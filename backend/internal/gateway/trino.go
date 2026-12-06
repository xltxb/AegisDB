package gateway

// Trino(#247,ADR 0037):trino-go-client 驱动,HTTP 协议(默认端口 8080)。
//
// 驱动与服务器的几处行为决定了这里的写法:
//
//   - 服务器一次只收一条语句,结尾的分号也不收:按 Trino 的词法切开,多于一条不执行,单条去掉分号再下发。
//   - USE、SET SESSION、SET PATH、PREPARE 改的是驱动在连接上带的请求头;连接回到池里时驱动把它们恢复成
//     建连时的样子(ResetSession),共享连接池不会把别人的会话设置带给下一个人。终端标签有自己的连接,
//     设置在标签里一直有效。
//   - ctx 结束时驱动向服务器发 DELETE 取消查询,服务器上的查询也停下。
//   - 有只读事务:START TRANSACTION READ ONLY 之后,任何 connector 上的写与 DDL 都被服务器拒绝。
//     手写的 START TRANSACTION 服务器不收(事务由驱动经请求头管理)。
//   - 密码只能走 HTTPS(驱动拒绝在明文 HTTP 上发密码):填了密码就用 HTTPS。
//   - DECIMAL 交来的是字符串;ARRAY / MAP / ROW 交来的是 []any、map[string]any、trino.Row;
//     DATE / TIME / TIMESTAMP 都是 time.Time(TIME 的年份是 0)。

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"math"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/trinodb/trino-go-client/trino"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
)

func isTrino(engine string) bool { return engineFamily(engine) == familyTrino }

// IsTrino 供 service 层分辨引擎。
func IsTrino(engine string) bool { return isTrino(engine) }

