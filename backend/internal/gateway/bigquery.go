package gateway

// BigQuery(#253,ADR 0040):官方客户端,外面包的一层在 bigquery_driver.go。
//
// 服务器行为决定了这里的写法(本地 bigquery-emulator 实测;真实服务的差异见 ADR):
//
//   - 一个作业一段 SQL:可以是一条语句,也可以是一整段脚本(变量、控制流、事务都只在这个作业里有效)。
//     网关没有脚本语句时逐条下发,有时整段下发(bigquery_split.go)。
//   - UPDATE / DELETE 必须带 WHERE。DML 报影响行数;DDL 不报。
//   - 没有 EXPLAIN 语句:EXPLAIN 由网关用 dry-run 实现(估算扫描量、语句类型、引用的表);EXPLAIN ANALYZE
//     只对查询真正执行,给出作业统计里的执行计划(按阶段)。
//   - 没有只读事务、没有只读会话:只读执行靠 dry-run 让服务器说出语句类型,再查引用的函数(bigquery_driver.go)。
//   - 按扫描量计费:每个连接有单次扫描上限(maxBilledGiB,默认 100 GiB)。
//   - 库表树:库是数据集(dataset),库字段是默认数据集;目录经 API 取(不同区域的 INFORMATION_SCHEMA
//     要写区域限定名,API 不用)。

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/bigquery"
	"google.golang.org/api/iterator"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
	"aegisdb/pkg/crypto"
)

