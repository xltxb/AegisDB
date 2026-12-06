package gateway

// ClickHouse 真实实例上的集成测试(#243)。
//
// 需要 AEGISDB_TEST_CLICKHOUSE=host:port/user/password/database,例如容器:
//
//	docker run -d --name ch -p 9000:9000 -e CLICKHOUSE_USER=aegis -e CLICKHOUSE_PASSWORD=aegis \
//	  -e CLICKHOUSE_DEFAULT_ACCESS_MANAGEMENT=1 clickhouse/clickhouse-server:24.8
//	AEGISDB_TEST_CLICKHOUSE=127.0.0.1:9000/aegis/aegis/aegis_test
//
// 库不在就建;测试在库里重建自己的表。

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/model"
)

func chConn(t *testing.T) (*model.Connection, *sql.DB) {
	t.Helper()
	v := os.Getenv("AEGISDB_TEST_CLICKHOUSE")
	if v == "" {
		t.Skip("未设置 AEGISDB_TEST_CLICKHOUSE")
	}
	p := strings.SplitN(v, "/", 4)
	if len(p) < 4 {
		t.Fatal("AEGISDB_TEST_CLICKHOUSE 的格式是 host:port/user/password/database")
	}
	hp := strings.SplitN(p[0], ":", 2)
	port, _ := strconv.Atoi(hp[1])
	base := &model.Connection{Name: "ch-default", Engine: "ClickHouse", Host: hp[0], Port: port,
		Username: p[1], Password: p[2]}
	bdb, release, err := openConn(base)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := bdb.Exec("CREATE DATABASE IF NOT EXISTS " + chQuoteIdent(p[3])); err != nil {
		t.Fatal(err)
	}
	conn := &model.Connection{Name: "ch", Engine: "ClickHouse", Host: hp[0], Port: port,
		Username: p[1], Password: p[2], Database: p[3]}
	admin, release2, err := openConn(conn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release2)
	for _, s := range []string{
		"DROP VIEW IF EXISTS v_orders",
		"DROP TABLE IF EXISTS orders",
		"DROP FUNCTION IF EXISTS aegis_add",
		`CREATE TABLE orders (id UInt32, amount Decimal(10, 2), note String, placed DateTime64(3), flag Bool,
			uid UUID, tags Array(String), attrs Map(String, Int32), n Nullable(Int64), ip IPv4, f Float64, d Date)
			ENGINE = MergeTree ORDER BY id COMMENT 'aegis 测试'`,
		"CREATE VIEW v_orders AS SELECT id, amount FROM orders",
		"CREATE FUNCTION aegis_add AS (x) -> x + 1",
		`INSERT INTO orders VALUES
			(1, 10.5, 'it''s C:\\new\nline 中文', '2026-12-01 08:00:00.123', true, '6f9619ff-8b86-d011-b42d-00c04fc964ff',
			 ['a', 'b''c'], {'k': 1}, NULL, '10.0.0.1', 0.1, '2026-12-01'),
			(2, 20, '', '2026-12-02 09:00:00', false, '00000000-0000-0000-0000-000000000000', [], {}, 7, '127.0.0.1', -1.5, '2026-12-02')`,
	} {
		if _, err := admin.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	return conn, admin
}

func TestCH_ExecuteBrowseExport(t *testing.T) {
	conn, admin := chConn(t)
	ctx := context.Background()
	run := func(q string) ExecResult {
		t.Helper()
		r, err := RealRun(ctx, conn, q, 10*time.Second)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}

	r := run("SELECT id, note, flag, uid, tags, attrs, n, ip, placed, amount, d FROM orders ORDER BY id")
	if len(r.Data) != 2 || r.Data[0][1] != "it's C:\\new\nline 中文" || r.Data[0][2] != "true" ||
		r.Data[0][3] != "6f9619ff-8b86-d011-b42d-00c04fc964ff" || r.Data[0][4] != `['a', 'b\'c']` ||
		r.Data[0][5] != "{'k': 1}" || r.Data[0][6] != "" || r.Data[1][6] != "7" || r.Data[0][7] != "10.0.0.1" ||
		r.Data[0][8] != "2026-12-01 08:00:00.123" || r.Data[0][9] != "10.5" || r.Data[0][10] != "2026-12-01" {
		t.Fatalf("查询: %q", r.Data)
	}
	// 写走 Exec:只插一次(走 Query 时驱动报 bad connection,database/sql 重试,插三遍)
	run("INSERT INTO orders (id, note) VALUES (3, 'x')")
	if r = run("SELECT count() FROM orders WHERE id = 3"); r.Data[0][0] != "1" {
		t.Fatalf("INSERT 应只插一行: %q", r.Data)
	}
	run("ALTER TABLE orders DELETE WHERE id = 3 SETTINGS mutations_sync = 1")
	if r = run("SELECT count() FROM orders"); r.Data[0][0] != "2" {
		t.Fatalf("异步删除: %q", r.Data)
	}
	if _, err := RealRun(ctx, conn, "SELECT 1; SELECT 2", 10*time.Second); err == nil {
		t.Fatal("一次两条应报错")
	}
	if r = run("EXPLAIN SELECT * FROM orders WHERE id = 1"); len(r.Data) == 0 || r.Columns[0] != "explain" {
		t.Fatalf("执行计划: %+v", r)
	}

	groups, err := RealSchema(conn)
	if err != nil {
		t.Fatalf("库表树: %v", err)
	}
	var tables []string
	for _, g := range groups {
		if g.Database == conn.Database {
			tables = g.Tables
		}
	}
	if !slices.Contains(tables, "orders") || !slices.Contains(tables, "v_orders") {
		t.Fatalf("库表树里没有 orders / v_orders: %+v", groups)
	}
	if cols, err := TableColumns(conn, "orders"); err != nil || strings.Join(cols, ",") != "id,amount,note,placed,flag,uid,tags,attrs,n,ip,f,d" {
		t.Fatalf("列: %v %v", cols, err)
	}
	if cols, err := TableColumns(conn, conn.Database+".v_orders"); err != nil || strings.Join(cols, ",") != "id,amount" {
		t.Fatalf("限定名取列: %v %v", cols, err)
	}
	mt, mc, err := RealMetadata(conn)
	if err != nil {
		t.Fatalf("元数据: %v", err)
	}
	var pk, comment, view bool
	for _, c := range mc {
		pk = pk || (c.Database == conn.Database && c.Table == "orders" && c.Name == "id" && c.IsPK && c.DataType == "UInt32")
	}
	for _, x := range mt {
		comment = comment || (x.Database == conn.Database && x.Table == "orders" && x.Comment == "aegis 测试")
		view = view || (x.Database == conn.Database && x.Table == "v_orders" && x.Kind == "view")
	}
	if !pk || !comment || !view {
		t.Fatalf("元数据:主键 %v 注释 %v 视图 %v", pk, comment, view)
	}
	if src, err := RealObjectSource(conn, conn.Database, "table", "orders"); err != nil || !strings.Contains(src, "ENGINE = MergeTree") {
		t.Fatalf("建表语句: %q %v", src, err)
	}
	if src, err := RealObjectSource(conn, "", "table", "v_orders"); err != nil || !strings.Contains(src, "CREATE VIEW") {
		t.Fatalf("视图(不带库名): %q %v", src, err)
	}
	if objs, err := RealObjects(conn, conn.Database); err != nil || !slices.Contains(objs.Functions, "aegis_add") {
		t.Fatalf("函数: %+v %v", objs, err)
	}
	if src, err := RealObjectSource(conn, conn.Database, "function", "aegis_add"); err != nil || !strings.Contains(src, "CREATE FUNCTION aegis_add") {
		t.Fatalf("函数定义: %q %v", src, err)
	}

	// 导出:INSERT 字面量原样导回(引号、反斜杠、换行、中文、数组、Map、Nullable、Decimal、DateTime64、UUID、IPv4、Bool)
	all := "id, amount, note, placed, flag, uid, tags, attrs, n, ip, f, d"
	var rows [][]Cell
	err = RealQueryEachCells(ctx, conn, "SELECT "+all+" FROM orders ORDER BY id", 10*time.Second,
		func([]string) error { return nil }, func(c []Cell) error { rows = append(rows, append([]Cell(nil), c...)); return nil })
	if err != nil || len(rows) != 2 {
		t.Fatalf("导出: %d 行 %v", len(rows), err)
	}
	ins := InsertStatements(conn.Engine, "orders_copy", strings.Split(strings.ReplaceAll(all, " ", ""), ","), rows)
	if _, err := admin.Exec("CREATE OR REPLACE TABLE orders_copy AS orders"); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec("DROP TABLE IF EXISTS orders_copy")
	if _, err := RealRun(ctx, conn, ins, 10*time.Second); err != nil {
		t.Fatalf("导回: %v\n%s", err, ins)
	}
	r = run("SELECT count() FROM (SELECT " + all + " FROM orders EXCEPT SELECT " + all + " FROM orders_copy)")
	if r.Data[0][0] != "0" {
		t.Fatalf("导回后的数据不一致:\n%s\n%q", ins, run("SELECT "+all+" FROM orders_copy ORDER BY id").Data)
	}

	for q, ok := range map[string]bool{
		"SELECT id FROM orders":                         true,
		"ALTER TABLE orders DELETE WHERE id = 1":        true,
		"INSERT INTO orders (id) VALUES (9)":            true,
		"SELECT id FROM nosuch":                         false,
		"SELECT id FROM orders WHERE":                   false,
		"SELECT * FROM url('http://127.0.0.1:1/', TSV)": true, // EXPLAIN AST,不去推断结构
	} {
		if err := CheckSyntax(conn, q); (err == nil) != ok {
			t.Errorf("语法预检 %s: %v", q, err)
		}
	}
	if r = run("SELECT count() FROM orders"); r.Data[0][0] != "2" {
		t.Fatalf("预检不该执行语句: %q", r.Data)
	}
}

// 只读守卫:语句带 readonly = 1,服务器拒绝写、改设置、表函数;实例上有可执行函数时整体拒绝。
func TestCH_ReadOnlyGuard(t *testing.T) {
	conn, admin := chConn(t)
	ro := WithReadOnlyGuard(context.Background())
	var execFn string
	_ = admin.QueryRow("SELECT name FROM system.functions WHERE origin = 'ExecutableUserDefined' LIMIT 1").Scan(&execFn)
	var refused *ErrReadOnlyRefused
	if execFn != "" {
		if _, err := RealRun(ro, conn, "SELECT 1", 10*time.Second); !errors.As(err, &refused) || refused.Ref.Args["name"] != execFn {
			t.Fatalf("实例上有可执行函数 %s,应拒绝: %v", execFn, err)
		}
		t.Skipf("实例上有可执行函数 %s,其余用例要在没有它的实例上跑", execFn)
	}
	if r, err := RealRun(ro, conn, "SELECT aegis_add(id) FROM orders ORDER BY id", 10*time.Second); err != nil || r.Data[0][0] != "2" {
		t.Fatalf("守卫下的查询应照常: %+v %v", r, err)
	}
	for _, q := range []string{
		"INSERT INTO orders (id) VALUES (9)",
		"SELECT id FROM orders SETTINGS readonly = 0",
		"SELECT * FROM url('http://127.0.0.1:1/', 'TSV', 'a String')",
	} {
		if _, err := RealRun(ro, conn, q, 10*time.Second); err == nil {
			t.Errorf("守卫下应被服务器拒绝: %s", q)
		}
	}
	// 导出(总是只读)同样
	err := RealQueryEach(context.Background(), conn, "SELECT * FROM url('http://127.0.0.1:1/', 'TSV', 'a String')", 10*time.Second,
		func([]string) error { return nil }, func([]string) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "readonly") {
		t.Fatalf("导出里的表函数应被拒绝: %v", err)
	}
	var n string
	if err := admin.QueryRow("SELECT toString(count()) FROM orders").Scan(&n); err != nil || n != "2" {
		t.Fatalf("守卫下不该写进去: %s %v", n, err)
	}
	// 不加守卫照常
	if _, err := RealRun(context.Background(), conn, "SELECT 1", 10*time.Second); err != nil {
		t.Fatal(err)
	}
}

// 取消:ctx 结束后另发 KILL QUERY,服务器上的查询停下来。
func TestCH_Cancel(t *testing.T) {
	conn, admin := chConn(t)
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	started := time.Now()
	q := "SELECT sleepEachRow(1) FROM numbers(30) SETTINGS max_block_size = 1 /* aegis-cancel */"
	if _, err := RealRun(ctx, conn, q, time.Minute); err == nil || time.Since(started) > 10*time.Second {
		t.Fatalf("取消后应很快返回: %v after %s", err, time.Since(started))
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var n uint64
		if err := admin.QueryRow("SELECT count() FROM system.processes WHERE query LIKE '%aegis-cancel%' AND query NOT LIKE '%system.processes%'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("取消之后服务器上的查询还在跑")
		}
		time.Sleep(200 * time.Millisecond)
	}
	if r, err := RealRun(context.Background(), conn, "SELECT 1", 10*time.Second); err != nil || r.Data[0][0] != "1" {
		t.Fatalf("取消之后连接池照常: %+v %v", r, err)
	}
}
