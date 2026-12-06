package gateway

// ClickHouse(#243,ADR 0035):原生协议(clickhouse-go),默认端口 9000,9440 走 TLS。
//
// 驱动的几处行为决定了这里的写法(实测 clickhouse-go v2.52 + ClickHouse 24.8):
//
//   - 一次只收一条语句(多条报 Multi-statements are not allowed)。
//   - 写语句(INSERT)不能走 Query:驱动报 bad connection,database/sql 会换连接重试 —— 一条 INSERT
//     插进去三遍。所以只有返回行的语句走 Query,其余一律 Exec。
//   - ctx 结束时驱动只断开本端连接,服务器上的查询继续跑。每条语句带一个 query_id,ctx 结束后另开
//     连接发 KILL QUERY WHERE query_id = …。query_id 每次新生成,打不到别人的语句上。
//   - 语句级设置随 ctx 发给服务器(clickhouse.Context)。readonly = 1 由服务器执行:写、改设置
//     (包括语句里的 SETTINGS readonly = 0)、表函数都被拒绝。
//   - SET 留在连接上,一直到连接关掉。

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/url"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ClickHouse/clickhouse-go/v2"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
)

func isClickHouse(engine string) bool { return engineFamily(engine) == familyClickHouse }

// IsClickHouse 供 service 层分辨引擎。
func IsClickHouse(engine string) bool { return isClickHouse(engine) }

// chDSN:clickhouse://user:pass@host:port/db。9440 是原生协议的 TLS 端口(ClickHouse Cloud 也是它)。
func chDSN(conn *model.Connection, pw string) string {
	u := url.URL{
		Scheme: "clickhouse",
		User:   url.UserPassword(conn.Username, pw),
		Host:   net.JoinHostPort(conn.Host, strconv.Itoa(conn.Port)),
		Path:   "/" + strings.TrimSpace(conn.Database),
	}
	q := url.Values{}
	q.Set("dial_timeout", "8s")
	q.Set("client_info_product", "AegisDB/1")
	if conn.Port == 9440 {
		q.Set("secure", "true")
		q.Set("skip_verify", "true")
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func newQueryID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return "aegis-" + hex.EncodeToString(b)
}

// chKillFn 发 KILL QUERY。包级变量,测试里可以换掉。
var chKillFn = chKill

func chKill(conn *model.Connection, queryID string) error {
	drv, dsn, ok := engineDriver(conn)
	if !ok {
		return apimsg.Errorf("未配置真实执行凭据")
	}
	db, err := sql.Open(drv, dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), killTimeout)
	defer cancel()
	_, err = db.ExecContext(ctx, "KILL QUERY WHERE query_id = ? ASYNC", queryID)
	return err
}

// chCtx 给一条语句带上 query_id(readOnly 时再带 readonly = 1),并在 ctx 先于 stop 结束时让服务器
// 停下这条语句。stop 在语句的结果读完之后调用。
func chCtx(ctx context.Context, conn *model.Connection, readOnly bool) (context.Context, func()) {
	id := newQueryID()
	opts := []clickhouse.QueryOption{clickhouse.WithQueryID(id)}
	if readOnly {
		opts = append(opts, clickhouse.WithSettings(clickhouse.Settings{"readonly": 1}))
	}
	qctx := clickhouse.Context(ctx, opts...)
	var (
		mu       sync.Mutex
		finished bool
		done     = make(chan struct{})
	)
	go func() {
		select {
		case <-ctx.Done():
			mu.Lock()
			defer mu.Unlock()
			if finished {
				return
			}
			if err := chKillFn(conn, id); err != nil {
				slog.Warn("超时/取消后终止目标库语句失败", "instance", conn.Name, "query_id", id, "err", err)
			} else {
				slog.Info("已终止目标库上的语句", "instance", conn.Name, "query_id", id, "reason", ctx.Err())
			}
		case <-done:
		}
	}()
	return qctx, func() {
		mu.Lock()
		finished = true
		mu.Unlock()
		close(done)
	}
}

// chRowVerbs:返回结果集的语句(首词)。其余一律 Exec。
var chRowVerbs = map[string]bool{
	"SELECT": true, "WITH": true, "SHOW": true, "DESC": true, "DESCRIBE": true, "EXPLAIN": true,
	"EXISTS": true, "CHECK": true, "KILL": true, "WATCH": true,
}

func chReturnsRows(stmt string) bool {
	n := strings.TrimSpace(chNorm(stmt))
	if strings.HasPrefix(n, "(") {
		return true // (SELECT …) UNION ALL (SELECT …)
	}
	return chRowVerbs[strings.ToUpper(firstWord(n))]
}