// trNameRe:catalog 与 schema 的名字(拼进连接串,也拼进 information_schema 的限定名)。
var trNameRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_$-]*$`)

func trDSN(conn *model.Connection, pw string) (string, bool) {
	if !ValidHost(conn.Host) || strings.ContainsFunc(conn.Username, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "", false
	}
	catalog, schema := sfSplitDatabase(conn.Database)
	if (catalog != "" && !trNameRe.MatchString(catalog)) || (schema != "" && !trNameRe.MatchString(schema)) {
		return "", false
	}
	port := conn.Port
	if port == 0 {
		port = 8080
	}
	u := url.URL{Scheme: "http", Host: net.JoinHostPort(strings.Trim(conn.Host, "[]"), strconv.Itoa(port)), User: url.User(conn.Username)}
	if pw != "" {
		u.Scheme, u.User = "https", url.UserPassword(conn.Username, pw)
	}
	cfg := trino.Config{ServerURI: u.String(), Source: "AegisDB", Catalog: catalog, Schema: schema}
	dsn, err := cfg.FormatDSN()
	if err != nil {
		return "", false
	}
	return dsn, true
}

// trRefuse:多于一条语句不交给驱动。
func trRefuse(query string) error {
	if len(trExecUnits(query)) > 1 {
		return apimsg.Errorf("Trino 一次只能执行一条语句")
	}
	return nil
}

// trExecVerbs:走 Exec、报影响行数的语句。其余走 Query(DDL 不返回列,CREATE TABLE AS 返回行数列)。
var trExecVerbs = map[string]bool{"INSERT": true, "UPDATE": true, "DELETE": true, "MERGE": true}

// trRun 执行一条语句。
func trRun(ctx context.Context, runner sqlRunner, query string) (ExecResult, error) {
	units := trExecUnits(query)
	if len(units) == 0 {
		return ExecResult{Output: "执行成功", RowsUnknown: true}, nil
	}
	if err := trRefuse(query); err != nil {
		return ExecResult{}, err
	}
	stmt := units[0]
	norm := trNorm(stmt)
	if trExecVerbs[strings.ToUpper(trVerb(norm))] && !strings.EqualFold(firstWord(norm), "EXPLAIN") {
		res, err := runner.ExecContext(ctx, stmt)
		phaseMark(ctx, func(p *phaseRec) { p.sent = time.Now() })
		if err != nil {
			return ExecResult{}, err
		}
		aff, err := res.RowsAffected()
		if err != nil {
			return ExecResult{Output: "执行成功", RowsUnknown: true}, nil
		}
		return ExecResult{Output: fmt.Sprintf("执行成功 · %d 行受影响", aff), Rows: int(aff),
			OutputRef: model.NewRuleRef(model.OutExecAffected, "n", strconv.FormatInt(aff, 10))}, nil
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
		for rows.Next() {
		}
		if err := rows.Err(); err != nil {
			return ExecResult{}, err
		}
		return ExecResult{Output: "执行成功", RowsUnknown: true}, nil
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	types := make([]string, len(cols))
	if cts, cerr := rows.ColumnTypes(); cerr == nil {
		for i, ct := range cts {
			types[i] = trTypeTag + strings.ToUpper(ct.DatabaseTypeName())
		}
	}
	return collectRows(ctx, stmt, cols, &sqlRowSource{rows: rows, vals: vals, ptrs: ptrs, types: types}, "", nil)
}

// trTypeTag:列类型名前面加上它,typedCellString / cellKind 才知道这是 Trino 的类型名
// (TIME 的值是第 0 年的 time.Time,ROW 是 trino.Row,别的引擎没有)。
const trTypeTag = "TR:"

// ---------------------------------------------------------------- 只读守卫

type txBeginner interface {
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

// trReadOnlyTx:在只读事务里执行(服务器拒绝任何 connector 上的写与 DDL)。透传到数据源执行的表函数
// 由数据源自己执行,只读事务管不到,直接拒绝。
func trReadOnlyTx(ctx context.Context, db pinner, runner sqlRunner, query string) (sqlRunner, func(), error) {
	noop := func() {}
	if fn := trEffectful(query); fn != "" {
		return runner, noop, &ErrReadOnlyRefused{Ref: model.NewRuleRef(model.BizFunc, "name", fn)}
	}
	release := noop
	b, ok := runner.(txBeginner)
	if !ok {
		c, err := db.Conn(ctx)
		if err != nil {
			return runner, noop, err
		}
		b, release = c, func() { _ = c.Close() }
	}
	tx, err := b.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		release()
		return runner, noop, err
	}
	return tx, func() {
		_ = tx.Rollback()
		release()
	}, nil
}

// ---------------------------------------------------------------- 库表树与元数据

// trListCatalogs:没填 catalog 时,库表树的第一层是 catalog。
func trListCatalogs(conn *model.Connection) ([]SchemaGroup, error) {
	db, release, err := openConn(conn)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	rows, err := db.QueryContext(ctx, "SHOW CATALOGS")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SchemaGroup{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, SchemaGroup{Database: n})
		if len(out) >= maxSchemaRows {
			break
		}
	}
	return out, rows.Err()
}

// trTablesQuery:当前 catalog 的表与视图(schema, 名字)。
const trTablesQuery = `SELECT table_schema, table_name FROM information_schema.tables
WHERE table_schema <> 'information_schema'
ORDER BY table_schema, table_name`

const trLiveTablesQuery = `SELECT table_schema, table_name FROM information_schema.tables
WHERE table_schema <> 'information_schema'`

// trColumnsQuery:取列。限定名可以是 schema,或 catalog.schema;不带 schema 时落在当前 schema。
// 不加引号的名字在 Trino 里折成小写。catalog 拼进限定名之前先校验。
func trColumnsQuery(qual, table string) (string, []any, error) {
	catalog, schema := "", qual
	if i := strings.IndexByte(qual, '.'); i >= 0 {
		catalog, schema = strings.Trim(qual[:i], `"`), strings.Trim(qual[i+1:], `"`)
		if !trNameRe.MatchString(catalog) {
			return "", nil, ErrBadTableName
		}
		catalog = `"` + catalog + `".`
	}
	q := `SELECT column_name FROM ` + catalog + `information_schema.columns
	      WHERE table_schema = COALESCE(NULLIF(lower(?), ''), current_schema) AND (table_name = ? OR table_name = lower(?))
	      ORDER BY ordinal_position`
	return q, []any{schema, table, table}, nil
}

// realMetadataTrino:连接上的 catalog 的表、视图与列。注释取 system.metadata.table_comments,
// 查不到就不标。Trino 没有主键。
func realMetadataTrino(ctx context.Context, db *sql.DB, conn *model.Connection) ([]MetaTableRow, []MetaColumnRow, error) {
	catalog, _ := sfSplitDatabase(conn.Database)
	if catalog == "" {
		return nil, nil, apimsg.Errorf("Trino 的元数据按 catalog 探查:请在库字段里填 catalog")
	}
	comments := map[string]string{}
	if crows, err := db.QueryContext(ctx, `SELECT schema_name, table_name, comment FROM system.metadata.table_comments
		WHERE catalog_name = ? AND comment IS NOT NULL`, catalog); err == nil {
		for crows.Next() {
			var s, t, c string
			if crows.Scan(&s, &t, &c) == nil {
				comments[s+"\x00"+t] = c
			}
		}
		crows.Close()
	}
	trows, err := db.QueryContext(ctx, `SELECT table_catalog, table_schema, table_name, table_type
		FROM information_schema.tables WHERE table_schema <> 'information_schema'
		ORDER BY table_schema, table_name`)
	if err != nil {
		return nil, nil, err
	}
	tables := []MetaTableRow{}
	for trows.Next() {
		var cat, schema, name, typ string
		if err := trows.Scan(&cat, &schema, &name, &typ); err != nil {
			trows.Close()
			return nil, nil, err
		}
		kind := "table"
		if strings.Contains(strings.ToUpper(typ), "VIEW") {
			kind = "view"
		}
		tables = append(tables, MetaTableRow{Database: cat, Schema: schema, Table: name, Kind: kind, Comment: comments[schema+"\x00"+name]})
	}
	err = trows.Err()
	trows.Close()
	if err != nil {
		return nil, nil, err
	}
	crows, err := db.QueryContext(ctx, `SELECT table_catalog, table_schema, table_name, ordinal_position, column_name,
		data_type, is_nullable, column_default
		FROM information_schema.columns WHERE table_schema <> 'information_schema'
		ORDER BY table_schema, table_name, ordinal_position`)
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
		var nullable string
		var def sql.NullString
		if err := crows.Scan(&c.Database, &c.Schema, &c.Table, &c.Ordinal, &c.Name, &c.DataType, &nullable, &def); err != nil {
			return nil, nil, err
		}
		c.Nullable = strings.EqualFold(nullable, "YES")
		c.Default = def.String
		cols = append(cols, c)
	}
	return tables, cols, crows.Err()
}

// trQualified:schema.名字,各段加引号(不带 schema 时落在当前 schema)。
func trQualified(schema, name string) string {
	q := func(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
	if schema == "" {
		return q(name)
	}
	return q(schema) + "." + q(name)
}

// trObjects:schema 下的 SQL 函数(SHOW FUNCTIONS FROM 只列这个 schema 里建的函数)。Trino 的存储过程
// 是各 connector 自带的,不列。
func trObjects(conn *model.Connection, schema string) (*DbObjects, error) {
	db, release, err := openConn(conn)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), objectQueryTimeout)
	defer cancel()
	out := &DbObjects{Functions: []string{}, Procedures: []string{}}
	if schema == "" {
		if err := db.QueryRowContext(ctx, "SELECT current_schema").Scan(&schema); err != nil || schema == "" {
			return out, nil
		}
	}
	rows, err := db.QueryContext(ctx, "SHOW FUNCTIONS FROM "+trQualified("", schema))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		if n, ok := vals[0].(string); ok && !slices.Contains(out.Functions, n) {
			out.Functions = append(out.Functions, n) // 重载的函数只列一次
		}
	}
	return out, rows.Err()
}

// trObjectSource:SHOW CREATE TABLE / VIEW / MATERIALIZED VIEW / FUNCTION。
func trObjectSource(conn *model.Connection, schema, typ, name string) (string, error) {
	db, release, err := openConn(conn)
	if err != nil {
		return "", err
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), objectQueryTimeout)
	defer cancel()
	obj := trQualified(schema, name)
	var kinds []string
	switch typ {
	case "table":
		kinds = []string{"TABLE", "VIEW", "MATERIALIZED VIEW"}
	case "view":
		kinds = []string{"VIEW", "MATERIALIZED VIEW"}
	case "function":
		kinds = []string{"FUNCTION"}
	default:
		return "", apimsg.Errorf("不支持的对象类型 %q", typ)
	}
	var firstErr error
	for _, k := range kinds {
		rows, err := db.QueryContext(ctx, "SHOW CREATE "+k+" "+obj)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		var parts []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				rows.Close()
				return "", err
			}
			parts = append(parts, s) // 重载的函数各一条
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return "", err
		}
		if len(parts) > 0 {
			return strings.Join(parts, ";\n\n"), nil
		}
	}
	if firstErr != nil {
		return "", firstErr
	}
	return "", apimsg.Errorf("对象不存在(数据库 %s, schema %s)", conn.Database, schema)
}

// trDefaultSchema:不带 schema 的名字落在当前 schema。
func trDefaultSchema(ctx context.Context, conn *model.Connection) (string, error) {
	db, release, err := openConn(conn)
	if err != nil {
		return "", err
	}
	defer release()
	var s sql.NullString
	err = db.QueryRowContext(ctx, `SELECT current_schema`).Scan(&s)
	return s.String, err
}

// ---------------------------------------------------------------- 语法预检

// trNotCheckable:EXPLAIN (TYPE VALIDATE) 包不了的语句(会话与事务控制、预备语句、过程)。
var trNotCheckable = map[string]bool{
	"EXPLAIN": true, "USE": true, "PREPARE": true, "EXECUTE": true, "DEALLOCATE": true,
	"START": true, "COMMIT": true, "ROLLBACK": true, "CALL": true,
}

// trSyntaxCheckable:EXPLAIN (TYPE VALIDATE) 只做分析、不执行,查询、DML 与 DDL 都能校验。
func trSyntaxCheckable(sql string) bool {
	units := trExecUnits(sql)
	if len(units) != 1 {
		return false
	}
	return !trNotCheckable[strings.ToUpper(firstWord(trNorm(units[0])))]
}

func trCheckSyntax(ctx context.Context, db *sql.DB, stmt string) error {
	units := trExecUnits(stmt)
	if len(units) != 1 {
		return ErrSyntaxCheckUnsupported
	}
	rows, err := db.QueryContext(ctx, "EXPLAIN (TYPE VALIDATE) "+units[0])
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
	}
	return rows.Err()
}

// ---------------------------------------------------------------- 值与字面量

// trType 是 Trino 类型名的一层:ARRAY(T)、MAP(K, V)、ROW(a T, …),或一个标量类型(head 是开头的词,
// 大写;full 是原文)。
type trType struct {
	head, full string
	args       []trType
}

// trSplitTop:按顶层的逗号切开(括号里的不切)。
func trSplitTop(s string) []string {
	var out []string
	depth, from := 0, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(s[from:i]))
				from = i + 1
			}
		}
	}
	return append(out, strings.TrimSpace(s[from:]))
}

// trTypeWords:类型名开头的词。ROW 的字段"名字 类型"与"类型"靠它分开(TIMESTAMP WITH TIME ZONE 是一个
// 类型,date DATE 是一个字段)。
var trTypeWords = map[string]bool{
	"BOOLEAN": true, "TINYINT": true, "SMALLINT": true, "INTEGER": true, "INT": true, "BIGINT": true,
	"REAL": true, "DOUBLE": true, "DECIMAL": true, "VARCHAR": true, "CHAR": true, "VARBINARY": true,
	"JSON": true, "DATE": true, "TIME": true, "TIMESTAMP": true, "INTERVAL": true, "ARRAY": true,
	"MAP": true, "ROW": true, "UUID": true, "IPADDRESS": true, "IPPREFIX": true,
}

func trLeadWord(s string) string {
	s = strings.TrimSpace(s)
	end := strings.IndexAny(s, " (")
	if end < 0 {
		end = len(s)
	}
	return strings.ToUpper(s[:end])
}

func trParseType(s string) trType {
	s = strings.TrimSpace(s)
	head := trLeadWord(s)
	t := trType{head: head, full: s}
	open := strings.IndexByte(s, '(')
	if open < 0 || !strings.HasSuffix(s, ")") {
		return t
	}
	inner := s[open+1 : len(s)-1]
	switch head {
	case "ARRAY":
		t.args = []trType{trParseType(inner)}
	case "MAP":
		for _, p := range trSplitTop(inner) {
			t.args = append(t.args, trParseType(p))
		}
	case "ROW":
		for _, f := range trSplitTop(inner) {
			// "名字 类型":第二个词起是一个类型;否则整段就是类型(匿名字段)
			if strings.HasPrefix(f, `"`) {
				if end := strings.Index(f[1:], `"`); end >= 0 {
					f = f[end+2:]
				}
			} else if sp := strings.IndexByte(f, ' '); sp > 0 && trTypeWords[trLeadWord(f[sp+1:])] &&
				(!trTypeWords[trLeadWord(f)] || trTypeWords[trLeadWord(f[sp+1:])]) {
				f = f[sp+1:]
			}
			t.args = append(t.args, trParseType(f))
		}
	}
	return t
}