var (
	// 项目 ID(可带老式的域名前缀 example.com:proj)、数据集 ID、区域
	bqProjectRe  = spProjectRe
	bqDatasetRe  = regexp.MustCompile(`^[A-Za-z0-9_]{1,1000}$`)
	bqLocationRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]{1,40}$`)
	bqMaxGiBRe   = regexp.MustCompile(`^[1-9][0-9]{0,6}$`)
	// 表名:数据集里的表 ID(可以有字母数字、下划线、连字符、空格之外的 Unicode 字母;网关只放常见的)
	bqTableRe = regexp.MustCompile(`^[\p{L}\p{N}_\-$]{1,1000}$`)
)

// bqTestEndpoint:测试连模拟器时设置(明文、不认证)。产品代码里永远是空的。
var bqTestEndpoint string

// CheckBigQueryOptions:连接参数里 location 与 maxBilledGiB 的写法(保存连接时检查)。
func CheckBigQueryOptions(opts map[string]string) error {
	if p := strings.TrimSpace(opts["project"]); p != "" && !bqProjectRe.MatchString(p) {
		return apimsg.Errorf("project 不是 Google Cloud 项目 ID 的写法:%q", p)
	}
	if l := strings.TrimSpace(opts["location"]); l != "" && !bqLocationRe.MatchString(l) {
		return apimsg.Errorf("location 不是 BigQuery 区域的写法:%q", l)
	}
	if m := strings.TrimSpace(opts["maxBilledGiB"]); m != "" && !bqMaxGiBRe.MatchString(m) {
		return apimsg.Errorf("maxBilledGiB 必须是 1 到 9999999 之间的整数")
	}
	return nil
}

// bqConfigOf:连接的 project / 数据集 / 区域 / 上限与凭据;字段不合规时 ok = false。
func bqConfigOf(conn *model.Connection) (bqConfig, bool) {
	cfg := bqConfig{
		Project:  strings.TrimSpace(conn.EngineOptions["project"]),
		Dataset:  strings.TrimSpace(conn.Database),
		Location: strings.TrimSpace(conn.EngineOptions["location"]),
	}
	if !bqProjectRe.MatchString(cfg.Project) || (cfg.Dataset != "" && !bqDatasetRe.MatchString(cfg.Dataset)) ||
		CheckBigQueryOptions(conn.EngineOptions) != nil {
		return bqConfig{}, false
	}
	gib := int64(bqDefaultMaxGiB)
	if m := strings.TrimSpace(conn.EngineOptions["maxBilledGiB"]); m != "" {
		gib, _ = strconv.ParseInt(m, 10, 64)
	}
	cfg.MaxBytes = gib << 30
	if bqTestEndpoint != "" {
		cfg.Endpoint = bqTestEndpoint
		return cfg, true
	}
	secret, err := crypto.DecryptSecret(conn.EngineSecret)
	if err != nil || CheckGoogleServiceAccount(secret) != nil {
		return bqConfig{}, false
	}
	cfg.Credentials = secret
	return cfg, true
}

func bqDSN(conn *model.Connection) (string, bool) {
	cfg, ok := bqConfigOf(conn)
	if !ok {
		return "", false
	}
	return cfg.dsn(), true
}

// bqSingle:下发的那一个作业。多于一个单元(多条不带脚本语句的语句)时拒绝:网关的通道一次只交一个作业。
func bqSingle(query string) (string, error) {
	us := bqExecUnits(query)
	if len(us) > 1 {
		return "", apimsg.Errorf("BigQuery 一次只能执行一条语句(或一整段脚本)")
	}
	if len(us) == 1 {
		return us[0], nil
	}
	return query, nil
}

// bqExplainHeadRe:原文开头的注释与 EXPLAIN [ANALYZE](取出后面那条语句的原文)。
var bqExplainHeadRe = regexp.MustCompile(`(?is)^(?:\s+|/\*.*?\*/|--[^\n]*\n?|#[^\n]*\n?)*EXPLAIN(\s+ANALYZE)?\b`)

// bqRun 执行一个作业(一条语句或一段脚本)。
func bqRun(ctx context.Context, runner sqlRunner, query string) (ExecResult, error) {
	stmt, err := bqSingle(query)
	if err != nil {
		return ExecResult{}, err
	}
	if strings.TrimSpace(stmt) == "" {
		return ExecResult{Output: "执行成功", RowsUnknown: true}, nil
	}
	if !bqScript(stmt) {
		norm := bqNorm(stmt)
		if _, analyze, ok := bqExplain(norm); ok {
			return bqRunExplain(ctx, runner, stmt, analyze)
		}
		cap := bqDialect{}.Capability(bqVerb(norm))
		if cap == "ddl" || cap == "grant" || bqIsDML(norm) {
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
	}
	rows, err := runner.QueryContext(ctx, stmt)
	phaseMark(ctx, func(p *phaseRec) { p.sent = time.Now() })
	if err != nil {
		return ExecResult{}, err
	}
	return spCollect(ctx, stmt, rows, "", nil)
}

// bqRunExplain:EXPLAIN 用 dry-run 估算。EXPLAIN ANALYZE 只对查询执行(给出执行计划),别的只估算。
func bqRunExplain(ctx context.Context, runner sqlRunner, stmt string, analyze bool) (ExecResult, error) {
	head := bqExplainHeadRe.FindString(stmt)
	inner := strings.TrimSpace(stmt[len(head):])
	if head == "" || inner == "" {
		return ExecResult{}, apimsg.Errorf("EXPLAIN 后面要跟一条语句")
	}
	mode := bqDry
	notice, noticeRef := "", (*model.RuleRef)(nil)
	if analyze {
		norm := bqNorm(inner)
		if !bqScript(inner) && (bqDialect{}).Capability(bqVerb(norm)) == "select" && bqEffectful(inner) == "" {
			mode = bqAnalyze
		} else {
			notice, noticeRef = planOnlyNotice, model.NewRuleRef("explainPlanOnly")
		}
	}
	rows, err := runner.QueryContext(ctx, inner, bqModeArg{mode: mode})
	phaseMark(ctx, func(p *phaseRec) { p.sent = time.Now() })
	if err != nil {
		return ExecResult{}, err
	}
	return spCollect(ctx, stmt, rows, notice, noticeRef)
}

// ---------------------------------------------------------------- 只读守卫

// bqReadOnlyRunner:只读执行。语句先由 dry-run 让服务器认定是 SELECT、不引用远程函数,再执行。
type bqReadOnlyRunner struct{ inner sqlRunner }

func (r bqReadOnlyRunner) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	return r.inner.QueryContext(ctx, q, append([]any{bqModeArg{mode: bqReadOnly}}, args...)...)
}

func (r bqReadOnlyRunner) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return nil, errBQReadOnly
}

// bqReadOnlyGuard:脚本、调用库外模型 / 服务的语句直接拒绝;其余交给 bqReadOnlyRunner。
func bqReadOnlyGuard(runner sqlRunner, query string) (sqlRunner, func(), error) {
	noop := func() {}
	if bqScript(query) {
		return runner, noop, &ErrReadOnlyRefused{Ref: model.NewRuleRef(model.BizNotSelect, "verb", "SCRIPT")}
	}
	if fn := bqEffectful(query); fn != "" {
		return runner, noop, &ErrReadOnlyRefused{Ref: model.NewRuleRef(model.BizFunc, "name", fn)}
	}
	return bqReadOnlyRunner{inner: runner}, noop, nil
}

