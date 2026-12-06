package gateway

// Databricks 的集成测试(#255)。
//
// AEGISDB_TEST_DATABRICKS 有两种写法:
//
//   - 真的 Databricks(SQL warehouse 或集群):https://<令牌>@<地址>/<HTTP 路径>?db=<catalog>.<schema>
//   - 本地的替身(Spark Thrift Server 的 HTTP 模式,带 Delta):spark://<地址:端口>/<HTTP 路径>
//
// 替身不是 Databricks:测试里起一个代理,把令牌换成 Spark 认的 Basic 认证、把 OpenSession 里驱动声明的协议
// 版本改成 Spark 认的那一版(驱动声明的那一版 Spark 退回到按行返回,驱动读不出),再转给 Spark。替身上的
// 差异:报错没有文本(驱动只读 Databricks 的 DisplayMessage)、不认初始 catalog / schema(库字段固定填
// spark_catalog.default)、Delta 表不能 SHOW CREATE TABLE。本地起替身(Delta 的两个 jar 先下到 ./sparkjars):
//
//	docker run -d --name spark -p 10011:10001 -e SPARK_NO_DAEMONIZE=1 -v $PWD/sparkjars:/opt/delta:ro apache/spark:3.5.3 \
//	  /opt/spark/sbin/start-thriftserver.sh --master 'local[2]' \
//	  --jars /opt/delta/delta-spark_2.12-3.2.1.jar,/opt/delta/delta-storage-3.2.1.jar \
//	  --conf spark.sql.extensions=io.delta.sql.DeltaSparkSessionExtension \
//	  --conf spark.sql.catalog.spark_catalog=org.apache.spark.sql.delta.catalog.DeltaCatalog \
//	  --conf spark.sql.warehouse.dir=/tmp/wh --conf spark.driver.extraJavaOptions=-Dderby.system.home=/tmp/derby \
//	  --hiveconf hive.server2.transport.mode=http --hiveconf hive.server2.thrift.http.port=10001 \
//	  --hiveconf hive.server2.thrift.http.path=cliservice
//	AEGISDB_TEST_DATABRICKS=spark://127.0.0.1:10011/cliservice

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/model"
)

// dbxStandIn:连的是本地的 Spark 替身。
var dbxStandIn bool

