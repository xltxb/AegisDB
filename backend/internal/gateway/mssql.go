package gateway

// Microsoft SQL Server(#241,ADR 0034):连接。判定见 mssql_split.go、mssql_judge.go。

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
)

// mssqlDSN:sqlserver://user:pass@host:port?database=…。
//
// encrypt=true + TrustServerCertificate:总是走 TLS(SQL Server 都支持,自带自签名证书),不校验证书 ——
// 与 MySQL 的 preferred、PostgreSQL 的 require 同一个档次:防窃听,不防冒充。
func mssqlDSN(conn *model.Connection, pw string) string {
	q := url.Values{}
	if db := strings.TrimSpace(conn.Database); db != "" {
		q.Set("database", db)
	}
	q.Set("encrypt", "true")
	q.Set("TrustServerCertificate", "true")
	q.Set("dial timeout", "8")
	q.Set("app name", "AegisDB")
	u := url.URL{
		Scheme:   "sqlserver",
		User:     url.UserPassword(conn.Username, pw),
		Host:     net.JoinHostPort(strings.Trim(conn.Host, "[]"), strconv.Itoa(conn.Port)),
		RawQuery: q.Encode(),
	}
	return u.String()
}

// 只读守卫(readonly_guard.go):SQL Server 没有会话级只读。一条"读"语句能带出副作用的,只有它调用的
// 函数 —— T-SQL 函数自己不能改表,却能调扩展存储过程(xp_cmdshell 一类)、借 OPENQUERY / OPENROWSET
// 把语句交给别的库;CLR 函数什么都能做。视图里也可以调函数,同义词、跨库引用能指到别的库里的函数。
// 所以只读执行在下发前查一遍当前库:
//
//   - 有 CLR 函数 / 聚合;
//   - 有函数或视图的定义里出现扩展过程、OLE 自动化、OPENQUERY / OPENROWSET / OPENDATASOURCE,
//     或定义加了密(看不见里面是什么);
//   - 有函数或视图引用了别的库、别的服务器的对象;
//   - 有指向别的库、别的服务器的同义词。
//
// 有就不执行(说不准就不执行)。语句自己用三段 / 四段名调别的库里的函数(otherdb.dbo.f())同样拒绝。
const mssqlHiddenEffectQuery = `SELECT TOP 1 s.name + '.' + o.name
FROM sys.objects o
JOIN sys.schemas s ON s.schema_id = o.schema_id
LEFT JOIN sys.sql_modules m ON m.object_id = o.object_id
WHERE o.is_ms_shipped = 0 AND (
  o.type IN ('FS', 'FT', 'AF')
  OR (o.type IN ('FN', 'IF', 'TF', 'V') AND (
    m.definition IS NULL
    OR m.definition LIKE '%xp[_]%' OR m.definition LIKE '%sp[_]OA%'
    OR m.definition LIKE '%OPENQUERY%' OR m.definition LIKE '%OPENROWSET%' OR m.definition LIKE '%OPENDATASOURCE%'
    OR EXISTS (SELECT 1 FROM sys.sql_expression_dependencies d
               WHERE d.referencing_id = o.object_id
                 AND (d.referenced_database_name IS NOT NULL OR d.referenced_server_name IS NOT NULL))))
)
UNION ALL
SELECT TOP 1 SCHEMA_NAME(y.schema_id) + '.' + y.name FROM sys.synonyms y
WHERE PARSENAME(y.base_object_name, 3) IS NOT NULL`

// tsqlCrossDBCallRe:a.b.c( 或 a..c( —— 调用别的库(或别的服务器)里的函数。
var tsqlCrossDBCallRe = regexp.MustCompile(`(?:^|[^\pL\pN_@#$."])((?:"[^"]*"|[\pL_][\pL\pN_@#$]*)\s*\.\s*(?:"[^"]*"|[\pL_][\pL\pN_@#$]*)?\s*\.\s*(?:"[^"]*"|[\pL_][\pL\pN_@#$]*)(?:\s*\.\s*(?:"[^"]*"|[\pL_][\pL\pN_@#$]*))?)\s*\(`)

