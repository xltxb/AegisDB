package gateway

// Hive(#249,ADR 0038):HiveServer2 的 Thrift 协议(gohive,外面包的 database/sql 驱动在 hive_driver.go)。
//
// 服务器行为决定了这里的写法(本地 apache/hive 容器实测):
//
//   - 一次只收一条语句,结尾的分号也不收。
//   - 不报影响行数。
//   - 没有 information_schema(要另装 sys 库):库表树、取列、元数据走 SHOW DATABASES / SHOW TABLES /
//     SHOW VIEWS / DESCRIBE / SHOW TBLPROPERTIES。
//   - EXPLAIN 对查询、DML、DDL、USE、LOAD 都只出计划不执行;EXPLAIN ANALYZE 会执行。
//   - 没有只读事务,也没有会话级只读。只读执行靠语句本身:判定确认是读,语句里调用的函数都是
//     内置函数(SHOW FUNCTIONS 列出的),并且不是 reflect / java_method / in_file 这类有副作用的;
//     永久函数(CREATE FUNCTION … USING JAR)不在内置清单里,一律不执行。

import (
	"context"
	"database/sql"
	"encoding/hex"
	"regexp"
	"slices"
	"strings"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
)

// hiveNameRe:库名(拼进连接串与 SHOW … IN)。
var hiveNameRe = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

func hiveDSN(conn *model.Connection, pw string) (string, bool) {
	db := strings.TrimSpace(conn.Database)
	if !ValidHost(conn.Host) || conn.Username == "" || (db != "" && !hiveNameRe.MatchString(db)) ||
		strings.ContainsFunc(conn.Username, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "", false
	}
	port := conn.Port
	if port == 0 {
		port = 10000
	}
	if db == "" {
		db = "default"
	}
	return hiveDSNString(strings.Trim(conn.Host, "[]"), port, conn.Username, pw, db), true
}

// hiveRefuse:多于一条语句不交给驱动。
func hiveRefuse(query string) error {
	if len(hiveExecUnits(query)) > 1 {
		return apimsg.Errorf("Hive 一次只能执行一条语句")
	}
	return nil
}

// hiveSingle:下发的那一条(去掉结尾分号)。
func hiveSingle(query string) (string, error) {
	if err := hiveRefuse(query); err != nil {
		return "", err
	}
	if us := hiveExecUnits(query); len(us) == 1 {
		return us[0], nil
	}
	return query, nil
}

