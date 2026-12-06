package gateway

// Cloud Spanner(#251,ADR 0039):go-sql-spanner,外面包的一层在 spanner_driver.go。只接 GoogleSQL 方言的库。
//
// 服务器行为决定了这里的写法(本地 cloud-spanner-emulator 实测,真实实例的差异见 ADR):
//
//   - 一次一条语句;DDL 不收结尾的分号。UPDATE / DELETE 必须带 WHERE(全表改要写 WHERE TRUE)。
//   - DML 报影响行数;DDL 经管理接口执行,等它完成才返回。
//   - 没有 EXPLAIN 语句:执行计划按 QueryMode 取。PLAN 只编译不执行;PROFILE 执行并带统计。
//     驱动对 DDL 不看 QueryMode(PLAN 模式下 DDL 照样执行),所以只对查询与 DML 取计划。
//   - 只读事务是原生的:里面的 DML、推进序列都被服务器拒绝。它管不到的是 ML.PREDICT 这类库外调用。
//   - 目录在 INFORMATION_SCHEMA;建表语句只能经管理接口 GetDatabaseDdl 取。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"github.com/googleapis/go-sql-spanner/parser"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/structpb"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
	"aegisdb/pkg/crypto"
)

var (
	// 项目 ID(可带老式的域名前缀 example.com:proj)、实例 ID、库 ID:拼进资源路径,不能带 /
	spProjectRe  = regexp.MustCompile(`^(?:[a-z0-9.-]+:)?[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
	spInstanceRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}[a-z0-9]$`)
	spDatabaseRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,28}[a-z0-9]$`)
)

// spTestEndpoint:测试连模拟器时设置(明文、不认证)。产品代码里永远是空的。
var spTestEndpoint string

// spConfigOf:连接的 project / instance / database 与凭据;字段不合规时 ok = false。
func spConfigOf(conn *model.Connection) (spConfig, bool) {
	cfg := spConfig{
		Project:  strings.TrimSpace(conn.EngineOptions["project"]),
		Instance: strings.TrimSpace(conn.EngineOptions["instance"]),
		Database: strings.TrimSpace(conn.Database),
	}
	if !spProjectRe.MatchString(cfg.Project) || !spInstanceRe.MatchString(cfg.Instance) || !spDatabaseRe.MatchString(cfg.Database) {
		return spConfig{}, false
	}
	if spTestEndpoint != "" {
		cfg.Endpoint = spTestEndpoint
		return cfg, true
	}
	secret, err := crypto.DecryptSecret(conn.EngineSecret)
	if err != nil || CheckGoogleServiceAccount(secret) != nil {
		return spConfig{}, false
	}
	cfg.Credentials = secret
	return cfg, true
}

func spDSN(conn *model.Connection) (string, bool) {
	cfg, ok := spConfigOf(conn)
	if !ok {
		return "", false
	}
	return cfg.dsn(), true
}

// spRefuse:多于一条语句不交给驱动。
func spRefuse(query string) error {
	if len(spExecUnits(query)) > 1 {
		return apimsg.Errorf("Spanner 一次只能执行一条语句")
	}
	return nil
}

// spSingle:下发的那一条(去掉结尾分号)。
func spSingle(query string) (string, error) {
	if err := spRefuse(query); err != nil {
		return "", err
	}
	if us := spExecUnits(query); len(us) == 1 {
		return us[0], nil
	}
	return query, nil
}

// spExplainHeadRe:原文开头的注释、提示与 EXPLAIN [ANALYZE](取出后面那条语句的原文)。
var spExplainHeadRe = regexp.MustCompile(`(?is)^(?:\s+|/\*.*?\*/|--[^\n]*\n?|#[^\n]*\n?|@\s*\{[^}]*\})*EXPLAIN(\s+ANALYZE)?\b`)

// spRun 执行一条语句。
func spRun(ctx context.Context, runner sqlRunner, query string) (ExecResult, error) {
	stmt, err := spSingle(query)
	if err != nil {
		return ExecResult{}, err
	}
	if strings.TrimSpace(stmt) == "" {
		return ExecResult{Output: "执行成功", RowsUnknown: true}, nil
	}
	norm := spNorm(stmt)
	if _, analyze, ok := spExplain(norm); ok {
		return spRunExplain(ctx, runner, stmt, analyze)
	}
	info := spParser.DetectStatementType(stmt)
	switch {
	case info.StatementType == parser.StatementTypeDdl:
		_, err := runner.ExecContext(ctx, stmt)
		phaseMark(ctx, func(p *phaseRec) { p.sent = time.Now() })
		if err != nil {
			return ExecResult{}, err
		}
		return ExecResult{Output: "执行成功", RowsUnknown: true}, nil
	case info.StatementType == parser.StatementTypeDml && !spThenReturnRe.MatchString(norm):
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
	return spCollect(ctx, stmt, rows, "", nil)
}

// spCollect:把结果集交给 collectRows(列类型名带 spTypeTag)。没有列时如实说执行成功。
func spCollect(ctx context.Context, stmt string, rows *sql.Rows, notice string, noticeRef *model.RuleRef) (ExecResult, error) {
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
			types[i] = ct.DatabaseTypeName()
		}
	}
	return collectRows(ctx, stmt, cols, &sqlRowSource{rows: rows, vals: vals, ptrs: ptrs, types: types}, notice, noticeRef)
}