// mssqlHiddenEffect:只读执行不能下发时的原因(nil = 可以)。ctx 结束时返回 ctx 的错误。
func mssqlHiddenEffect(ctx context.Context, q queryRunner, query string) (*model.RuleRef, error) {
	for _, u := range mssqlJudgeUnits(query) {
		if m := tsqlCrossDBCallRe.FindStringSubmatch(blankStringLiterals(u)); m != nil {
			return model.NewRuleRef(model.BizUDF, "name", strings.Join(strings.Fields(m[1]), "")), nil
		}
	}
	rows, err := q.QueryContext(ctx, mssqlHiddenEffectQuery)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return model.NewRuleRef(model.BizHiddenCheckFailed, "err", err.Error()), nil
	}
	defer rows.Close()
	if rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return model.NewRuleRef(model.BizHiddenCheckFailed, "err", err.Error()), nil
		}
		return model.NewRuleRef(model.BizUDF, "name", name), nil
	}
	if err := rows.Err(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return model.NewRuleRef(model.BizHiddenCheckFailed, "err", err.Error()), nil
	}
	return nil, nil
}

// mssqlDatabasesQuery:登录账号能进的、在线的库(系统库不列)。
const mssqlDatabasesQuery = `SELECT name FROM sys.databases
WHERE state_desc = 'ONLINE' AND name NOT IN ('master', 'tempdb', 'model', 'msdb') AND HAS_DBACCESS(name) = 1
ORDER BY name`

// mssqlTablesQuery:当前库的表与视图(schema, 名字)。
const mssqlTablesQuery = `SELECT TABLE_SCHEMA, TABLE_NAME FROM INFORMATION_SCHEMA.TABLES
WHERE TABLE_TYPE IN ('BASE TABLE', 'VIEW') AND TABLE_SCHEMA NOT IN ('sys', 'INFORMATION_SCHEMA')
ORDER BY TABLE_SCHEMA, TABLE_NAME`

// realMetadataMSSQL:连接上的库(没填库名时是登录的默认库)的表、视图与列;注释取 MS_Description。
func realMetadataMSSQL(ctx context.Context, db *sql.DB) ([]MetaTableRow, []MetaColumnRow, error) {
	trows, err := db.QueryContext(ctx, `SELECT DB_NAME(), s.name, o.name, o.type,
		CAST(ISNULL(ep.value, '') AS nvarchar(4000))
		FROM sys.objects o
		JOIN sys.schemas s ON s.schema_id = o.schema_id
		LEFT JOIN sys.extended_properties ep ON ep.class = 1 AND ep.major_id = o.object_id AND ep.minor_id = 0 AND ep.name = 'MS_Description'
		WHERE o.type IN ('U', 'V') AND o.is_ms_shipped = 0
		ORDER BY s.name, o.name`)
	if err != nil {
		return nil, nil, err
	}
	tables := []MetaTableRow{}
	for trows.Next() {
		var dbName, schema, name, typ, comment string
		if err := trows.Scan(&dbName, &schema, &name, &typ, &comment); err != nil {
			trows.Close()
			return nil, nil, err
		}
		kind := "table"
		if strings.TrimSpace(typ) == "V" {
			kind = "view"
		}
		tables = append(tables, MetaTableRow{Database: dbName, Schema: schema, Table: name, Kind: kind, Comment: comment})
	}
	err = trows.Err()
	trows.Close()
	if err != nil {
		return nil, nil, err
	}
	crows, err := db.QueryContext(ctx, `SELECT DB_NAME(), s.name, o.name, c.column_id, c.name,
		TYPE_NAME(c.user_type_id) +
		  CASE WHEN TYPE_NAME(c.user_type_id) IN ('varchar', 'char', 'varbinary', 'binary')
		         THEN '(' + CASE WHEN c.max_length = -1 THEN 'max' ELSE CAST(c.max_length AS varchar(10)) END + ')'
		       WHEN TYPE_NAME(c.user_type_id) IN ('nvarchar', 'nchar')
		         THEN '(' + CASE WHEN c.max_length = -1 THEN 'max' ELSE CAST(c.max_length / 2 AS varchar(10)) END + ')'
		       WHEN TYPE_NAME(c.user_type_id) IN ('decimal', 'numeric')
		         THEN '(' + CAST(c.precision AS varchar(10)) + ',' + CAST(c.scale AS varchar(10)) + ')'
		       ELSE '' END,
		c.is_nullable, ISNULL(OBJECT_DEFINITION(c.default_object_id), ''),
		CAST(ISNULL(ep.value, '') AS nvarchar(4000)),
		CASE WHEN EXISTS (SELECT 1 FROM sys.indexes i JOIN sys.index_columns ic
		                    ON ic.object_id = i.object_id AND ic.index_id = i.index_id
		                  WHERE i.object_id = o.object_id AND i.is_primary_key = 1 AND ic.column_id = c.column_id)
		     THEN 1 ELSE 0 END
		FROM sys.columns c
		JOIN sys.objects o ON o.object_id = c.object_id
		JOIN sys.schemas s ON s.schema_id = o.schema_id
		LEFT JOIN sys.extended_properties ep ON ep.class = 1 AND ep.major_id = c.object_id AND ep.minor_id = c.column_id AND ep.name = 'MS_Description'
		WHERE o.type IN ('U', 'V') AND o.is_ms_shipped = 0
		ORDER BY s.name, o.name, c.column_id`)
	if err != nil {
		return nil, nil, err
	}
	defer crows.Close()
	cols := []MetaColumnRow{}
	for crows.Next() {
		if len(cols) >= maxMetaRows {
			return tables, cols, ErrMetaTruncated
		}
		var c MetaColumnRow
		var nullable, pk bool
		if err := crows.Scan(&c.Database, &c.Schema, &c.Table, &c.Ordinal, &c.Name, &c.DataType, &nullable, &c.Default, &c.Comment, &pk); err != nil {
			return nil, nil, err
		}
		c.Nullable, c.IsPK = nullable, pk
		cols = append(cols, c)
	}
	return tables, cols, crows.Err()
}