// hiveRun 执行一条语句。改数据的语句服务器不报行数。
func hiveRun(ctx context.Context, runner sqlRunner, query string) (ExecResult, error) {
	stmt, err := hiveSingle(query)
	if err != nil {
		return ExecResult{}, err
	}
	if strings.TrimSpace(stmt) == "" {
		return ExecResult{Output: "执行成功", RowsUnknown: true}, nil
	}
	norm := hiveNorm(stmt)
	switch strings.ToUpper(hiveVerb(norm)) {
	case "INSERT", "UPDATE", "DELETE", "MERGE", "LOAD":
		if !strings.EqualFold(firstWord(norm), "EXPLAIN") {
			_, err := runner.ExecContext(ctx, stmt)
			phaseMark(ctx, func(p *phaseRec) { p.sent = time.Now() })
			if err != nil {
				return ExecResult{}, err
			}
			return ExecResult{Output: "执行成功", RowsUnknown: true}, nil
		}
	}
	rows, err := runner.QueryContext(ctx, stmt)
	phaseMark(ctx, func(p *phaseRec) { p.sent = time.Now() })
	if err != nil {
		return ExecResult{}, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return ExecResult{}, err
	}
	if len(cols) == 0 {
		return ExecResult{Output: "执行成功", RowsUnknown: true}, rows.Err()
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	types := make([]string, len(cols))
	if cts, cerr := rows.ColumnTypes(); cerr == nil {
		for i, ct := range cts {
			types[i] = ct.DatabaseTypeName()
		}
	}
	return collectRows(ctx, stmt, cols, &sqlRowSource{rows: rows, vals: vals, ptrs: ptrs, types: types}, "", nil)
}

// ---------------------------------------------------------------- 只读守卫

var (
	// 一次函数调用:名字(可带库名)后面跟括号
	hiveCallRe = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*(?:\s*\.\s*[A-Za-z_][A-Za-z0-9_]*)?|"[^"]*"(?:\s*\.\s*"[^"]*")?)\s*\(`)
	// 后面跟括号、却不是函数调用的词
	hiveNotCall = map[string]bool{"IN": true, "EXISTS": true, "VALUES": true, "OVER": true, "AS": true, "ON": true,
		"USING": true, "AND": true, "OR": true, "NOT": true, "WHEN": true, "THEN": true, "ELSE": true, "CASE": true,
		"FROM": true, "JOIN": true, "WHERE": true, "SELECT": true, "TABLE": true, "PARTITION": true, "ROWS": true,
		"RANGE": true, "BETWEEN": true, "VIEW": true, "INTERVAL": true, "WINDOW": true, "BY": true, "SETS": true,
		"CUBE": true, "ROLLUP": true, "ALL": true, "ANY": true, "SOME": true, "DISTINCT": true, "HAVING": true,
		"UNION": true, "EXCEPT": true, "INTERSECT": true, "WITH": true, "LIMIT": true, "IS": true, "LIKE": true,
		"RLIKE": true, "REGEXP": true, "DECIMAL": true, "VARCHAR": true, "CHAR": true, "CAST": true, "TRY_CAST": true,
		"EXTRACT": true, "SORT": true, "CLUSTER": true, "DISTRIBUTE": true, "ORDER": true, "GROUP": true,
		"LATERAL": true, "OUTER": true, "INNER": true, "LEFT": true, "RIGHT": true, "FULL": true, "CROSS": true,
		"SEMI": true, "ANTI": true, "EXPLAIN": true, "PRECEDING": true, "FOLLOWING": true, "ROW": true, "COLUMNS": true}
)

// hiveStrLitRe:规范化之后的字符串字面量(里面的引号已经换掉)。
var hiveStrLitRe = regexp.MustCompile(`'[^']*'`)

