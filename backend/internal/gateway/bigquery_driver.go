package gateway

// BigQuery 的 database/sql 适配层(#253,ADR 0040):官方客户端 cloud.google.com/go/bigquery 包成驱动
// aegis-bigquery,执行、浏览、导出、预检与别的引擎走同一条路。
//
//   - 一次 QueryContext / ExecContext 是一个查询作业。作业 ID 由网关先定好:ctx 结束时按 ID 取消作业
//     (客户端自己不会在 ctx 结束时取消服务器上的作业)。
//   - 成本护栏:每个作业都带计费上限(MaximumBytesBilled,超出时服务器拒绝、不计费);单条语句执行前先
//     dry-run 估算扫描量,超出上限直接拒绝,说出估算与上限。脚本 dry-run 估不准,只靠计费上限。
//   - dry-run 走 REST 接口(bigquery/v2):客户端库的统计里没有 referencedRoutines,只读守卫要用它。
//   - 取值按结果集的 schema 转换:整数、浮点、布尔、字节照原样;NUMERIC、日期时间、JSON、GEOGRAPHY 是文本;
//     ARRAY / STRUCT / RANGE / INTERVAL 显示成文本,导出时写成带类型的字面量。

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/civil"
	bqv2 "google.golang.org/api/bigquery/v2"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
)

const bqDriverName = "aegis-bigquery"

func init() { sql.Register(bqDriverName, bqDriver{}) }

// bqTypeTag:列类型名的前缀,取值、导出按它认出 BigQuery 的列。
const bqTypeTag = "BQ:"

// bqDefaultMaxGiB:连接没有填单次扫描上限时的默认值。
const bqDefaultMaxGiB = 100

// bqConfig 是网关自己的连接串(JSON):用户填的字段不拼进任何参数串。
type bqConfig struct {
	Project     string `json:"p"`
	Dataset     string `json:"d,omitempty"`
	Location    string `json:"l,omitempty"`
	MaxBytes    int64  `json:"m"`
	Credentials string `json:"c,omitempty"`
	Endpoint    string `json:"e,omitempty"` // 只给测试连模拟器用
}

func (c bqConfig) dsn() string {
	b, _ := json.Marshal(c)
	return string(b)
}

type bqDriver struct{}

func (d bqDriver) Open(dsn string) (driver.Conn, error) {
	c, err := d.OpenConnector(dsn)
	if err != nil {
		return nil, err
	}
	return c.Connect(context.Background())
}

func (bqDriver) OpenConnector(dsn string) (driver.Connector, error) {
	var cfg bqConfig
	if err := json.Unmarshal([]byte(dsn), &cfg); err != nil || cfg.Project == "" {
		return nil, apimsg.Errorf("BigQuery 连接参数不完整")
	}
	if cfg.Endpoint == "" {
		if err := CheckGoogleServiceAccount(cfg.Credentials); err != nil {
			return nil, err
		}
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = bqDefaultMaxGiB << 30
	}
	return &bqConnector{cfg: cfg}, nil
}

type bqConnector struct{ cfg bqConfig }

func (c *bqConnector) Driver() driver.Driver { return bqDriver{} }

func (c *bqConnector) Connect(ctx context.Context) (driver.Conn, error) {
	client, svc, err := bqClients(ctx, c.cfg)
	if err != nil {
		return nil, err
	}
	return &bqConn{cfg: c.cfg, client: client, svc: svc}, nil
}

// bqOptions:客户端的连接选项。模拟器:明文、不认证;否则只用服务账号密钥。
func bqOptions(cfg bqConfig, rest bool) []option.ClientOption {
	if cfg.Endpoint != "" {
		ep := cfg.Endpoint
		if rest {
			ep = strings.TrimSuffix(ep, "/") + "/bigquery/v2/"
		}
		return []option.ClientOption{option.WithEndpoint(ep), option.WithoutAuthentication()}
	}
	return []option.ClientOption{option.WithAuthCredentialsJSON(option.ServiceAccount, []byte(cfg.Credentials))}
}

func bqClients(ctx context.Context, cfg bqConfig) (*bigquery.Client, *bqv2.Service, error) {
	client, err := bigquery.NewClient(ctx, cfg.Project, bqOptions(cfg, false)...)
	if err != nil {
		return nil, nil, err
	}
	svc, err := bqv2.NewService(ctx, bqOptions(cfg, true)...)
	if err != nil {
		client.Close()
		return nil, nil, err
	}
	return client, svc, nil
}