// spRunExplain:EXPLAIN 只取执行计划。EXPLAIN ANALYZE 只对纯读的查询执行(PROFILE),别的去掉 ANALYZE。
func spRunExplain(ctx context.Context, runner sqlRunner, stmt string, analyze bool) (ExecResult, error) {
	head := spExplainHeadRe.FindString(stmt)
	if head == "" {
		return ExecResult{}, ErrSpannerNoPlan
	}
	inner := strings.TrimSpace(stmt[len(head):])
	profile := false
	notice, noticeRef := "", (*model.RuleRef)(nil)
	if analyze {
		if spParser.DetectStatementType(inner).StatementType == parser.StatementTypeQuery && spEffectful(inner) == "" {
			profile = true
		} else {
			notice, noticeRef = planOnlyNotice, model.NewRuleRef("explainPlanOnly")
		}
	}
	rows, err := runner.QueryContext(ctx, inner, spPlanArg{Profile: profile})
	phaseMark(ctx, func(p *phaseRec) { p.sent = time.Now() })
	if err != nil {
		return ExecResult{}, err
	}
	return spCollect(ctx, stmt, rows, notice, noticeRef)
}

// ---------------------------------------------------------------- 执行计划的结果集

// spPlanRows:计划树按行列出关系算子(深度优先,缩进表示层级):编号、算子、细节(元数据,PROFILE 时带行数与耗时)。
func spPlanRows(qp *sppb.QueryPlan) driver.Rows {
	nodes := qp.GetPlanNodes()
	var out [][]driver.Value
	seen := map[int32]bool{}
	var walk func(i int32, depth int)
	walk = func(i int32, depth int) {
		if i < 0 || int(i) >= len(nodes) || seen[i] {
			return
		}
		seen[i] = true
		n := nodes[i]
		next := depth
		if n.GetKind() == sppb.PlanNode_RELATIONAL {
			out = append(out, []driver.Value{int64(n.GetIndex()), strings.Repeat("  ", depth) + n.GetDisplayName(), spPlanDetail(n)})
			next = depth + 1
		}
		for _, l := range n.GetChildLinks() {
			walk(l.GetChildIndex(), next)
		}
	}
	if len(nodes) > 0 {
		walk(0, 0)
	}
	return &spValueRows{cols: []string{"id", "operator", "detail"}, rows: out}
}

func spPlanDetail(n *sppb.PlanNode) string {
	var parts []string
	if d := n.GetShortRepresentation().GetDescription(); d != "" {
		parts = append(parts, d)
	}
	md := n.GetMetadata().GetFields()
	keys := make([]string, 0, len(md))
	for k := range md {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if s := spStructText(md[k]); s != "" {
			parts = append(parts, k+"="+s)
		}
	}
	if st := n.GetExecutionStats().GetFields(); len(st) > 0 {
		for _, k := range []string{"rows", "latency", "execution_summary"} {
			if v, ok := st[k]; ok {
				if s := spStatText(v); s != "" {
					parts = append(parts, k+"="+s)
				}
			}
		}
	}
	return strings.Join(parts, ", ")
}