// hiveCalls:语句里调用的函数名(小写;限定名保留点号)。
func hiveCalls(u string) []string {
	var out []string
	text := hiveStrLitRe.ReplaceAllString(u, "''") // 字符串的内容不算;"…" 是反引号标识符,留着
	for _, m := range hiveCallRe.FindAllStringSubmatch(text, -1) {
		name := strings.ToLower(strings.Join(strings.Fields(m[1]), ""))
		if hiveNotCall[strings.ToUpper(name)] {
			continue
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// hiveHiddenEffect:只读执行前查语句里调用的函数。有副作用的内置函数、不在内置清单里的函数(永久函数、
// 库名限定的函数)都拒绝,并说出是哪一个。
func hiveHiddenEffect(ctx context.Context, runner sqlRunner, query string) (*model.RuleRef, error) {
	if fn := hiveEffectful(query); fn != "" {
		return model.NewRuleRef(model.BizFunc, "name", fn), nil
	}
	var calls []string
	for _, u := range hiveJudgeUnits(query) {
		for _, c := range hiveCalls(u) {
			if !slices.Contains(calls, c) {
				calls = append(calls, c)
			}
		}
	}
	if len(calls) == 0 {
		return nil, nil
	}
	rows, err := runner.QueryContext(ctx, "SHOW FUNCTIONS")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	builtin := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		if !strings.Contains(n, ".") { // 库名限定的是永久函数
			builtin[strings.ToLower(n)] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, c := range calls {
		if !builtin[c] {
			return model.NewRuleRef(model.BizUDF, "name", strings.ReplaceAll(c, `"`, "")), nil
		}
	}
	return nil, nil
}

// ---------------------------------------------------------------- 库表树与元数据

// hiveQuote:`名字`。
func hiveQuote(name string) string { return "`" + strings.ReplaceAll(name, "`", "``") + "`" }

func hiveStrings(ctx context.Context, db *sql.DB, q string) ([]string, error) {
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s sql.NullString
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s.String)
	}
	return out, rows.Err()
}

// hiveSchema:库 → 表(含视图)。库字段填了库时只列这个库。
func hiveSchema(conn *model.Connection) ([]SchemaGroup, error) {
	db, release, err := openConn(conn)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var dbs []string
	if d := strings.TrimSpace(conn.Database); d != "" {
		dbs = []string{d}
	} else if dbs, err = hiveStrings(ctx, db, "SHOW DATABASES"); err != nil {
		return nil, err
	}
	out := []SchemaGroup{}
	n := 0
	for _, d := range dbs {
		if !hiveNameRe.MatchString(d) {
			continue
		}
		tables, err := hiveStrings(ctx, db, "SHOW TABLES IN "+hiveQuote(d))
		if err != nil {
			return nil, err
		}
		if len(tables) == 0 {
			tables = []string{}
		}
		out = append(out, SchemaGroup{Database: d, Tables: tables})
		if n += len(tables) + 1; n >= maxSchemaRows {
			break
		}
	}
	return out, nil
}

// hiveDescribe:DESCRIBE 的列(到空行或 # 开头的段落为止:后面是分区信息,分区列已经在前面列过)。
func hiveDescribe(ctx context.Context, db *sql.DB, qualified string) ([][3]string, error) {
	rows, err := db.QueryContext(ctx, "DESCRIBE "+qualified)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][3]string
	for rows.Next() {
		var name, typ, cmt sql.NullString
		if err := rows.Scan(&name, &typ, &cmt); err != nil {
			return nil, err
		}
		n := strings.TrimSpace(name.String)
		if n == "" || strings.HasPrefix(n, "#") {
			break
		}
		out = append(out, [3]string{n, strings.TrimSpace(typ.String), strings.TrimSpace(cmt.String)})
	}
	return out, rows.Err()
}

func hiveQualified(qual, table string) (string, error) {
	if qual != "" && !hiveNameRe.MatchString(qual) {
		return "", ErrBadTableName
	}
	t := hiveQuote(strings.ToLower(table))
	if qual == "" {
		return t, nil
	}
	return hiveQuote(strings.ToLower(qual)) + "." + t, nil
}

// hiveColumns:一张表的列名。不存在的表返回空切片。
func hiveColumns(conn *model.Connection, qual, table string) ([]string, error) {
	q, err := hiveQualified(qual, table)
	if err != nil {
		return nil, err
	}
	db, release, err := openConn(conn)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), columnsTimeout)
	defer cancel()
	cols, err := hiveDescribe(ctx, db, q)
	if err != nil {
		if strings.Contains(err.Error(), "not found") || strings.Contains(err.Error(), "does not exist") {
			return []string{}, nil
		}
		return nil, err
	}
	out := []string{}
	for _, c := range cols {
		out = append(out, c[0])
	}
	return out, nil
}

// realMetadataHive:表、视图与列,逐表 DESCRIBE;表注释取 SHOW TBLPROPERTIES。库字段填了库时只探查这个库。
// Hive 没有主键约束可依赖(NOT VALIDATE 的约束不强制),不标。
func realMetadataHive(ctx context.Context, db *sql.DB, conn *model.Connection) ([]MetaTableRow, []MetaColumnRow, error) {
	var dbs []string
	var err error
	if d := strings.TrimSpace(conn.Database); d != "" {
		dbs = []string{d}
	} else if dbs, err = hiveStrings(ctx, db, "SHOW DATABASES"); err != nil {
		return nil, nil, err
	}
	tables := []MetaTableRow{}
	cols := []MetaColumnRow{}
	for _, d := range dbs {
		if !hiveNameRe.MatchString(d) {
			continue
		}
		names, err := hiveStrings(ctx, db, "SHOW TABLES IN "+hiveQuote(d))
		if err != nil {
			return nil, nil, err
		}
		views, err := hiveStrings(ctx, db, "SHOW VIEWS IN "+hiveQuote(d))
		if err != nil {
			return nil, nil, err
		}
		for _, t := range names {
			q := hiveQuote(d) + "." + hiveQuote(t)
			row := MetaTableRow{Database: d, Table: t, Kind: "table"}
			if slices.Contains(views, t) {
				row.Kind = "view"
			}
			if props, err := db.QueryContext(ctx, "SHOW TBLPROPERTIES "+q+"('comment')"); err == nil {
				for props.Next() {
					var k, v sql.NullString
					if props.Scan(&k, &v) == nil && k.String == "comment" {
						row.Comment = v.String
					}
				}
				props.Close()
			}
			tables = append(tables, row)
			desc, err := hiveDescribe(ctx, db, q)
			if err != nil {
				continue // 读不了的表(权限、坏的 SerDe):列空着,别的表照常
			}
			for i, c := range desc {
				if len(cols) >= maxMetaRows {
					return tables, cols, ErrMetaTruncated
				}
				cols = append(cols, MetaColumnRow{Database: d, Table: t, Ordinal: i + 1, Name: c[0], DataType: c[1],
					Nullable: true, Comment: c[2]})
			}
		}
	}
	return tables, cols, nil
}

