package gateway

// Databricks(#255,ADR 0041):SQL warehouse / 集群的 Thrift-over-HTTP 接口(databricks-sql-go,外面包的驱动在
// databricks_driver.go)。
//
// 服务器行为决定了这里的写法:
//
//   - 一次只收一条语句(复合语句 BEGIN … END 算一条)。
//   - 改数据的语句返回一行 num_affected_rows(…):影响行数从这里取。
//   - 三段名 catalog.schema.表。库字段可以填 catalog,或 catalog.schema;不填时库表树先列 catalog。
//   - 库表树、取列、元数据用 SHOW CATALOGS / SHOW SCHEMAS / SHOW TABLES / DESCRIBE TABLE:Unity Catalog 与
//     本地测试用的 Spark(没有 information_schema)都认。
//   - EXPLAIN 只出计划,不执行(DML、DDL 也是)。
//   - 没有只读事务,也没有会话级只读。只读执行靠语句本身:判定确认是读,不调越出这次查询的函数,
//     语句里调用的函数都是系统函数(SHOW SYSTEM FUNCTIONS 列出的);Unity Catalog 里建的函数一律不执行。

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
	"aegisdb/pkg/crypto"
)

var (
	// dbxNameRe:catalog 与 schema 的名字(进驱动的连接串,也拼进 SHOW … IN)
	dbxNameRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]{0,254}$`)
	// dbxPathRe:SQL warehouse / 集群的 HTTP 路径
	dbxPathRe = regexp.MustCompile(`^/[A-Za-z0-9_./-]{1,500}$`)
	// dbxTestPlain:只给测试:本地的替身走 http
	dbxTestPlain bool
)

// CheckDatabricksOptions:HTTP 路径的写法(保存连接时与连接时都查)。
func CheckDatabricksOptions(opts map[string]string) error {
	if p := strings.TrimSpace(opts["httpPath"]); p != "" && (!dbxPathRe.MatchString(p) || strings.Contains(p, "..")) {
		return apimsg.Errorf("httpPath 不是 SQL warehouse 或集群的 HTTP 路径写法(形如 /sql/1.0/warehouses/…)")
	}
	return nil
}

// CheckDatabricksDatabase:库字段是 catalog,或 catalog.schema。
func CheckDatabricksDatabase(db string) error {
	cat, sch := sfSplitDatabase(db)
	if (cat == "" && sch != "") || (cat != "" && !dbxNameRe.MatchString(cat)) || (sch != "" && !dbxNameRe.MatchString(sch)) {
		return apimsg.Errorf("库字段填 catalog,或 catalog.schema(字母、数字、下划线、连字符)")
	}
	return nil
}

// dbxConfigOf:连接的地址、HTTP 路径、catalog / schema 与令牌;字段不合规时 ok = false。
func dbxConfigOf(conn *model.Connection) (dbxConfig, bool) {
	path := strings.TrimSpace(conn.EngineOptions["httpPath"])
	if !ValidHost(conn.Host) || path == "" || CheckDatabricksOptions(conn.EngineOptions) != nil ||
		CheckDatabricksDatabase(conn.Database) != nil {
		return dbxConfig{}, false
	}
	token, err := crypto.DecryptSecret(conn.EngineSecret)
	if err != nil || strings.TrimSpace(token) == "" {
		return dbxConfig{}, false
	}
	cat, sch := sfSplitDatabase(conn.Database)
	port := conn.Port
	if port == 0 {
		port = 443
	}
	return dbxConfig{Host: strings.Trim(conn.Host, "[]"), Port: port, Path: path, Catalog: cat, Schema: sch,
		Token: strings.TrimSpace(token), Plain: dbxTestPlain}, true
}

func dbxDSN(conn *model.Connection) (string, bool) {
	cfg, ok := dbxConfigOf(conn)
	if !ok {
		return "", false
	}
	return cfg.dsn(), true
}

// dbxSingle:下发的那一条。多于一个单元时拒绝:网关的通道一次只交一条。
func dbxSingle(query string) (string, error) {
	us := dbxExecUnits(query)
	if len(us) > 1 {
		return "", apimsg.Errorf("Databricks 一次只能执行一条语句(或一整段复合语句)")
	}
	if len(us) == 1 {
		return us[0], nil
	}
	return query, nil
}

// dbxRun 执行一条语句。改数据的语句从结果的 num_affected_rows 取影响行数;DDL 与授权只报成功。
func dbxRun(ctx context.Context, runner sqlRunner, query string) (ExecResult, error) {
	stmt, err := dbxSingle(query)
	if err != nil {
		return ExecResult{}, err
	}
	if strings.TrimSpace(stmt) == "" {
		return ExecResult{Output: "执行成功", RowsUnknown: true}, nil
	}
	if !dbxScript(stmt) {
		norm := dbxNorm(stmt)
		verb := dbxVerb(norm)
		explain := strings.EqualFold(firstWord(norm), "EXPLAIN")
		switch cap := (dbxDialect{}).Capability(verb); {
		case explain:
		case verb == "INSERT" || verb == "UPDATE" || verb == "DELETE" || verb == "MERGE":
			return dbxRunDML(ctx, runner, stmt)
		case cap == "ddl" || cap == "grant":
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
	return spCollect(ctx, stmt, rows, "", nil)
}

// dbxRunDML:改数据的语句。结果的第一列是 num_affected_rows 时报影响行数,否则如实说行数未知。
func dbxRunDML(ctx context.Context, runner sqlRunner, stmt string) (ExecResult, error) {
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
	var n sql.NullInt64
	if len(cols) > 0 && cols[0] == "num_affected_rows" && rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		ptrs[0] = &n
		for i := 1; i < len(cols); i++ {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return ExecResult{}, err
		}
	}
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		return ExecResult{}, err
	}
	if !n.Valid {
		return ExecResult{Output: "执行成功", RowsUnknown: true}, nil
	}
	return ExecResult{Output: fmt.Sprintf("执行成功 · %d 行受影响", n.Int64), Rows: int(n.Int64),
		OutputRef: model.NewRuleRef(model.OutExecAffected, "n", strconv.FormatInt(n.Int64, 10))}, nil
}

// ---------------------------------------------------------------- 只读守卫

// dbxHiddenEffect:只读执行前查语句。复合语句、动态语句、越出这次查询的调用直接拒绝;语句里调用的函数
// 不是系统函数(Unity Catalog 里建的 SQL / Python 函数)的,也拒绝,并说出是哪一个。
func dbxHiddenEffect(ctx context.Context, runner sqlRunner, query string) (*model.RuleRef, error) {
	if dbxScript(query) {
		return model.NewRuleRef(model.BizNotSelect, "verb", "BEGIN … END"), nil
	}
	if fn := dbxEffectful(query); fn != "" {
		return model.NewRuleRef(model.BizFunc, "name", fn), nil
	}
	var calls []string
	for _, p := range dbxPieces(query) {
		if strings.EqualFold(firstWord(p.norm), "EXECUTE") {
			return model.NewRuleRef(model.BizNotSelect, "verb", "EXECUTE IMMEDIATE"), nil
		}
	}
	for _, u := range dbxJudgeUnits(query) {
		for _, c := range hiveCalls(u) {
			if !slices.Contains(calls, c) {
				calls = append(calls, c)
			}
		}
	}
	if len(calls) == 0 {
		return nil, nil
	}
	rows, err := runner.QueryContext(ctx, "SHOW SYSTEM FUNCTIONS")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	builtin := map[string]bool{}
	for rows.Next() {
		var n sql.NullString
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		builtin[strings.ToLower(n.String)] = true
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

// dbxQualified:各段加反引号;限定名可以是 schema,或 catalog.schema。不带时落在连接的 catalog / schema。
func dbxQualified(qual, name string) (string, error) {
	var parts []string
	if qual != "" {
		parts = strings.Split(qual, ".")
		if len(parts) > 2 {
			return "", ErrBadTableName
		}
		for _, p := range parts {
			if !dbxNameRe.MatchString(p) {
				return "", ErrBadTableName
			}
		}
	}
	if name == "" || strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "", ErrBadTableName
	}
	q := make([]string, 0, len(parts)+1)
	for _, p := range append(parts, name) {
		q = append(q, hiveQuote(p))
	}
	return strings.Join(q, "."), nil
}

// dbxNames:SHOW … 的某一列(按列名找;找不到用第一列)。
func dbxNames(ctx context.Context, db *sql.DB, q, col string, skip func(row map[string]any) bool) ([]string, error) {
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	idx := max(slices.Index(cols, col), 0)
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	var out []string
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := map[string]any{}
		for i, c := range cols {
			row[c] = vals[i]
		}
		if skip != nil && skip(row) {
			continue
		}
		if s, ok := vals[idx].(string); ok {
			out = append(out, s)
		}
	}
	return out, rows.Err()
}

// dbxTemporary:SHOW TABLES 里的临时视图(会话里的,不属于任何 schema)。
func dbxTemporary(row map[string]any) bool { b, _ := row["isTemporary"].(bool); return b }

// dbxSchemas:catalog 里的 schema(不含 information_schema)。
func dbxSchemas(ctx context.Context, db *sql.DB, cat string) ([]string, error) {
	names, err := dbxNames(ctx, db, "SHOW SCHEMAS IN "+hiveQuote(cat), "databaseName", nil)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(names, func(s string) bool { return strings.EqualFold(s, "information_schema") }), nil
}

// dbxSchema:没填 catalog 时列 catalog;填了时 catalog → schema → 表(含视图)。
func dbxSchema(conn *model.Connection) ([]SchemaGroup, error) {
	db, release, err := openConn(conn)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cat, _ := sfSplitDatabase(conn.Database)
	if cat == "" {
		cats, err := dbxNames(ctx, db, "SHOW CATALOGS", "catalog", nil)
		if err != nil {
			return nil, err
		}
		out := []SchemaGroup{}
		for _, c := range cats {
			if out = append(out, SchemaGroup{Database: c}); len(out) >= maxSchemaRows {
				break
			}
		}
		return out, nil
	}
	schemas, err := dbxSchemas(ctx, db, cat)
	if err != nil {
		return nil, err
	}
	g := SchemaGroup{Database: cat, Schemas: []SchemaEntry{}}
	n := 0
	for _, s := range schemas {
		if !dbxNameRe.MatchString(s) {
			continue
		}
		tables, err := dbxNames(ctx, db, "SHOW TABLES IN "+hiveQuote(cat)+"."+hiveQuote(s), "tableName", dbxTemporary)
		if err != nil {
			return nil, err
		}
		if tables == nil {
			tables = []string{}
		}
		g.Schemas = append(g.Schemas, SchemaEntry{Name: s, Tables: tables})
		if n += len(tables) + 1; n >= maxSchemaRows {
			break
		}
	}
	return []SchemaGroup{g}, nil
}

// dbxDescribe:DESCRIBE TABLE EXTENDED 的列(到空行或 # 开头的段落为止)与表注释(详细信息里的 Comment)。
func dbxDescribe(ctx context.Context, db *sql.DB, qualified string) ([][3]string, string, error) {
	rows, err := db.QueryContext(ctx, "DESCRIBE TABLE EXTENDED "+qualified)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var cols [][3]string
	comment, inCols := "", true
	for rows.Next() {
		var name, typ, cmt sql.NullString
		if err := rows.Scan(&name, &typ, &cmt); err != nil {
			return nil, "", err
		}
		n := strings.TrimSpace(name.String)
		if inCols && (n == "" || strings.HasPrefix(n, "#")) {
			inCols = false
		}
		switch {
		case inCols:
			cols = append(cols, [3]string{n, strings.TrimSpace(typ.String), strings.TrimSpace(cmt.String)})
		case n == "Comment":
			comment = typ.String
		}
	}
	return cols, comment, rows.Err()
}

// dbxNotFound:服务器说找不到表 / schema。
func dbxNotFound(err error) bool {
	s := err.Error()
	return strings.Contains(s, "NOT_FOUND") || strings.Contains(s, "not found") || strings.Contains(s, "cannot be found")
}

// dbxColumns:一张表的列名。不存在的表返回空切片。
func dbxColumns(conn *model.Connection, qual, table string) ([]string, error) {
	q, err := dbxQualified(qual, table)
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
	cols, _, err := dbxDescribe(ctx, db, q)
	if err != nil {
		if dbxNotFound(err) {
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

// realMetadataDatabricks:连接上的 catalog 的表、视图与列,逐表 DESCRIBE TABLE EXTENDED。库字段填了
// catalog.schema 时只探查这个 schema。主键是信息性的约束(不强制),不标;DESCRIBE 不说是否可空,一律按可空。
func realMetadataDatabricks(ctx context.Context, db *sql.DB, conn *model.Connection) ([]MetaTableRow, []MetaColumnRow, error) {
	cat, sch := sfSplitDatabase(conn.Database)
	if cat == "" {
		return nil, nil, apimsg.Errorf("Databricks 的元数据按 catalog 探查:请在库字段里填 catalog")
	}
	schemas := []string{sch}
	if sch == "" {
		var err error
		if schemas, err = dbxSchemas(ctx, db, cat); err != nil {
			return nil, nil, err
		}
	}
	tables := []MetaTableRow{}
	cols := []MetaColumnRow{}
	for _, s := range schemas {
		if !dbxNameRe.MatchString(s) {
			continue
		}
		in := hiveQuote(cat) + "." + hiveQuote(s)
		names, err := dbxNames(ctx, db, "SHOW TABLES IN "+in, "tableName", dbxTemporary)
		if err != nil {
			return nil, nil, err
		}
		views, err := dbxNames(ctx, db, "SHOW VIEWS IN "+in, "viewName", dbxTemporary)
		if err != nil {
			return nil, nil, err
		}
		for _, t := range names {
			row := MetaTableRow{Database: cat, Schema: s, Table: t, Kind: "table"}
			if slices.Contains(views, t) {
				row.Kind = "view"
			}
			desc, comment, err := dbxDescribe(ctx, db, in+"."+hiveQuote(t))
			row.Comment = comment
			tables = append(tables, row)
			if err != nil {
				continue // 读不了的表(权限):列空着,别的表照常
			}
			for i, c := range desc {
				if len(cols) >= maxMetaRows {
					return tables, cols, ErrMetaTruncated
				}
				cols = append(cols, MetaColumnRow{Database: cat, Schema: s, Table: t, Ordinal: i + 1, Name: c[0],
					DataType: c[1], Nullable: true, Comment: c[2]})
			}
		}
	}
	return tables, cols, nil
}

// dbxObjects:schema 下建的函数(SHOW USER FUNCTIONS)。存储过程不列。
func dbxObjects(conn *model.Connection, scope string) (*DbObjects, error) {
	db, release, err := openConn(conn)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), objectQueryTimeout)
	defer cancel()
	out := &DbObjects{Functions: []string{}, Procedures: []string{}}
	q := "SHOW USER FUNCTIONS"
	if scope != "" {
		in, err := dbxQualified("", scope)
		if strings.Contains(scope, ".") {
			i := strings.LastIndexByte(scope, '.')
			in, err = dbxQualified(scope[:i], scope[i+1:])
		}
		if err != nil {
			return nil, err
		}
		q += " IN " + in
	}
	names, err := dbxNames(ctx, db, q, "function", nil)
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		if i := strings.LastIndexByte(n, '.'); i >= 0 {
			n = n[i+1:] // 带 catalog.schema 的全名:只留函数名
		}
		if !slices.Contains(out.Functions, n) {
			out.Functions = append(out.Functions, n)
		}
	}
	return out, nil
}

// dbxObjectSource:表与视图取 SHOW CREATE TABLE;函数取 DESCRIBE FUNCTION EXTENDED。
func dbxObjectSource(conn *model.Connection, scope, typ, name string) (string, error) {
	q, err := dbxQualified(scope, name)
	if err != nil {
		return "", err
	}
	var stmt string
	switch typ {
	case "table", "view":
		stmt = "SHOW CREATE TABLE " + q
	case "function":
		stmt = "DESCRIBE FUNCTION EXTENDED " + q
	default:
		return "", apimsg.Errorf("不支持的对象类型 %q", typ)
	}
	db, release, err := openConn(conn)
	if err != nil {
		return "", err
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), objectQueryTimeout)
	defer cancel()
	lines, err := hiveStrings(ctx, db, stmt)
	if err != nil {
		return "", err
	}
	return strings.Join(lines, "\n"), nil
}

// dbxDefaultSchema:不带 schema 的表落在当前 schema。
func dbxDefaultSchema(ctx context.Context, conn *model.Connection) (string, error) {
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

// dbxNotCheckable:EXPLAIN 包不了的语句(会话命令、资源、文件命令、复合语句、已经是 EXPLAIN 的)。
var dbxNotCheckable = map[string]bool{"EXPLAIN": true, "SET": true, "SET VAR": true, "RESET": true, "USE": true,
	"ADD": true, "LIST": true, "PUT": true, "GET FILE": true, "REMOVE": true, "DECLARE": true, "BEGIN": true,
	"COMMIT": true, "ROLLBACK": true, "EXECUTE IMMEDIATE": true, "": true}

// dbxSyntaxCheckable:EXPLAIN 只编译、不执行,查询、DML、DDL 都能预检。
func dbxSyntaxCheckable(stmt string) bool {
	units := dbxExecUnits(stmt)
	if len(units) != 1 || dbxScript(units[0]) {
		return false
	}
	n := dbxNorm(units[0])
	return !dbxNotCheckable[strings.ToUpper(firstWord(n))] && !dbxNotCheckable[dbxVerb(n)]
}

func dbxCheckSyntax(ctx context.Context, db *sql.DB, stmt string) error {
	if !dbxSyntaxCheckable(stmt) {
		return ErrSyntaxCheckUnsupported
	}
	rows, err := db.QueryContext(ctx, "EXPLAIN "+dbxExecUnits(stmt)[0])
	if err != nil {
		return err
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var s sql.NullString
		if rows.Scan(&s) == nil {
			plan = append(plan, s.String)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// EXPLAIN 把分析、解析错误写进计划文本,不报错
	if loc := dbxPlanErrRe.FindStringIndex(strings.Join(plan, "\n")); loc != nil {
		return errors.New(strings.TrimSpace(strings.Join(plan, "\n")[loc[0]:])) // 服务器的原文
	}
	return nil
}

// dbxPlanErrRe:计划文本里的错误(Databricks 与 Spark 的写法)。
var dbxPlanErrRe = regexp.MustCompile(`(?m)^\s*(?:Error occurred during query planning|org\.apache\.spark\.sql\.\S*(?:Analysis|Parse)Exception)`)

// ---------------------------------------------------------------- 取值、显示与导出

// dbxType:去掉 "DBX:" 前缀的类型名;不是 Databricks 的列时 ok = false。
func dbxType(typeName string) (string, bool) { return strings.CutPrefix(typeName, dbxTypeTag) }

// dbxCellString:时间按类型写(DATE 只有日期,TIMESTAMP 带到微秒);二进制写成十六进制。
func dbxCellString(v any, typeName string) (string, bool) {
	tn, ok := dbxType(typeName)
	if !ok || v == nil {
		return "", false
	}
	switch x := v.(type) {
	case time.Time:
		if tn == "DATE" {
			return x.Format("2006-01-02"), true
		}
		return x.Format("2006-01-02 15:04:05.999999"), true
	case float64:
		return dbxFloat(x), true
	case float32:
		return dbxFloat(float64(x)), true
	}
	return "", false
}

func dbxFloat(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// dbxCellKind:Databricks 的类型名;不是时 ok = false。ARRAY / MAP / STRUCT / VARIANT 交来的是 JSON 文本。
func dbxCellKind(typeName string) (CellKind, bool) {
	tn, ok := dbxType(typeName)
	if !ok {
		return KindText, false
	}
	switch tn {
	case "TINYINT", "SMALLINT", "INT", "BIGINT", "FLOAT", "DOUBLE", "DECIMAL":
		return KindNumber, true
	case "BOOLEAN":
		return KindBool, true
	case "BINARY":
		return KindBinary, true
	}
	return KindText, true
}

// dbxCellLiteral:扫描时就按类型写好的字面量:日期、时间带类型;别的为空,导出时按 Kind 写。
func dbxCellLiteral(v any, typeName string) string {
	tn, ok := dbxType(typeName)
	if !ok || v == nil {
		return ""
	}
	s, ok := dbxCellString(v, typeName)
	if !ok {
		return ""
	}
	switch tn {
	case "DATE", "TIMESTAMP", "TIMESTAMP_NTZ":
		return tn + " '" + s + "'"
	case "FLOAT", "DOUBLE":
		if f, err := strconv.ParseFloat(s, 64); err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return "CAST('" + s + "' AS " + tn + ")"
		}
	}
	return ""
}

// dbxLiteral:导出成 SQL 时一格值的字面量。字符串按反斜杠转义;二进制写成 X'…';NaN / Infinity 写成 CAST。
func dbxLiteral(c Cell) string {
	switch c.Kind {
	case KindNumber:
		if numberLiteralRe.MatchString(c.Text) {
			return c.Text
		}
		switch strings.ToLower(c.Text) {
		case "nan":
			return "CAST('NaN' AS DOUBLE)"
		case "infinity", "inf", "+infinity":
			return "CAST('Infinity' AS DOUBLE)"
		case "-infinity", "-inf":
			return "CAST('-Infinity' AS DOUBLE)"
		}
	case KindBool:
		switch strings.ToLower(c.Text) {
		case "true", "1":
			return "TRUE"
		case "false", "0":
			return "FALSE"
		}
	case KindBinary:
		return "X'" + strings.ToUpper(hex.EncodeToString([]byte(c.Text))) + "'"
	}
	return hiveQuoteString(c.Text)
}