func spStructText(v *structpb.Value) string {
	switch x := v.GetKind().(type) {
	case *structpb.Value_StringValue:
		return x.StringValue
	case *structpb.Value_NumberValue:
		return strconv.FormatFloat(x.NumberValue, 'g', -1, 64)
	case *structpb.Value_BoolValue:
		return strconv.FormatBool(x.BoolValue)
	}
	return ""
}

// spStatText:执行统计里的 {total, unit}。
func spStatText(v *structpb.Value) string {
	f := v.GetStructValue().GetFields()
	t := spStructText(f["total"])
	if t == "" {
		return ""
	}
	if u := spStructText(f["unit"]); u != "" {
		return t + " " + u
	}
	return t
}

// spValueRows:网关自己产出的结果集(执行计划)。
type spValueRows struct {
	cols []string
	rows [][]driver.Value
	i    int
}

func (r *spValueRows) Columns() []string { return r.cols }
func (r *spValueRows) Close() error      { return nil }
func (r *spValueRows) Next(dest []driver.Value) error {
	if r.i >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.i])
	r.i++
	return nil
}

// ---------------------------------------------------------------- 只读守卫

// spReadOnlyTx:在只读事务里执行(服务器拒绝 DML、推进序列)。库外调用(ML.PREDICT)只读事务管不到,
// 直接拒绝。
func spReadOnlyTx(ctx context.Context, db pinner, runner sqlRunner, query string) (sqlRunner, func(), error) {
	noop := func() {}
	if fn := spEffectful(query); fn != "" {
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

// spUserSchemas:用户的 schema(默认 schema 的名字是空串)。
const spUserSchemas = `table_catalog = '' AND table_schema NOT IN ('INFORMATION_SCHEMA', 'SPANNER_SYS')`

// spSchema:库 → schema → 表与视图。默认 schema 的名字是空串(不加限定名就落在这里)。
func spSchema(conn *model.Connection) ([]SchemaGroup, error) {
	db, release, err := openConn(conn)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rows, err := db.QueryContext(ctx, `SELECT table_schema, table_name FROM information_schema.tables
		WHERE `+spUserSchemas+` AND table_type IN ('BASE TABLE', 'VIEW') ORDER BY table_schema, table_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var order []string
	by := map[string][]string{}
	n := 0
	for rows.Next() {
		var schema, table string
		if err := rows.Scan(&schema, &table); err != nil {
			return nil, err
		}
		if _, ok := by[schema]; !ok {
			order = append(order, schema)
		}
		by[schema] = append(by[schema], table)
		if n++; n >= maxSchemaRows {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(order) == 0 {
		order, by[""] = []string{""}, []string{}
	}
	g := SchemaGroup{Database: conn.Database}
	for _, s := range order {
		g.Schemas = append(g.Schemas, SchemaEntry{Name: s, Tables: by[s]})
	}
	return []SchemaGroup{g}, nil
}

// spColumns:一张表的列名(表名与 schema 名不分大小写)。不存在的表返回空切片。
func spColumns(conn *model.Connection, qual, table string) ([]string, error) {
	db, release, err := openConn(conn)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), columnsTimeout)
	defer cancel()
	rows, err := db.QueryContext(ctx, `SELECT column_name FROM information_schema.columns
		WHERE table_catalog = '' AND LOWER(table_schema) = LOWER(?) AND LOWER(table_name) = LOWER(?)
		ORDER BY ordinal_position`, qual, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// realMetadataSpanner:表、视图与列。主键来自 index_columns 的 PRIMARY_KEY;Spanner 没有注释。
func realMetadataSpanner(ctx context.Context, db *sql.DB, conn *model.Connection) ([]MetaTableRow, []MetaColumnRow, error) {
	trows, err := db.QueryContext(ctx, `SELECT table_schema, table_name, table_type FROM information_schema.tables
		WHERE `+spUserSchemas+` AND table_type IN ('BASE TABLE', 'VIEW') ORDER BY table_schema, table_name`)
	if err != nil {
		return nil, nil, err
	}
	tables := []MetaTableRow{}
	for trows.Next() {
		var schema, name, typ string
		if err := trows.Scan(&schema, &name, &typ); err != nil {
			trows.Close()
			return nil, nil, err
		}
		kind := "table"
		if typ == "VIEW" {
			kind = "view"
		}
		tables = append(tables, MetaTableRow{Database: conn.Database, Schema: schema, Table: name, Kind: kind})
	}
	err = trows.Err()
	trows.Close()
	if err != nil {
		return nil, nil, err
	}
	pks := map[string]bool{}
	if prows, err := db.QueryContext(ctx, `SELECT table_schema, table_name, column_name FROM information_schema.index_columns
		WHERE `+spUserSchemas+` AND index_type = 'PRIMARY_KEY'`); err == nil {
		for prows.Next() {
			var s, t, c string
			if prows.Scan(&s, &t, &c) == nil {
				pks[s+"\x00"+t+"\x00"+c] = true
			}
		}
		prows.Close()
	}
	crows, err := db.QueryContext(ctx, `SELECT table_schema, table_name, ordinal_position, column_name, spanner_type,
		is_nullable, column_default FROM information_schema.columns WHERE `+spUserSchemas+`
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
		var ord int64
		var typ, nullable, def sql.NullString
		if err := crows.Scan(&c.Schema, &c.Table, &ord, &c.Name, &typ, &nullable, &def); err != nil {
			return nil, nil, err
		}
		c.Database, c.Ordinal, c.DataType = conn.Database, int(ord), typ.String
		c.Nullable = strings.EqualFold(nullable.String, "YES")
		c.Default = def.String
		c.IsPK = pks[c.Schema+"\x00"+c.Table+"\x00"+c.Name]
		cols = append(cols, c)
	}
	return tables, cols, crows.Err()
}

// spObjects:Spanner 没有用户自定义函数与存储过程:给空清单。
func spObjects() (*DbObjects, error) {
	return &DbObjects{Functions: []string{}, Procedures: []string{}}, nil
}

// spDatabaseDDL:整个库的 DDL(管理接口 GetDatabaseDdl,与执行用同一份凭据)。
func spDatabaseDDL(ctx context.Context, conn *model.Connection) ([]string, error) {
	cfg, ok := spConfigOf(conn)
	if !ok {
		return nil, apimsg.Errorf("引擎 %q 未配置真实执行(需填写连接凭据)", conn.Engine)
	}
	var opts []option.ClientOption
	if cfg.Endpoint != "" {
		opts = []option.ClientOption{option.WithEndpoint(cfg.Endpoint), option.WithoutAuthentication(),
			option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))}
	} else {
		opts = []option.ClientOption{option.WithAuthCredentialsJSON(option.ServiceAccount, []byte(cfg.Credentials))}
	}
	client, err := database.NewDatabaseAdminClient(ctx, opts...)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	resp, err := client.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{
		Database: "projects/" + cfg.Project + "/instances/" + cfg.Instance + "/databases/" + cfg.Database})
	if err != nil {
		return nil, err
	}
	return resp.GetStatements(), nil
}