// bqConn:一条"连接"只是一对客户端;BigQuery 没有会话(网关不建 session),作业之间什么都不留。
type bqConn struct {
	cfg    bqConfig
	client *bigquery.Client
	svc    *bqv2.Service
	mode   bqMode
}

// bqMode:这一次查询要做的事(经查询参数传进来,见 CheckNamedValue)。
type bqMode int

const (
	bqExec     bqMode = iota
	bqDry             // 只 dry-run:结果集是估算(EXPLAIN、语法预检)
	bqAnalyze         // 执行,结果集是执行计划(EXPLAIN ANALYZE)
	bqReadOnly        // 执行前确认服务器把它认作 SELECT、不引用远程函数(只读守卫)
)

// bqModeArg 作为查询参数传给驱动,选 bqMode。
type bqModeArg struct{ mode bqMode }

var (
	errBQNoArgs   = apimsg.Errorf("bigquery: 不支持查询参数")
	errBQNoTx     = apimsg.Errorf("BigQuery 不支持经驱动开事务:把 BEGIN … COMMIT 写在同一段脚本里")
	errBQNoPrep   = apimsg.Errorf("bigquery: 不支持预备语句")
	errBQReadOnly = apimsg.Errorf("bigquery: 只读执行只能是查询")
)

func (c *bqConn) Prepare(string) (driver.Stmt, error) { return nil, errBQNoPrep }
func (c *bqConn) Begin() (driver.Tx, error)           { return nil, errBQNoTx }
func (c *bqConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return nil, errBQNoTx
}

func (c *bqConn) Close() error { return c.client.Close() }

// Ping:dry-run 一条 SELECT 1(不计费),确认凭据与项目。
func (c *bqConn) Ping(ctx context.Context) error {
	_, err := c.dryRun(ctx, "SELECT 1")
	return err
}

func (c *bqConn) CheckNamedValue(v *driver.NamedValue) error {
	if m, ok := v.Value.(bqModeArg); ok {
		c.mode = m.mode
		return driver.ErrRemoveArgument
	}
	return errBQNoArgs
}

func (c *bqConn) takeMode() bqMode {
	m := c.mode
	c.mode = bqExec
	return m
}

// newJobID:作业 ID 由网关定,ctx 结束时能按 ID 取消。
func newJobID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "_aegis_" + hex.EncodeToString(b[:])
}

// dryRun:只估算、不执行(不计费)。返回 REST 接口的统计(带 referencedRoutines)。
func (c *bqConn) dryRun(ctx context.Context, query string) (*bqv2.JobStatistics, error) {
	cfg := &bqv2.JobConfigurationQuery{Query: query, UseLegacySql: new(bool), ForceSendFields: []string{"UseLegacySql"}}
	if c.cfg.Dataset != "" {
		cfg.DefaultDataset = &bqv2.DatasetReference{ProjectId: c.cfg.Project, DatasetId: c.cfg.Dataset}
	}
	job, err := c.svc.Jobs.Insert(c.cfg.Project, &bqv2.Job{
		JobReference:  &bqv2.JobReference{ProjectId: c.cfg.Project, JobId: newJobID(), Location: c.cfg.Location},
		Configuration: &bqv2.JobConfiguration{DryRun: true, Query: cfg},
	}).Context(ctx).Do()
	if err != nil {
		return nil, err
	}
	if job.Status != nil && job.Status.ErrorResult != nil {
		return nil, errors.New(job.Status.ErrorResult.Message)
	}
	if job.Statistics == nil {
		return &bqv2.JobStatistics{}, nil
	}
	return job.Statistics, nil
}

// bqStatementType:dry-run 统计里服务器认定的语句类型。
func bqStatementType(st *bqv2.JobStatistics) string {
	if st != nil && st.Query != nil {
		return st.Query.StatementType
	}
	return ""
}

// bqGiB:字节数写成 GiB(保留两位)。
func bqGiB(n int64) string {
	return strconv.FormatFloat(float64(n)/(1<<30), 'f', 2, 64) + " GiB"
}

// ErrBQOverBudget:估算的扫描量超出这个连接的单次上限。
func errBQOverBudget(est, limit int64) error {
	return apimsg.Errorf("预计扫描 %s,超出这个连接的单次上限 %s(连接参数 maxBilledGiB)", bqGiB(est), bqGiB(limit))
}

