package gateway

// StarRocks 真实实例上的集成测试(#233)。
//
// 需要 AEGISDB_TEST_STARROCKS=host:port/user/password(FE 的 MySQL 端口),例如本地:
//
//	docker run -d --name sr -p 9030:9030 starrocks/allin1-ubuntu:3.3-latest
//	AEGISDB_TEST_STARROCKS=127.0.0.1:9030/root/
//
// BE 要求 open files 不低于 60000。宿主的硬上限更低、又改不了时,把 BE 的门槛调低再启动:
//
//	docker run -d --name sr -p 9030:9030 starrocks/allin1-ubuntu:3.3-latest \
//	  bash -c 'echo min_file_descriptor_number=10000 >> /data/deploy/starrocks/be/conf/be.conf; exec ./entrypoint.sh'
//
// 自定义函数的用例另要 AEGISDB_TEST_STARROCKS_UDF_JAR:FE 下载得到的 jar 地址,里面有类 x.Y,
// 带 public Integer evaluate(Integer)。容器里自带 JDK,可以就地做一个:
//
//	docker exec sr bash -c 'mkdir -p /tmp/jar/x && cd /tmp/jar &&
//	  echo "package x; public class Y { public Integer evaluate(Integer a) { return a; } }" > x/Y.java &&
//	  javac --release 8 x/Y.java && jar cf u.jar x/Y.class && (nohup python3 -m http.server 18080 &)'
//	AEGISDB_TEST_STARROCKS_UDF_JAR=http://127.0.0.1:18080/u.jar

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/model"
)

