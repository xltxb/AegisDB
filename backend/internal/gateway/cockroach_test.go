package gateway

// CockroachDB 真实实例上的集成测试(#237)。
//
// 需要 AEGISDB_TEST_COCKROACH=host:port/user/password,例如本地(不加密的单节点,root 无密码):
//
//	docker run -d --name crdb -p 26257:26257 cockroachdb/cockroach:latest-v25.2 start-single-node --insecure
//	AEGISDB_TEST_COCKROACH=127.0.0.1:26257/root/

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

func crdbConn(t *testing.T) (*model.Connection, *sql.DB) {
	t.Helper()
	v := os.Getenv("AEGISDB_TEST_COCKROACH")
	if v == "" {
		t.Skip("未设置 AEGISDB_TEST_COCKROACH")
	}
	p := strings.SplitN(v, "/", 3)
	hp := strings.SplitN(p[0], ":", 2)
	port, _ := strconv.Atoi(hp[1])
	pass := ""
	if len(p) > 2 {
		pass = p[2]
	}
	admin, err := sql.Open("postgres", fmt.Sprintf("host=%s port=%d user=%s password='%s' dbname=defaultdb sslmode=disable", hp[0], port, p[1], pass))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	for _, s := range []string{
		"CREATE DATABASE IF NOT EXISTS aegis_cr",
		"DROP TABLE IF EXISTS aegis_cr.public.orders CASCADE",
		"CREATE TABLE aegis_cr.public.orders (id INT PRIMARY KEY, amount DECIMAL(10,2), note STRING, placed TIMESTAMP, INDEX idx_placed (placed))",
		"INSERT INTO aegis_cr.public.orders VALUES (1, 10.50, 'it''s', '2026-12-01 08:00:00'), (2, 20.00, NULL, '2026-12-02 09:00:00')",
		"CREATE OR REPLACE VIEW aegis_cr.public.v_orders AS SELECT id, amount FROM aegis_cr.public.orders",
	} {
		if _, err := admin.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	return &model.Connection{Name: "crdb", Engine: "CockroachDB", Host: hp[0], Port: port,
		Username: p[1], Password: pass, Database: "aegis_cr"}, admin
}

func TestCockroach_ExecuteBrowseExport(t *testing.T) {
	conn, _ := crdbConn(t)
	ctx := context.Background()

	r, err := RealRun(ctx, conn, "SELECT id, note FROM orders ORDER BY id", 10*time.Second)
	if err != nil || len(r.Data) != 2 || r.Data[0][1] != "it's" {
		t.Fatalf("查询: %+v %v", r.Data, err)
	}
	if r, err = RealRun(ctx, conn, "UPDATE orders SET note = 'x' WHERE id = 2", 10*time.Second); err != nil || r.Rows != 1 {
		t.Fatalf("写: %+v %v", r, err)
	}

	groups, err := RealSchema(conn)
	if err != nil {
		t.Fatalf("库表树: %v", err)
	}
	var tables []string
	for _, g := range groups {
		for _, sc := range g.Schemas {
			switch sc.Name {
			case "crdb_internal", "pg_catalog", "information_schema", "pg_extension":
				t.Errorf("库表树里出现了系统 schema %s.%s", g.Database, sc.Name)
			}
			if g.Database == "aegis_cr" && sc.Name == "public" {
				tables = sc.Tables
			}
		}
	}
	if !slices.Contains(tables, "orders") {
		t.Fatalf("库表树里没有 orders: %+v", groups)
	}
	cols, err := TableColumns(conn, "orders")
	if err != nil || strings.Join(cols, ",") != "id,amount,note,placed" {
		t.Fatalf("列: %v %v", cols, err)
	}
	if _, err := RealObjects(conn, "public"); err != nil {
		t.Fatalf("对象: %v", err)
	}
	mt, mc, err := RealMetadata(conn)
	if err != nil || len(mt) == 0 || len(mc) == 0 {
		t.Fatalf("元数据: %d 表 %d 列 %v", len(mt), len(mc), err)
	}

	// 导出:INSERT 字面量能原样导回
	var rows [][]Cell
	err = RealQueryEachCells(ctx, conn, "SELECT id, amount, note, placed FROM orders ORDER BY id", 10*time.Second,
		func([]string) error { return nil }, func(c []Cell) error { rows = append(rows, append([]Cell(nil), c...)); return nil })
	if err != nil || len(rows) != 2 {
		t.Fatalf("导出: %d 行 %v", len(rows), err)
	}
	ins := InsertStatements(conn.Engine, "orders", []string{"id", "amount", "note", "placed"}, rows)
	if _, err := RealRun(ctx, conn, "DELETE FROM orders WHERE id > 0", 10*time.Second); err != nil {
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

	snap, err := RealSchemaSnapshot(conn, "aegis_cr", "")
	if err != nil || snap == nil {
		t.Fatalf("结构快照: %v", err)
	}
	if snap, err = RealSchemaSnapshot(conn, "aegis_cr", "public"); err != nil || snap == nil {
		t.Fatalf("结构快照(指定 schema): %v", err)
	}
	if err := CheckSyntax(conn, "SELECT id FROM orders"); err != nil {
		t.Errorf("语法预检(正确语句): %v", err)
	}
	if err := CheckSyntax(conn, "SELECT id FROM orders WHERE"); err == nil {
		t.Error("语法预检应指出错误")
	}
}

// 取消:PostgreSQL 协议的 CancelRequest,库端语句真的停下。
func TestCockroach_CancelStopsTheQuery(t *testing.T) {
	conn, admin := crdbConn(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	started := time.Now()
	_, err := RealRun(ctx, conn, "SELECT pg_sleep(30), 'aegis-cancel-probe'", time.Minute)
	if err == nil || time.Since(started) > 10*time.Second {
		t.Fatalf("取消后应很快返回: %v after %s", err, time.Since(started))
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var n int
		_ = admin.QueryRow("SELECT count(*) FROM [SHOW CLUSTER QUERIES] WHERE query LIKE '%aegis-cancel-probe%' AND query NOT LIKE '%SHOW CLUSTER%'").Scan(&n)
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("取消之后语句还在库端跑")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// 只读守卫:库端拒绝写(25006)。
func TestCockroach_ReadOnlyGuard(t *testing.T) {
	conn, _ := crdbConn(t)
	ro := WithReadOnlyGuard(context.Background())
	if r, err := RealRun(ro, conn, "SELECT count(*) FROM orders", 10*time.Second); err != nil || len(r.Data) != 1 {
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
	// 守卫用完恢复:同一个池子里的下一条写照常
	if _, err := RealRun(context.Background(), conn, "UPDATE orders SET note = 'after' WHERE id = 2", 10*time.Second); err != nil {
		t.Fatalf("守卫之后的写: %v", err)
	}
}

// 业务查询:只读事务 + statement_timeout。
func TestCockroach_BizQuery(t *testing.T) {
	conn, _ := crdbConn(t)
	res, err := RealBizQuery(context.Background(), conn, "SELECT id FROM orders ORDER BY id", 100, 10*time.Second)
	if err != nil || len(res.Data) != 2 {
		t.Fatalf("业务查询: %+v %v", res, err)
	}
	// 跨库检查要的库名全集:同集群的别的库(含 system)都在里面
	dbs, err := RealDatabaseNames(conn)
	if err != nil || !slices.Contains(dbs, "defaultdb") || !slices.Contains(dbs, "system") || !slices.Contains(dbs, "aegis_cr") {
		t.Fatalf("库名: %v %v", dbs, err)
	}
	if r := BizReadOnlyCheck(conn.Engine, "SELECT * FROM system.users", "aegis_cr", dbs); r == nil {
		t.Fatal("system.users 应被拦下")
	}
	// 只读事务兜得住写语句源
	if _, err := RealBizQuery(context.Background(), conn, "SELECT * FROM [DELETE FROM orders RETURNING id]", 100, 10*time.Second); err == nil {
		t.Fatal("只读事务里的写语句源应被库拒绝")
	}
	names, _, err := RealBizTables(conn, "aegis_cr")
	if err != nil || !slices.Contains(names, "orders") {
		t.Fatalf("业务查询的表: %v %v", names, err)
	}
	started := time.Now()
	if _, err = RealBizQuery(context.Background(), conn, "SELECT pg_sleep(5)", 100, time.Second); err == nil {
		t.Fatal("业务查询的时限应生效")
	}
	if time.Since(started) > 4*time.Second {
		t.Fatalf("时限 1 秒,跑了 %s", time.Since(started))
	}
}

// 自定义函数与存储过程:对象列表与源码看得到;函数体里的写,只读守卫下由库端拒绝。
func TestCockroach_RoutinesAndHiddenWrites(t *testing.T) {
	conn, _ := crdbConn(t)
	// 函数只能建在当前库里(跨库引用不支持)
	admin, err := sql.Open("postgres", fmt.Sprintf("host=%s port=%d user=%s password='%s' dbname=aegis_cr sslmode=disable", conn.Host, conn.Port, conn.Username, conn.Password))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	for _, s := range []string{
		"CREATE OR REPLACE FUNCTION public.f_add(a INT) RETURNS INT LANGUAGE SQL AS 'SELECT a + 1'",
		"CREATE OR REPLACE FUNCTION public.f_touch() RETURNS INT LANGUAGE SQL AS 'UPDATE public.orders SET note = ''fn'' WHERE id = 1 RETURNING id'",
		"CREATE OR REPLACE PROCEDURE public.p_touch() LANGUAGE SQL AS 'UPDATE public.orders SET note = ''proc'' WHERE id = 1'",
	} {
		if _, err := admin.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	objs, err := RealObjects(conn, "public") // PostgreSQL 系的范围是 schema
	if err != nil || !slices.Contains(objs.Functions, "f_add") || !slices.Contains(objs.Procedures, "p_touch") {
		t.Fatalf("对象: %+v %v", objs, err)
	}
	if src, err := RealObjectSource(conn, "public", "function", "f_add"); err != nil || !strings.Contains(src, "a + 1") {
		t.Fatalf("函数源码: %q %v", src, err)
	}
	// 只读守卫:一条 SELECT 借函数写,库端拒绝
	if _, err := RealRun(WithReadOnlyGuard(context.Background()), conn, "SELECT f_touch()", 10*time.Second); err == nil {
		t.Fatal("只读守卫下借函数写应被库端拒绝")
	}
	if _, err := RealBizQuery(context.Background(), conn, "SELECT f_touch()", 100, 10*time.Second); err == nil {
		t.Fatal("业务查询借函数写应被库端拒绝")
	}
	r, _ := RealRun(context.Background(), conn, "SELECT note FROM orders WHERE id = 1", 10*time.Second)
	if len(r.Data) != 1 || r.Data[0][0] != "it's" {
		t.Fatalf("借函数的写落了库: %+v", r.Data)
	}
}