// chRun 执行一条语句(只读守卫开着时带 readonly = 1)。
func chRun(ctx context.Context, runner sqlRunner, conn *model.Connection, query string) (ExecResult, error) {
	units := chExecUnits(query)
	switch len(units) {
	case 0:
		return ExecResult{Output: "执行成功", RowsUnknown: true}, nil
	case 1:
	default:
		return ExecResult{}, apimsg.Errorf("ClickHouse 一次只能执行一条语句")
	}
	stmt := units[0]
	qctx, stop := chCtx(ctx, conn, readOnlyGuarded(ctx))
	defer stop()
	if !chReturnsRows(stmt) {
		_, err := runner.ExecContext(qctx, stmt)
		phaseMark(ctx, func(p *phaseRec) { p.sent = time.Now() })
		if err != nil {
			return ExecResult{}, err
		}
		// 驱动不报影响行数(INSERT、异步变更都是 0)
		return ExecResult{Output: "执行成功", RowsUnknown: true}, nil
	}
	rows, err := runner.QueryContext(qctx, stmt)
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
			types[i] = strings.ToUpper(ct.DatabaseTypeName())
		}
	}
	return collectRows(ctx, stmt, cols, &sqlRowSource{rows: rows, vals: vals, ptrs: ptrs, types: types}, "", nil)
}

// chHiddenEffectQuery:readonly = 1 管不到的东西 —— 可执行的自定义函数(服务器上跑脚本),以及配置文件里
// 定义、数据源是可执行脚本(或还没加载、看不出来源)的字典。用 DDL 建的字典不能是可执行源(服务器拒绝)。
const chHiddenEffectQuery = `SELECT name FROM system.functions WHERE origin = 'ExecutableUserDefined'
UNION ALL
SELECT name FROM system.dictionaries WHERE database = '' AND (source = '' OR source ILIKE 'Executable%')
LIMIT 1`

func chHiddenEffect(ctx context.Context, q sqlRunner) (*model.RuleRef, error) {
	rows, err := q.QueryContext(ctx, chHiddenEffectQuery)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		return model.NewRuleRef(model.BizHiddenCheckFailed, "err", err.Error()), nil
	}
	defer rows.Close()
	if rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		return model.NewRuleRef(model.BizUDF, "name", name), nil
	}
	if err := rows.Err(); err != nil {
		return model.NewRuleRef(model.BizHiddenCheckFailed, "err", err.Error()), nil
	}
	return nil, nil
}

// chSystemDBs:不进库表树与元数据清单的库。
const chSystemDBs = `('system', 'INFORMATION_SCHEMA', 'information_schema')`

const chSchemaQuery = `SELECT database, name FROM system.tables
WHERE database NOT IN ` + chSystemDBs + ` AND NOT is_temporary
ORDER BY database, name`

const chLiveTablesQuery = `SELECT database, name FROM system.tables WHERE database NOT IN ` + chSystemDBs

const chColumnsQuery = `SELECT name FROM system.columns
WHERE database = if(? = '', currentDatabase(), ?) AND table = ?
ORDER BY position`

func realMetadataCH(ctx context.Context, db *sql.DB) ([]MetaTableRow, []MetaColumnRow, error) {
	trows, err := db.QueryContext(ctx, `SELECT database, name, engine, comment FROM system.tables
		WHERE database NOT IN `+chSystemDBs+` AND NOT is_temporary ORDER BY database, name`)
	if err != nil {
		return nil, nil, err
	}
	tables := []MetaTableRow{}
	for trows.Next() {
		var database, name, eng, comment string
		if err := trows.Scan(&database, &name, &eng, &comment); err != nil {
			trows.Close()
			return nil, nil, err
		}
		kind := "table"
		if strings.HasSuffix(eng, "View") {
			kind = "view"
		}
		tables = append(tables, MetaTableRow{Database: database, Table: name, Kind: kind, Comment: comment})
	}
	if err := trows.Err(); err != nil {
		trows.Close()
		return nil, nil, err
	}
	trows.Close()
	crows, err := db.QueryContext(ctx, `SELECT database, table, toInt64(position), name, type, default_expression,
		comment, is_in_primary_key FROM system.columns WHERE database NOT IN `+chSystemDBs+`
		ORDER BY database, table, position`)
	if err != nil {
		return nil, nil, err
	}
	defer crows.Close()
	cols := []MetaColumnRow{}
	for crows.Next() {
		if len(cols) >= maxMetaRows {
			return tables, cols, ErrMetaTruncated
		}
		var database, table, name, typ, def, comment string
		var pos int64
		var pk uint8
		if err := crows.Scan(&database, &table, &pos, &name, &typ, &def, &comment, &pk); err != nil {
			return nil, nil, err
		}
		cols = append(cols, MetaColumnRow{Database: database, Table: table, Ordinal: int(pos), Name: name,
			DataType: typ, Nullable: strings.HasPrefix(typ, "Nullable("), Default: def, Comment: comment, IsPK: pk == 1})
	}
	return tables, cols, crows.Err()
}