// mssqlDefaultSchema:不带 schema 的名字落在登录用户的默认 schema(多半是 dbo)。
func mssqlDefaultSchema(ctx context.Context, conn *model.Connection) (string, error) {
	db, release, err := openConn(conn)
	if err != nil {
		return "", err
	}
	defer release()
	var s string
	err = db.QueryRowContext(ctx, `SELECT SCHEMA_NAME()`).Scan(&s)
	return s, err
}

// mssqlObjects:schema 下的函数、存储过程、触发器(表上的 DML 触发器按表的 schema 算)。
func mssqlObjects(conn *model.Connection, schema string) (*DbObjects, error) {
	db, release, err := openConn(conn)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), objectQueryTimeout)
	defer cancel()
	rows, err := db.QueryContext(ctx, `SELECT o.name, o.type FROM sys.objects o
		WHERE o.schema_id = SCHEMA_ID(@p1) AND o.is_ms_shipped = 0
		  AND o.type IN ('FN', 'IF', 'TF', 'FS', 'FT', 'P', 'PC', 'TR')
		ORDER BY o.name`, schema)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &DbObjects{}
	for rows.Next() {
		var name, typ string
		if err := rows.Scan(&name, &typ); err != nil {
			return nil, err
		}
		switch strings.TrimSpace(typ) {
		case "P", "PC":
			out.Procedures = append(out.Procedures, name)
		case "TR":
			out.Triggers = append(out.Triggers, name)
		default:
			out.Functions = append(out.Functions, name)
		}
	}
	return out, rows.Err()
}

// mssqlObjectSource:函数、存储过程、触发器、视图取 OBJECT_DEFINITION;表按 sys.columns 拼 CREATE TABLE。
func mssqlObjectSource(conn *model.Connection, schema, typ, name string) (string, error) {
	db, release, err := openConn(conn)
	if err != nil {
		return "", err
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), objectQueryTimeout)
	defer cancel()
	switch typ {
	case "table", "function", "procedure", "trigger", "view":
	default:
		return "", apimsg.Errorf("不支持的对象类型 %q", typ)
	}
	var otype, def sql.NullString
	err = db.QueryRowContext(ctx, `SELECT o.type, OBJECT_DEFINITION(o.object_id) FROM sys.objects o
		WHERE o.schema_id = SCHEMA_ID(@p1) AND o.name = @p2`, schema, name).Scan(&otype, &def)
	if errors.Is(err, sql.ErrNoRows) {
		return "", apimsg.Errorf("对象不存在(数据库 %s, schema %s)", conn.Database, schema)
	}
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(otype.String) != "U" {
		if !def.Valid {
			return "", apimsg.Errorf("对象的定义看不到(加密,或没有 VIEW DEFINITION 权限)")
		}
		return strings.TrimSpace(def.String), nil
	}
	return mssqlTableDDL(ctx, db, schema, name)
}

func mssqlQuoteIdent(s string) string { return "[" + strings.ReplaceAll(s, "]", "]]") + "]" }