func (t trType) arg(i int) trType {
	if i < len(t.args) {
		return t.args[i]
	}
	return trType{}
}

func (t trType) withZone() bool { return strings.Contains(strings.ToUpper(t.full), "WITH TIME ZONE") }

// trZone:时区名(IANA 名或 UTC),否则写成偏移。
func trZone(x time.Time) string {
	if n := x.Location().String(); strings.Contains(n, "/") || n == "UTC" {
		return n
	}
	return x.Format("-07:00")
}

// trTimeText:时间值的文本(与 Trino 自己显示的一样,也是它的字面量里的写法)。
func trTimeText(x time.Time, t trType) string {
	switch t.head {
	case "DATE":
		return x.Format("2006-01-02")
	case "TIME":
		if t.withZone() {
			return x.Format("15:04:05.999999999") + " " + x.Format("-07:00")
		}
		return x.Format("15:04:05.999999999")
	}
	if t.withZone() {
		return x.Format("2006-01-02 15:04:05.999999999") + " " + trZone(x)
	}
	return x.Format("2006-01-02 15:04:05.999999999")
}

// trDisplay:一格值显示用的文本。ARRAY / MAP / ROW 写成 JSON 的样子(ROW 带字段名)。
func trDisplay(v any, t trType) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case time.Time:
		return trTimeText(x, t)
	case []byte:
		return "0x" + hex.EncodeToString(x)
	case string:
		return x
	case trino.Row:
		if !x.Valid {
			return "null"
		}
		var b strings.Builder
		b.WriteByte('{')
		for i := 0; i < x.Len(); i++ {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(strconv.Quote(x.Name(i)) + ": " + trDisplayNested(x.Value(i), t.arg(i)))
		}
		b.WriteByte('}')
		return b.String()
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = trDisplayNested(e, t.arg(0))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = strconv.Quote(k) + ": " + trDisplayNested(x[k], t.arg(1))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return fmt.Sprintf("%v", v)
}

