package gateway

// Amazon Redshift 真实实例上的集成测试(#239)。
//
// 需要 AEGISDB_TEST_REDSHIFT=host:port/user/password/database,例如
//
//	AEGISDB_TEST_REDSHIFT=example.abc123.us-east-1.redshift.amazonaws.com:5439/awsuser/<口令>/dev
//
// 测试在那个库里建 schema aegis_rs(先删后建)。Redshift 只在云上有,没有账号时可以拿一台 PostgreSQL
// 顶替,检查 Redshift 分支的 SQL 与退化路径(SHOW TABLE、pg_proc_info 不在时)。顶替时先把库的字符串
// 规则调成 Redshift 的样子(普通字符串里反斜杠是转义符):
//
//	ALTER DATABASE <库> SET standard_conforming_strings = off;

import (
	"context"
	"database/sql"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/model"
)

// rsConn 返回连接、管理用的库句柄,以及对面是不是真的 Redshift。
func rsConn(t *testing.T) (*model.Connection, *sql.DB, bool) {
	t.Helper()
	v := os.Getenv("AEGISDB_TEST_REDSHIFT")
	if v == "" {
		t.Skip("未设置 AEGISDB_TEST_REDSHIFT")
	}
	p := strings.SplitN(v, "/", 4)
	if len(p) < 4 {
		t.Fatal("AEGISDB_TEST_REDSHIFT 的格式是 host:port/user/password/database")
	}
	hp := strings.SplitN(p[0], ":", 2)
	port, _ := strconv.Atoi(hp[1])
	conn := &model.Connection{Name: "rs", Engine: "Amazon Redshift", Host: hp[0], Port: port,
		Username: p[1], Password: p[2], Database: p[3]}
	// 和网关同一套连法(先 TLS,对面不支持再明文)
	admin, release, err := openConn(conn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	var version string
	if err := admin.QueryRow("SELECT version()").Scan(&version); err != nil {
		t.Fatal(err)
	}
	real := strings.Contains(version, "Redshift")
	for _, s := range []string{
		"DROP SCHEMA IF EXISTS aegis_rs CASCADE",
		"CREATE SCHEMA aegis_rs",
		"CREATE TABLE aegis_rs.orders (id INT NOT NULL PRIMARY KEY, amount DECIMAL(10,2), note VARCHAR(100), placed TIMESTAMP)",
		"COMMENT ON TABLE aegis_rs.orders IS 'aegis 测试'",
		"CREATE VIEW aegis_rs.v_orders AS SELECT id, amount FROM aegis_rs.orders",
		"CREATE OR REPLACE FUNCTION aegis_rs.f_add(int) RETURNS int STABLE AS $$ SELECT $1 + 1 $$ LANGUAGE sql",
		"CREATE OR REPLACE PROCEDURE aegis_rs.p_touch() AS $$ BEGIN UPDATE aegis_rs.orders SET note = 'proc' WHERE id = 1; END; $$ LANGUAGE plpgsql",
	} {
		if _, err := admin.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	// 参数绑定,不经字面量:值里的反斜杠、引号原样落库
	if _, err := admin.Exec("INSERT INTO aegis_rs.orders VALUES ($1, $2, $3, $4), ($5, $6, $7, $8)",
		1, "10.50", `it's C:\new`, "2026-12-01 08:00:00", 2, "20.00", nil, "2026-12-02 09:00:00"); err != nil {
		t.Fatal(err)
	}
	return conn, admin, real
}

func TestRedshift_ExecuteBrowseExport(t *testing.T) {
	conn, _, real := rsConn(t)
	ctx := context.Background()

	r, err := RealRun(ctx, conn, "SELECT id, note FROM aegis_rs.orders ORDER BY id", 10*time.Second)
	if err != nil || len(r.Data) != 2 || r.Data[0][1] != `it's C:\new` {
		t.Fatalf("查询: %+v %v", r.Data, err)
	}
	if r, err = RealRun(ctx, conn, "UPDATE aegis_rs.orders SET note = 'x' WHERE id = 2", 10*time.Second); err != nil || r.Rows != 1 {
		t.Fatalf("写: %+v %v", r, err)
	}

	groups, err := RealSchema(conn)
	if err != nil {
		t.Fatalf("库表树: %v", err)
	}
	var tables []string
	for _, g := range groups {
		for _, sc := range g.Schemas {
			if sc.Name == "aegis_rs" {
				tables = sc.Tables
			}
		}
	}
	if !slices.Contains(tables, "orders") || !slices.Contains(tables, "v_orders") {
		t.Fatalf("库表树里没有 orders / v_orders: %+v", groups)
	}
	cols, err := TableColumns(conn, "aegis_rs.orders")
	if err != nil || strings.Join(cols, ",") != "id,amount,note,placed" {
		t.Fatalf("列: %v %v", cols, err)
	}
	mt, mc, err := RealMetadata(conn)
	if err != nil {
		t.Fatalf("元数据: %v", err)
	}
	var pk, comment bool
	for _, c := range mc {
		pk = pk || (c.Schema == "aegis_rs" && c.Table == "orders" && c.Name == "id" && c.IsPK)
	}
	for _, x := range mt {
		comment = comment || (x.Schema == "aegis_rs" && x.Table == "orders" && x.Comment == "aegis 测试")
	}
	if !pk || !comment {
		t.Fatalf("元数据:主键 %v 注释 %v(%d 表 %d 列)", pk, comment, len(mt), len(mc))
	}
	ddl, err := RealObjectSource(conn, "aegis_rs", "table", "orders")
	if err != nil || !strings.Contains(ddl, "amount") {
		t.Fatalf("表结构: %q %v", ddl, err)
	}
	if real && !strings.Contains(strings.ToUpper(ddl), "DISTSTYLE") {
		t.Errorf("Redshift 的表结构应来自 SHOW TABLE(带 DISTSTYLE):%s", ddl)
	}

	// 导出:INSERT 字面量能原样导回(反斜杠、引号)
	var rows [][]Cell
	err = RealQueryEachCells(ctx, conn, "SELECT id, amount, note, placed FROM aegis_rs.orders ORDER BY id", 10*time.Second,
		func([]string) error { return nil }, func(c []Cell) error { rows = append(rows, append([]Cell(nil), c...)); return nil })
	if err != nil || len(rows) != 2 {
		t.Fatalf("导出: %d 行 %v", len(rows), err)
	}
	ins := InsertStatements(conn.Engine, "aegis_rs.orders", []string{"id", "amount", "note", "placed"}, rows)
	if _, err := RealRun(ctx, conn, "DELETE FROM aegis_rs.orders WHERE id > 0", 10*time.Second); err != nil {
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
	r, _ = RealRun(ctx, conn, "SELECT id, amount, note, placed FROM aegis_rs.orders ORDER BY id", 10*time.Second)
	if len(r.Data) != 2 || r.Data[0][2] != `it's C:\new` || r.Data[1][1] != "20.00" || !strings.HasPrefix(r.Data[0][3], "2026-12-01") {
		t.Fatalf("导回后的数据: %+v\n%s", r.Data, ins)
	}

	if snap, err := RealSchemaSnapshot(conn, conn.Database, "aegis_rs"); err != nil || snap == nil {
		t.Fatalf("结构快照: %v", err)
	}
	if err := CheckSyntax(conn, "SELECT id FROM aegis_rs.orders"); err != nil {
		t.Errorf("语法预检(正确语句): %v", err)
	}
	if err := CheckSyntax(conn, "SELECT id FROM aegis_rs.orders WHERE"); err == nil {
		t.Error("语法预检应指出错误")
	}
}

// 函数与存储过程:对象列表与源码(没有 pg_get_functiondef,从 pg_proc 拼)。
func TestRedshift_Routines(t *testing.T) {
	conn, _, real := rsConn(t)
	objs, err := RealObjects(conn, "aegis_rs")
	if err != nil || !slices.Contains(objs.Functions, "f_add") {
		t.Fatalf("对象: %+v %v", objs, err)
	}
	// pg_proc_info 只有 Redshift 有;顶替的 PostgreSQL 上存储过程按函数列
	if real && !slices.Contains(objs.Procedures, "p_touch") {
		t.Errorf("存储过程: %+v", objs)
	}
	src, err := RealObjectSource(conn, "aegis_rs", "function", "f_add")
	if err != nil || !strings.Contains(src, "$1 + 1") || !strings.Contains(src, "LANGUAGE sql") {
		t.Fatalf("函数源码: %q %v", src, err)
	}
	if src, err = RealObjectSource(conn, "aegis_rs", "procedure", "p_touch"); err != nil || !strings.Contains(src, "PROCEDURE") {
		t.Fatalf("存储过程源码: %q %v", src, err)
	}
}

// 只读守卫与业务查询:库里只有 SQL 函数与存储过程时照常执行;库名全集给跨库检查。
func TestRedshift_ReadOnlyAndBizQuery(t *testing.T) {
	conn, admin, _ := rsConn(t)
	if ref, err := redshiftFuncRef(context.Background(), admin); err != nil || ref != nil {
		t.Fatalf("库里没有库外函数,不该拒绝: %+v %v", ref, err)
	}
	ro := WithReadOnlyGuard(context.Background())
	if r, err := RealRun(ro, conn, "SELECT aegis_rs.f_add(id) FROM aegis_rs.orders ORDER BY id", 10*time.Second); err != nil || len(r.Data) != 2 {
		t.Fatalf("守卫下的查询应照常: %+v %v", r, err)
	}
	res, err := RealBizQuery(context.Background(), conn, "SELECT id FROM aegis_rs.orders ORDER BY id", 100, 10*time.Second)
	if err != nil || len(res.Data) != 2 {
		t.Fatalf("业务查询: %+v %v", res, err)
	}
	dbs, err := RealDatabaseNames(conn)
	if err != nil || !slices.Contains(dbs, conn.Database) {
		t.Fatalf("库名: %v %v", dbs, err)
	}
	names, _, err := RealBizTables(conn, conn.Database)
	if err != nil || !(slices.Contains(names, "aegis_rs.orders") || slices.Contains(names, "orders")) {
		t.Fatalf("业务查询的表: %v %v", names, err)
	}
}

// 取消:PostgreSQL 协议的 CancelRequest。对面没有 pg_sleep(Redshift 的计算节点上没有)时跳过。
func TestRedshift_Cancel(t *testing.T) {
	conn, admin, _ := rsConn(t)
	if _, err := admin.Exec("SELECT pg_sleep(0)"); err != nil {
		t.Skipf("没有 pg_sleep: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	started := time.Now()
	if _, err := RealRun(ctx, conn, "SELECT pg_sleep(30)", time.Minute); err == nil || time.Since(started) > 10*time.Second {
		t.Fatalf("取消后应很快返回: %v after %s", err, time.Since(started))
	}
}
