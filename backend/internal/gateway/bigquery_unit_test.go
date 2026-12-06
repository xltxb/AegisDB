package gateway

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/civil"

	"aegisdb/internal/model"
)

// bqFake:假的 BigQuery REST 服务。dry-run 按语句文本给统计;取函数的元数据按名字给。别的请求一律算"执行了"。
type bqFake struct {
	stats    map[string]map[string]any // 语句 → statistics.query
	routines map[string]map[string]any // 函数 ID → routine
	dry, ran atomic.Int32
}

func (f *bqFake) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
			var job struct {
				JobReference  map[string]any `json:"jobReference"`
				Configuration struct {
					DryRun bool `json:"dryRun"`
					Query  struct {
						Query string `json:"query"`
					} `json:"query"`
				} `json:"configuration"`
			}
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &job)
			if !job.Configuration.DryRun {
				f.ran.Add(1)
				http.Error(w, `{"error":{"code":500,"message":"not in this fake"}}`, 500)
				return
			}
			f.dry.Add(1)
			q := f.stats[job.Configuration.Query.Query]
			if q == nil {
				q = map[string]any{"statementType": "SELECT", "totalBytesProcessed": "0"}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jobReference": job.JobReference, "status": map[string]any{"state": "DONE"},
				"statistics": map[string]any{"totalBytesProcessed": q["totalBytesProcessed"], "query": q},
			})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/routines/"):
			id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			rt, ok := f.routines[id]
			if !ok {
				http.Error(w, `{"error":{"code":404,"message":"Not found"}}`, 404)
				return
			}
			_ = json.NewEncoder(w).Encode(rt)
		default:
			f.ran.Add(1)
			t.Logf("假服务器没处理:%s %s", r.Method, r.URL.Path)
			http.Error(w, `{"error":{"code":500,"message":"not in this fake"}}`, 500)
		}
	})
}