// trDisplayNested:嵌在 ARRAY / MAP / ROW 里的值,文本加引号。
func trDisplayNested(v any, t trType) string {
	switch v.(type) {
	case string, time.Time, []byte:
		return strconv.Quote(trDisplay(v, t))
	}
	return trDisplay(v, t)
}

// trQuoteString:'…'。只有引号要写两遍;换行等字符在字符串里原样有效。
func trQuoteString(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// trValueLiteral:一格值的 Trino 字面量,按列类型写(TIMESTAMP '…'、X'…'、ARRAY[…]、MAP(…)、ROW(…))。
// VALUES 里能直接写:Trino 把它们隐式转换成列的类型。
func trValueLiteral(v any, t trType) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case bool:
		if x {
			return "TRUE"
		}
		return "FALSE"
	case int64, int32, int16, int8, int:
		return fmt.Sprintf("%d", x)
	case float64:
		return trFloatLiteral(x, t)
	case float32:
		return trFloatLiteral(float64(x), t)
	case []byte:
		return "X'" + hex.EncodeToString(x) + "'"
	case time.Time:
		kw := "TIMESTAMP"
		switch t.head {
		case "DATE", "TIME":
			kw = t.head
		}
		return kw + " " + trQuoteString(trTimeText(x, t))
	case trino.Row:
		if !x.Valid {
			return "NULL"
		}
		parts := make([]string, x.Len())
		for i := range parts {
			parts[i] = trValueLiteral(x.Value(i), t.arg(i))
		}
		return "ROW(" + strings.Join(parts, ", ") + ")"
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = trValueLiteral(e, t.arg(0))
		}
		return "ARRAY[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		ks := make([]string, len(keys))
		vs := make([]string, len(keys))
		for i, k := range keys {
			ks[i] = trStringLiteral(k, t.arg(0))
			vs[i] = trValueLiteral(x[k], t.arg(1))
		}
		return "MAP(ARRAY[" + strings.Join(ks, ", ") + "], ARRAY[" + strings.Join(vs, ", ") + "])"
	case string:
		return trStringLiteral(x, t)
	}
	return trQuoteString(fmt.Sprintf("%v", v))
}