// spDDLNameRe:DDL 里建的对象与它挂在哪张表上。
var (
	spCreateObjRe = regexp.MustCompile("(?is)^\\s*CREATE\\s+(?:OR\\s+REPLACE\\s+)?(TABLE|VIEW)\\s+(?:IF\\s+NOT\\s+EXISTS\\s+)?([`\\w.]+)")
	spIndexOnRe   = regexp.MustCompile("(?is)^\\s*CREATE\\s+(?:UNIQUE\\s+|NULL_FILTERED\\s+|SEARCH\\s+|VECTOR\\s+)*INDEX\\s+[`\\w.]+\\s+ON\\s+([`\\w.]+)")
)

// spSameName:DDL 里的名字(可能带反引号)与要找的名字是不是同一个(不分大小写)。
func spSameName(ddlName, want string) bool {
	return strings.EqualFold(strings.ReplaceAll(ddlName, "`", ""), want)
}

// spObjectSource:表(连同它的索引)与视图的 DDL。
func spObjectSource(conn *model.Connection, scope, typ, name string) (string, error) {
	if typ != "table" && typ != "view" {
		return "", apimsg.Errorf("不支持的对象类型 %q", typ)
	}
	want := name
	if scope != "" {
		want = scope + "." + name
	}
	ctx, cancel := context.WithTimeout(context.Background(), objectQueryTimeout)
	defer cancel()
	stmts, err := spDatabaseDDL(ctx, conn)
	if err != nil {
		return "", err
	}
	var out []string
	for _, s := range stmts {
		if m := spCreateObjRe.FindStringSubmatch(s); m != nil && strings.EqualFold(m[1], typ) && spSameName(m[2], want) {
			out = append([]string{s}, out...)
			continue
		}
		if m := spIndexOnRe.FindStringSubmatch(s); typ == "table" && m != nil && spSameName(m[1], want) {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return "", apimsg.Errorf("没有找到 %s", want)
	}
	return strings.Join(out, ";\n\n") + ";", nil
}

// spDefaultSchema:不带限定名的表落在默认 schema(名字是空串)。
func spDefaultSchema() (string, error) { return "", nil }

// ---------------------------------------------------------------- 语法预检

// spSyntaxCheckable:查询与 DML 用 PLAN 模式只编译、不执行。DDL 不行(驱动对 DDL 不看 QueryMode)。
func spSyntaxCheckable(stmt string) bool {
	units := spExecUnits(stmt)
	if len(units) != 1 {
		return false
	}
	if _, _, ok := spExplain(spNorm(units[0])); ok {
		return false
	}
	switch spParser.DetectStatementType(units[0]).StatementType {
	case parser.StatementTypeQuery, parser.StatementTypeDml:
		return true
	}
	return false
}

func spCheckSyntax(ctx context.Context, db *sql.DB, stmt string) error {
	if !spSyntaxCheckable(stmt) {
		return ErrSyntaxCheckUnsupported
	}
	rows, err := db.QueryContext(ctx, spExecUnits(stmt)[0], spPlanArg{})
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
	}
	return rows.Err()
}