func bqFakeConn(t *testing.T, f *bqFake) *bqConn {
	t.Helper()
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	cfg := bqConfig{Project: "proj-test", Dataset: "d", Endpoint: srv.URL, MaxBytes: 10 << 30}
	client, svc, err := bqClients(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := &bqConn{cfg: cfg, client: client, svc: svc}
	t.Cleanup(func() { c.Close() })
	return c
}

func routineRef(id string) map[string]any {
	return map[string]any{"projectId": "proj-test", "datasetId": "d", "routineId": id}
}

// 成本护栏与只读守卫:都看 dry-run 的结论(服务器认定的语句类型、估算的扫描量、引用的函数)。
func TestBigQuery_DryRunGuard(t *testing.T) {
	f := &bqFake{
		stats: map[string]map[string]any{
			"SELECT * FROM big":          {"statementType": "SELECT", "totalBytesProcessed": "21474836480"}, // 20 GiB
			"SELECT * FROM small":        {"statementType": "SELECT", "totalBytesProcessed": "1024"},
			"UPDATE t SET a = 1 WHERE b": {"statementType": "UPDATE", "totalBytesProcessed": "0"},
			"SELECT d.f_remote(1)":       {"statementType": "SELECT", "referencedRoutines": []any{routineRef("f_remote")}},
			"SELECT d.f_sql(1)":          {"statementType": "SELECT", "referencedRoutines": []any{routineRef("f_sql")}},
			"SELECT d.f_js(1)":           {"statementType": "SELECT", "referencedRoutines": []any{routineRef("f_js")}},
			"SELECT d.f_py(1)":           {"statementType": "SELECT", "referencedRoutines": []any{routineRef("f_py")}},
		},
		routines: map[string]map[string]any{
			"f_remote": {"routineReference": routineRef("f_remote"), "routineType": "SCALAR_FUNCTION",
				"remoteFunctionOptions": map[string]any{"endpoint": "https://example.com/fn", "connection": "c"}},
			"f_sql": {"routineReference": routineRef("f_sql"), "routineType": "SCALAR_FUNCTION", "language": "SQL"},
			"f_js":  {"routineReference": routineRef("f_js"), "routineType": "SCALAR_FUNCTION", "language": "JAVASCRIPT"},
			"f_py":  {"routineReference": routineRef("f_py"), "routineType": "SCALAR_FUNCTION", "language": "PYTHON"},
		},
	}
	c := bqFakeConn(t, f)
	ctx := context.Background()

	// 成本护栏:估算超出上限就不执行,说出估算与上限
	err := c.guard(ctx, "SELECT * FROM big", bqExec)
	if err == nil || !strings.Contains(err.Error(), "20.00 GiB") || !strings.Contains(err.Error(), "10.00 GiB") {
		t.Fatalf("超出上限应拒绝并说出估算与上限: %v", err)
	}
	if err := c.guard(ctx, "SELECT * FROM small", bqExec); err != nil {
		t.Fatalf("上限之内照常: %v", err)
	}
	// 脚本估不准:不 dry-run,靠作业的计费上限
	before := f.dry.Load()
	if err := c.guard(ctx, "DECLARE x INT64; SELECT x", bqExec); err != nil || f.dry.Load() != before {
		t.Fatalf("脚本不该 dry-run: %v", err)
	}

	// 只读守卫:服务器认定的语句类型
	refused := func(q, arg, want string) {
		t.Helper()
		var ro *ErrReadOnlyRefused
		err := c.guard(ctx, q, bqReadOnly)
		if !errors.As(err, &ro) || ro.Ref.Args[arg] != want {
			t.Errorf("%s 应被拒绝(%s=%s): %v", q, arg, want, err)
		}
	}
	refused("UPDATE t SET a = 1 WHERE b", "verb", "UPDATE")
	refused("DECLARE x INT64; SELECT x", "verb", "SCRIPT")
	refused("SELECT d.f_remote(1)", "name", "proj-test.d.f_remote")
	refused("SELECT d.f_py(1)", "name", "proj-test.d.f_py")
	if err := c.guard(ctx, "SELECT * FROM big", bqReadOnly); err == nil { // 只读也受成本护栏约束
		t.Error("只读执行也不能超出上限")
	}
	for _, q := range []string{"SELECT * FROM small", "SELECT d.f_sql(1)", "SELECT d.f_js(1)"} {
		if err := c.guard(ctx, q, bqReadOnly); err != nil {
			t.Errorf("%s 只读执行应放行: %v", q, err)
		}
	}
	if f.ran.Load() != 0 {
		t.Fatalf("守卫不该执行任何作业:%d", f.ran.Load())
	}

	// dry-run 的结论(EXPLAIN、语法预检):估算、上限、引用的表与函数
	st, err := c.dryRun(ctx, "SELECT d.f_sql(1)")
	if err != nil {
		t.Fatal(err)
	}
	rows := bqDryRows(st, c.cfg.MaxBytes).(*spValueRows)
	got := map[string]string{}
	for _, r := range rows.rows {
		got[r[0].(string)] = r[1].(string)
	}
	if got["statement_type"] != "SELECT" || got["referenced_routine"] != "proj-test.d.f_sql" || !strings.Contains(got["bytes_limit"], "10.00 GiB") {
		t.Fatalf("dry-run 的结论: %v", got)
	}

	// 只读执行经驱动:超出上限、写都不执行
	db := bqTestDB(t, c)
	if _, err := db.QueryContext(ctx, "UPDATE t SET a = 1 WHERE b", bqModeArg{mode: bqReadOnly}); err == nil {
		t.Fatal("只读执行的 UPDATE 应拒绝")
	}
	if _, err := db.ExecContext(ctx, "SELECT * FROM big"); err == nil || !strings.Contains(err.Error(), "maxBilledGiB") {
		t.Fatalf("超出上限应拒绝: %v", err)
	}
	if f.ran.Load() != 0 {
		t.Fatalf("不该执行任何作业:%d", f.ran.Load())
	}
}

// 连接参数:不合规的 project / 数据集 / 区域 / 上限不进连接串;凭据只认服务账号。
func TestBigQuery_Config(t *testing.T) {
	ok := map[string]string{"project": "proj-test"}
	for _, c := range []struct {
		opts map[string]string
		db   string
		ok   bool
	}{
		{ok, "", true},
		{ok, "sales_2024", true},
		{map[string]string{"project": "proj-test", "location": "asia-northeast1", "maxBilledGiB": "500"}, "d", true},
		{map[string]string{"project": "proj-test", "location": "US"}, "", true},
		{map[string]string{"project": "Bad/Project"}, "", false},
		{ok, "sales.x", false},
		{ok, "sales;drop", false},
		{map[string]string{"project": "proj-test", "location": "us east"}, "", false},
		{map[string]string{"project": "proj-test", "maxBilledGiB": "0"}, "", false},
		{map[string]string{"project": "proj-test", "maxBilledGiB": "1.5"}, "", false},
		{map[string]string{"project": "proj-test", "maxBilledGiB": "-1"}, "", false},
	} {
		bqTestEndpoint = "http://127.0.0.1:1"
		cfg, got := bqConfigOf(&model.Connection{Engine: "BigQuery", Database: c.db, EngineOptions: c.opts})
		bqTestEndpoint = ""
		if got != c.ok {
			t.Errorf("%v %q: %v,应为 %v", c.opts, c.db, got, c.ok)
		}
		if got && c.opts["maxBilledGiB"] == "500" && cfg.MaxBytes != 500<<30 {
			t.Errorf("上限: %d", cfg.MaxBytes)
		}
		if got && c.opts["maxBilledGiB"] == "" && cfg.MaxBytes != bqDefaultMaxGiB<<30 {
			t.Errorf("默认上限: %d", cfg.MaxBytes)
		}
	}
	// 没有测试端点时凭据必须是服务账号密钥
	if _, ok := bqConfigOf(&model.Connection{Engine: "BigQuery", EngineOptions: ok, EngineSecret: ""}); ok {
		t.Error("没有凭据不该连")
	}
	if _, err := (bqDriver{}).OpenConnector(`{"p":"proj-test","c":"{\"type\":\"external_account\"}"}`); err == nil {
		t.Error("驱动也只认服务账号密钥")
	}
	// 一次多条(没有脚本语句)不交给驱动
	if _, err := bqSingle("SELECT 1; SELECT 2"); err == nil {
		t.Error("多条应拒绝")
	}
	if q, err := bqSingle("DECLARE x INT64; SELECT x;"); err != nil || q != "DECLARE x INT64; SELECT x;" {
		t.Errorf("脚本整段: %q %v", q, err)
	}
}

// 取值:标量、NUMERIC、时间;ARRAY / STRUCT / RANGE 的文本与带类型的字面量。
func TestBigQuery_ValuesAndLiterals(t *testing.T) {
	st := &bigquery.FieldSchema{Name: "st", Type: bigquery.RecordFieldType, Schema: bigquery.Schema{
		{Name: "a", Type: bigquery.IntegerFieldType},
		{Name: "s", Type: bigquery.StringFieldType},
		{Name: "xs", Type: bigquery.FloatFieldType, Repeated: true},
	}}
	if got := bqTypeName(st); got != "STRUCT<`a` INT64, `s` STRING, `xs` ARRAY<FLOAT64>>" {
		t.Fatalf("类型名: %s", got)
	}
	v := bqValue(st, []bigquery.Value{int64(1), "it's", []bigquery.Value{1.5, math.NaN()}}).(bqComposite)
	if v.text != `{"a":1,"s":"it's","xs":[1.5,"NaN"]}` {
		t.Errorf("结构的文本: %s", v.text)
	}
	if v.lit != `STRUCT<`+"`a`"+` INT64, `+"`s`"+` STRING, `+"`xs`"+` ARRAY<FLOAT64>>(1, 'it\'s', ARRAY<FLOAT64>[1.5, CAST('NaN' AS FLOAT64)])` {
		t.Errorf("结构的字面量: %s", v.lit)
	}
	arr := &bigquery.FieldSchema{Type: bigquery.StringFieldType, Repeated: true}
	if a := bqValue(arr, []bigquery.Value{"x", "y\n"}).(bqComposite); a.text != `["x","y\n"]` || a.lit != `ARRAY<STRING>['x', 'y\n']` {
		t.Errorf("数组: %+v", a)
	}
	if a := bqValue(arr, []bigquery.Value{}).(bqComposite); a.text != "[]" || a.lit != "ARRAY<STRING>[]" {
		t.Errorf("空数组: %+v", a)
	}
	rg := &bigquery.FieldSchema{Type: bigquery.RangeFieldType, RangeElementType: &bigquery.RangeElementType{Type: bigquery.DateFieldType}}
	r := bqValue(rg, &bigquery.RangeValue{Start: civil.Date{Year: 2026, Month: 1, Day: 2}}).(bqComposite)
	if r.text != "[2026-01-02, UNBOUNDED)" || r.lit != "RANGE<DATE> '[2026-01-02, UNBOUNDED)'" {
		t.Errorf("RANGE: %+v", r)
	}
	num := &bigquery.FieldSchema{Type: bigquery.NumericFieldType}
	if x := bqValue(num, big.NewRat(21, 2)); x != "10.5" || bqScalarLiteral("NUMERIC", x) != "NUMERIC '10.5'" {
		t.Errorf("NUMERIC: %v", x)
	}
	ts := &bigquery.FieldSchema{Type: bigquery.TimestampFieldType}
	tv := bqValue(ts, time.Date(2026, 12, 1, 8, 0, 0, 123000000, time.UTC))
	if tv != "2026-12-01 08:00:00.123 UTC" || bqScalarLiteral("TIMESTAMP", tv) != "TIMESTAMP '2026-12-01 08:00:00.123 UTC'" {
		t.Errorf("TIMESTAMP: %v", tv)
	}
	dt := &bigquery.FieldSchema{Type: bigquery.DateTimeFieldType}
	if x := bqValue(dt, civil.DateTime{Date: civil.Date{Year: 2026, Month: 1, Day: 2}, Time: civil.Time{Hour: 3, Minute: 4, Second: 5}}); x != "2026-01-02 03:04:05" {
		t.Errorf("DATETIME: %v", x)
	}
	for _, c := range []struct {
		typ  string
		v    any
		want string
	}{
		{"FLOAT64", math.Inf(-1), "CAST('-Inf' AS FLOAT64)"},
		{"BYTES", []byte{0, 0xff, '\''}, `b'\x00\xff\''`},
		{"GEOGRAPHY", "POINT(1 2)", "ST_GEOGFROMTEXT('POINT(1 2)')"},
		{"JSON", `{"a":1}`, `JSON '{"a":1}'`},
		{"INTERVAL", "1-2 3 4:5:6", "CAST('1-2 3 4:5:6' AS INTERVAL)"},
		{"BOOL", true, "TRUE"},
	} {
		if got := bqScalarLiteral(c.typ, c.v); got != c.want {
			t.Errorf("%s 的字面量 %s,应为 %s", c.typ, got, c.want)
		}
	}
	// 格子:显示文本、种类、导出字面量
	if s, ok := bqCellString(bqComposite{text: "[1]"}, "BQ:ARRAY<INT64>"); !ok || s != "[1]" {
		t.Errorf("复合类型的显示: %q", s)
	}
	if k, _ := bqCellKind("BQ:NUMERIC"); k != KindNumber {
		t.Error("NUMERIC 是数")
	}
	if k, _ := bqCellKind("BQ:TIMESTAMP"); k != KindRaw {
		t.Error("TIMESTAMP 要带类型写")
	}
	if l := bqCellLiteral("2026-01-02", "BQ:DATE"); l != "DATE '2026-01-02'" {
		t.Errorf("DATE 的导出: %s", l)
	}
}

// 执行计划:按阶段列出。
func TestBigQuery_PlanRows(t *testing.T) {
	qs := &bigquery.QueryStatistics{QueryPlan: []*bigquery.ExplainQueryStage{
		{ID: 1, Name: "S00: Input", Status: "COMPLETE", RecordsRead: 10, RecordsWritten: 2,
			Steps: []*bigquery.ExplainQueryStep{{Kind: "READ", Substeps: []string{"$1:id", "FROM d.t"}}, {Kind: "WRITE", Substeps: []string{"__stage00_output"}}}},
	}}
	rows := bqPlanRows(qs).(*spValueRows)
	if len(rows.rows) != 1 || rows.rows[0][1] != "S00: Input (COMPLETE)" || rows.rows[0][3] != "READ: $1:id; FROM d.t | WRITE: __stage00_output" ||
		!strings.Contains(rows.rows[0][2].(string), "records_read=10") {
		t.Fatalf("执行计划: %q", rows.rows)
	}
	if rows := bqPlanRows(nil).(*spValueRows); len(rows.rows) != 0 || len(rows.cols) != 4 {
		t.Fatal("没有计划时给空表")
	}
}

// bqFixedConnector 把现成的连接交给 database/sql(只开一条)。
type bqFixedConnector struct{ c *bqConn }

func (f bqFixedConnector) Connect(context.Context) (driver.Conn, error) { return f.c, nil }
func (bqFixedConnector) Driver() driver.Driver                          { return bqDriver{} }

func bqTestDB(t *testing.T, c *bqConn) *sql.DB {
	db := sql.OpenDB(bqFixedConnector{c})
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}
