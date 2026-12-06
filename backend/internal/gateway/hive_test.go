package gateway

// Hive 的集成测试(#249)。
//
// AEGISDB_TEST_HIVE=host:port/user/password/database,例如本地容器(内嵌 metastore 的 HiveServer2):
//
//	docker run -d --name hive -p 10000:10000 -p 10002:10002 -e SERVICE_NAME=hiveserver2 apache/hive:4.0.1
//	AEGISDB_TEST_HIVE=127.0.0.1:10000/aegis//aegis_test
//	AEGISDB_TEST_HIVE_WEB=http://127.0.0.1:10002   (可选:取消之后到 HiveServer2 的网页上确认查询停了)
//
// 容器里的 Hive 没有 ACID 事务管理器,UPDATE / DELETE 不测。表用 ORC(文本格式的表把换行当行分隔)。

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/model"
)

// hiveConnT 返回连接(库字段是测试库)与建表用的连接。
func hiveConnT(t *testing.T) (*model.Connection, *sql.DB) {
	t.Helper()
	v := os.Getenv("AEGISDB_TEST_HIVE")
	if v == "" {
		t.Skip("未设置 AEGISDB_TEST_HIVE")
	}
	p := strings.SplitN(v, "/", 4)
	if len(p) < 4 || p[3] == "" {
		t.Fatal("AEGISDB_TEST_HIVE 的格式是 host:port/user/password/database")
	}
	host, port, err := net.SplitHostPort(p[0])
	if err != nil {
		t.Fatal(err)
	}
	pn, _ := strconv.Atoi(port)
	mk := func(db string) *model.Connection {
		return &model.Connection{ID: 9249, Name: "hive", Engine: "Hive", Host: host, Port: pn, Username: p[1], Password: p[2], Database: db}
	}
	base, release, err := openConn(mk(""))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := base.Exec("CREATE DATABASE IF NOT EXISTS " + p[3]); err != nil {
		t.Fatal(err)
	}
	conn := mk(p[3])
	admin, release2, err := openConn(conn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release2)
	for _, s := range []string{
		"DROP VIEW IF EXISTS v_orders",
		"DROP TABLE IF EXISTS orders",
		`CREATE TABLE orders (id bigint, amount decimal(10,2), note string, placed timestamp, flag boolean,
			b binary, f double, d date) COMMENT 'aegis 测试' STORED AS ORC`,
		"CREATE VIEW v_orders AS SELECT id, amount FROM orders",
		`INSERT INTO orders VALUES (1, 10.5, 'it\'s C:\\new` + `\nline 中文', '2026-12-01 08:00:00.123', true,
			unhex('00ff'), cast('NaN' as double), '2026-12-01'),
			(2, 20, '', '2026-12-02 09:00:00', false, NULL, -1.5, '2026-12-02')`,
	} {
		if _, err := admin.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	return conn, admin
}

func TestHive_ExecuteBrowseExport(t *testing.T) {
	conn, admin := hiveConnT(t)
	ctx := context.Background()
	run := func(q string) ExecResult {
		t.Helper()
		r, err := RealRun(ctx, conn, q, 2*time.Minute)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}

	r := run("SELECT id, note, flag, amount, placed, d, f FROM orders ORDER BY id;")
	if len(r.Data) != 2 || r.Data[0][1] != "it's C:\\new\nline 中文" || r.Data[0][2] != "true" || r.Data[0][3] != "10.50" ||
		r.Data[0][4] != "2026-12-01 08:00:00.123" || r.Data[0][5] != "2026-12-01" || r.Data[0][6] != "NaN" || r.Data[1][6] != "-1.5" {
		t.Fatalf("查询: %q", r.Data)
	}
	// 写:服务器不报行数
	if r = run("INSERT INTO orders (id, note) VALUES (3, 'x')"); !r.RowsUnknown {
		t.Fatalf("INSERT: %+v", r)
	}
	if r = run("SELECT count(*) FROM orders"); r.Data[0][0] != "3" {
		t.Fatalf("INSERT 之后: %q", r.Data)
	}
	run("CREATE TABLE IF NOT EXISTS scratch AS SELECT 1 AS a")
	run("DROP TABLE scratch")
	if _, err := RealRun(ctx, conn, "SELECT 1; SELECT 2", 10*time.Second); err == nil {
		t.Fatal("一次两条应报错")
	}
	if r = run("EXPLAIN SELECT * FROM orders WHERE id = 1"); len(r.Data) == 0 {
		t.Fatalf("执行计划: %+v", r)
	}

	// 库表树:没填库时列全部库,填了只列这个库;表与视图都在
	c0 := *conn
	c0.Database = ""
	groups, err := RealSchema(&c0)
	if err != nil {
		t.Fatalf("库清单: %v", err)
	}
	if !slices.ContainsFunc(groups, func(g SchemaGroup) bool { return g.Database == conn.Database }) {
		t.Fatalf("库清单里没有 %s: %+v", conn.Database, groups)
	}
	groups, err = RealSchema(conn)
	if err != nil || len(groups) != 1 || !slices.Contains(groups[0].Tables, "orders") || !slices.Contains(groups[0].Tables, "v_orders") {
		t.Fatalf("库表树: %+v %v", groups, err)
	}
	if cols, err := TableColumns(conn, "ORDERS"); err != nil || strings.Join(cols, ",") != "id,amount,note,placed,flag,b,f,d" {
		t.Fatalf("列(名字折成小写): %v %v", cols, err)
	}
	if cols, err := TableColumns(conn, conn.Database+".v_orders"); err != nil || strings.Join(cols, ",") != "id,amount" {
		t.Fatalf("限定名取列: %v %v", cols, err)
	}
	if cols, err := TableColumns(conn, "nosuch"); err != nil || len(cols) != 0 {
		t.Fatalf("不存在的表: %v %v", cols, err)
	}
	mt, mc, err := RealMetadata(conn)
	if err != nil {
		t.Fatalf("元数据: %v", err)
	}
	var comment, view, typ bool
	for _, c := range mc {
		typ = typ || (c.Table == "orders" && c.Name == "amount" && c.DataType == "decimal(10,2)")
	}
	for _, x := range mt {
		comment = comment || (x.Table == "orders" && x.Comment == "aegis 测试")
		view = view || (x.Table == "v_orders" && x.Kind == "view")
	}
	if !typ || !comment || !view {
		t.Fatalf("元数据:类型 %v 注释 %v 视图 %v", typ, comment, view)
	}
	if src, err := RealObjectSource(conn, conn.Database, "table", "orders"); err != nil || !strings.Contains(src, "TABLE `") {
		t.Fatalf("建表语句: %q %v", src, err)
	}
	if src, err := RealObjectSource(conn, "", "table", "orders"); err != nil || !strings.Contains(src, "TABLE `") {
		t.Fatalf("不带库名的表: %q %v", src, err)
	}
	if src, err := RealObjectSource(conn, conn.Database, "view", "v_orders"); err != nil || !strings.Contains(src, "CREATE VIEW") {
		t.Fatalf("视图定义: %q %v", src, err)
	}

	// 导出:字面量原样导回(引号、反斜杠、换行、中文、二进制、NaN、小数、时间、NULL)
	all := "id, amount, note, placed, flag, b, f, d"
	var rows [][]Cell
	err = RealQueryEachCells(ctx, conn, "SELECT "+all+" FROM orders WHERE id <= 2 ORDER BY id;", time.Minute,
		func([]string) error { return nil }, func(c []Cell) error { rows = append(rows, append([]Cell(nil), c...)); return nil })
	if err != nil || len(rows) != 2 {
		t.Fatalf("导出: %d 行 %v", len(rows), err)
	}
	if rows[0][1].Kind != KindNumber || rows[0][5].Kind != KindBinary || rows[0][3].Kind != KindTime {
		t.Fatalf("导出的格子种类: %+v", rows[0])
	}
	ins := InsertStatements(conn.Engine, "orders_copy", strings.Split(strings.ReplaceAll(all, " ", ""), ","), rows)
	for _, s := range []string{"DROP TABLE IF EXISTS orders_copy", "CREATE TABLE orders_copy LIKE orders"} {
		if _, err := admin.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	defer admin.Exec("DROP TABLE IF EXISTS orders_copy")
	if _, err := RealRun(ctx, conn, ins, 2*time.Minute); err != nil {
		t.Fatalf("导回: %v\n%s", err, ins)
	}
	cmp := "SELECT id, amount, note, placed, flag, hex(b), cast(f AS string), d FROM "
	r = run("SELECT count(*) FROM (" + cmp + "orders WHERE id <= 2 EXCEPT " + cmp + "orders_copy) x")
	if r.Data[0][0] != "0" {
		t.Fatalf("导回后的数据不一致:\n%s\n%q", ins, run(cmp+"orders_copy ORDER BY id").Data)
	}

	for q, ok := range map[string]bool{
		"SELECT id FROM orders":               true,
		"INSERT INTO orders (id) VALUES (99)": true,
		"CREATE TABLE never_made (a int)":     true,
		"SELECT id FROM nosuch":               false,
		"SELECT id FROM orders WHERE":         false,
		"SET hive.exec.parallel=true":         false, // 包不进 EXPLAIN:不预检,如实说没查
	} {
		if err := CheckSyntax(conn, q); (err == nil) != ok && !(errors.Is(err, ErrSyntaxCheckUnsupported) && !ok) {
			t.Errorf("语法预检 %s: %v", q, err)
		}
	}
	if r = run("SELECT count(*) FROM orders WHERE id = 99"); r.Data[0][0] != "0" {
		t.Fatalf("预检不该执行语句: %q", r.Data)
	}
	if r = run("SHOW TABLES LIKE 'never_made'"); len(r.Data) != 0 {
		t.Fatalf("预检不该建表: %q", r.Data)
	}
}

// 共享连接池上单独执行一条 USE:执行过的连接不回池,下一个人仍在连接上的库。
func TestHive_SessionStatementNotPooled(t *testing.T) {
	conn, _ := hiveConnT(t)
	ctx := context.Background()
	if _, err := RealRun(ctx, conn, "USE default", 10*time.Second); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		r, err := RealRun(ctx, conn, "SELECT current_database()", time.Minute)
		if err != nil || r.Data[0][0] != conn.Database {
			t.Fatalf("USE 之后共享池里的连接换了库: %+v %v", r.Data, err)
		}
	}
}

// 只读守卫:内置函数照常;有副作用的内置函数、永久函数拒绝。
func TestHive_ReadOnlyGuard(t *testing.T) {
	conn, admin := hiveConnT(t)
	for _, q := range []string{"DROP FUNCTION IF EXISTS aegis_upper",
		"CREATE FUNCTION aegis_upper AS 'org.apache.hadoop.hive.ql.udf.generic.GenericUDFUpper'"} {
		if _, err := admin.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	ro := WithReadOnlyGuard(context.Background())
	if r, err := RealRun(ro, conn, "SELECT id, upper(note), coalesce(f, 0) FROM orders WHERE id IN (1, 2) ORDER BY id", time.Minute); err != nil || r.Data[0][0] != "1" {
		t.Fatalf("守卫下的查询应照常: %+v %v", r, err)
	}
	for q, name := range map[string]string{
		"SELECT reflect('java.lang.System', 'getProperty', 'user.name')": "REFLECT",
		"SELECT aegis_upper(note) FROM orders":                           "aegis_upper",
		"SELECT " + conn.Database + ".aegis_upper(note) FROM orders":     conn.Database + ".aegis_upper",
	} {
		var refused *ErrReadOnlyRefused
		if _, err := RealRun(ro, conn, q, time.Minute); !errors.As(err, &refused) || refused.Ref.Args["name"] != name {
			t.Errorf("%s 应被拒绝(%s): %v", q, name, err)
		}
	}
	err := RealQueryEach(context.Background(), conn, "SELECT id FROM orders", time.Minute,
		func([]string) error { return nil }, func([]string) error { return nil })
	if err != nil {
		t.Fatalf("导出(总是只读): %v", err)
	}
	if _, err := RealRunAsyncGuarded(conn, "SELECT reflect('java.lang.System', 'getProperty', 'user.name')", time.Minute, nil, true); err == nil {
		t.Fatal("只读的后台任务里调 reflect 应被拒绝")
	}
	if _, err := RealRunAsyncGuarded(conn, "INSERT INTO orders (id) VALUES (96);", 2*time.Minute, nil, false); err != nil {
		t.Fatalf("后台任务的写: %v", err)
	}
}

// 取消:ctx 结束后驱动发 CancelOperation,服务器上的查询停下。
func TestHive_Cancel(t *testing.T) {
	conn, _ := hiveConnT(t)
	marker := "aegis_cancel_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	// 每行睡 15 秒:两行要跑 30 秒以上
	q := "SELECT count(reflect('java.lang.Thread', 'sleep', cast(id * 15000 AS bigint))) AS " + marker + " FROM orders WHERE id <= 2"
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	started := time.Now()
	if _, err := RealRun(ctx, conn, q, time.Minute); err == nil || time.Since(started) > 12*time.Second {
		t.Fatalf("取消后应很快返回: %v after %s", err, time.Since(started))
	}
	if web := os.Getenv("AEGISDB_TEST_HIVE_WEB"); web != "" {
		deadline := time.Now().Add(15 * time.Second)
		for {
			resp, err := http.Get(web + "/hiveserver2.jsp")
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			page := string(b)
			open := page
			if i := strings.Index(page, "Open Queries"); i >= 0 {
				open = page[i:]
			}
			if i := strings.Index(open, "Last Max"); i >= 0 {
				open = open[:i]
			}
			if !strings.Contains(open, marker) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("取消后服务器上的查询还在跑")
			}
			time.Sleep(300 * time.Millisecond)
		}
	}
	// 常量表达式在编译时就求值:服务器在执行请求里同步跑,驱动的调用不看 ctx。ctx 结束后照样很快返回,
	// 那条会话作废,不回池
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	started = time.Now()
	if _, err := RealRun(ctx2, conn, "SELECT reflect('java.lang.Thread', 'sleep', cast(20000 AS bigint))", time.Minute); err == nil ||
		time.Since(started) > 8*time.Second {
		t.Fatalf("执行请求阻塞时也应很快返回: %v after %s", err, time.Since(started))
	}
	if r, err := RealRun(context.Background(), conn, "SELECT 1", time.Minute); err != nil || r.Data[0][0] != "1" {
		t.Fatalf("取消之后连接池照常: %+v %v", r, err)
	}
}