// ---------------------------------------------------------------- 取值与导出字面量

// spCellString:显示用的文本;typeName 不是 Spanner 的类型时 ok = false。
func spCellString(v any, typeName string) (string, bool) {
	if !strings.HasPrefix(typeName, spTypeTag) || v == nil {
		return "", false
	}
	switch x := v.(type) {
	case spComposite:
		return x.text, true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return strconv.FormatFloat(x, 'g', -1, 64), true
		}
		return strconv.FormatFloat(x, 'f', -1, 64), true
	}
	return "", false
}

// spCellKind:Spanner 的类型名;不是时 ok = false。
func spCellKind(typeName string) (CellKind, bool) {
	tn, ok := strings.CutPrefix(typeName, spTypeTag)
	if !ok {
		return KindText, false
	}
	switch tn {
	case "INT64", "FLOAT64", "FLOAT32", "NUMERIC":
		return KindNumber, true
	case "BOOL":
		return KindBool, true
	case "BYTES":
		return KindBinary, true
	case "DATE", "TIMESTAMP":
		return KindTime, true
	case "STRING":
		return KindText, true
	}
	return KindRaw, true // JSON、ARRAY、STRUCT、PROTO、ENUM …:字面量要按类型写(Cell.Lit)
}

// spCellLiteral:导出时这一格的字面量;列类型不是 Spanner 的时为空。
func spCellLiteral(v any, typeName string) string {
	tn, ok := strings.CutPrefix(typeName, spTypeTag)
	if !ok || v == nil {
		return ""
	}
	if c, ok := v.(spComposite); ok {
		return c.lit
	}
	return spScalarLiteral(tn, v)
}

// spLiteral:导出成 SQL 时一格值的字面量。扫描时按列类型写好的(Cell.Lit)优先;打码改写过的格子是一段文本。
func spLiteral(c Cell) string {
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
		return spQuoteBytes([]byte(c.Text))
	}
	return spQuoteString(c.Text)
}