// guard:执行前的检查。单条语句 dry-run 估算扫描量(成本护栏);只读模式还要服务器认定是 SELECT、不引用远程函数。
func (c *bqConn) guard(ctx context.Context, query string, mode bqMode) error {
	script := bqScript(query)
	if mode == bqReadOnly && script {
		return &ErrReadOnlyRefused{Ref: model.NewRuleRef(model.BizNotSelect, "verb", "SCRIPT")}
	}
	if script {
		return nil // 脚本:估不准,靠作业的计费上限
	}
	st, err := c.dryRun(ctx, query)
	if err != nil {
		return err
	}
	if st.TotalBytesProcessed > c.cfg.MaxBytes {
		return errBQOverBudget(st.TotalBytesProcessed, c.cfg.MaxBytes)
	}
	if mode != bqReadOnly {
		return nil
	}
	if t := bqStatementType(st); t != "SELECT" {
		return &ErrReadOnlyRefused{Ref: model.NewRuleRef(model.BizNotSelect, "verb", t)}
	}
	if st.Query != nil {
		for _, r := range st.Query.ReferencedRoutines {
			if err := c.checkRoutine(ctx, r); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkRoutine:只读执行里引用的函数只能是 SQL / JavaScript 写的(远程函数会调用库外的服务)。
func (c *bqConn) checkRoutine(ctx context.Context, r *bqv2.RoutineReference) error {
	if r == nil {
		return nil
	}
	name := r.ProjectId + "." + r.DatasetId + "." + r.RoutineId
	md, err := c.client.DatasetInProject(r.ProjectId, r.DatasetId).Routine(r.RoutineId).Metadata(ctx)
	if err != nil {
		return err
	}
	if md.RemoteFunctionOptions != nil || (md.Language != "SQL" && md.Language != "JAVASCRIPT" && md.Language != "") {
		return &ErrReadOnlyRefused{Ref: model.NewRuleRef(model.BizFunc, "name", name)}
	}
	return nil
}

// start:提交一个查询作业。ctx 结束时按作业 ID 取消(stop 在作业完成之后调用)。
func (c *bqConn) start(ctx context.Context, query string) (*bigquery.Job, func(), error) {
	q := c.client.Query(query)
	if c.cfg.Dataset != "" {
		q.DefaultProjectID, q.DefaultDatasetID = c.cfg.Project, c.cfg.Dataset
	}
	q.Location = c.cfg.Location
	q.MaxBytesBilled = c.cfg.MaxBytes
	q.JobID = newJobID()
	id := q.JobID
	stop := context.AfterFunc(ctx, func() { c.cancelJob(id) })
	job, err := q.Run(ctx)
	if err != nil {
		stop()
		return nil, func() {}, err
	}
	return job, func() { stop() }, nil
}

// cancelJob:请服务器取消作业(取消是异步的;作业已经结束时服务器忽略)。
func (c *bqConn) cancelJob(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	call := c.svc.Jobs.Cancel(c.cfg.Project, id).Context(ctx)
	if c.cfg.Location != "" {
		call = call.Location(c.cfg.Location)
	}
	_, _ = call.Do()
}

func (c *bqConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.takeMode() != bqExec {
		return nil, errBQReadOnly
	}
	if err := c.guard(ctx, query, bqExec); err != nil {
		return nil, err
	}
	job, stop, err := c.start(ctx, query)
	if err != nil {
		return nil, err
	}
	defer stop()
	st, err := job.Wait(ctx)
	if err != nil {
		return nil, err
	}
	if err := st.Err(); err != nil {
		return nil, err
	}
	if qs, ok := st.Statistics.Details.(*bigquery.QueryStatistics); ok && bqIsDMLType(qs.StatementType) {
		return bqResult{n: qs.NumDMLAffectedRows, known: true}, nil
	}
	return bqResult{}, nil
}

func bqIsDMLType(t string) bool {
	switch t {
	case "INSERT", "UPDATE", "DELETE", "MERGE":
		return true
	}
	return false
}

type bqResult struct {
	n     int64
	known bool
}

func (r bqResult) LastInsertId() (int64, error) { return 0, apimsg.Errorf("bigquery: 没有自增 ID") }
func (r bqResult) RowsAffected() (int64, error) {
	if !r.known {
		return 0, apimsg.Errorf("bigquery: 这个作业不报影响行数")
	}
	return r.n, nil
}

func (c *bqConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	mode := c.takeMode()
	if mode == bqDry {
		st, err := c.dryRun(ctx, query)
		if err != nil {
			return nil, err
		}
		return bqDryRows(st, c.cfg.MaxBytes), nil
	}
	if err := c.guard(ctx, query, mode); err != nil {
		return nil, err
	}
	job, stop, err := c.start(ctx, query)
	if err != nil {
		return nil, err
	}
	if mode == bqAnalyze {
		defer stop()
		st, err := job.Wait(ctx)
		if err != nil {
			return nil, err
		}
		if err := st.Err(); err != nil {
			return nil, err
		}
		qs, _ := st.Statistics.Details.(*bigquery.QueryStatistics)
		return bqPlanRows(qs), nil
	}
	it, err := job.Read(ctx)
	if err != nil {
		stop()
		return nil, err
	}
	r := &bqRows{it: it, stop: stop}
	if err := r.prime(); err != nil {
		stop()
		return nil, err
	}
	return r, nil
}

// ---------------------------------------------------------------- 结果集

// bqRows:先取第一行(取了才有 schema),再按 schema 交出列与取值。
type bqRows struct {
	it      *bigquery.RowIterator
	stop    func()
	schema  bigquery.Schema
	first   []bigquery.Value
	pending bool
	done    bool
}

func (r *bqRows) prime() error {
	var row []bigquery.Value
	err := r.it.Next(&row)
	r.schema = r.it.Schema
	switch {
	case err == iterator.Done:
		r.done = true
	case err != nil:
		return err
	default:
		r.first, r.pending = row, true
	}
	return nil
}

func (r *bqRows) Columns() []string {
	out := make([]string, len(r.schema))
	for i, f := range r.schema {
		out[i] = f.Name
	}
	return out
}

func (r *bqRows) Close() error {
	r.stop()
	return nil
}

func (r *bqRows) ColumnTypeDatabaseTypeName(i int) string {
	if i < 0 || i >= len(r.schema) {
		return ""
	}
	return bqTypeTag + bqTypeName(r.schema[i])
}

func (r *bqRows) Next(dest []driver.Value) error {
	var row []bigquery.Value
	switch {
	case r.pending:
		row, r.pending = r.first, false
	case r.done:
		return io.EOF
	default:
		if err := r.it.Next(&row); err != nil {
			if err == iterator.Done {
				r.done = true
				return io.EOF
			}
			return err
		}
	}
	for i := range dest {
		if i < len(row) && i < len(r.schema) {
			dest[i] = bqValue(r.schema[i], row[i])
		} else {
			dest[i] = nil
		}
	}
	return nil
}

// bqValueRows:网关自己产出的结果集(dry-run 的估算、执行计划)。
type bqValueRows = spValueRows

// bqDryRows:dry-run 的结论,一项一行。
func bqDryRows(st *bqv2.JobStatistics, limit int64) driver.Rows {
	var rows [][]driver.Value
	add := func(k, v string) { rows = append(rows, []driver.Value{k, v}) }
	add("statement_type", bqStatementType(st))
	add("estimated_bytes", strconv.FormatInt(st.TotalBytesProcessed, 10)+" ("+bqGiB(st.TotalBytesProcessed)+")")
	add("bytes_limit", strconv.FormatInt(limit, 10)+" ("+bqGiB(limit)+")")
	if st.Query != nil {
		if a := st.Query.TotalBytesProcessedAccuracy; a != "" {
			add("estimate_accuracy", a)
		}
		for _, t := range st.Query.ReferencedTables {
			add("referenced_table", t.ProjectId+"."+t.DatasetId+"."+t.TableId)
		}
		for _, r := range st.Query.ReferencedRoutines {
			add("referenced_routine", r.ProjectId+"."+r.DatasetId+"."+r.RoutineId)
		}
	}
	return &bqValueRows{cols: []string{"item", "value"}, rows: rows}
}

// bqPlanRows:执行计划按阶段列出:编号、阶段名与状态、读写行数与耗时、步骤。
func bqPlanRows(qs *bigquery.QueryStatistics) driver.Rows {
	var rows [][]driver.Value
	if qs != nil {
		for _, s := range qs.QueryPlan {
			if s == nil {
				continue
			}
			detail := fmt.Sprintf("records_read=%d, records_written=%d, read_avg=%s, compute_avg=%s, shuffle_bytes=%d",
				s.RecordsRead, s.RecordsWritten, s.ReadAvg, s.ComputeAvg, s.ShuffleOutputBytes)
			var steps []string
			for _, st := range s.Steps {
				if st != nil {
					steps = append(steps, st.Kind+": "+strings.Join(st.Substeps, "; "))
				}
			}
			rows = append(rows, []driver.Value{s.ID, s.Name + " (" + s.Status + ")", detail, strings.Join(steps, " | ")})
		}
	}
	return &bqValueRows{cols: []string{"id", "stage", "detail", "steps"}, rows: rows}
}

// ---------------------------------------------------------------- 类型与取值

// bqTypeName:GoogleSQL 的类型名(INT64、STRUCT<a INT64>、ARRAY<STRING> …)。
func bqTypeName(f *bigquery.FieldSchema) string {
	t := bqScalarTypeName(f)
	if f.Repeated {
		return "ARRAY<" + t + ">"
	}
	return t
}

func bqScalarTypeName(f *bigquery.FieldSchema) string {
	switch f.Type {
	case bigquery.IntegerFieldType:
		return "INT64"
	case bigquery.FloatFieldType:
		return "FLOAT64"
	case bigquery.BooleanFieldType:
		return "BOOL"
	case bigquery.RecordFieldType:
		parts := make([]string, len(f.Schema))
		for i, s := range f.Schema {
			parts[i] = spQuoteIdent(s.Name) + " " + bqTypeName(s)
		}
		return "STRUCT<" + strings.Join(parts, ", ") + ">"
	case bigquery.RangeFieldType:
		if f.RangeElementType != nil {
			return "RANGE<" + string(f.RangeElementType.Type) + ">"
		}
		return "RANGE"
	}
	return string(f.Type)
}

// bqComposite:ARRAY / STRUCT / RANGE / INTERVAL 的一格:显示的文本与导出的字面量。
type bqComposite struct{ text, lit string }

func (c bqComposite) String() string { return c.text }

// bqValue:一格的取值。标量给 Go 的基本类型;复合类型给 bqComposite。
func bqValue(f *bigquery.FieldSchema, v bigquery.Value) any {
	if v == nil {
		return nil
	}
	if f.Repeated || f.Type == bigquery.RecordFieldType || f.Type == bigquery.RangeFieldType || f.Type == bigquery.IntervalFieldType {
		return bqComposite{text: bqText(f, v, true), lit: bqLiteralOf(f, v, true)}
	}
	return bqScalar(f, v)
}

// bqScalar:标量的取值(时间、NUMERIC 写成文本)。
func bqScalar(f *bigquery.FieldSchema, v bigquery.Value) any {
	switch x := v.(type) {
	case nil:
		return nil
	case int64, float64, bool, string, []byte:
		return x
	case *big.Rat:
		if f.Type == bigquery.BigNumericFieldType {
			return bqTrimDecimal(bigquery.BigNumericString(x))
		}
		return bqTrimDecimal(bigquery.NumericString(x))
	case time.Time:
		return x.UTC().Format("2006-01-02 15:04:05.999999") + " UTC"
	case civil.Date:
		return x.String()
	case civil.Time:
		return x.String()
	case civil.DateTime:
		return x.Date.String() + " " + x.Time.String()
	case *bigquery.IntervalValue:
		return x.String()
	}
	return fmt.Sprint(v)
}

// bqTrimDecimal:去掉小数末尾的 0(1.500000000 → 1.5)。
func bqTrimDecimal(s string) string {
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}

// bqText:显示用的文本。复合类型写成 JSON 的样子(top 为 true 时字符串不加引号)。
func bqText(f *bigquery.FieldSchema, v bigquery.Value, top bool) string {
	if v == nil {
		if top {
			return ""
		}
		return "null"
	}
	if f.Repeated {
		elem := *f
		elem.Repeated = false
		xs, _ := v.([]bigquery.Value)
		parts := make([]string, len(xs))
		for i, x := range xs {
			parts[i] = bqText(&elem, x, false)
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	switch f.Type {
	case bigquery.RecordFieldType:
		xs, _ := v.([]bigquery.Value)
		parts := make([]string, 0, len(f.Schema))
		for i, s := range f.Schema {
			var x bigquery.Value
			if i < len(xs) {
				x = xs[i]
			}
			k, _ := json.Marshal(s.Name)
			parts = append(parts, string(k)+":"+bqText(s, x, false))
		}
		return "{" + strings.Join(parts, ",") + "}"
	case bigquery.RangeFieldType:
		rv, _ := v.(*bigquery.RangeValue)
		if rv == nil {
			return fmt.Sprint(v)
		}
		el := bqRangeElem(f)
		s, e := "UNBOUNDED", "UNBOUNDED"
		if rv.Start != nil {
			s = fmt.Sprint(bqScalar(el, rv.Start))
		}
		if rv.End != nil {
			e = fmt.Sprint(bqScalar(el, rv.End))
		}
		t := "[" + s + ", " + e + ")"
		if top {
			return t
		}
		b, _ := json.Marshal(t)
		return string(b)
	}
	x := bqScalar(f, v)
	switch y := x.(type) {
	case int64:
		return strconv.FormatInt(y, 10)
	case float64:
		if math.IsNaN(y) || math.IsInf(y, 0) {
			b, _ := json.Marshal(strconv.FormatFloat(y, 'g', -1, 64))
			return string(b)
		}
		return strconv.FormatFloat(y, 'g', -1, 64)
	case bool:
		return strconv.FormatBool(y)
	case []byte:
		b, _ := json.Marshal(y) // base64,与 BigQuery 自己导出 JSON 时一样
		return string(b)
	case string:
		if top {
			return y
		}
		b, _ := json.Marshal(y)
		return string(b)
	}
	return fmt.Sprint(x)
}

func bqRangeElem(f *bigquery.FieldSchema) *bigquery.FieldSchema {
	t := bigquery.DateFieldType
	if f.RangeElementType != nil {
		t = f.RangeElementType.Type
	}
	return &bigquery.FieldSchema{Type: t}
}

// bqLiteralOf:导出用的字面量(带类型,导回同类型的列)。
func bqLiteralOf(f *bigquery.FieldSchema, v bigquery.Value, top bool) string {
	if v == nil {
		if top {
			return "NULL"
		}
		return "CAST(NULL AS " + bqTypeName(f) + ")"
	}
	if f.Repeated {
		elem := *f
		elem.Repeated = false
		xs, _ := v.([]bigquery.Value)
		parts := make([]string, len(xs))
		for i, x := range xs {
			parts[i] = bqLiteralOf(&elem, x, false)
		}
		return "ARRAY<" + bqScalarTypeName(&elem) + ">[" + strings.Join(parts, ", ") + "]"
	}
	switch f.Type {
	case bigquery.RecordFieldType:
		xs, _ := v.([]bigquery.Value)
		parts := make([]string, len(f.Schema))
		for i, s := range f.Schema {
			var x bigquery.Value
			if i < len(xs) {
				x = xs[i]
			}
			parts[i] = bqLiteralOf(s, x, false)
		}
		return bqScalarTypeName(f) + "(" + strings.Join(parts, ", ") + ")"
	case bigquery.RangeFieldType:
		return bqScalarTypeName(f) + " " + spQuoteString(bqText(f, v, true))
	}
	return bqScalarLiteral(bqScalarTypeName(f), bqScalar(f, v))
}

// bqScalarLiteral:标量的字面量。
func bqScalarLiteral(typeName string, x any) string {
	switch v := x.(type) {
	case nil:
		return "NULL"
	case bool:
		if v {
			return "TRUE"
		}
		return "FALSE"
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return "CAST('" + strconv.FormatFloat(v, 'g', -1, 64) + "' AS FLOAT64)"
		}
		return strconv.FormatFloat(v, 'g', -1, 64)
	case []byte:
		return spQuoteBytes(v)
	case string:
		switch typeName {
		case "STRING":
			return spQuoteString(v)
		case "NUMERIC", "BIGNUMERIC", "DATE", "DATETIME", "TIME", "TIMESTAMP", "JSON":
			return typeName + " " + spQuoteString(v)
		case "GEOGRAPHY":
			return "ST_GEOGFROMTEXT(" + spQuoteString(v) + ")"
		}
		return "CAST(" + spQuoteString(v) + " AS " + typeName + ")"
	}
	return "NULL"
}
