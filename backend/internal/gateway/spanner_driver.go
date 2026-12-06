package gateway

// Cloud Spanner 的 database/sql 适配层(#251,ADR 0039)。
//
// go-sql-spanner 本身是 database/sql 驱动,这里再包一层 "aegis-spanner",管四件事:
//
//   - 连接:按 project / instance / database 建驱动的 Connector,凭据只认服务账号的 JSON 密钥
//     (option.WithAuthCredentialsJSON(ServiceAccount, …):别的凭据类型能让网关去读本机文件、访问任意 URL)。
//     连接串是网关自己的 JSON,用户填的字段不会拼进驱动的连接串参数里。PostgreSQL 方言的库不接。
//   - 一次一条:驱动会把一次多条拆开逐条执行。网关按自己的词法与驱动的拆法都只看到一条,才交给它。
//   - 客户端语句:驱动在客户端解释 SET / RESET / BEGIN / COMMIT / START BATCH / RUN BATCH … 。网关逐条执行,
//     连接回池时驱动把这些状态都重置(ResetSession),执行了也不生效:直接拒绝,只放行 SHOW VARIABLE。
//   - 取值:驱动给的 Go 类型分不出 NULL 与空的 BYTES / ARRAY,也不报列类型。这里按原始值(DecodeOptionProto)
//     与结果集元数据自己转:INT64 → int64,FLOAT → float64,BOOL → bool,BYTES → []byte,其余标量是字符串,
//     ARRAY / STRUCT 是 spComposite(显示用 JSON,导出用 GoogleSQL 字面量)。列类型名前面带 spTypeTag。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"

	"cloud.google.com/go/spanner"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	spannerdriver "github.com/googleapis/go-sql-spanner"
	"github.com/googleapis/go-sql-spanner/parser"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/types/known/structpb"

	"aegisdb/internal/apimsg"
)

const spDriverName = "aegis-spanner"

func init() { sql.Register(spDriverName, spDriver{}) }

// spTypeTag:列类型名前面加上它,typedCellString / cellKind 才知道这是 Spanner 的类型名。
const spTypeTag = "SP:"

// spConfig:网关自己的连接串(JSON)。Endpoint 只有测试设置(连模拟器,明文、不认证)。
type spConfig struct {
	Project     string `json:"p"`
	Instance    string `json:"i"`
	Database    string `json:"d"`
	Credentials string `json:"c,omitempty"`
	Endpoint    string `json:"e,omitempty"`
}

func (c spConfig) dsn() string {
	b, _ := json.Marshal(c)
	return string(b)
}

// spParser:GoogleSQL 的语句解析器(驱动自己用的那一个),拆语句、认客户端语句、认语句类型。
var spParser = func() *parser.StatementParser {
	p, err := parser.NewStatementParser(databasepb.DatabaseDialect_GOOGLE_STANDARD_SQL, 1000)
	if err != nil {
		panic(err)
	}
	return p
}()

type spDriver struct{}

func (d spDriver) Open(dsn string) (driver.Conn, error) {
	c, err := d.OpenConnector(dsn)
	if err != nil {
		return nil, err
	}
	return c.Connect(context.Background())
}

func (spDriver) OpenConnector(dsn string) (driver.Connector, error) {
	var cfg spConfig
	if err := json.Unmarshal([]byte(dsn), &cfg); err != nil {
		return nil, err
	}
	cc := spannerdriver.ConnectorConfig{Project: cfg.Project, Instance: cfg.Instance, Database: cfg.Database,
		Params: map[string]string{}}
	if cfg.Endpoint != "" {
		cc.Host = cfg.Endpoint
		cc.Params["useplaintext"] = "true"
	} else {
		if err := CheckGoogleServiceAccount(cfg.Credentials); err != nil {
			return nil, err
		}
		creds := []byte(cfg.Credentials)
		cc.Configurator = func(_ *spanner.ClientConfig, opts *[]option.ClientOption) {
			*opts = append(*opts, option.WithAuthCredentialsJSON(option.ServiceAccount, creds))
		}
	}
	inner, err := spannerdriver.CreateConnector(cc)
	if err != nil {
		return nil, err
	}
	return &spConnector{inner: inner}, nil
}

type spConnector struct{ inner driver.Connector }

func (c *spConnector) Driver() driver.Driver { return spDriver{} }

