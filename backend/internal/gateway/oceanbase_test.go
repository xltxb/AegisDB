package gateway

// OceanBase(MySQL 模式)真实实例上的集成测试(#229)。
//
// 需要 AEGISDB_TEST_OCEANBASE=host:port/user/password,例如本地:
//
//	docker run -d -p 2881:2881 -e MODE=slim -e OB_TENANT_PASSWORD=aegis oceanbase/oceanbase-ce:4.2.1-lts
//	AEGISDB_TEST_OCEANBASE=127.0.0.1:2881/root@test/aegis
//
// 用户名是 OceanBase 的 user@tenant 写法(经 OBProxy 时是 user@tenant#cluster)。
// 宿主的 max user processes 低于 120000 时,镜像的部署工具会拒绝启动(见 docs/adr/0029)。
// 改不了 ulimit 的沙箱里,把这项预检降为告警再启动:
//
//	docker run -d --name ob -p 2881:2881 -e MODE=slim -e OB_TENANT_PASSWORD=aegis --entrypoint bash \
//	  oceanbase/oceanbase-ce:4.2.1-lts -c "obd cluster list >/dev/null 2>&1; \
//	  for f in \$(grep -rl \"critical(server, 'ulimit'\" /usr/obd/plugins /root/.obd/plugins); do \
//	  sed -i \"s/critical(server, 'ulimit'/alert(server, 'ulimit'/\" \$f; done; cd /root && exec /root/boot/start.sh"

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/model"
)

