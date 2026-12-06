package gateway

// Cloud Spanner 的集成测试(#251)。
//
// AEGISDB_TEST_SPANNER=host:port/project/instance/database,指向模拟器(明文、不认证;实例与库由测试建):
//
//	docker run -d --name spanner -p 9010:9010 -p 9020:9020 gcr.io/cloud-spanner-emulator/emulator
//	AEGISDB_TEST_SPANNER=127.0.0.1:9010/aegis-test/aegis/aegis_test
//
// 模拟器不出执行计划(PLAN / PROFILE 模式返回空的计划),计划的内容只在真实实例上看得到;这里测的是
// "取计划不执行语句"。

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	spannerdriver "github.com/googleapis/go-sql-spanner"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"aegisdb/internal/model"
)

// spConnT 返回连接与建表用的连接。库每次删掉重建。
func spConnT(t *testing.T) (*model.Connection, *sql.DB) {
	t.Helper()
	v := os.Getenv("AEGISDB_TEST_SPANNER")
	if v == "" {
		t.Skip("未设置 AEGISDB_TEST_SPANNER")
	}
	p := strings.SplitN(v, "/", 4)
	if len(p) < 4 || p[3] == "" {
		t.Fatal("AEGISDB_TEST_SPANNER 的格式是 host:port/project/instance/database")
	}
	ctx := context.Background()
	admin, err := database.NewDatabaseAdminClient(ctx, option.WithEndpoint(p[0]), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	_ = admin.DropDatabase(ctx, &databasepb.DropDatabaseRequest{
		Database: "projects/" + p[1] + "/instances/" + p[2] + "/databases/" + p[3]})
	admin.Close()
	// 上一个测试缓存的连接池还拿着旧库的会话
	dbPoolMu.Lock()
	for key, db := range dbPoolCache {
		if strings.HasPrefix(key, spDriverName+"\x00") {
			db.Close()
			delete(dbPoolCache, key)
		}
	}
	dbPoolMu.Unlock()
	// 驱动的 autoConfigEmulator 建实例与库
	c, err := spannerdriver.CreateConnector(spannerdriver.ConnectorConfig{Host: p[0], Project: p[1], Instance: p[2],
		Database: p[3], AutoConfigEmulator: true, Params: map[string]string{"useplaintext": "true"}})
	if err != nil {
		t.Fatal(err)
	}
	boot := sql.OpenDB(c)
	if err := boot.Ping(); err != nil {
		t.Fatal(err)
	}
	boot.Close()

	spTestEndpoint = p[0]
	t.Cleanup(func() { spTestEndpoint = "" })
	conn := &model.Connection{ID: 9251, Name: "spanner", Engine: "Cloud Spanner", Database: p[3], EngineSecret: "{}",
		EngineOptions: model.ConnOptions{"project": p[1], "instance": p[2]}}
	db, release, err := openConn(conn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	for _, s := range []string{
		`CREATE TABLE orders (id INT64 NOT NULL, amount NUMERIC, note STRING(MAX), placed TIMESTAMP, flag BOOL,
			b BYTES(MAX), j JSON, f FLOAT64, d DATE, tags ARRAY<STRING(MAX)>, nums ARRAY<FLOAT64>) PRIMARY KEY (id)`,
		"CREATE INDEX idx_orders_note ON orders (note)",
		"CREATE VIEW v_orders SQL SECURITY INVOKER AS SELECT orders.id, orders.amount FROM orders",
		"CREATE SCHEMA sch",
		"CREATE TABLE sch.items (id INT64 NOT NULL, name STRING(MAX)) PRIMARY KEY (id)",
		"CREATE SEQUENCE seq OPTIONS (sequence_kind = 'bit_reversed_positive')",
		`INSERT INTO orders (id, amount, note, placed, flag, b, j, f, d, tags, nums) VALUES
			(1, NUMERIC '10.50', 'it\'s C:\\new\nline 中文', TIMESTAMP '2026-12-01T08:00:00.123Z', TRUE, b'\x00\xff\'',
			 JSON '{"a":[1,"x"]}', CAST('nan' AS FLOAT64), DATE '2026-12-01', ['x', NULL], [1.5, CAST('inf' AS FLOAT64)]),
			(2, NUMERIC '20', '', TIMESTAMP '2026-12-02T09:00:00Z', FALSE, NULL, NULL, -1.5, DATE '2026-12-02', [], NULL)`,
		"INSERT INTO sch.items (id, name) VALUES (1, 'a')",
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	return conn, db
}

func TestSpanner_ExecuteBrowseExport(t *testing.T) {
	conn, admin := spConnT(t)
	ctx := context.Background()
	run := func(q string) ExecResult {
		t.Helper()
		r, err := RealRun(ctx, conn, q, 2*time.Minute)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}

	r := run("SELECT id, note, flag, amount, placed, d, f, j, tags, nums, b FROM orders ORDER BY id;")
	want := [][]string{
		{"1", "it's C:\\new\nline 中文", "true", "10.5", "2026-12-01T08:00:00.123Z", "2026-12-01", "NaN", `{"a":[1,"x"]}`,
			`["x",null]`, `[1.5,"+Inf"]`, "\x00\xff'"},
		{"2", "", "false", "20", "2026-12-02T09:00:00Z", "2026-12-02", "-1.5", "", "[]", "", ""},
	}
	if !slices.EqualFunc(r.Data, want, slices.Equal) {
		t.Fatalf("查询:\n%q\n应为\n%q", r.Data, want)
	}
	// 写:报影响行数;THEN RETURN 返回行
	if r = run("UPDATE orders SET note = 'y' WHERE id = 2"); r.Rows != 1 || r.RowsUnknown {
		t.Fatalf("UPDATE: %+v", r)
	}
	if r = run("INSERT INTO orders (id, note) VALUES (3, 'x') THEN RETURN id, note"); len(r.Data) != 1 || r.Data[0][1] != "x" {
		t.Fatalf("THEN RETURN: %+v", r)
	}
	if r = run("DELETE FROM orders WHERE id = 3"); r.Rows != 1 {
		t.Fatalf("DELETE: %+v", r)
	}
	if r = run("@{USE_ADDITIONAL_PARALLELISM=TRUE} SELECT COUNT(*) FROM orders"); r.Data[0][0] != "2" {
		t.Fatalf("带提示的查询: %+v", r)
	}
	run("CREATE TABLE scratch (a INT64) PRIMARY KEY (a);")
	run("DROP TABLE scratch")
	if r = run("SHOW VARIABLE AUTOCOMMIT_DML_MODE"); len(r.Columns) != 1 {
		t.Fatalf("SHOW VARIABLE: %+v", r)
	}
	for _, q := range []string{"SELECT 1; SELECT 2", "SET AUTOCOMMIT_DML_MODE = 'PARTITIONED_NON_ATOMIC'", "BEGIN",
		"START BATCH DDL", "SELECT 1; DELETE FROM orders WHERE TRUE"} {
		if _, err := RealRun(ctx, conn, q, 10*time.Second); err == nil {
			t.Errorf("%s 应拒绝", q)
		}
	}
	if r = run("SELECT COUNT(*) FROM orders"); r.Data[0][0] != "2" {
		t.Fatalf("拒绝的语句不该执行: %q", r.Data)
	}

	// 执行计划:不执行被解释的语句
	run("EXPLAIN SELECT * FROM orders WHERE id = 1")
	run("EXPLAIN UPDATE orders SET note = 'plan' WHERE id = 1")
	if r = run("EXPLAIN ANALYZE UPDATE orders SET note = 'plan' WHERE id = 1"); r.NoticeRef == nil {
		t.Fatalf("EXPLAIN ANALYZE 的写应去掉 ANALYZE 并提示: %+v", r)
	}
	if r = run("EXPLAIN ANALYZE SELECT id FROM orders"); r.NoticeRef != nil {
		t.Fatalf("纯读的 EXPLAIN ANALYZE 照常执行: %+v", r)
	}
	if _, err := RealRun(ctx, conn, "EXPLAIN CREATE TABLE never_made (a INT64) PRIMARY KEY (a)", time.Minute); !errors.Is(err, ErrSpannerNoPlan) {
		t.Fatalf("DDL 不取计划: %v", err)
	}
	if r = run("SELECT note FROM orders WHERE id = 1"); r.Data[0][0] == "plan" {
		t.Fatal("EXPLAIN 不该执行 UPDATE")
	}

	// 库表树:库 → schema(默认的名字是空串)→ 表与视图
	groups, err := RealSchema(conn)
	if err != nil || len(groups) != 1 || groups[0].Database != conn.Database {
		t.Fatalf("库表树: %+v %v", groups, err)
	}
	sc := groups[0].Schemas
	if len(sc) != 2 || sc[0].Name != "" || !slices.Contains(sc[0].Tables, "orders") || !slices.Contains(sc[0].Tables, "v_orders") ||
		sc[1].Name != "sch" || !slices.Equal(sc[1].Tables, []string{"items"}) {
		t.Fatalf("库表树: %+v", sc)
	}
	if cols, err := TableColumns(conn, "ORDERS"); err != nil || strings.Join(cols, ",") != "id,amount,note,placed,flag,b,j,f,d,tags,nums" {
		t.Fatalf("列(表名不分大小写): %v %v", cols, err)
	}
	if cols, err := TableColumns(conn, "sch.items"); err != nil || strings.Join(cols, ",") != "id,name" {
		t.Fatalf("限定名取列: %v %v", cols, err)
	}
	if cols, err := TableColumns(conn, "nosuch"); err != nil || len(cols) != 0 {
		t.Fatalf("不存在的表: %v %v", cols, err)
	}
	mt, mc, err := RealMetadata(conn)
	if err != nil {
		t.Fatalf("元数据: %v", err)
	}
	var pk, view, typ, named bool
	for _, c := range mc {
		pk = pk || (c.Table == "orders" && c.Name == "id" && c.IsPK && !c.Nullable)
		typ = typ || (c.Table == "orders" && c.Name == "tags" && c.DataType == "ARRAY<STRING(MAX)>")
	}
	for _, x := range mt {
		view = view || (x.Table == "v_orders" && x.Kind == "view")
		named = named || (x.Schema == "sch" && x.Table == "items")
	}
	if !pk || !typ || !view || !named {
		t.Fatalf("元数据:主键 %v 类型 %v 视图 %v schema %v", pk, typ, view, named)
	}
	if src, err := RealObjectSource(conn, "", "table", "orders"); err != nil || !strings.Contains(src, "CREATE TABLE orders") ||
		!strings.Contains(src, "CREATE INDEX idx_orders_note") {
		t.Fatalf("建表语句(连同索引): %q %v", src, err)
	}
	if src, err := RealObjectSource(conn, "", "view", "v_orders"); err != nil || !strings.Contains(src, "CREATE VIEW v_orders") {
		t.Fatalf("视图定义: %q %v", src, err)
	}
	if src, err := RealObjectSource(conn, "sch", "table", "items"); err != nil || !strings.Contains(src, "sch.items") {
		t.Fatalf("schema 里的表: %q %v", src, err)
	}

	// 导出:字面量原样导回(引号、反斜杠、换行、中文、二进制、NaN / Inf、NUMERIC、时间、JSON、数组、NULL)
	all := "id, amount, note, placed, flag, b, j, f, d, tags, nums"
	var rows [][]Cell
	err = RealQueryEachCells(ctx, conn, "SELECT "+all+" FROM orders ORDER BY id;", time.Minute,
		func([]string) error { return nil }, func(c []Cell) error { rows = append(rows, append([]Cell(nil), c...)); return nil })
	if err != nil || len(rows) != 2 {
		t.Fatalf("导出: %d 行 %v", len(rows), err)
	}
	if rows[0][1].Kind != KindNumber || rows[0][5].Kind != KindBinary || rows[0][3].Kind != KindTime || rows[0][9].Kind != KindRaw {
		t.Fatalf("导出的格子种类: %+v", rows[0])
	}
	ins := InsertStatements(conn.Engine, "orders_copy", strings.Split(strings.ReplaceAll(all, " ", ""), ","), rows)
	if _, err := admin.Exec(`CREATE TABLE orders_copy (id INT64 NOT NULL, amount NUMERIC, note STRING(MAX), placed TIMESTAMP,
		flag BOOL, b BYTES(MAX), j JSON, f FLOAT64, d DATE, tags ARRAY<STRING(MAX)>, nums ARRAY<FLOAT64>) PRIMARY KEY (id)`); err != nil {
		t.Fatal(err)
	}
	for _, s := range spExecUnits(ins) {
		if _, err := RealRun(ctx, conn, s, 2*time.Minute); err != nil {
			t.Fatalf("导回: %v\n%s", err, s)
		}
	}
	sel := "SELECT " + all + " FROM %s ORDER BY id"
	a, b := run(strings.Replace(sel, "%s", "orders", 1)), run(strings.Replace(sel, "%s", "orders_copy", 1))
	if !slices.EqualFunc(a.Data, b.Data, slices.Equal) {
		t.Fatalf("导回后的数据不一致:\n%s\n%q\n%q", ins, a.Data, b.Data)
	}

	for q, ok := range map[string]bool{
		"SELECT id FROM orders":                             true,
		"INSERT INTO orders (id) VALUES (99)":               true,
		"SELECT id FROM nosuch":                             false,
		"SELECT id FROM orders WHERE":                       false,
		"CREATE TABLE never_made (a INT64) PRIMARY KEY (a)": false, // DDL 不能预检(PLAN 模式下照样执行),如实说没查
	} {
		if err := CheckSyntax(conn, q); (err == nil) != ok && !(errors.Is(err, ErrSyntaxCheckUnsupported) && !ok) {
			t.Errorf("语法预检 %s: %v", q, err)
		}
	}
	if r = run("SELECT COUNT(*) FROM orders WHERE id = 99"); r.Data[0][0] != "0" {
		t.Fatalf("预检不该执行语句: %q", r.Data)
	}
	if r = run("SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'never_made'"); r.Data[0][0] != "0" {
		t.Fatalf("不该建表: %q", r.Data)
	}
}

// 只读守卫:语句在只读事务里执行;库外调用、推进序列直接拒绝。
func TestSpanner_ReadOnlyGuard(t *testing.T) {
	conn, _ := spConnT(t)
	ro := WithReadOnlyGuard(context.Background())
	if r, err := RealRun(ro, conn, "SELECT id, UPPER(note) FROM orders WHERE id IN (1, 2) ORDER BY id", time.Minute); err != nil || r.Data[0][0] != "1" {
		t.Fatalf("守卫下的查询应照常: %+v %v", r, err)
	}
	if _, err := RealRun(ro, conn, "UPDATE orders SET note = 'ro' WHERE id = 2", time.Minute); err == nil {
		t.Fatal("只读事务里的 UPDATE 应被服务器拒绝")
	}
	for q, name := range map[string]string{
		"SELECT GET_NEXT_SEQUENCE_VALUE(SEQUENCE seq)":                 "GET_NEXT_SEQUENCE_VALUE",
		"SELECT * FROM ML.PREDICT(MODEL m, (SELECT note FROM orders))": "ML.PREDICT",
	} {
		var refused *ErrReadOnlyRefused
		if _, err := RealRun(ro, conn, q, time.Minute); !errors.As(err, &refused) || refused.Ref.Args["name"] != name {
			t.Errorf("%s 应被拒绝(%s): %v", q, name, err)
		}
	}
	if r, err := RealRun(context.Background(), conn, "SELECT note FROM orders WHERE id = 2", time.Minute); err != nil || r.Data[0][0] != "" {
		t.Fatalf("只读守卫下的写不该生效: %+v %v", r, err)
	}
	err := RealQueryEach(context.Background(), conn, "SELECT id FROM orders", time.Minute,
		func([]string) error { return nil }, func([]string) error { return nil })
	if err != nil {
		t.Fatalf("导出(总是只读): %v", err)
	}
}

// 取消:ctx 结束后驱动取消 gRPC 调用,很快返回;连接池照常。
func TestSpanner_Cancel(t *testing.T) {
	conn, _ := spConnT(t)
	q := "SELECT COUNT(*) FROM UNNEST(GENERATE_ARRAY(1, 16000)) a, UNNEST(GENERATE_ARRAY(1, 16000)) b, UNNEST(GENERATE_ARRAY(1, 1000)) c"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	started := time.Now()
	if _, err := RealRun(ctx, conn, q, time.Minute); err == nil || time.Since(started) > 8*time.Second {
		t.Fatalf("取消后应很快返回: %v after %s", err, time.Since(started))
	}
	started = time.Now()
	if r, err := RealRun(context.Background(), conn, "SELECT 1", time.Minute); err != nil || r.Data[0][0] != "1" || time.Since(started) > 8*time.Second {
		t.Fatalf("取消之后连接池照常: %+v %v after %s", r, err, time.Since(started))
	}
}