func (c *spConnector) Connect(ctx context.Context) (driver.Conn, error) {
	ic, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if sc, ok := ic.(spannerdriver.SpannerConn); ok && sc.DatabaseDialect() == databasepb.DatabaseDialect_POSTGRESQL {
		_ = ic.Close()
		return nil, apimsg.Errorf("暂只支持 GoogleSQL 方言的 Spanner 库,这个库是 PostgreSQL 方言")
	}
	return &spConn{inner: ic}, nil
}

// Close:sql.DB 关闭时关掉驱动的 Connector(它持有 Spanner 客户端与会话池)。
func (c *spConnector) Close() error {
	if cl, ok := c.inner.(io.Closer); ok {
		return cl.Close()
	}
	return nil
}

type spConn struct {
	inner driver.Conn
	plan  *spPlanArg // 下一次 QueryContext 只取执行计划(参数里带了 spPlanArg)
}

// spPlanArg:网关自己的参数,让这一次 Query 只取执行计划(Profile 为 true 时执行查询、计划带执行统计)。
// 经 database/sql 传进来,在 *sql.DB、*sql.Conn、*sql.Tx(只读守卫)上都能用。
type spPlanArg struct{ Profile bool }

var (
	_ driver.QueryerContext    = (*spConn)(nil)
	_ driver.ExecerContext     = (*spConn)(nil)
	_ driver.SessionResetter   = (*spConn)(nil)
	_ driver.Validator         = (*spConn)(nil)
	_ driver.Pinger            = (*spConn)(nil)
	_ driver.ConnBeginTx       = (*spConn)(nil)
	_ driver.NamedValueChecker = (*spConn)(nil)
)

// spPrepare:交给驱动的那一条语句(去掉结尾分号)。多于一条、驱动的客户端会话语句,拒绝。
func spPrepare(query string) (string, error) {
	units := spExecUnits(query)
	if len(units) > 1 {
		return "", apimsg.Errorf("Spanner 一次只能执行一条语句")
	}
	if len(units) == 0 {
		return query, nil
	}
	s := units[0]
	if multi, _, err := spParser.Split(s); err != nil {
		return "", err
	} else if multi {
		return "", apimsg.Errorf("Spanner 一次只能执行一条语句")
	}
	if cs, _ := spParser.ParseClientSideStatement(s); cs != nil && cs.Name() != "SHOW" {
		return "", apimsg.Errorf("网关逐条执行 Spanner 语句,%s 这类会话语句(事务、批量、会话变量)不会生效,已拒绝", cs.Name())
	}
	return s, nil
}

func (c *spConn) Prepare(string) (driver.Stmt, error) {
	return nil, apimsg.Errorf("spanner: 不支持预备语句")
}

func (c *spConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *spConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.inner.(driver.ConnBeginTx).BeginTx(ctx, opts)
}

func (c *spConn) Close() error { return c.inner.Close() }

