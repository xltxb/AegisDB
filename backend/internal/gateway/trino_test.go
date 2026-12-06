package gateway

// Trino 的集成测试(#247)。
//
// AEGISDB_TEST_TRINO=host:port/user/password/catalog.schema,例如本地容器:
//
//	docker run -d --name trino -p 8080:8080 trinodb/trino:470
//	AEGISDB_TEST_TRINO=127.0.0.1:8080/aegis//memory.aegis
//
// 用 memory catalog(容器自带):能建表、写入,不支持 UPDATE / DELETE。密码要留空(驱动只在 HTTPS 上发密码)。
// 取消用 tpch catalog(容器自带)上一条要跑很久的查询。

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/model"
)

// trConn 返回连接(库字段是 catalog.schema)与建表用的连接。
func trConn(t *testing.T) (*model.Connection, *sql.DB) {
	t.Helper()
	v := os.Getenv("AEGISDB_TEST_TRINO")
	if v == "" {
		t.Skip("未设置 AEGISDB_TEST_TRINO")
	}
	p := strings.SplitN(v, "/", 4)
	if len(p) < 4 || !strings.Contains(p[3], ".") {
		t.Fatal("AEGISDB_TEST_TRINO 的格式是 host:port/user/password/catalog.schema")
	}
	host, port, err := net.SplitHostPort(p[0])
	if err != nil {
		t.Fatal(err)
	}
	pn, _ := strconv.Atoi(port)
	catalog, schema := sfSplitDatabase(p[3])
	mk := func(db string) *model.Connection {
		return &model.Connection{ID: 9247, Name: "trino", Engine: "Trino", Host: host, Port: pn, Username: p[1], Password: p[2], Database: db}
	}
	base, release, err := openConn(mk(catalog))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := base.Exec("CREATE SCHEMA IF NOT EXISTS " + catalog + "." + schema); err != nil {
		t.Fatal(err)
	}
	conn := mk(catalog + "." + schema)
	admin, release2, err := openConn(conn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release2)
	for _, s := range []string{
		"DROP VIEW IF EXISTS v_orders",
		"DROP TABLE IF EXISTS orders",
		`CREATE TABLE orders (id bigint, amount decimal(10, 2), note varchar, placed timestamp(3), flag boolean,
			b varbinary, j json, f double, d date, tags array(varchar), attrs map(varchar, integer),
			pt row(x integer, at timestamp(3) with time zone), tm time(3))
			COMMENT 'aegis 测试'`,
		"CREATE VIEW v_orders AS SELECT id, amount FROM orders",
		`INSERT INTO orders VALUES (1, 10.5, 'it''s C:\new` + "\n" + `line 中文', TIMESTAMP '2026-12-01 08:00:00.123', true,
			X'00ff', JSON '{"k":[1,"x"]}', nan(), DATE '2026-12-01', ARRAY['a', 'b''c'], MAP(ARRAY['k'], ARRAY[1]),
			ROW(7, TIMESTAMP '2026-12-01 08:00:00.123 Asia/Shanghai'), TIME '08:00:00.500')`,
		`INSERT INTO orders VALUES (2, 20, '', TIMESTAMP '2026-12-02 09:00:00', false, NULL, NULL, -1.5, DATE '2026-12-02',
			ARRAY[], NULL, NULL, NULL)`,
	} {
		if _, err := admin.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	return conn, admin
}

func TestTR_ExecuteBrowseExport(t *testing.T) {
	conn, admin := trConn(t)
	ctx := context.Background()
	run := func(q string) ExecResult {
		t.Helper()
		r, err := RealRun(ctx, conn, q, 30*time.Second)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}

	r := run("SELECT id, note, flag, amount, placed, d, f, tags, pt, tm FROM orders ORDER BY id;")
	if len(r.Data) != 2 || r.Data[0][1] != "it's C:\\new\nline 中文" || r.Data[0][2] != "true" || r.Data[0][3] != "10.50" ||
		r.Data[0][4] != "2026-12-01 08:00:00.123" || r.Data[0][5] != "2026-12-01" || r.Data[1][6] != "-1.5" ||
		r.Data[0][7] != `["a", "b'c"]` || r.Data[0][8] != `{"x": 7, "at": "2026-12-01 08:00:00.123 Asia/Shanghai"}` ||
		r.Data[0][9] != "08:00:00.5" {
		t.Fatalf("查询: %q", r.Data)
	}
	// 写走 Exec,报影响行数(memory connector 不支持 DELETE)
	if r = run("INSERT INTO orders (id, note) VALUES (3, 'x'), (4, 'y')"); r.Rows != 2 {
		t.Fatalf("INSERT 影响行数: %+v", r)
	}
	run("CREATE TABLE IF NOT EXISTS scratch AS SELECT 1 AS a")
	run("DROP TABLE scratch")
	if _, err := RealRun(ctx, conn, "SELECT 1; SELECT 2", 10*time.Second); err == nil {
		t.Fatal("一次两条应报错")
	}
	if r = run("EXPLAIN SELECT * FROM orders WHERE id = 1"); len(r.Data) == 0 {
		t.Fatalf("执行计划: %+v", r)
	}
	// SQL 函数:函数体里的分号不分句
	if r = run("WITH FUNCTION g(x int) RETURNS int BEGIN DECLARE y int DEFAULT 2; RETURN x * y; END SELECT g(21);"); r.Data[0][0] != "42" {
		t.Fatalf("内联函数: %q", r.Data)
	}

	// 库表树:没填 catalog 时列 catalog,填了列 schema → 表
	catalog, schema := sfSplitDatabase(conn.Database)
	c0 := *conn
	c0.Database = ""
	groups, err := RealSchema(&c0)
	if err != nil {
		t.Fatalf("catalog 清单: %v", err)
	}
	if !slices.ContainsFunc(groups, func(g SchemaGroup) bool { return g.Database == catalog }) {
		t.Fatalf("catalog 清单里没有 %s: %+v", catalog, groups)
	}
	groups, err = RealSchema(conn)
	if err != nil {
		t.Fatalf("库表树: %v", err)
	}
	var tables []string
	for _, g := range groups {
		for _, s := range g.Schemas {
			if s.Name == schema {
				tables = s.Tables
			}
		}
	}
	if !slices.Contains(tables, "orders") || !slices.Contains(tables, "v_orders") {
		t.Fatalf("库表树里没有 orders / v_orders: %+v", groups)
	}
	if cols, err := TableColumns(conn, "ORDERS"); err != nil || strings.Join(cols, ",") != "id,amount,note,placed,flag,b,j,f,d,tags,attrs,pt,tm" {
		t.Fatalf("列(不加引号的名字折成小写): %v %v", cols, err)
	}
	if cols, err := TableColumns(conn, catalog+"."+schema+".v_orders"); err != nil || strings.Join(cols, ",") != "id,amount" {
		t.Fatalf("三段名取列: %v %v", cols, err)
	}
	mt, mc, err := RealMetadata(conn)
	if err != nil {
		t.Fatalf("元数据: %v", err)
	}
	var comment, view, typ bool
	for _, c := range mc {
		typ = typ || (c.Schema == schema && c.Table == "orders" && c.Name == "amount" && c.DataType == "decimal(10,2)")
	}
	for _, x := range mt {
		comment = comment || (x.Schema == schema && x.Table == "orders" && x.Comment == "aegis 测试")
		view = view || (x.Schema == schema && x.Table == "v_orders" && x.Kind == "view")
	}
	if !typ || !comment || !view {
		t.Fatalf("元数据:类型 %v 注释 %v 视图 %v", typ, comment, view)
	}
	if src, err := RealObjectSource(conn, schema, "table", "orders"); err != nil || !strings.Contains(src, "CREATE TABLE") {
		t.Fatalf("建表语句: %q %v", src, err)
	}
	if src, err := RealObjectSource(conn, schema, "view", "v_orders"); err != nil || !strings.Contains(src, "CREATE VIEW") {
		t.Fatalf("视图定义: %q %v", src, err)
	}
	if src, err := RealObjectSource(conn, "", "table", "orders"); err != nil || !strings.Contains(src, "CREATE TABLE") {
		t.Fatalf("不带 schema 的表: %q %v", src, err)
	}
	if _, err := RealObjects(conn, schema); err != nil {
		t.Fatalf("函数清单: %v", err)
	}

	// 导出:字面量按列类型写,原样导回(引号、反斜杠、换行、中文、二进制、JSON、NaN、时间、ARRAY / MAP / ROW、NULL)
	all := "id, amount, note, placed, flag, b, j, f, d, tags, attrs, pt, tm"
	var rows [][]Cell
	err = RealQueryEachCells(ctx, conn, "SELECT "+all+" FROM orders WHERE id <= 2 ORDER BY id;", 30*time.Second,
		func([]string) error { return nil }, func(c []Cell) error { rows = append(rows, append([]Cell(nil), c...)); return nil })
	if err != nil || len(rows) != 2 {
		t.Fatalf("导出: %d 行 %v", len(rows), err)
	}
	if rows[0][1].Kind != KindNumber || rows[0][5].Kind != KindBinary || rows[0][9].Kind != KindRaw || rows[0][3].Kind != KindTime {
		t.Fatalf("导出的格子种类: %+v", rows[0])
	}
	ins := InsertStatements(conn.Engine, "orders_copy", strings.Split(strings.ReplaceAll(all, " ", ""), ","), rows)
	if _, err := admin.Exec("DROP TABLE IF EXISTS orders_copy"); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec("CREATE TABLE orders_copy AS SELECT * FROM orders WITH NO DATA"); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec("DROP TABLE IF EXISTS orders_copy")
	if _, err := RealRun(ctx, conn, ins, 30*time.Second); err != nil {
		t.Fatalf("导回: %v\n%s", err, ins)
	}
	// NaN 不等于自己:比较时换成文本
	cmp := "SELECT id, amount, note, placed, flag, b, json_format(j), CAST(f AS varchar), d, tags, CAST(attrs AS json), pt.x, CAST(pt.at AS varchar), tm FROM "
	r = run("SELECT COUNT(*) FROM (" + cmp + "orders WHERE id <= 2 EXCEPT " + cmp + "orders_copy)")
	if r.Data[0][0] != "0" {
		t.Fatalf("导回后的数据不一致:\n%s\n%q", ins, run(cmp+"orders_copy ORDER BY id").Data)
	}

	for q, ok := range map[string]bool{
		"SELECT id FROM orders":                       true,
		"INSERT INTO orders (id) VALUES (99)":         true,
		"CREATE TABLE never_made (a int)":             true,
		"SELECT id FROM nosuch":                       false,
		"SELECT id FROM orders WHERE":                 false,
		"USE memory.other":                            false, // 包不进 EXPLAIN:不预检,如实说没查
		"EXPLAIN ANALYZE INSERT INTO orders VALUES 1": false,
	} {
		if err := CheckSyntax(conn, q); (err == nil) != ok && !(errors.Is(err, ErrSyntaxCheckUnsupported) && !ok) {
			t.Errorf("语法预检 %s: %v", q, err)
		}
	}
	if r = run("SELECT COUNT(*) FROM orders WHERE id = 99"); r.Data[0][0] != "0" {
		t.Fatalf("预检不该执行语句: %q", r.Data)
	}
	if r = run("SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'never_made'"); r.Data[0][0] != "0" {
		t.Fatalf("预检不该建表: %q", r.Data)
	}
}

// 共享连接池上单独执行一条 USE:驱动在连接回到池里时恢复原来的 catalog / schema。
func TestTR_SessionStatementNotPooled(t *testing.T) {
	conn, admin := trConn(t)
	catalog, schema := sfSplitDatabase(conn.Database)
	if _, err := admin.Exec("CREATE SCHEMA IF NOT EXISTS " + catalog + ".aegis_other"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := RealRun(ctx, conn, "USE "+catalog+".aegis_other", 10*time.Second); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		r, err := RealRun(ctx, conn, "SELECT current_schema", 10*time.Second)
		if err != nil || r.Data[0][0] != schema {
			t.Fatalf("USE 之后共享池里的连接换了 schema: %+v %v", r.Data, err)
		}
	}
}

// 只读守卫:语句在只读事务里执行,写与 DDL 由服务器拒绝;透传的表函数网关直接拒绝。
func TestTR_ReadOnlyGuard(t *testing.T) {
	conn, _ := trConn(t)
	ro := WithReadOnlyGuard(context.Background())
	if r, err := RealRun(ro, conn, "SELECT id FROM orders ORDER BY id", 30*time.Second); err != nil || r.Data[0][0] != "1" {
		t.Fatalf("守卫下的查询应照常: %+v %v", r, err)
	}
	for _, q := range []string{"INSERT INTO orders (id) VALUES (98)", "CREATE TABLE ro_made (a int)"} {
		if _, err := RealRun(ro, conn, q, 30*time.Second); err == nil {
			t.Fatalf("只读事务里 %s 应被服务器拒绝", q)
		}
	}
	if r, err := RealRun(context.Background(), conn, "SELECT COUNT(*) FROM orders WHERE id = 98", 30*time.Second); err != nil || r.Data[0][0] != "0" {
		t.Fatalf("只读事务里的写不该生效: %+v %v", r, err)
	}
	var refused *ErrReadOnlyRefused
	if _, err := RealRun(ro, conn, "SELECT * FROM TABLE(system.query(query => 'SELECT 1'))", 30*time.Second); !errors.As(err, &refused) {
		t.Fatalf("透传的表函数应被拒绝: %v", err)
	}
	err := RealQueryEach(context.Background(), conn, "SELECT id FROM orders", 30*time.Second,
		func([]string) error { return nil }, func([]string) error { return nil })
	if err != nil {
		t.Fatalf("导出(总是只读): %v", err)
	}
	// 后台执行的只读任务也在只读事务里
	if _, err := RealRunAsyncGuarded(conn, "INSERT INTO orders (id) VALUES (97)", 30*time.Second, nil, true); err == nil {
		t.Fatal("只读的后台任务里写应被拒绝")
	}
	if n, err := RealRunAsyncGuarded(conn, "INSERT INTO orders (id) VALUES (96);", 30*time.Second, nil, false); err != nil || n != 1 {
		t.Fatalf("后台任务的写: %d %v", n, err)
	}
}

// 取消:ctx 结束后驱动向服务器发 DELETE,服务器上的查询也停下。
func TestTR_Cancel(t *testing.T) {
	conn, admin := trConn(t)
	marker := "aegis_cancel_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	q := "SELECT count(*) AS " + marker + " FROM tpch.sf1000.lineitem a CROSS JOIN tpch.sf1000.lineitem b WHERE a.orderkey + b.orderkey < 0"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	started := time.Now()
	if _, err := RealRun(ctx, conn, q, time.Minute); err == nil || time.Since(started) > 10*time.Second {
		t.Fatalf("取消后应很快返回: %v after %s", err, time.Since(started))
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		var state string
		err := admin.QueryRow("SELECT state FROM system.runtime.queries WHERE query LIKE '%' || ? || '%' AND query NOT LIKE '%system.runtime%'", marker).Scan(&state)
		if err != nil {
			t.Fatalf("查服务器上的查询: %v", err)
		}
		if state == "FAILED" || state == "FINISHED" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("取消后服务器上的查询还在跑: %s", state)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if r, err := RealRun(context.Background(), conn, "SELECT 1", time.Minute); err != nil || r.Data[0][0] != "1" {
		t.Fatalf("取消之后连接池照常: %+v %v", r, err)
	}
}