// hiveObjects:Hive 的永久函数在 SHOW FUNCTIONS 里列不出来,没有存储过程:给空清单。
func hiveObjects() (*DbObjects, error) {
	return &DbObjects{Functions: []string{}, Procedures: []string{}}, nil
}

// hiveObjectSource:表与视图的建表语句(SHOW CREATE TABLE 对两者都适用)。
func hiveObjectSource(conn *model.Connection, scope, typ, name string) (string, error) {
	if typ != "table" && typ != "view" {
		return "", apimsg.Errorf("不支持的对象类型 %q", typ)
	}
	q, err := hiveQualified(scope, name)
	if err != nil {
		return "", err
	}
	db, release, err := openConn(conn)
	if err != nil {
		return "", err
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), objectQueryTimeout)
	defer cancel()
	lines, err := hiveStrings(ctx, db, "SHOW CREATE TABLE "+q)
	if err != nil {
		return "", err
	}
	return strings.Join(lines, "\n"), nil
}

// hiveDefaultSchema:不带库名的表落在当前库。
func hiveDefaultSchema(ctx context.Context, conn *model.Connection) (string, error) {
	db, release, err := openConn(conn)
	if err != nil {
		return "", err
	}
	defer release()
	var s sql.NullString
	err = db.QueryRowContext(ctx, "SELECT current_database()").Scan(&s)
	return s.String, err
}

// ---------------------------------------------------------------- 语法预检

// hiveNotCheckable:EXPLAIN 包不了的语句(会话命令、资源、文件命令、已经是 EXPLAIN 的)。
var hiveNotCheckable = map[string]bool{"EXPLAIN": true, "SET": true, "RESET": true, "ADD": true, "LIST": true,
	"DELETE RESOURCE": true, "RELOAD": true, "COMPILE": true, "DFS": true, "": true}

// hiveSyntaxCheckable:EXPLAIN 只编译、不执行,查询、DML、DDL 都能预检。
func hiveSyntaxCheckable(stmt string) bool {
	units := hiveExecUnits(stmt)
	if len(units) != 1 {
		return false
	}
	n := hiveNorm(units[0])
	return !hiveNotCheckable[strings.ToUpper(firstWord(n))] && !hiveNotCheckable[hiveVerb(n)]
}

func hiveCheckSyntax(ctx context.Context, db *sql.DB, stmt string) error {
	units := hiveExecUnits(stmt)
	if len(units) != 1 {
		return ErrSyntaxCheckUnsupported
	}
	rows, err := db.QueryContext(ctx, "EXPLAIN "+units[0])
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
	}
	return rows.Err()
}

// ---------------------------------------------------------------- 导出字面量

// hiveLiteral:导出成 SQL 时一格值的 Hive 字面量。字符串里反斜杠是转义符;二进制写成 unhex('…')
// (VALUES 里能写函数调用);NaN / Infinity 写成 cast('…' as double)。
func hiveLiteral(c Cell) string {
	switch c.Kind {
	case KindNumber:
		if numberLiteralRe.MatchString(c.Text) {
			return c.Text
		}
		switch strings.ToLower(c.Text) {
		case "nan":
			return "cast('NaN' as double)"
		case "+inf", "inf", "infinity":
			return "cast('Infinity' as double)"
		case "-inf", "-infinity":
			return "cast('-Infinity' as double)"
		}
	case KindBool:
		switch strings.ToLower(c.Text) {
		case "true", "1":
			return "TRUE"
		case "false", "0":
			return "FALSE"
		}
	case KindBinary:
		return "unhex('" + hex.EncodeToString([]byte(c.Text)) + "')"
	}
	return hiveQuoteString(c.Text)
}