func (c *spConn) Ping(ctx context.Context) error {
	if p, ok := c.inner.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *spConn) ResetSession(ctx context.Context) error {
	c.plan = nil
	if r, ok := c.inner.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c *spConn) IsValid() bool {
	if v, ok := c.inner.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

func (c *spConn) CheckNamedValue(v *driver.NamedValue) error {
	if p, ok := v.Value.(spPlanArg); ok {
		c.plan = &p
		return driver.ErrRemoveArgument
	}
	if _, ok := v.Value.(spannerdriver.ExecOptions); ok {
		return apimsg.Errorf("spanner: 参数里不能带执行选项")
	}
	if _, ok := v.Value.(*spannerdriver.ExecOptions); ok {
		return apimsg.Errorf("spanner: 参数里不能带执行选项")
	}
	return c.inner.(driver.NamedValueChecker).CheckNamedValue(v)
}

// withOptions:把这一次调用的执行选项交给驱动(驱动只在 CheckNamedValue 里认它)。
func (c *spConn) withOptions(opts spannerdriver.ExecOptions) error {
	err := c.inner.(driver.NamedValueChecker).CheckNamedValue(&driver.NamedValue{Value: opts})
	if errors.Is(err, driver.ErrRemoveArgument) {
		return nil
	}
	if err == nil {
		return apimsg.Errorf("spanner: 驱动没有接受执行选项")
	}
	return err
}

func (c *spConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.plan != nil {
		c.plan = nil
		return nil, apimsg.Errorf("spanner: 执行计划只能经 Query 取")
	}
	q, err := spPrepare(query)
	if err != nil {
		return nil, err
	}
	return c.inner.(driver.ExecerContext).ExecContext(ctx, q, args)
}

func (c *spConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if p := c.plan; p != nil {
		c.plan = nil
		qp, err := c.queryPlan(ctx, query, p.Profile)
		if err != nil {
			return nil, err
		}
		return spPlanRows(qp), nil
	}
	q, err := spPrepare(query)
	if err != nil {
		return nil, err
	}
	if err := c.withOptions(spannerdriver.ExecOptions{DecodeOption: spannerdriver.DecodeOptionProto,
		ReturnResultSetMetadata: true}); err != nil {
		return nil, err
	}
	rows, err := c.inner.(driver.QueryerContext).QueryContext(ctx, q, args)
	if err != nil {
		return nil, err
	}
	return spWrapRows(rows)
}

// queryPlan:执行计划。PLAN 模式只编译、不执行;PROFILE 模式执行查询,计划带执行统计(只给纯读的查询)。
// 只给查询与 DML:驱动对 DDL 不看 QueryMode,照样执行。
func (c *spConn) queryPlan(ctx context.Context, query string, profile bool) (*sppb.QueryPlan, error) {
	q, err := spPrepare(query)
	if err != nil {
		return nil, err
	}
	mode := sppb.ExecuteSqlRequest_PLAN
	switch spParser.DetectStatementType(q).StatementType {
	case parser.StatementTypeQuery:
		if profile {
			mode = sppb.ExecuteSqlRequest_PROFILE
		}
	case parser.StatementTypeDml:
	default:
		return nil, ErrSpannerNoPlan
	}
	if err := c.withOptions(spannerdriver.ExecOptions{DecodeOption: spannerdriver.DecodeOptionProto,
		QueryOptions: spanner.QueryOptions{Mode: &mode}, ReturnResultSetStats: true}); err != nil {
		return nil, err
	}
	rows, err := c.inner.(driver.QueryerContext).QueryContext(ctx, q, nil)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	dest := make([]driver.Value, len(rows.Columns()))
	for {
		if err := rows.Next(dest); err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}
	}
	nr, ok := rows.(driver.RowsNextResultSet)
	if !ok || nr.NextResultSet() != nil {
		return &sppb.QueryPlan{}, nil
	}
	one := make([]driver.Value, 1)
	if err := rows.Next(one); err != nil && err != io.EOF {
		return nil, err
	}
	st, _ := one[0].(*sppb.ResultSetStats)
	if st.GetQueryPlan() == nil {
		return &sppb.QueryPlan{}, nil
	}
	return st.GetQueryPlan(), nil
}

// ErrSpannerNoPlan:Spanner 只能对查询与 DML 取执行计划。
var ErrSpannerNoPlan = apimsg.Errorf("Spanner 只能对查询与 DML 取执行计划")

// ---------------------------------------------------------------- 凭据

// googleTokenURIs:服务账号密钥里 token_uri 允许的值(Google 的 OAuth 端点)。
var googleTokenURIs = map[string]bool{"https://oauth2.googleapis.com/token": true, "https://accounts.google.com/o/oauth2/token": true}