func trFloatLiteral(f float64, t trType) string {
	kw := "DOUBLE"
	if t.head == "REAL" {
		kw = "REAL"
	}
	switch {
	case math.IsNaN(f):
		return kw + " 'NaN'"
	case math.IsInf(f, 1):
		return kw + " 'Infinity'"
	case math.IsInf(f, -1):
		return kw + " '-Infinity'"
	}
	return kw + " '" + strconv.FormatFloat(f, 'g', -1, 64) + "'"
}

// trStringLiteral:驱动交来字符串的值(DECIMAL、JSON、UUID、INTERVAL …,以及 MAP 的键)。
func trStringLiteral(s string, t trType) string {
	switch t.head {
	case "DECIMAL", "TINYINT", "SMALLINT", "INTEGER", "INT", "BIGINT":
		if numberLiteralRe.MatchString(s) {
			return s
		}
	case "REAL", "DOUBLE":
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return trFloatLiteral(f, t)
		}
	case "BOOLEAN":
		if b, err := strconv.ParseBool(s); err == nil {
			return trValueLiteral(b, t)
		}
	case "JSON", "UUID", "IPADDRESS", "IPPREFIX":
		return t.head + " " + trQuoteString(s)
	case "INTERVAL":
		if unit := strings.TrimSpace(t.full[len("INTERVAL"):]); unit != "" {
			return "INTERVAL " + trQuoteString(s) + " " + unit
		}
	case "DATE", "TIME", "TIMESTAMP":
		return t.head + " " + trQuoteString(s)
	}
	return trQuoteString(s)
}