// chObjects:自定义函数(SQL 写的,全实例共用;可执行函数来自服务器配置,不在这里)。
func chObjects(conn *model.Connection) (*DbObjects, error) {
	db, release, err := openConn(conn)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), objectQueryTimeout)
	defer cancel()
	rows, err := db.QueryContext(ctx, `SELECT name FROM system.functions WHERE origin = 'SQLUserDefined' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &DbObjects{Functions: []string{}}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out.Functions = append(out.Functions, name)
	}
	return out, rows.Err()
}

// chObjectSource:表、视图、字典的建表语句(system.tables 里存着),函数的 CREATE FUNCTION。
// database 为空时用连接上的库。
func chObjectSource(conn *model.Connection, database, typ, name string) (string, error) {
	var q string
	var args []any
	switch typ {
	case "table", "view":
		q = `SELECT create_table_query FROM system.tables WHERE database = if(? = '', currentDatabase(), ?) AND name = ?`
		args = []any{database, database, name}
	case "function":
		q = `SELECT create_query FROM system.functions WHERE origin = 'SQLUserDefined' AND name = ?`
		args = []any{name}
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
	var src string
	if err := db.QueryRowContext(ctx, q, args...).Scan(&src); err != nil {
		if err == sql.ErrNoRows {
			return "", apimsg.Errorf("对象不存在(数据库 %s, schema %s)", conn.Database, database)
		}
		return "", err
	}
	return src, nil
}

// chNoCheckRe:不做预检的语句 —— 已经是 EXPLAIN,或只是会话设置。
var chNoCheckRe = regexp.MustCompile(`(?is)^\s*(EXPLAIN|SET|USE)\b`)

// chCheckSyntax:语法预检。SELECT(不调库外表函数)用 EXPLAIN,顺带检查表和列在不在;其余用
// EXPLAIN AST,只解析。都带 readonly = 1:EXPLAIN 里的表函数会去推断结构(外发请求),readonly 下
// 服务器直接拒绝。
func chCheckSyntax(ctx context.Context, db *sql.DB, conn *model.Connection, stmt string) error {
	units := chExecUnits(stmt)
	if len(units) != 1 {
		return ErrSyntaxCheckUnsupported
	}
	norm := chNorm(units[0])
	q := "EXPLAIN AST " + units[0]
	if chVerb(norm) == "SELECT" && chExternal(norm) == "" {
		q = "EXPLAIN " + units[0]
	}
	qctx, stop := chCtx(ctx, conn, true)
	defer stop()
	rows, err := db.QueryContext(qctx, q)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
	}
	return rows.Err()
}

// ---------------------------------------------------------------- 值与字面量

// chDeref:Nullable 列的值是指针。
func chDeref(v any) any {
	rv := reflect.ValueOf(v)
	for rv.IsValid() && rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	if !rv.IsValid() {
		return nil
	}
	return rv.Interface()
}

// chComposite:Array / Map / Tuple 写成 ClickHouse 的字面量;不是这几种时 ok = false。
// typeName 是列类型(大写),只用来分辨顶层的 Tuple。
func chComposite(v any, typeName string) (string, bool) {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice:
		if rv.Type().Elem().Kind() == reflect.Uint8 && !strings.HasPrefix(typeName, "ARRAY(") {
			return "", false // []byte:字符串(Array(UInt8) 也是 []byte,看列类型)
		}
		parts := make([]string, rv.Len())
		for i := range parts {
			parts[i] = chValueLiteral(rv.Index(i).Interface())
		}
		if rv.Type().Elem().Kind() == reflect.Interface && (typeName == "" || strings.HasPrefix(typeName, "TUPLE(")) {
			return "(" + strings.Join(parts, ", ") + ")", true
		}
		return "[" + strings.Join(parts, ", ") + "]", true
	case reflect.Map:
		keys := rv.MapKeys()
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = chValueLiteral(k.Interface()) + ": " + chValueLiteral(rv.MapIndex(k).Interface())
		}
		sort.Strings(parts)
		return "{" + strings.Join(parts, ", ") + "}", true
	}
	return "", false
}

// chValueLiteral:嵌套在 Array / Map / Tuple 里的一个值。
func chValueLiteral(v any) string {
	v = chDeref(v)
	switch x := v.(type) {
	case nil:
		return "NULL"
	case bool:
		return strconv.FormatBool(x)
	case string:
		return chQuoteString(x)
	case []byte:
		return chQuoteString(string(x))
	case time.Time:
		return chQuoteString(chTimeString(x, ""))
	case net.IP:
		return chQuoteString(x.String())
	case float32:
		return chFloat(float64(x))
	case float64:
		return chFloat(x)
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return fmt.Sprint(x)
	}
	if s, ok := chComposite(v, ""); ok {
		return s
	}
	if st, ok := v.(fmt.Stringer); ok { // UUID 加引号;Decimal 的文本不加引号也能读回
		s := st.String()
		if numberLiteralRe.MatchString(s) {
			return s
		}
		return chQuoteString(s)
	}
	return chQuoteString(fmt.Sprint(v))
}

func chFloat(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// chBaseType:去掉 Nullable(…) / LowCardinality(…) 外壳的列类型(大写)。
func chBaseType(tn string) string {
	for {
		switch {
		case strings.HasPrefix(tn, "NULLABLE(") && strings.HasSuffix(tn, ")"):
			tn = tn[len("NULLABLE(") : len(tn)-1]
		case strings.HasPrefix(tn, "LOWCARDINALITY(") && strings.HasSuffix(tn, ")"):
			tn = tn[len("LOWCARDINALITY(") : len(tn)-1]
		default:
			return tn
		}
	}
}

// chTimeString:DateTime64(p) 带 p 位小数秒,Date / Date32 只要日期,其余到秒。
func chTimeString(t time.Time, typeName string) string {
	tn := chBaseType(typeName)
	switch {
	case strings.HasPrefix(tn, "DATETIME64("):
		args := strings.SplitN(strings.TrimSuffix(tn[len("DATETIME64("):], ")"), ",", 2)
		p, err := strconv.Atoi(strings.TrimSpace(args[0]))
		if err != nil {
			p = 3
		}
		if p <= 0 {
			return t.Format("2006-01-02 15:04:05")
		}
		return t.Format("2006-01-02 15:04:05." + strings.Repeat("0", p))
	case tn == "DATE" || tn == "DATE32":
		return t.Format("2006-01-02")
	}
	return t.Format("2006-01-02 15:04:05")
}

// chCellString:clickhouse-go 交来的值的文本形式;不是它特有的类型时 ok = false。
func chCellString(v any, typeName string) (string, bool) {
	tn := chBaseType(typeName)
	switch x := v.(type) {
	case net.IP:
		return x.String(), true
	case time.Time:
		if strings.HasPrefix(tn, "DATETIME64(") || tn == "DATE" || tn == "DATE32" {
			return chTimeString(x, tn), true
		}
		return "", false
	case float32:
		return chFloat(float64(x)), true
	case float64:
		if strings.HasPrefix(tn, "FLOAT") {
			return chFloat(x), true
		}
		return "", false
	}
	if s, ok := chComposite(v, tn); ok {
		return s, true
	}
	return "", false
}

// chQuoteString:'…',反斜杠与引号转义;控制字符与不成 UTF-8 的字节写成 \xHH。
func chQuoteString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('\'')
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && n <= 1:
			fmt.Fprintf(&b, `\x%02X`, s[i])
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\'':
			b.WriteString(`\'`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02X`, r)
		default:
			b.WriteString(s[i : i+n])
		}
		i += n
	}
	b.WriteByte('\'')
	return b.String()
}

// chQuoteIdent:`名字`。
func chQuoteIdent(p string) string {
	return "`" + strings.NewReplacer(`\`, `\\`, "`", "\\`").Replace(p) + "`"
}

// chLiteral:导出成 SQL 时一格值的字面量。
func chLiteral(c Cell) string {
	switch c.Kind {
	case KindNumber:
		if numberLiteralRe.MatchString(c.Text) || c.Text == "nan" || c.Text == "inf" || c.Text == "-inf" {
			return c.Text
		}
	case KindBool:
		switch strings.ToLower(c.Text) {
		case "true", "1":
			return "true"
		case "false", "0":
			return "false"
		}
	case KindBinary:
		return "unhex('" + hex.EncodeToString([]byte(c.Text)) + "')"
	case KindRaw:
		if t := strings.TrimSpace(c.Text); t != "" && strings.ContainsRune("[{(", rune(t[0])) {
			return t
		}
	}
	return chQuoteString(c.Text)
}