// CheckGoogleServiceAccount 校验 Google 服务账号的 JSON 密钥。只认 service_account 类型:别的类型
// (external_account、impersonated_service_account、authorized_user …)会让网关读本机文件、执行命令或
// 访问密钥里写的任意地址来换令牌 —— 客户端库并不替我们拒绝它们(实测 external_account 照样被使用)。
// token_uri / universe_domain 也只认 Google 的默认值。错误信息只说哪里不对,不带值。
func CheckGoogleServiceAccount(js string) error {
	var m map[string]any
	if strings.TrimSpace(js) == "" {
		return apimsg.Errorf("没有配置服务账号密钥")
	}
	if json.Unmarshal([]byte(js), &m) != nil || m == nil {
		return apimsg.Errorf("服务账号密钥必须是一个 JSON 对象")
	}
	if t, _ := m["type"].(string); t != "service_account" {
		return apimsg.Errorf("只支持服务账号密钥(type 为 service_account)")
	}
	for _, k := range []string{"client_email", "private_key"} {
		if v, _ := m[k].(string); strings.TrimSpace(v) == "" {
			return apimsg.Errorf("服务账号密钥缺少 %s", k)
		}
	}
	if v, ok := m["token_uri"]; ok {
		if s, _ := v.(string); !googleTokenURIs[s] {
			return apimsg.Errorf("服务账号密钥的 token_uri 不是 Google 的地址")
		}
	}
	if v, ok := m["universe_domain"]; ok {
		if s, _ := v.(string); s != "googleapis.com" {
			return apimsg.Errorf("服务账号密钥的 universe_domain 不是 googleapis.com")
		}
	}
	for _, k := range []string{"credential_source", "service_account_impersonation_url", "source_credentials",
		"executable", "subject_token_type", "audience", "workforce_pool_user_project"} {
		if _, ok := m[k]; ok {
			return apimsg.Errorf("服务账号密钥里不能有 %s", k)
		}
	}
	return nil
}

// ---------------------------------------------------------------- 结果集

type spRows struct {
	inner driver.Rows
	cols  []string
	types []*sppb.Type
	buf   []driver.Value
	stats bool // 在统计信息那个结果集上(调用方要了 ReturnResultSetStats)
}

var (
	_ driver.RowsNextResultSet              = (*spRows)(nil)
	_ driver.RowsColumnTypeDatabaseTypeName = (*spRows)(nil)
)