// dbxSparkProxy:把驱动的请求改成 Spark 认的样子再转过去。
func dbxSparkProxy(t *testing.T, target string) string {
	t.Helper()
	u, err := url.Parse("http://" + target)
	if err != nil {
		t.Fatal(err)
	}
	rp := httputil.NewSingleHostReverseProxy(u)
	open := []byte{0x0c, 0x00, 0x01, 0x08, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00} // 第 1 个字段(client_protocol)= V1
	v10 := []byte{0x0c, 0x00, 0x01, 0x08, 0x00, 0x01, 0x00, 0x00, 0x00, 0x09}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer aegis-test-token" {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		r.SetBasicAuth("aegis", "x")
		b, _ := io.ReadAll(r.Body)
		if bytes.Contains(b, []byte("OpenSession")) {
			b = bytes.Replace(b, open, v10, 1)
		}
		r.Body = io.NopCloser(bytes.NewReader(b))
		r.ContentLength = int64(len(b))
		r.Header.Set("Content-Length", strconv.Itoa(len(b)))
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

// dbxConnT 返回连接(库字段是测试用的 catalog.schema),建好测试表。
func dbxConnT(t *testing.T) *model.Connection {
	t.Helper()
	v := os.Getenv("AEGISDB_TEST_DATABRICKS")
	if v == "" {
		t.Skip("未设置 AEGISDB_TEST_DATABRICKS")
	}
	u, err := url.Parse(v)
	if err != nil {
		t.Fatal(err)
	}
	var addr, token, db string
	switch u.Scheme {
	case "spark":
		dbxStandIn = true
		dbxTestPlain = true
		t.Cleanup(func() { dbxTestPlain = false })
		addr, token, db = dbxSparkProxy(t, u.Host), "aegis-test-token", "spark_catalog.default"
	case "https":
		addr, token, db = u.Host, u.User.Username(), u.Query().Get("db")
		if !strings.Contains(addr, ":") {
			addr += ":443"
		}
	default:
		t.Fatal("AEGISDB_TEST_DATABRICKS 的格式是 https://令牌@地址/HTTP路径?db=catalog.schema 或 spark://地址:端口/HTTP路径")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	pn, _ := strconv.Atoi(port)
	conn := &model.Connection{ID: 9255, Name: "databricks", Engine: "Databricks", Host: host, Port: pn, Database: db,
		EngineOptions: map[string]string{"httpPath": u.Path}, EngineSecret: token}
	ctx := context.Background()
	for _, s := range []string{
		"DROP VIEW IF EXISTS aegis_v_orders",
		"DROP TABLE IF EXISTS aegis_orders",
		"DROP TABLE IF EXISTS aegis_pq",
		`CREATE TABLE aegis_orders (id BIGINT, amount DECIMAL(10,2), note STRING, placed TIMESTAMP, flag BOOLEAN,
			b BINARY, f DOUBLE, d DATE, tags ARRAY<STRING>) USING DELTA COMMENT 'aegis 测试'`,
		"CREATE VIEW aegis_v_orders AS SELECT id, amount FROM aegis_orders",
		"CREATE TABLE aegis_pq (a INT, s STRING) USING parquet",
		`INSERT INTO aegis_orders VALUES (1, 10.5, 'it\'s C:\\new` + `\nline 中文', TIMESTAMP '2026-12-01 08:00:00.123', true,
			X'00FF', CAST('NaN' AS DOUBLE), DATE '2026-12-01', array('a', 'b')),
			(2, 20, '', TIMESTAMP '2026-12-02 09:00:00', false, NULL, -1.5, DATE '2026-12-02', NULL)`,
	} {
		if _, err := RealRun(ctx, conn, s, 2*time.Minute); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	return conn
}

func TestDatabricks_ExecuteBrowseExport(t *testing.T) {
	conn := dbxConnT(t)
	ctx := context.Background()
	run := func(q string) ExecResult {
		t.Helper()
		r, err := RealRun(ctx, conn, q, 2*time.Minute)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}

	r := run("SELECT id, note, flag, amount, placed, d, f, tags FROM aegis_orders ORDER BY id;")
	if len(r.Data) != 2 || r.Data[0][1] != "it's C:\\new\nline 中文" || r.Data[0][2] != "true" || r.Data[0][3] != "10.50" ||
		r.Data[0][4] != "2026-12-01 08:00:00.123" || r.Data[0][5] != "2026-12-01" || r.Data[0][6] != "NaN" ||
		r.Data[1][6] != "-1.5" || r.Data[0][7] != `["a","b"]` {
		t.Fatalf("查询: %q", r.Data)
	}
	// 写:影响行数取自 num_affected_rows
	// (替身上的 INSERT 不返回行数:如实说未知)
	if r = run("INSERT INTO aegis_orders (id, note) VALUES (3, 'x'), (4, 'y')"); (r.Rows != 2 || r.RowsUnknown) && !(dbxStandIn && r.RowsUnknown) {
		t.Fatalf("INSERT: %+v", r)
	}
	if r = run("UPDATE aegis_orders SET note = 'z' WHERE id >= 3"); r.Rows != 2 {
		t.Fatalf("UPDATE: %+v", r)
	}
	if r = run("DELETE FROM aegis_orders WHERE id = 4"); r.Rows != 1 {
		t.Fatalf("DELETE: %+v", r)
	}
	if r = run("SELECT count(*) FROM aegis_orders"); r.Data[0][0] != "3" {
		t.Fatalf("写之后: %q", r.Data)
	}
	run("CREATE TABLE IF NOT EXISTS aegis_scratch AS SELECT 1 AS a")
	run("DROP TABLE aegis_scratch")
	if _, err := RealRun(ctx, conn, "SELECT 1; SELECT 2", 10*time.Second); err == nil {
		t.Fatal("一次两条应报错")
	}
	if r = run("EXPLAIN SELECT * FROM aegis_orders WHERE id = 1"); len(r.Data) == 0 {
		t.Fatalf("执行计划: %+v", r)
	}
	if _, err := RealRun(ctx, conn, "PUT '/etc/hostname' INTO '/Volumes/x/y/z/h'", 10*time.Second); err == nil {
		t.Fatal("PUT 应被拒绝")
	}

	// 库表树:没填库时列 catalog;填了时 catalog → schema → 表与视图
	c0 := *conn
	c0.Database = ""
	cat, sch := sfSplitDatabase(conn.Database)
	groups, err := RealSchema(&c0)
	if err != nil || !slices.ContainsFunc(groups, func(g SchemaGroup) bool { return g.Database == cat }) {
		t.Fatalf("catalog 清单: %+v %v", groups, err)
	}
	groups, err = RealSchema(conn)
	if err != nil || len(groups) != 1 {
		t.Fatalf("库表树: %+v %v", groups, err)
	}
	i := slices.IndexFunc(groups[0].Schemas, func(s SchemaEntry) bool { return s.Name == sch })
	if i < 0 || !slices.Contains(groups[0].Schemas[i].Tables, "aegis_orders") || !slices.Contains(groups[0].Schemas[i].Tables, "aegis_v_orders") {
		t.Fatalf("库表树: %+v", groups)
	}
	if cols, err := TableColumns(conn, "aegis_orders"); err != nil || strings.Join(cols, ",") != "id,amount,note,placed,flag,b,f,d,tags" {
		t.Fatalf("列: %v %v", cols, err)
	}
	if cols, err := TableColumns(conn, conn.Database+".aegis_v_orders"); err != nil || strings.Join(cols, ",") != "id,amount" {
		t.Fatalf("三段名取列: %v %v", cols, err)
	}
	if cols, err := TableColumns(conn, "nosuch"); !dbxStandIn && (err != nil || len(cols) != 0) {
		t.Fatalf("不存在的表: %v %v", cols, err) // 替身的报错没有文本,认不出"找不到"
	}
	mt, mc, err := RealMetadata(conn)
	if err != nil {
		t.Fatalf("元数据: %v", err)
	}
	var comment, view, typ bool
	for _, c := range mc {
		typ = typ || (c.Table == "aegis_orders" && c.Name == "amount" && c.DataType == "decimal(10,2)")
	}
	for _, x := range mt {
		comment = comment || (x.Table == "aegis_orders" && x.Comment == "aegis 测试")
		view = view || (x.Table == "aegis_v_orders" && x.Kind == "view")
	}
	if !typ || !comment || !view {
		t.Fatalf("元数据:类型 %v 注释 %v 视图 %v", typ, comment, view)
	}
	if src, err := RealObjectSource(conn, conn.Database, "table", "aegis_pq"); err != nil || !strings.Contains(src, "CREATE TABLE") {
		t.Fatalf("建表语句: %q %v", src, err)
	}
	if src, err := RealObjectSource(conn, "", "view", "aegis_v_orders"); err != nil || !strings.Contains(src, "VIEW") {
		t.Fatalf("视图定义: %q %v", src, err)
	}
	if _, err := RealObjects(conn, conn.Database); err != nil {
		t.Fatalf("函数清单: %v", err)
	}

	// 导出:字面量原样导回(引号、反斜杠、换行、中文、二进制、NaN、小数、时间、NULL)
	all := "id, amount, note, placed, flag, b, f, d"
	var rows [][]Cell
	err = RealQueryEachCells(ctx, conn, "SELECT "+all+" FROM aegis_orders WHERE id <= 2 ORDER BY id;", time.Minute,
		func([]string) error { return nil }, func(c []Cell) error { rows = append(rows, append([]Cell(nil), c...)); return nil })
	if err != nil || len(rows) != 2 {
		t.Fatalf("导出: %d 行 %v", len(rows), err)
	}
	if rows[0][1].Kind != KindNumber || rows[0][5].Kind != KindBinary {
		t.Fatalf("导出的格子种类: %+v", rows[0])
	}
	ins := InsertStatements(conn.Engine, "aegis_orders_copy", strings.Split(strings.ReplaceAll(all, " ", ""), ","), rows)
	run("DROP TABLE IF EXISTS aegis_orders_copy")
	run("CREATE TABLE aegis_orders_copy (id BIGINT, amount DECIMAL(10,2), note STRING, placed TIMESTAMP, flag BOOLEAN, b BINARY, f DOUBLE, d DATE) USING DELTA")
	defer RealRun(ctx, conn, "DROP TABLE IF EXISTS aegis_orders_copy", time.Minute)
	if _, err := RealRun(ctx, conn, ins, 2*time.Minute); err != nil {
		t.Fatalf("导回: %v\n%s", err, ins)
	}
	cmp := "SELECT id, amount, note, placed, flag, hex(b), cast(f AS string), d FROM "
	r = run("SELECT count(*) FROM (" + cmp + "aegis_orders WHERE id <= 2 EXCEPT " + cmp + "aegis_orders_copy) x")
	if r.Data[0][0] != "0" {
		t.Fatalf("导回后的数据不一致:\n%s\n%q", ins, run(cmp+"aegis_orders_copy ORDER BY id").Data)
	}

	for q, ok := range map[string]bool{
		"SELECT id FROM aegis_orders":               true,
		"INSERT INTO aegis_orders (id) VALUES (99)": true,
		"CREATE TABLE aegis_never_made (a INT)":     true,
		"SELECT id FROM nosuch":                     false,
		"SELECT id FROM aegis_orders WHERE id =":    false,
		"SET spark.sql.ansi.enabled = true":         false, // 包不进 EXPLAIN:不预检,如实说没查
	} {
		if err := CheckSyntax(conn, q); (err == nil) != ok && !(errors.Is(err, ErrSyntaxCheckUnsupported) && !ok) {
			t.Errorf("语法预检 %s: %v", q, err)
		}
	}
	if r = run("SELECT count(*) FROM aegis_orders WHERE id = 99"); r.Data[0][0] != "0" {
		t.Fatalf("预检不该执行语句: %q", r.Data)
	}
	if r = run("SHOW TABLES LIKE 'aegis_never_made'"); len(r.Data) != 0 {
		t.Fatalf("预检不该建表: %q", r.Data)
	}
}

// 共享连接池上单独执行一条 USE:执行过的连接不回池,下一个人仍在原来的 schema。
func TestDatabricks_SessionStatementNotPooled(t *testing.T) {
	conn := dbxConnT(t)
	ctx := context.Background()
	if _, err := RealRun(ctx, conn, "CREATE SCHEMA IF NOT EXISTS aegis_other", time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := RealRun(ctx, conn, "USE aegis_other", 10*time.Second); err != nil {
		t.Fatal(err)
	}
	_, sch := sfSplitDatabase(conn.Database)
	for range 3 {
		r, err := RealRun(ctx, conn, "SELECT current_database()", time.Minute)
		if err != nil || r.Data[0][0] != sch {
			t.Fatalf("USE 之后共享池里的连接换了 schema: %+v %v", r.Data, err)
		}
	}
}

// 只读守卫:系统函数照常;有副作用的函数、建的函数、复合语句拒绝。
func TestDatabricks_ReadOnlyGuard(t *testing.T) {
	conn := dbxConnT(t)
	ctx := context.Background()
	mk := "CREATE OR REPLACE FUNCTION aegis_twice(x STRING) RETURNS STRING RETURN upper(x)"
	if dbxStandIn { // Spark 3.5 没有 SQL 函数:建一个 Hive 的 Java 函数
		mk = "CREATE OR REPLACE FUNCTION aegis_twice AS 'org.apache.hadoop.hive.ql.udf.generic.GenericUDFUpper'"
	}
	if _, err := RealRun(ctx, conn, mk, time.Minute); err != nil {
		t.Fatal(err)
	}
	ro := WithReadOnlyGuard(ctx)
	if r, err := RealRun(ro, conn, "SELECT id, upper(note), coalesce(f, 0) FROM aegis_orders WHERE id IN (1, 2) ORDER BY id", time.Minute); err != nil || r.Data[0][0] != "1" {
		t.Fatalf("守卫下的查询应照常: %+v %v", r, err)
	}
	for q, name := range map[string]string{
		"SELECT reflect('java.lang.System', 'getProperty', 'user.name')": "REFLECT",
		"SELECT aegis_twice(note) FROM aegis_orders":                     "aegis_twice",
		"BEGIN SELECT 1; END": "BEGIN … END",
	} {
		var refused *ErrReadOnlyRefused
		if _, err := RealRun(ro, conn, q, time.Minute); !errors.As(err, &refused) ||
			(refused.Ref.Args["name"] != name && refused.Ref.Args["verb"] != name) {
			t.Errorf("%s 应被拒绝(%s): %v", q, name, err)
		}
	}
	err := RealQueryEach(ctx, conn, "SELECT id FROM aegis_orders", time.Minute,
		func([]string) error { return nil }, func([]string) error { return nil })
	if err != nil {
		t.Fatalf("导出(总是只读): %v", err)
	}
	if _, err := RealRunAsyncGuarded(conn, "SELECT reflect('java.lang.System', 'getProperty', 'user.name')", time.Minute, nil, true); err == nil {
		t.Fatal("只读的后台任务里调 reflect 应被拒绝")
	}
	if _, err := RealRunAsyncGuarded(conn, "INSERT INTO aegis_orders (id) VALUES (96);", 2*time.Minute, nil, false); err != nil {
		t.Fatalf("后台任务的写: %v", err)
	}
}

// 取消:ctx 结束后驱动发 CancelOperation,很快返回,连接池照常。
func TestDatabricks_Cancel(t *testing.T) {
	conn := dbxConnT(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	started := time.Now()
	q := "SELECT count(*) FROM range(0, 1000000000000) a WHERE hash(a.id) = 7"
	if _, err := RealRun(ctx, conn, q, time.Minute); err == nil || time.Since(started) > 15*time.Second {
		t.Fatalf("取消后应很快返回: %v after %s", err, time.Since(started))
	}
	if r, err := RealRun(context.Background(), conn, "SELECT 1", time.Minute); err != nil || r.Data[0][0] != "1" {
		t.Fatalf("取消之后连接池照常: %+v %v", r, err)
	}
}