// mssqlTableDDL 拼一张表的 CREATE TABLE:列(类型、IDENTITY、可空、默认值)与主键。
func mssqlTableDDL(ctx context.Context, db *sql.DB, schema, name string) (string, error) {
	rows, err := db.QueryContext(ctx, `SELECT c.name,
		TYPE_NAME(c.user_type_id) +
		  CASE WHEN TYPE_NAME(c.user_type_id) IN ('varchar', 'char', 'varbinary', 'binary')
		         THEN '(' + CASE WHEN c.max_length = -1 THEN 'max' ELSE CAST(c.max_length AS varchar(10)) END + ')'
		       WHEN TYPE_NAME(c.user_type_id) IN ('nvarchar', 'nchar')
		         THEN '(' + CASE WHEN c.max_length = -1 THEN 'max' ELSE CAST(c.max_length / 2 AS varchar(10)) END + ')'
		       WHEN TYPE_NAME(c.user_type_id) IN ('decimal', 'numeric')
		         THEN '(' + CAST(c.precision AS varchar(10)) + ',' + CAST(c.scale AS varchar(10)) + ')'
		       WHEN TYPE_NAME(c.user_type_id) IN ('datetime2', 'time', 'datetimeoffset')
		         THEN '(' + CAST(c.scale AS varchar(10)) + ')'
		       ELSE '' END,
		c.is_identity, c.is_nullable, ISNULL(OBJECT_DEFINITION(c.default_object_id), '')
		FROM sys.columns c WHERE c.object_id = OBJECT_ID(@p1)
		ORDER BY c.column_id`, mssqlQuoteIdent(schema)+"."+mssqlQuoteIdent(name))
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var col, typ, def string
		var ident, nullable bool
		if err := rows.Scan(&col, &typ, &ident, &nullable, &def); err != nil {
			return "", err
		}
		l := "  " + mssqlQuoteIdent(col) + " " + typ
		if ident {
			l += " IDENTITY"
		}
		if nullable {
			l += " NULL"
		} else {
			l += " NOT NULL"
		}
		if def != "" {
			l += " DEFAULT " + def
		}
		lines = append(lines, l)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(lines) == 0 {
		return "", apimsg.Errorf("对象不存在(数据库 %s, schema %s)", "", schema)
	}
	krows, err := db.QueryContext(ctx, `SELECT i.name, c.name FROM sys.indexes i
		JOIN sys.index_columns ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id
		JOIN sys.columns c ON c.object_id = ic.object_id AND c.column_id = ic.column_id
		WHERE i.object_id = OBJECT_ID(@p1) AND i.is_primary_key = 1
		ORDER BY ic.key_ordinal`, mssqlQuoteIdent(schema)+"."+mssqlQuoteIdent(name))
	if err != nil {
		return "", err
	}
	defer krows.Close()
	var pkName string
	var pkCols []string
	for krows.Next() {
		var c string
		if err := krows.Scan(&pkName, &c); err != nil {
			return "", err
		}
		pkCols = append(pkCols, mssqlQuoteIdent(c))
	}
	if err := krows.Err(); err != nil {
		return "", err
	}
	if len(pkCols) > 0 {
		lines = append(lines, "  CONSTRAINT "+mssqlQuoteIdent(pkName)+" PRIMARY KEY ("+strings.Join(pkCols, ", ")+")")
	}
	return "CREATE TABLE " + mssqlQuoteIdent(schema) + "." + mssqlQuoteIdent(name) + " (\n" + strings.Join(lines, ",\n") + "\n);", nil
}

// mssqlLiteral 写 SQL Server 的字面量:字符串 N'…'(换行写成 NCHAR(13) / NCHAR(10) 拼接)、二进制 0x…、
// bit 写 1 / 0。
//
// 换行不能留在字面量里:导出文件常用 sqlcmd / SSMS 回放,它们按行认 GO,字符串里单独一行的 GO 也会把
// 批次切开 —— 一条数据写着 '<换行>GO<换行>EXEC xp_cmdshell …',回放的人就执行了后半截(与 Oracle 的
// quoteOracleString 同一个理由)。
func mssqlLiteral(c Cell) string {
	switch c.Kind {
	case KindNumber:
		if numberLiteralRe.MatchString(c.Text) {
			return c.Text
		}
	case KindBool:
		switch strings.ToLower(c.Text) {
		case "true", "t", "1":
			return "1"
		case "false", "f", "0":
			return "0"
		}
	case KindBinary:
		if c.Text == "" {
			return "0x"
		}
		return "0x" + strings.ToUpper(hex.EncodeToString([]byte(c.Text)))
	}
	return mssqlQuoteString(c.Text)
}

func mssqlQuoteString(s string) string {
	if !strings.ContainsAny(s, "\r\n") {
		return "N'" + strings.ReplaceAll(s, "'", "''") + "'"
	}
	var parts []string
	start := 0
	flush := func(end int) {
		if end > start {
			parts = append(parts, "N'"+strings.ReplaceAll(s[start:end], "'", "''")+"'")
		}
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\n':
			flush(i)
			parts = append(parts, "NCHAR(10)")
			start = i + 1
		case '\r':
			flush(i)
			parts = append(parts, "NCHAR(13)")
			start = i + 1
		}
	}
	flush(len(s))
	return strings.Join(parts, " + ")
}
