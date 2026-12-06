package gateway

// BigQuery 的集成测试(#253)。
//
// AEGISDB_TEST_BIGQUERY=host:port/project/dataset,指向 bigquery-emulator(明文、不认证;数据集由测试建):
//
//	go install github.com/goccy/bigquery-emulator/cmd/bigquery-emulator@latest
//	bigquery-emulator --project=aegis-test --port=9050
//	AEGISDB_TEST_BIGQUERY=127.0.0.1:9050/aegis-test/aegis
//
// 模拟器和真实服务的差别(这里的写法绕开它们,真实服务的行为见 ADR 0040):
//   - DDL 里不带数据集的表名会报错:测试里的表名都带数据集。
//   - dry-run 不检查语法,语句类型一律报 SELECT,也不报引用的函数:只读守卫与成本护栏的判断在
//     bigquery_unit_test.go 里对着假的服务器测。
//   - DML 不报影响行数;没有执行计划;查询在提交作业的请求里同步执行(取消靠断开请求)。
//   - 用 SQL 建的表再用 SQL 删会报错(找不到表的元数据)。

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"google.golang.org/api/option"

	"aegisdb/internal/model"
)

// bqConnT 返回连接与建表用的客户端。两个数据集每次删掉重建。
func bqConnT(t *testing.T) (*model.Connection, *bigquery.Client) {
	t.Helper()
	v := os.Getenv("AEGISDB_TEST_BIGQUERY")
	if v == "" {
		t.Skip("未设置 AEGISDB_TEST_BIGQUERY")
	}
	p := strings.SplitN(v, "/", 3)
	if len(p) < 3 || p[2] == "" {
		t.Fatal("AEGISDB_TEST_BIGQUERY 的格式是 host:port/project/dataset")
	}
	endpoint := "http://" + p[0]
	ctx := context.Background()
	admin, err := bigquery.NewClient(ctx, p[1], option.WithEndpoint(endpoint), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	for _, ds := range []string{p[2], p[2] + "_other"} {
		_ = admin.Dataset(ds).DeleteWithContents(ctx)
		if err := admin.Dataset(ds).Create(ctx, &bigquery.DatasetMetadata{}); err != nil {
			t.Fatalf("建数据集 %s: %v", ds, err)
		}
	}
	bqTestEndpoint = endpoint
	t.Cleanup(func() { bqTestEndpoint = "" })
	conn := &model.Connection{ID: 9253, Name: "bigquery", Engine: "BigQuery", Database: p[2], EngineSecret: "{}",
		EngineOptions: model.ConnOptions{"project": p[1]}}
	ds := p[2]
	// orders 经 API 建:模拟器建表时不记 NOT NULL
	schema := bigquery.Schema{
		{Name: "id", Type: bigquery.IntegerFieldType, Required: true},
		{Name: "amount", Type: bigquery.NumericFieldType}, {Name: "note", Type: bigquery.StringFieldType},
		{Name: "placed", Type: bigquery.TimestampFieldType}, {Name: "flag", Type: bigquery.BooleanFieldType},
		{Name: "b", Type: bigquery.BytesFieldType}, {Name: "j", Type: bigquery.JSONFieldType},
		{Name: "f", Type: bigquery.FloatFieldType}, {Name: "d", Type: bigquery.DateFieldType},
		{Name: "tags", Type: bigquery.StringFieldType, Repeated: true},
		{Name: "st", Type: bigquery.RecordFieldType, Schema: bigquery.Schema{
			{Name: "a", Type: bigquery.IntegerFieldType}, {Name: "s", Type: bigquery.StringFieldType}}},
	}
	if err := admin.Dataset(ds).Table("orders").Create(ctx, &bigquery.TableMetadata{Schema: schema}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"CREATE VIEW " + ds + ".v_orders AS SELECT id, amount FROM " + ds + ".orders",
		"CREATE TABLE " + ds + "_other.items (id INT64, name STRING)",
		"INSERT INTO " + ds + `.orders (id, amount, note, placed, flag, b, j, f, d, tags, st) VALUES
			(1, NUMERIC '10.50', 'it\'s C:\\new\nline 中文', TIMESTAMP '2026-12-01 08:00:00.123 UTC', TRUE, b'\x00\xff\'',
			 JSON '{"a":[1,"x"]}', 1.25, DATE '2026-12-01', ['x', 'y'], STRUCT(7, 'q')),
			(2, NUMERIC '20', '', TIMESTAMP '2026-12-02 09:00:00 UTC', FALSE, NULL, NULL, -1.5, DATE '2026-12-02', [], NULL)`,
		"INSERT INTO " + ds + "_other.items (id, name) VALUES (1, 'a')",
	} {
		q := admin.Query(s)
		job, err := q.Run(ctx)
		if err == nil {
			_, err = job.Read(ctx)
		}
		if err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	return conn, admin
}

func TestBigQuery_ExecuteBrowseExport(t *testing.T) {
	conn, _ := bqConnT(t)
	ds := conn.Database
	ctx := context.Background()
	run := func(q string) ExecResult {
		t.Helper()
		r, err := RealRun(ctx, conn, q, 2*time.Minute)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}
	orders := ds + ".orders"

	r := run("SELECT id, note, flag, amount, placed, d, f, j, tags, st, b FROM " + orders + " ORDER BY id;")
	want := [][]string{
		{"1", "it's C:\\new\nline 中文", "true", "10.5", "2026-12-01 08:00:00.123 UTC", "2026-12-01", "1.25", `{"a":[1,"x"]}`,
			`["x","y"]`, `{"a":7,"s":"q"}`, "\x00\xff'"},
		{"2", "", "false", "20", "2026-12-02 09:00:00 UTC", "2026-12-02", "-1.5", "", "[]", "", ""},
	}
	if !slices.EqualFunc(r.Data, want, slices.Equal) {
		t.Fatalf("查询:\n%q\n应为\n%q", r.Data, want)
	}
	// 写(模拟器不报影响行数,真实服务报)
	run("UPDATE " + orders + " SET note = 'y' WHERE id = 2")
	if r = run("SELECT note FROM " + orders + " WHERE id = 2"); r.Data[0][0] != "y" {
		t.Fatalf("UPDATE 没生效: %q", r.Data)
	}
	run("INSERT INTO " + orders + " (id, note) VALUES (3, 'x')")
	run("DELETE FROM " + orders + " WHERE id = 3")
	// 脚本:整段一个作业,结果是最后一条语句的
	if r = run("DECLARE n INT64 DEFAULT 1; SET n = n + 1; SELECT n AS v"); len(r.Data) != 1 || r.Data[0][0] != "2" {
		t.Fatalf("脚本: %+v", r)
	}
	run("CREATE TABLE " + ds + ".scratch (a INT64);")
	// DROP TABLE 不测:模拟器删不掉用 SQL 建的表(找不到表的元数据),真实服务没有这个问题
	// 一次多条(没有脚本语句时)不交给服务器
	for _, q := range []string{"SELECT 1; SELECT 2", "SELECT 1; DELETE FROM " + orders + " WHERE TRUE"} {
		if _, err := RealRun(ctx, conn, q, 10*time.Second); err == nil {
			t.Errorf("%s 应拒绝", q)
		}
	}
	if r = run("SELECT COUNT(*) FROM " + orders); r.Data[0][0] != "2" {
		t.Fatalf("拒绝的语句不该执行: %q", r.Data)
	}

	// EXPLAIN:dry-run,不执行被解释的语句
	if r = run("EXPLAIN SELECT * FROM " + orders + " WHERE id = 1"); len(r.Columns) != 2 || r.Data[0][0] != "statement_type" {
		t.Fatalf("EXPLAIN: %+v", r)
	}
	run("EXPLAIN UPDATE " + orders + " SET note = 'plan' WHERE id = 1")
	if r = run("EXPLAIN ANALYZE UPDATE " + orders + " SET note = 'plan' WHERE id = 1"); r.NoticeRef == nil {
		t.Fatalf("EXPLAIN ANALYZE 的写应只估算并提示: %+v", r)
	}
	if r = run("EXPLAIN ANALYZE SELECT id FROM " + orders); r.NoticeRef != nil || len(r.Columns) != 4 {
		t.Fatalf("纯读的 EXPLAIN ANALYZE 照常执行: %+v", r)
	}
	if r = run("SELECT note FROM " + orders + " WHERE id = 1"); r.Data[0][0] == "plan" {
		t.Fatal("EXPLAIN 不该执行 UPDATE")
	}

	// 库表树:数据集 → 表与视图
	groups, err := RealSchema(conn)
	if err != nil || len(groups) != 2 || groups[0].Database != ds || groups[1].Database != ds+"_other" {
		t.Fatalf("库表树: %+v %v", groups, err)
	}
	if !slices.Contains(groups[0].Tables, "orders") || !slices.Contains(groups[0].Tables, "v_orders") ||
		!slices.Equal(groups[1].Tables, []string{"items"}) {
		t.Fatalf("库表树: %+v", groups)
	}
	if cols, err := TableColumns(conn, "orders"); err != nil || strings.Join(cols, ",") != "id,amount,note,placed,flag,b,j,f,d,tags,st" {
		t.Fatalf("列(默认数据集): %v %v", cols, err)
	}
	if cols, err := TableColumns(conn, ds+"_other.items"); err != nil || strings.Join(cols, ",") != "id,name" {
		t.Fatalf("限定名取列: %v %v", cols, err)
	}
	if cols, err := TableColumns(conn, "nosuch"); err != nil || len(cols) != 0 {
		t.Fatalf("不存在的表: %v %v", cols, err)
	}
	mt, mc, err := RealMetadata(conn)
	if err != nil {
		t.Fatalf("元数据: %v", err)
	}
	var notNull, typ, view bool
	for _, c := range mc {
		notNull = notNull || (c.Table == "orders" && c.Name == "id" && !c.Nullable)
		typ = typ || (c.Table == "orders" && c.Name == "st" && c.DataType == "STRUCT<`a` INT64, `s` STRING>")
	}
	for _, x := range mt {
		view = view || (x.Table == "v_orders" && x.Kind == "view")
	}
	if !notNull || !typ || !view {
		t.Fatalf("元数据:非空 %v 类型 %v 视图 %v\n%+v\n%+v", notNull, typ, view, mt, mc)
	}
	if src, err := RealObjectSource(conn, "", "table", "orders"); err != nil || !strings.Contains(src, "CREATE TABLE `"+ds+"`.`orders`") ||
		!strings.Contains(src, "`id` INT64 NOT NULL") || !strings.Contains(src, "`tags` ARRAY<STRING>") {
		t.Fatalf("建表语句: %q %v", src, err)
	}
	if src, err := RealObjectSource(conn, ds+"_other", "table", "items"); err != nil || !strings.Contains(src, "`items`") {
		t.Fatalf("别的数据集里的表: %q %v", src, err)
	}

	// 导出:字面量原样导回(引号、反斜杠、换行、中文、二进制、NUMERIC、时间、JSON、数组、结构、NULL)
	all := "id, amount, note, placed, flag, b, j, f, d, tags, st"
	var rows [][]Cell
	err = RealQueryEachCells(ctx, conn, "SELECT "+all+" FROM "+orders+" ORDER BY id;", time.Minute,
		func([]string) error { return nil }, func(c []Cell) error { rows = append(rows, append([]Cell(nil), c...)); return nil })
	if err != nil || len(rows) != 2 {
		t.Fatalf("导出: %d 行 %v", len(rows), err)
	}
	if rows[0][1].Kind != KindNumber || rows[0][5].Kind != KindBinary || rows[0][3].Kind != KindRaw || rows[0][9].Kind != KindRaw {
		t.Fatalf("导出的格子种类: %+v", rows[0])
	}
	run("CREATE TABLE " + ds + `.orders_copy (id INT64 NOT NULL, amount NUMERIC, note STRING, placed TIMESTAMP, flag BOOL,
		b BYTES, j JSON, f FLOAT64, d DATE, tags ARRAY<STRING>, st STRUCT<a INT64, s STRING>)`)
	ins := InsertStatements(conn.Engine, ds+".orders_copy", strings.Split(strings.ReplaceAll(all, " ", ""), ","), rows)
	for _, s := range bqExecUnits(ins) {
		if _, err := RealRun(ctx, conn, s, 2*time.Minute); err != nil {
			t.Fatalf("导回: %v\n%s", err, s)
		}
	}
	sel := "SELECT " + all + " FROM " + ds + ".%s ORDER BY id"
	a, b := run(strings.Replace(sel, "%s", "orders", 1)), run(strings.Replace(sel, "%s", "orders_copy", 1))
	if !slices.EqualFunc(a.Data, b.Data, slices.Equal) {
		t.Fatalf("导回后的数据不一致:\n%s\n%q\n%q", ins, a.Data, b.Data)
	}

	// 语法预检:dry-run,不执行(模拟器的 dry-run 不检查语法,这里只看不执行)
	for _, q := range []string{"SELECT id FROM " + orders, "INSERT INTO " + orders + " (id) VALUES (99)",
		"CREATE TABLE " + ds + ".never_made (a INT64)", "DECLARE x INT64; SET x = 1"} {
		if err := CheckSyntax(conn, q); err != nil {
			t.Errorf("语法预检 %s: %v", q, err)
		}
	}
	if err := CheckSyntax(conn, "EXPLAIN SELECT 1"); !errors.Is(err, ErrSyntaxCheckUnsupported) {
		t.Errorf("EXPLAIN 不预检: %v", err)
	}
	if r = run("SELECT COUNT(*) FROM " + orders + " WHERE id = 99"); r.Data[0][0] != "0" {
		t.Fatalf("预检不该执行语句: %q", r.Data)
	}
	if cols, err := TableColumns(conn, "never_made"); err != nil || len(cols) != 0 {
		t.Fatalf("预检不该建表: %v %v", cols, err)
	}
}

// 只读守卫:写、脚本、库外的模型 / 服务调用都拒绝;查询照常。
func TestBigQuery_ReadOnlyGuard(t *testing.T) {
	conn, _ := bqConnT(t)
	orders := conn.Database + ".orders"
	ro := WithReadOnlyGuard(context.Background())
	if r, err := RealRun(ro, conn, "SELECT id, UPPER(note) FROM "+orders+" WHERE id IN (1, 2) ORDER BY id", time.Minute); err != nil || r.Data[0][0] != "1" {
		t.Fatalf("守卫下的查询应照常: %+v %v", r, err)
	}
	if _, err := RealRun(ro, conn, "UPDATE "+orders+" SET note = 'ro' WHERE id = 2", time.Minute); err == nil {
		t.Fatal("只读执行里的 UPDATE 应拒绝")
	}
	for q, name := range map[string]string{
		"SELECT * FROM ML.GENERATE_TEXT(MODEL m, (SELECT note AS prompt FROM " + orders + "))": "ML.GENERATE_TEXT",
		"SELECT * FROM EXTERNAL_QUERY('us.pg', 'SELECT 1')":                                    "EXTERNAL_QUERY",
		"DECLARE x INT64 DEFAULT 1; SELECT x":                                                  "",
	} {
		var refused *ErrReadOnlyRefused
		if _, err := RealRun(ro, conn, q, time.Minute); !errors.As(err, &refused) || refused.Ref.Args["name"] != name {
			t.Errorf("%s 应被拒绝(%s): %v", q, name, err)
		}
	}
	if r, err := RealRun(context.Background(), conn, "SELECT note FROM "+orders+" WHERE id = 2", time.Minute); err != nil || r.Data[0][0] != "" {
		t.Fatalf("只读守卫下的写不该生效: %+v %v", r, err)
	}
	err := RealQueryEach(context.Background(), conn, "SELECT id FROM "+orders, time.Minute,
		func([]string) error { return nil }, func([]string) error { return nil })
	if err != nil {
		t.Fatalf("导出(总是只读): %v", err)
	}
}

// 取消:ctx 结束后请求断开、按作业 ID 取消,很快返回;之后照常。
func TestBigQuery_Cancel(t *testing.T) {
	conn, _ := bqConnT(t)
	q := "SELECT COUNT(*) FROM UNNEST(GENERATE_ARRAY(1, 3000000)) a, UNNEST(GENERATE_ARRAY(1, 300)) b"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	started := time.Now()
	if _, err := RealRun(ctx, conn, q, time.Minute); err == nil || time.Since(started) > 8*time.Second {
		t.Fatalf("取消后应很快返回: %v after %s", err, time.Since(started))
	}
	started = time.Now()
	if r, err := RealRun(context.Background(), conn, "SELECT 1", time.Minute); err != nil || r.Data[0][0] != "1" || time.Since(started) > 8*time.Second {
		t.Fatalf("取消之后照常: %+v %v after %s", r, err, time.Since(started))
	}
}