func srConn(t *testing.T) (*model.Connection, *sql.DB) {
	t.Helper()
	v := os.Getenv("AEGISDB_TEST_STARROCKS")
	if v == "" {
		t.Skip("未设置 AEGISDB_TEST_STARROCKS")
	}
	p := strings.SplitN(v, "/", 3)
	hp := strings.SplitN(p[0], ":", 2)
	port, _ := strconv.Atoi(hp[1])
	pass := ""
	if len(p) > 2 {
		pass = p[2]
	}
	admin, err := sql.Open("mysql", fmt.Sprintf("%s:%s@tcp(%s)/", p[1], pass, p[0]))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	for _, s := range []string{
		"CREATE DATABASE IF NOT EXISTS aegis_sr",
		"DROP TABLE IF EXISTS aegis_sr.orders FORCE",
		"CREATE TABLE aegis_sr.orders (id INT NOT NULL, amount DECIMAL(10,2), note VARCHAR(64), placed DATETIME) " +
			"PRIMARY KEY(id) DISTRIBUTED BY HASH(id) BUCKETS 1 PROPERTIES('replication_num'='1')",
		"INSERT INTO aegis_sr.orders VALUES (1, 10.50, 'it''s', '2026-12-01 08:00:00'), (2, 20.00, NULL, '2026-12-02 09:00:00')",
	} {
		if _, err := admin.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	return &model.Connection{Name: "sr", Engine: "StarRocks", Host: hp[0], Port: port,
		Username: p[1], Password: pass, Database: "aegis_sr"}, admin
}

func TestStarRocks_ExecuteBrowseExport(t *testing.T) {
	conn, _ := srConn(t)
	ctx := context.Background()

	r, err := RealRun(ctx, conn, "SELECT id, note FROM orders ORDER BY id", 10*time.Second)
	if err != nil || len(r.Data) != 2 || r.Data[0][1] != "it's" {
		t.Fatalf("查询: %+v %v", r.Data, err)
	}
	if _, err = RealRun(ctx, conn, "UPDATE orders SET note = 'x' WHERE id = 2", 10*time.Second); err != nil {
		t.Fatalf("写: %v", err)
	}
	// 库端时限放开了:query_timeout 默认 300 秒,网关连接时设成一天
	if r, err = RealRun(ctx, conn, "SELECT @@query_timeout", 10*time.Second); err != nil || r.Data[0][0] != "86400" {
		t.Fatalf("query_timeout: %+v %v", r.Data, err)
	}

	groups, err := RealSchema(conn)
	if err != nil {
		t.Fatalf("库表树: %v", err)
	}
	var tables []string
	for _, g := range groups {
		if g.Database == "aegis_sr" {
			tables = g.Tables
		}
		if g.Database == "_statistics_" || g.Database == "information_schema" || g.Database == "sys" {
			t.Errorf("库表树里出现了系统库 %s", g.Database)
		}
	}
	if !slices.Contains(tables, "orders") {
		t.Fatalf("库表树里没有 aegis_sr.orders: %+v", groups)
	}
	cols, err := TableColumns(conn, "orders")
	if err != nil || strings.Join(cols, ",") != "id,amount,note,placed" {
		t.Fatalf("列: %v %v", cols, err)
	}
	if _, err := RealObjects(conn, "aegis_sr"); err != nil {
		t.Fatalf("对象: %v", err)
	}
	mt, mc, err := RealMetadata(conn)
	if err != nil || len(mt) == 0 || len(mc) == 0 {
		t.Fatalf("元数据: %d 表 %d 列 %v", len(mt), len(mc), err)
	}

	// 导出:INSERT 字面量能原样导回 StarRocks
	var rows [][]Cell
	err = RealQueryEachCells(ctx, conn, "SELECT id, amount, note, placed FROM orders ORDER BY id", 10*time.Second,
		func([]string) error { return nil }, func(c []Cell) error { rows = append(rows, append([]Cell(nil), c...)); return nil })
	if err != nil || len(rows) != 2 {
		t.Fatalf("导出: %d 行 %v", len(rows), err)
	}
	ins := InsertStatements(conn.Engine, "orders", []string{"id", "amount", "note", "placed"}, rows)
	if _, err := RealRun(ctx, conn, "TRUNCATE TABLE orders", 10*time.Second); err != nil {
		t.Fatal(err)
	}
	for _, st := range strings.Split(strings.TrimSpace(ins), ";\n") {
		if st = strings.TrimSuffix(strings.TrimSpace(st), ";"); st == "" {
			continue
		}
		if _, err := RealRun(ctx, conn, st, 10*time.Second); err != nil {
			t.Fatalf("导回 %q: %v", st, err)
		}
	}
	r, _ = RealRun(ctx, conn, "SELECT id, amount, note, placed FROM orders ORDER BY id", 10*time.Second)
	if len(r.Data) != 2 || r.Data[0][2] != "it's" || r.Data[1][1] != "20.00" || !strings.HasPrefix(r.Data[0][3], "2026-12-01") {
		t.Fatalf("导回后的数据: %+v\n%s", r.Data, ins)
	}

	snap, err := RealSchemaSnapshot(conn, "aegis_sr", "")
	if err != nil || snap == nil {
		t.Fatalf("结构快照: %v", err)
	}
	if err := CheckSyntax(conn, "SELECT id FROM orders"); err != nil {
		t.Errorf("语法预检(正确语句): %v", err)
	}
	if err := CheckSyntax(conn, "SELECT id FROM orders WHERE"); err == nil {
		t.Error("语法预检应指出错误")
	}
}

// 取消:网关钉住连接号,另开连接发 KILL QUERY,库端真的停下。
func TestStarRocks_CancelKillsTheQuery(t *testing.T) {
	conn, admin := srConn(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	started := time.Now()
	_, err := RealRun(ctx, conn, "SELECT sleep(30), 'aegis-cancel-probe'", time.Minute)
	if err == nil || time.Since(started) > 10*time.Second {
		t.Fatalf("取消后应很快返回: %v after %s", err, time.Since(started))
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		rows, err := admin.Query("SHOW PROCESSLIST")
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		running := false
		for rows.Next() {
			vals := make([]sql.NullString, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			_ = rows.Scan(ptrs...)
			for _, v := range vals {
				if strings.Contains(v.String, "aegis-cancel-probe") {
					running = true
				}
			}
		}
		rows.Close()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("取消之后语句还在库端跑")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// StarRocks 没有事务:会话只读设了也照写,ROLLBACK 也撤不回。这正是矩阵不声明"只读用户可用"的原因;
// 这条用例钉住这个事实 —— 哪天 StarRocks 真的守住了只读,再回头放开。
func TestStarRocks_SessionReadOnlyIsNotEnforced(t *testing.T) {
	_, admin := srConn(t)
	c, err := admin.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()
	if _, err := c.ExecContext(ctx, "SET SESSION transaction_read_only = 1"); err != nil {
		t.Fatalf("设只读: %v", err)
	}
	if _, err := c.ExecContext(ctx, "INSERT INTO aegis_sr.orders VALUES (9, 1, 'ro', NOW())"); err != nil {
		t.Skipf("只读会话拒绝了写(%v):StarRocks 守住了只读,可以重新考虑矩阵里的 readOnly", err)
	}
	var n int
	_ = c.QueryRowContext(ctx, "SELECT COUNT(*) FROM aegis_sr.orders WHERE id = 9").Scan(&n)
	if n != 1 {
		t.Fatalf("写没有落库: %d", n)
	}
}

// 只读执行:实例上没有自定义函数时照常(不去设一个不生效的只读变量);有了就拒绝,说出是哪一个。
// 业务查询同样。
func TestStarRocks_ReadOnlyNeedsNoUDFs(t *testing.T) {
	conn, admin := srConn(t)
	ro := WithReadOnlyGuard(context.Background())
	r, err := RealRun(ro, conn, "SELECT @@transaction_read_only", 10*time.Second)
	if err != nil || len(r.Data) != 1 || r.Data[0][0] != "0" {
		t.Fatalf("没有自定义函数时只读执行应照常: %+v %v", r.Data, err)
	}
	if _, err := RealBizQuery(context.Background(), conn, "SELECT id FROM orders", 100, 10*time.Second); err != nil {
		t.Fatalf("没有自定义函数时业务查询应照常: %v", err)
	}

	jar := os.Getenv("AEGISDB_TEST_STARROCKS_UDF_JAR")
	if jar == "" {
		t.Skip("未设置 AEGISDB_TEST_STARROCKS_UDF_JAR,跳过有自定义函数的一半")
	}
	_, _ = admin.Exec("DROP FUNCTION aegis_sr.aegis_udf(INT)")
	if _, err := admin.Exec("CREATE FUNCTION aegis_sr.aegis_udf(INT) RETURNS INT PROPERTIES('symbol'='x.Y','type'='StarrocksJar','file'='" + jar + "')"); err != nil {
		t.Fatalf("建自定义函数: %v", err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP FUNCTION aegis_sr.aegis_udf(INT)") })

	// 语句里根本没调它也拒绝:视图里同样能调,只看语句看不全
	_, err = RealRun(ro, conn, "SELECT id FROM orders", 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), "aegis_sr.aegis_udf") {
		t.Fatalf("有自定义函数时只读执行应被拒: %v", err)
	}
	_, err = RealBizQuery(context.Background(), conn, "SELECT id FROM orders", 100, 10*time.Second)
	var refused *BizRefused
	if !errors.As(err, &refused) || refused.Ref.Code != model.BizUDF || refused.Ref.Args["name"] != "aegis_sr.aegis_udf" {
		t.Fatalf("有自定义函数时业务查询应被拒: %v", err)
	}
	// 有写权限的人不走守卫,照常
	if _, err := RealRun(context.Background(), conn, "SELECT aegis_sr.aegis_udf(1)", 10*time.Second); err != nil {
		t.Fatalf("不带守卫的执行: %v", err)
	}
}

// 业务查询:不开只读事务(StarRocks 不认这个语法),库端时限用 query_timeout。
func TestStarRocks_BizQuery(t *testing.T) {
	conn, _ := srConn(t)
	res, err := RealBizQuery(context.Background(), conn, "SELECT id FROM orders ORDER BY id", 100, 10*time.Second)
	if err != nil || len(res.Data) != 2 {
		t.Fatalf("业务查询: %+v %v", res, err)
	}
	names, _, err := RealBizTables(conn, "aegis_sr")
	if err != nil || !slices.Contains(names, "orders") {
		t.Fatalf("业务查询的表: %v %v", names, err)
	}
	started := time.Now()
	if _, err = RealBizQuery(context.Background(), conn, "SELECT sleep(5)", 100, time.Second); err == nil {
		t.Fatal("业务查询的时限应生效")
	}
	if time.Since(started) > 4*time.Second {
		t.Fatalf("时限 1 秒,跑了 %s", time.Since(started))
	}
	// 时限是临时的:连接回到池子里还是一天
	r, _ := RealRun(context.Background(), conn, "SELECT @@query_timeout", 10*time.Second)
	if len(r.Data) != 1 || r.Data[0][0] != "86400" {
		t.Fatalf("业务查询之后 query_timeout 没恢复: %+v", r.Data)
	}
}