// ---------------------------------------------------------------- 库表树与元数据

// bqClient:目录用的客户端(与执行用同一份凭据)。
func bqClient(ctx context.Context, conn *model.Connection) (*bigquery.Client, bqConfig, error) {
	cfg, ok := bqConfigOf(conn)
	if !ok {
		return nil, cfg, apimsg.Errorf("引擎 %q 未配置真实执行(需填写连接凭据)", conn.Engine)
	}
	c, err := bigquery.NewClient(ctx, cfg.Project, bqOptions(cfg, false)...)
	return c, cfg, err
}

// bqDatasets:项目里的数据集(按名字排序)。
func bqDatasets(ctx context.Context, c *bigquery.Client) ([]string, error) {
	var out []string
	it := c.Datasets(ctx)
	for {
		ds, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(ds.DatasetID, "_") {
			continue // 匿名数据集(存放查询结果的临时表),真实服务默认也不列出
		}
		out = append(out, ds.DatasetID)
		if len(out) >= maxSchemaRows {
			break
		}
	}
	sort.Strings(out)
	return out, nil
}

// bqTables:一个数据集里的表与视图(名字、类型)。
func bqTables(ctx context.Context, c *bigquery.Client, dataset string) ([]*bigquery.Table, error) {
	var out []*bigquery.Table
	it := c.Dataset(dataset).Tables(ctx)
	for {
		t, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, err
		}
		out = append(out, t)
		if len(out) >= maxSchemaRows {
			break
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TableID < out[j].TableID })
	return out, nil
}

// bqSchema:数据集 → 表(与 MySQL 一样的形状)。
func bqSchema(conn *model.Connection) ([]SchemaGroup, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, _, err := bqClient(ctx, conn)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	dss, err := bqDatasets(ctx, c)
	if err != nil {
		return nil, err
	}
	out := []SchemaGroup{}
	n := 0
	for _, d := range dss {
		ts, err := bqTables(ctx, c, d)
		if err != nil {
			return nil, err
		}
		names := []string{}
		for _, t := range ts {
			names = append(names, t.TableID)
		}
		out = append(out, SchemaGroup{Database: d, Tables: names})
		if n += len(names) + 1; n >= maxSchemaRows {
			break
		}
	}
	return out, nil
}

// bqTableRef:限定名(数据集)与表名;不带数据集时用默认数据集。
func bqTableRef(cfg bqConfig, qual, table string) (string, string, error) {
	ds := qual
	if ds == "" {
		ds = cfg.Dataset
	}
	if !bqDatasetRe.MatchString(ds) || !bqTableRe.MatchString(table) {
		return "", "", ErrBadTableName
	}
	return ds, table, nil
}

// bqColumns:一张表的列名(嵌套字段只列顶层)。不存在的表返回空切片。
func bqColumns(conn *model.Connection, qual, table string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), columnsTimeout)
	defer cancel()
	c, cfg, err := bqClient(ctx, conn)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	ds, tb, err := bqTableRef(cfg, qual, table)
	if err != nil {
		return nil, err
	}
	md, err := c.Dataset(ds).Table(tb).Metadata(ctx)
	if err != nil {
		if bqNotFound(err) {
			return []string{}, nil
		}
		return nil, err
	}
	out := []string{}
	for _, f := range md.Schema {
		out = append(out, f.Name)
	}
	return out, nil
}

func bqNotFound(err error) bool {
	s := err.Error()
	return strings.Contains(s, "404") || strings.Contains(s, "notFound") || strings.Contains(s, "Not found")
}