// trCellString:trino-go-client 交来的值的文本形式;typeName 不是 Trino 的类型时 ok = false。
func trCellString(v any, typeName string) (string, bool) {
	tn, ok := strings.CutPrefix(typeName, trTypeTag)
	if !ok || v == nil {
		return "", false
	}
	switch v.(type) {
	case time.Time, trino.Row, []any, map[string]any:
		return trDisplay(v, trParseType(tn)), true
	}
	return "", false
}

// trCellKind:Trino 的类型名;不是时 ok = false。
func trCellKind(typeName string) (CellKind, bool) {
	tn, ok := strings.CutPrefix(typeName, trTypeTag)
	if !ok {
		return KindText, false
	}
	switch trLeadWord(tn) {
	case "TINYINT", "SMALLINT", "INTEGER", "BIGINT", "REAL", "DOUBLE", "DECIMAL":
		return KindNumber, true
	case "BOOLEAN":
		return KindBool, true
	case "VARBINARY":
		return KindBinary, true
	case "DATE", "TIME", "TIMESTAMP":
		return KindTime, true
	case "VARCHAR", "CHAR":
		return KindText, true
	}
	return KindRaw, true // JSON、ARRAY、MAP、ROW、UUID、INTERVAL …:字面量要按类型写(Cell.Lit)
}

// trCellLiteral:导出时这一格的字面量(trValueLiteral),列类型不是 Trino 的时为空。
func trCellLiteral(v any, typeName string) string {
	tn, ok := strings.CutPrefix(typeName, trTypeTag)
	if !ok {
		return ""
	}
	return trValueLiteral(v, trParseType(tn))
}

// trLiteral:导出成 SQL 时一格值的字面量。扫描时按列类型写好的(Cell.Lit)优先;打码改写过的格子
// 是一段文本。
func trLiteral(c Cell) string {
	if c.Lit != "" && c.Kind != KindText {
		return c.Lit
	}
	switch c.Kind {
	case KindNumber:
		if numberLiteralRe.MatchString(c.Text) {
			return c.Text
		}
	case KindBool:
		switch strings.ToLower(c.Text) {
		case "true", "1":
			return "TRUE"
		case "false", "0":
			return "FALSE"
		}
	case KindBinary:
		return "X'" + hex.EncodeToString([]byte(c.Text)) + "'"
	}
	return trQuoteString(c.Text)
}