// spWrapRows:先读掉元数据那个结果集,拿到列名与列类型。
func spWrapRows(rows driver.Rows) (driver.Rows, error) {
	nr, ok := rows.(driver.RowsNextResultSet)
	if !ok {
		_ = rows.Close()
		return nil, apimsg.Errorf("spanner: 驱动没有返回结果集元数据")
	}
	one := make([]driver.Value, 1)
	if err := rows.Next(one); err != nil && err != io.EOF {
		_ = rows.Close()
		return nil, err
	}
	md, _ := one[0].(*sppb.ResultSetMetadata)
	if err := nr.NextResultSet(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	r := &spRows{inner: rows}
	for _, f := range md.GetRowType().GetFields() {
		r.cols = append(r.cols, f.GetName())
		r.types = append(r.types, f.GetType())
	}
	if r.cols == nil {
		r.cols = []string{}
	}
	return r, nil
}

func (r *spRows) Columns() []string {
	if r.stats {
		return r.inner.Columns()
	}
	return r.cols
}

func (r *spRows) Close() error { return r.inner.Close() }

func (r *spRows) ColumnTypeDatabaseTypeName(i int) string {
	if r.stats || i >= len(r.types) {
		return ""
	}
	return spTypeTag + spTypeName(r.types[i])
}

func (r *spRows) Next(dest []driver.Value) error {
	if r.stats {
		return r.inner.Next(dest)
	}
	if len(r.cols) == 0 {
		// 没有列的结果(DDL、DML 走了 Query):把驱动那一侧读完
		var none []driver.Value
		for {
			if err := r.inner.Next(none); err != nil {
				return err
			}
		}
	}
	if len(r.buf) != len(dest) {
		r.buf = make([]driver.Value, len(dest))
	}
	if err := r.inner.Next(r.buf); err != nil {
		return err
	}
	for i, v := range r.buf {
		g, ok := v.(spanner.GenericColumnValue)
		if !ok {
			dest[i] = v
			continue
		}
		x, err := spValue(g.Type, g.Value)
		if err != nil {
			return err
		}
		dest[i] = x
	}
	return nil
}

func (r *spRows) HasNextResultSet() bool {
	nr, ok := r.inner.(driver.RowsNextResultSet)
	return ok && nr.HasNextResultSet()
}

func (r *spRows) NextResultSet() error {
	nr, ok := r.inner.(driver.RowsNextResultSet)
	if !ok {
		return io.EOF
	}
	if err := nr.NextResultSet(); err != nil {
		return err
	}
	r.stats = true
	return nil
}

// ---------------------------------------------------------------- 取值

// spComposite:ARRAY / STRUCT 的值。显示用 JSON 文本,导出用 GoogleSQL 字面量。
type spComposite struct{ text, lit string }

func (c spComposite) String() string { return c.text }

// spTypeName:GoogleSQL 的类型名(ARRAY<STRING>、STRUCT<a INT64>、PROTO / ENUM 写全名)。
func spTypeName(t *sppb.Type) string {
	switch t.GetCode() {
	case sppb.TypeCode_ARRAY:
		return "ARRAY<" + spTypeName(t.GetArrayElementType()) + ">"
	case sppb.TypeCode_STRUCT:
		var parts []string
		for _, f := range t.GetStructType().GetFields() {
			n := spTypeName(f.GetType())
			if f.GetName() != "" {
				n = spQuoteIdent(f.GetName()) + " " + n
			}
			parts = append(parts, n)
		}
		return "STRUCT<" + strings.Join(parts, ", ") + ">"
	case sppb.TypeCode_PROTO, sppb.TypeCode_ENUM:
		if fqn := t.GetProtoTypeFqn(); fqn != "" {
			return spQuoteIdent(fqn)
		}
	}
	return t.GetCode().String()
}

func spIsNull(v *structpb.Value) bool {
	_, ok := v.GetKind().(*structpb.Value_NullValue)
	return v == nil || ok
}

// spFloat:FLOAT64 / FLOAT32 在线上是数字,或 "NaN" / "Infinity" / "-Infinity"。
func spFloat(v *structpb.Value) (float64, error) {
	if n, ok := v.GetKind().(*structpb.Value_NumberValue); ok {
		return n.NumberValue, nil
	}
	switch s := v.GetStringValue(); s {
	case "NaN":
		return math.NaN(), nil
	case "Infinity":
		return math.Inf(1), nil
	case "-Infinity":
		return math.Inf(-1), nil
	default:
		return strconv.ParseFloat(s, 64)
	}
}

// spValue:一格值的 Go 值。
func spValue(t *sppb.Type, v *structpb.Value) (any, error) {
	if spIsNull(v) {
		return nil, nil
	}
	switch t.GetCode() {
	case sppb.TypeCode_INT64, sppb.TypeCode_ENUM:
		return strconv.ParseInt(v.GetStringValue(), 10, 64)
	case sppb.TypeCode_FLOAT64, sppb.TypeCode_FLOAT32:
		return spFloat(v)
	case sppb.TypeCode_BOOL:
		return v.GetBoolValue(), nil
	case sppb.TypeCode_BYTES, sppb.TypeCode_PROTO:
		return base64.StdEncoding.DecodeString(v.GetStringValue())
	case sppb.TypeCode_ARRAY, sppb.TypeCode_STRUCT:
		j, err := spJSON(t, v)
		if err != nil {
			return nil, err
		}
		b, err := json.Marshal(j)
		if err != nil {
			return nil, err
		}
		lit, err := spValueLiteral(t, v)
		if err != nil {
			return nil, err
		}
		return spComposite{text: string(b), lit: lit}, nil
	}
	if s, ok := v.GetKind().(*structpb.Value_StringValue); ok {
		return s.StringValue, nil
	}
	b, err := v.MarshalJSON()
	return string(b), err
}

// spJSON:ARRAY / STRUCT 显示用的 JSON 值(STRUCT 有字段名时是对象,没有时是数组)。
func spJSON(t *sppb.Type, v *structpb.Value) (any, error) {
	if spIsNull(v) {
		return nil, nil
	}
	switch t.GetCode() {
	case sppb.TypeCode_ARRAY:
		out := []any{}
		for _, e := range v.GetListValue().GetValues() {
			x, err := spJSON(t.GetArrayElementType(), e)
			if err != nil {
				return nil, err
			}
			out = append(out, x)
		}
		return out, nil
	case sppb.TypeCode_STRUCT:
		fields := t.GetStructType().GetFields()
		vals := v.GetListValue().GetValues()
		named := len(fields) > 0
		for _, f := range fields {
			named = named && f.GetName() != ""
		}
		obj, arr := map[string]any{}, []any{}
		for i, f := range fields {
			if i >= len(vals) {
				break
			}
			x, err := spJSON(f.GetType(), vals[i])
			if err != nil {
				return nil, err
			}
			obj[f.GetName()] = x
			arr = append(arr, x)
		}
		if named {
			return obj, nil
		}
		return arr, nil
	case sppb.TypeCode_BYTES, sppb.TypeCode_PROTO:
		return v.GetStringValue(), nil // base64
	case sppb.TypeCode_JSON:
		var x any
		if json.Unmarshal([]byte(v.GetStringValue()), &x) == nil {
			return x, nil
		}
		return v.GetStringValue(), nil
	}
	x, err := spValue(t, v)
	if f, ok := x.(float64); ok && (math.IsNaN(f) || math.IsInf(f, 0)) {
		return strconv.FormatFloat(f, 'g', -1, 64), nil // JSON 写不了 NaN / Infinity
	}
	return x, err
}

// spValueLiteral:一格值的 GoogleSQL 字面量(导出成 INSERT 时用)。
func spValueLiteral(t *sppb.Type, v *structpb.Value) (string, error) {
	if spIsNull(v) {
		return "NULL", nil
	}
	switch t.GetCode() {
	case sppb.TypeCode_ARRAY:
		var parts []string
		for _, e := range v.GetListValue().GetValues() {
			s, err := spValueLiteral(t.GetArrayElementType(), e)
			if err != nil {
				return "", err
			}
			parts = append(parts, s)
		}
		return spTypeName(t) + "[" + strings.Join(parts, ", ") + "]", nil
	case sppb.TypeCode_STRUCT:
		var parts []string
		vals := v.GetListValue().GetValues()
		for i, f := range t.GetStructType().GetFields() {
			if i >= len(vals) {
				break
			}
			s, err := spValueLiteral(f.GetType(), vals[i])
			if err != nil {
				return "", err
			}
			parts = append(parts, s)
		}
		return spTypeName(t) + "(" + strings.Join(parts, ", ") + ")", nil
	}
	x, err := spValue(t, v)
	if err != nil {
		return "", err
	}
	return spScalarLiteral(spTypeName(t), x), nil
}

// spScalarLiteral:标量的字面量。typeName 是 spTypeName 给的名字(不带 spTypeTag)。
func spScalarLiteral(typeName string, x any) string {
	switch v := x.(type) {
	case nil:
		return "NULL"
	case bool:
		if v {
			return "TRUE"
		}
		return "FALSE"
	case int64:
		if typeName != "INT64" { // ENUM
			return "CAST(" + strconv.FormatInt(v, 10) + " AS " + typeName + ")"
		}
		return strconv.FormatInt(v, 10)
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return "CAST('" + strconv.FormatFloat(v, 'g', -1, 64) + "' AS " + typeName + ")"
		}
		s := strconv.FormatFloat(v, 'g', -1, 64)
		if typeName == "FLOAT32" {
			return "CAST(" + s + " AS FLOAT32)"
		}
		return s
	case []byte:
		if typeName != "BYTES" { // PROTO
			return "CAST(" + spQuoteBytes(v) + " AS " + typeName + ")"
		}
		return spQuoteBytes(v)
	case string:
		switch typeName {
		case "STRING":
			return spQuoteString(v)
		case "NUMERIC", "DATE", "TIMESTAMP", "JSON", "INTERVAL":
			return typeName + " " + spQuoteString(v)
		}
		return "CAST(" + spQuoteString(v) + " AS " + typeName + ")"
	}
	return "NULL"
}

// spQuoteString:'…'。反斜杠是转义符;引号、反斜杠、控制字符都转义。
func spQuoteString(s string) string {
	var b strings.Builder
	b.WriteByte('\'')
	for _, r := range s {
		switch {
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
			b.WriteString(`\x` + strconv.FormatInt(int64(r)|0x100, 16)[1:])
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('\'')
	return b.String()
}

// spQuoteBytes:b'…',可打印的 ASCII 原样(引号、反斜杠转义),其余写成 \xHH。
func spQuoteBytes(p []byte) string {
	var b strings.Builder
	b.WriteString("b'")
	for _, c := range p {
		switch {
		case c == '\\' || c == '\'':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c >= 0x20 && c < 0x7f:
			b.WriteByte(c)
		default:
			b.WriteString(`\x` + strconv.FormatInt(int64(c)|0x100, 16)[1:])
		}
	}
	b.WriteByte('\'')
	return b.String()
}

// spQuoteIdent:`名字`(反引号与反斜杠转义)。
func spQuoteIdent(name string) string {
	return "`" + strings.NewReplacer(`\`, `\\`, "`", "\\`").Replace(name) + "`"
}