// realMetadataBigQuery:表、视图与列。BigQuery 没有强制的主键(声明的主键不强制),不标。
func realMetadataBigQuery(ctx context.Context, conn *model.Connection) ([]MetaTableRow, []MetaColumnRow, error) {
	c, cfg, err := bqClient(ctx, conn)
	if err != nil {
		return nil, nil, err
	}
	defer c.Close()
	var dss []string
	if cfg.Dataset != "" {
		dss = []string{cfg.Dataset}
	} else if dss, err = bqDatasets(ctx, c); err != nil {
		return nil, nil, err
	}
	tables := []MetaTableRow{}
	cols := []MetaColumnRow{}
	for _, d := range dss {
		ts, err := bqTables(ctx, c, d)
		if err != nil {
			return nil, nil, err
		}
		for _, t := range ts {
			md, err := t.Metadata(ctx)
			if err != nil {
				continue // 读不了的表:列空着,别的表照常
			}
			kind := "table"
			if md.Type == bigquery.ViewTable || md.Type == bigquery.MaterializedView {
				kind = "view"
			}
			tables = append(tables, MetaTableRow{Database: d, Table: t.TableID, Kind: kind, Comment: md.Description})
			for i, f := range md.Schema {
				if len(cols) >= maxMetaRows {
					return tables, cols, ErrMetaTruncated
				}
				cols = append(cols, MetaColumnRow{Database: d, Table: t.TableID, Ordinal: i + 1, Name: f.Name,
					DataType: bqTypeName(f), Nullable: !f.Required, Comment: f.Description})
			}
		}
	}
	return tables, cols, nil
}

// bqObjects:函数与存储过程(当前数据集的 routine)。没有默认数据集时给空清单。
func bqObjects(conn *model.Connection) (*DbObjects, error) {
	out := &DbObjects{Functions: []string{}, Procedures: []string{}}
	ctx, cancel := context.WithTimeout(context.Background(), objectQueryTimeout)
	defer cancel()
	c, cfg, err := bqClient(ctx, conn)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if cfg.Dataset == "" {
		return out, nil
	}
	it := c.Dataset(cfg.Dataset).Routines(ctx)
	for {
		r, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return out, nil // 列不出来(权限、模拟器不支持):给空清单,不让整页失败
		}
		md, err := r.Metadata(ctx)
		if err != nil {
			continue
		}
		if md.Type == "PROCEDURE" {
			out.Procedures = append(out.Procedures, r.RoutineID)
		} else {
			out.Functions = append(out.Functions, r.RoutineID)
		}
	}
	return out, nil
}

// bqObjectSource:表与视图的建表语句(由表的元数据拼出,不是服务器给的原文)。函数 / 存储过程给定义体。
func bqObjectSource(conn *model.Connection, scope, typ, name string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), objectQueryTimeout)
	defer cancel()
	c, cfg, err := bqClient(ctx, conn)
	if err != nil {
		return "", err
	}
	defer c.Close()
	ds, tb, err := bqTableRef(cfg, scope, name)
	if err != nil {
		return "", err
	}
	full := spQuoteIdent(ds) + "." + spQuoteIdent(tb)
	switch typ {
	case "function", "procedure":
		md, err := c.Dataset(ds).Routine(tb).Metadata(ctx)
		if err != nil {
			return "", err
		}
		return md.Body, nil
	case "table", "view":
	default:
		return "", apimsg.Errorf("不支持的对象类型 %q", typ)
	}
	md, err := c.Dataset(ds).Table(tb).Metadata(ctx)
	if err != nil {
		if bqNotFound(err) {
			return "", apimsg.Errorf("没有找到 %s", ds+"."+tb)
		}
		return "", err
	}
	if md.Type == bigquery.ViewTable {
		return "CREATE VIEW " + full + " AS\n" + md.ViewQuery + ";", nil
	}
	if md.Type == bigquery.MaterializedView && md.MaterializedView != nil {
		return "CREATE MATERIALIZED VIEW " + full + " AS\n" + md.MaterializedView.Query + ";", nil
	}
	var lines []string
	for _, f := range md.Schema {
		l := "  " + spQuoteIdent(f.Name) + " " + bqTypeName(f)
		if f.Required {
			l += " NOT NULL"
		}
		if f.Description != "" {
			l += " OPTIONS (description = " + spQuoteString(f.Description) + ")"
		}
		lines = append(lines, l)
	}
	ddl := "CREATE TABLE " + full + " (\n" + strings.Join(lines, ",\n") + "\n)"
	if tp := md.TimePartitioning; tp != nil {
		if tp.Field != "" {
			ddl += "\nPARTITION BY " + bqPartitionExpr(tp.Type, spQuoteIdent(tp.Field), md.Schema, tp.Field)
		} else {
			ddl += "\nPARTITION BY _PARTITIONDATE"
		}
	}
	if cl := md.Clustering; cl != nil && len(cl.Fields) > 0 {
		var fs []string
		for _, f := range cl.Fields {
			fs = append(fs, spQuoteIdent(f))
		}
		ddl += "\nCLUSTER BY " + strings.Join(fs, ", ")
	}
	if md.Description != "" {
		ddl += "\nOPTIONS (description = " + spQuoteString(md.Description) + ")"
	}
	return ddl + ";", nil
}