func obConn(t *testing.T) (*model.Connection, *sql.DB) {
	t.Helper()
	v := os.Getenv("AEGISDB_TEST_OCEANBASE")
	if v == "" {
		t.Skip("未设置 AEGISDB_TEST_OCEANBASE")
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
		"CREATE DATABASE IF NOT EXISTS aegis_ob",
		"DROP TABLE IF EXISTS aegis_ob.orders",
		"CREATE TABLE aegis_ob.orders (id INT PRIMARY KEY, amount DECIMAL(10,2), note VARCHAR(64), placed DATETIME)",
		"INSERT INTO aegis_ob.orders VALUES (1, 10.50, 'it''s', '2026-12-01 08:00:00'), (2, 20.00, NULL, '2026-12-02 09:00:00')",
		"DROP PROCEDURE IF EXISTS aegis_ob.p_touch",
		"CREATE PROCEDURE aegis_ob.p_touch() BEGIN SELECT 1; END",
	} {
		if _, err := admin.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	return &model.Connection{Name: "ob", Engine: "OceanBase", Host: hp[0], Port: port,
		Username: p[1], Password: pass, Database: "aegis_ob"}, admin
}

func TestOceanBase_ExecuteBrowseExport(t *testing.T) {
	conn, _ := obConn(t)
	ctx := context.Background()

	r, err := RealRun(ctx, conn, "SELECT id, note FROM orders ORDER BY id", 10*time.Second)
	if err != nil || len(r.Data) != 2 || r.Data[0][1] != "it's" {
		t.Fatalf("查询: %+v %v", r.Data, err)
	}
	if r, err = RealRun(ctx, conn, "UPDATE orders SET note = 'x' WHERE id = 2", 10*time.Second); err != nil || r.Rows != 1 {
		t.Fatalf("写: %+v %v", r, err)
	}

	// 库表树:库与表
	groups, err := RealSchema(conn)
	if err != nil {
		t.Fatalf("库表树: %v", err)
	}
	var tables []string
	for _, g := range groups {
		if g.Database == "aegis_ob" {
			tables = g.Tables
		}
		if g.Database == "oceanbase" || g.Database == "information_schema" || g.Database == "mysql" {
			t.Errorf("库表树里出现了系统库 %s", g.Database)
		}
	}
	if !slices.Contains(tables, "orders") {
		t.Fatalf("库表树里没有 aegis_ob.orders: %+v", groups)
	}
	// 补全:列
	cols, err := TableColumns(conn, "orders")
	if err != nil || strings.Join(cols, ",") != "id,amount,note,placed" {
		t.Fatalf("列: %v %v", cols, err)
	}
	// 对象:存储过程与源码
	objs, err := RealObjects(conn, "aegis_ob")
	if err != nil || !slices.Contains(objs.Procedures, "p_touch") {
		t.Fatalf("对象: %+v %v", objs, err)
	}
	if src, err := RealObjectSource(conn, "aegis_ob", "procedure", "p_touch"); err != nil || !strings.Contains(src, "SELECT 1") {
		t.Fatalf("源码: %q %v", src, err)
	}
	// 元数据同步
	mt, mc, err := RealMetadata(conn)
	if err != nil || len(mt) == 0 || len(mc) == 0 {
		t.Fatalf("元数据: %d 表 %d 列 %v", len(mt), len(mc), err)
	}

	// 导出:逐行取出,生成 INSERT 字面量(带引号的字符串、NULL、小数)
	var rows [][]Cell
	err = RealQueryEachCells(ctx, conn, "SELECT id, amount, note FROM orders ORDER BY id", 10*time.Second,
		func([]string) error { return nil }, func(c []Cell) error { rows = append(rows, append([]Cell(nil), c...)); return nil }) // 行缓冲会复用
	if err != nil || len(rows) != 2 {
		t.Fatalf("导出: %d 行 %v", len(rows), err)
	}
	ins := InsertStatements(conn.Engine, "orders", []string{"id", "amount", "note"}, rows[:1])
	if !strings.Contains(ins, "'it\\'s'") && !strings.Contains(ins, "'it''s'") {
		t.Errorf("导出的字面量: %q", ins)
	}

	// 结构对比的快照
	snap, err := RealSchemaSnapshot(conn, "aegis_ob", "")
	if err != nil || snap == nil {
		t.Fatalf("结构快照: %v", err)
	}
	// 发布预检:语法由目标库 EXPLAIN 校验
	if err := CheckSyntax(conn, "SELECT id FROM orders"); err != nil {
		t.Errorf("语法预检(正确语句): %v", err)
	}
	if err := CheckSyntax(conn, "SELECT id FROM orders WHERE"); err == nil {
		t.Error("语法预检应指出错误")
	}
}

// OceanBase 的 ob_query_timeout 默认 10 秒,比网关的执行超时短:网关连接时放开它,由网关自己的
// 超时(ctx + KILL QUERY)管。否则一条 11 秒的查询会被库端以"超时"掐掉。
func TestOceanBase_GatewayTimeoutGoverns(t *testing.T) {
	conn, _ := obConn(t)
	r, err := RealRun(context.Background(), conn, "SELECT SLEEP(11)", 30*time.Second)
	if err != nil || len(r.Data) != 1 {
		t.Fatalf("11 秒的查询应跑完: %+v %v", r.Data, err)
	}
}

// 取消:网关钉住线程号,另开连接发 KILL QUERY,库端真的停下。
func TestOceanBase_CancelKillsTheQuery(t *testing.T) {
	conn, admin := obConn(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	started := time.Now()
	_, err := RealRun(ctx, conn, "SELECT SLEEP(30), 'aegis-cancel-probe'", time.Minute)
	if err == nil || time.Since(started) > 10*time.Second {
		t.Fatalf("取消后应很快返回: %v after %s", err, time.Since(started))
	}
	// 库端不再有这条语句
	deadline := time.Now().Add(5 * time.Second)
	for {
		var n int
		_ = admin.QueryRow("SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE INFO LIKE '%aegis-cancel-probe%' AND INFO NOT LIKE '%PROCESSLIST%'").Scan(&n)
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("取消之后语句还在库端跑")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// 只读守卫:库端拒绝写。
func TestOceanBase_ReadOnlyGuard(t *testing.T) {
	conn, _ := obConn(t)
	ro := WithReadOnlyGuard(context.Background())
	if r, err := RealRun(ro, conn, "SELECT COUNT(*) FROM orders", 10*time.Second); err != nil || len(r.Data) != 1 {
		t.Fatalf("守卫下的查询应照常: %+v %v", r, err)
	}
	if _, err := RealRun(ro, conn, "UPDATE orders SET note = 'ro' WHERE id = 1", 10*time.Second); err == nil {
		t.Fatal("守卫下的写应被库端拒绝")
	}
	if n, err := RealRunAsyncGuarded(conn, "DELETE FROM orders WHERE id = 1", 10*time.Second, nil, true); err == nil {
		t.Fatalf("只读后台任务的写应被库端拒绝,删了 %d 行", n)
	}
	r, _ := RealRun(context.Background(), conn, "SELECT note FROM orders WHERE id = 1", 10*time.Second)
	if len(r.Data) != 1 || r.Data[0][0] != "it's" {
		t.Fatalf("只读守卫下的写落了库: %+v", r.Data)
	}
}

// 业务查询:只读事务 + 库端时限,结果照常。
func TestOceanBase_BizQuery(t *testing.T) {
	conn, _ := obConn(t)
	res, err := RealBizQuery(context.Background(), conn, "SELECT id FROM orders ORDER BY id", 100, 10*time.Second)
	if err != nil || len(res.Data) != 2 {
		t.Fatalf("业务查询: %+v %v", res, err)
	}
	names, _, err := RealBizTables(conn, "aegis_ob")
	if err != nil || !slices.Contains(names, "orders") {
		t.Fatalf("业务查询的表: %v %v", names, err)
	}
	_, err = RealBizQuery(context.Background(), conn, "SELECT SLEEP(5)", 100, time.Second)
	if err == nil {
		t.Fatalf("业务查询的时限应生效: %v", err)
	}
}

// 业务查询不能读 OceanBase 租户的内部视图:oceanbase 库里有账号表(__all_user)。
func TestOceanBase_BizQueryRefusesTenantInternals(t *testing.T) {
	for _, q := range []string{
		"SELECT * FROM oceanbase.__all_user",
		"SELECT * FROM `oceanbase`.DBA_OB_USERS",
		"SELECT * FROM __recyclebin.t",
	} {
		if BizReadOnlyCheck("OceanBase", q, "app", []string{"app", "oceanbase", "__recyclebin"}) == nil {
			t.Errorf("业务查询放过了 %s", q)
		}
	}
	if r := BizReadOnlyCheck("OceanBase", "SELECT * FROM app.orders", "app", []string{"app"}); r != nil {
		t.Errorf("授权库里的查询被拒: %+v", r)
	}
}