// bqPartitionExpr:按时间分区的列的分区表达式。
func bqPartitionExpr(t bigquery.TimePartitioningType, col string, schema bigquery.Schema, field string) string {
	isDate := false
	for _, f := range schema {
		if f.Name == field && f.Type == bigquery.DateFieldType {
			isDate = true
		}
	}
	switch t {
	case bigquery.HourPartitioningType:
		return "TIMESTAMP_TRUNC(" + col + ", HOUR)"
	case bigquery.MonthPartitioningType:
		if isDate {
			return "DATE_TRUNC(" + col + ", MONTH)"
		}
		return "TIMESTAMP_TRUNC(" + col + ", MONTH)"
	case bigquery.YearPartitioningType:
		if isDate {
			return "DATE_TRUNC(" + col + ", YEAR)"
		}
		return "TIMESTAMP_TRUNC(" + col + ", YEAR)"
	}
	if isDate {
		return col
	}
	return "DATE(" + col + ")"
}

// bqDefaultSchema:不带数据集的表落在默认数据集。
func bqDefaultSchema(conn *model.Connection) (string, error) {
	return strings.TrimSpace(conn.Database), nil
}

// ---------------------------------------------------------------- 语法预检

// bqSyntaxCheckable:dry-run 只检查、不执行,查询、DML、DDL、脚本都能预检;已经是 EXPLAIN 的不行。
func bqSyntaxCheckable(stmt string) bool {
	units := bqExecUnits(stmt)
	if len(units) != 1 {
		return false
	}
	if bqScript(units[0]) {
		return true
	}
	_, _, ok := bqExplain(bqNorm(units[0]))
	return !ok
}

func bqCheckSyntax(ctx context.Context, db *sql.DB, stmt string) error {
	if !bqSyntaxCheckable(stmt) {
		return ErrSyntaxCheckUnsupported
	}
	rows, err := db.QueryContext(ctx, bqExecUnits(stmt)[0], bqModeArg{mode: bqDry})
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
	}
	return rows.Err()
}

// ---------------------------------------------------------------- 取值与导出字面量

// bqCellString:显示用的文本;typeName 不是 BigQuery 的类型时 ok = false。
func bqCellString(v any, typeName string) (string, bool) {
	if !strings.HasPrefix(typeName, bqTypeTag) || v == nil {
		return "", false
	}
	switch x := v.(type) {
	case bqComposite:
		return x.text, true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return strconv.FormatFloat(x, 'g', -1, 64), true
		}
		return strconv.FormatFloat(x, 'f', -1, 64), true
	}
	return "", false
}

// bqCellKind:BigQuery 的类型名;不是时 ok = false。
func bqCellKind(typeName string) (CellKind, bool) {
	tn, ok := strings.CutPrefix(typeName, bqTypeTag)
	if !ok {
		return KindText, false
	}
	switch tn {
	case "INT64", "FLOAT64", "NUMERIC", "BIGNUMERIC":
		return KindNumber, true
	case "BOOL":
		return KindBool, true
	case "BYTES":
		return KindBinary, true
	case "STRING":
		return KindText, true
	}
	return KindRaw, true // 日期时间、JSON、GEOGRAPHY、ARRAY、STRUCT …:字面量要按类型写(Cell.Lit)
}

// bqCellLiteral:导出时这一格的字面量;列类型不是 BigQuery 的时为空。
func bqCellLiteral(v any, typeName string) string {
	tn, ok := strings.CutPrefix(typeName, bqTypeTag)
	if !ok || v == nil {
		return ""
	}
	if c, ok := v.(bqComposite); ok {
		return c.lit
	}
	return bqScalarLiteral(tn, v)
}

// bqLiteral:导出成 SQL 时一格值的字面量。与 Spanner 同是 GoogleSQL 的写法。
func bqLiteral(c Cell) string { return spLiteral(c) }
