package gateway

// 新引擎的巡检采集、锁图、会话指纹与止血(#281)。连真实实例,没设对应的环境变量就跳过:
//
//	AEGISDB_TEST_TIDB=host:port/user[/password]       docker run -p 4000:4000 pingcap/tidb
//	AEGISDB_TEST_OCEANBASE=host:port/user[/password]  docker run -p 2881:2881 -e MODE=mini oceanbase/oceanbase-ce(user 形如 root@test)

import (
	"context"
	"database/sql"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/model"
)

func connFromEnv(t *testing.T, env, engine, database string) *model.Connection {
	t.Helper()
	v := os.Getenv(env)
	if v == "" {
		t.Skip("未设置 " + env + ",跳过")
	}
	p := strings.SplitN(v, "/", 3)
	hp := strings.SplitN(p[0], ":", 2)
	port, _ := strconv.Atoi(hp[1])
	c := &model.Connection{Name: env, Engine: engine, Host: hp[0], Port: port, Username: p[1], Database: database}
	if len(p) > 2 {
		c.Password = p[2]
	}
	return c
}

// inspectAndKill:造一个"持锁 → 等锁",采快照看锁图,取阻塞源指纹,终止它,再确认它没了。
func inspectAndKill(t *testing.T, conn *model.Connection, user string, setup []string, tbl string) *InspectSnapshot {
	t.Helper()
	return inspectAndKillBegin(t, conn, user, setup, tbl, "BEGIN")
}

func inspectAndKillBegin(t *testing.T, conn *model.Connection, user string, setup []string, tbl, begin string) *InspectSnapshot {
	t.Helper()
	old := inspectSlowSec
	inspectSlowSec = 1
	t.Cleanup(func() { inspectSlowSec = old })
	setup = append(setup, "DROP TABLE IF EXISTS "+tbl, "CREATE TABLE "+tbl+" (id int PRIMARY KEY, v varchar(20))",
		"INSERT INTO "+tbl+" VALUES (1, 'x')")
	done := holdLockBegin(t, conn, setup, begin, "UPDATE "+tbl+" SET v = '13800138000' WHERE id = 1", "UPDATE "+tbl+" SET v = 'b' WHERE id = 1")
	defer done()
	s, err := RealInspect(context.Background(), conn)
	if err != nil {
		t.Fatal(err)
	}
	if s.Version == "" || s.Connections == nil {
		t.Errorf("基础指标没采到: %+v", s)
	}
	if len(s.Blocked) == 0 || s.Blocked[0].Kind != "lock-wait" {
		t.Errorf("应看到等锁的会话: %+v skipped=%+v sessions=%+v edges=%+v", s.Blocked, s.Skipped, s.Sessions, s.LockEdges)
	}
	assertLockGraphUser(t, s, user)
	root := s.LockEdges[0].Blocker
	p, err := RealSessionPrint(context.Background(), conn, root)
	if err != nil || !p.Exists || p.Blocked != 1 || p.User != user || p.TrxSec < 1 || p.System {
		t.Fatalf("阻塞源指纹: %v %+v", err, p)
	}
	if err := RealKillSession(context.Background(), conn, root); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		p, err = RealSessionPrint(context.Background(), conn, root)
		if err == nil && !p.Exists && p.Blocked == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("终止之后不该还在: %v %+v", err, p)
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Logf("skipped: %+v; health %+v; topSQL %d; took %dms", s.Skipped, s.Health, len(s.TopSQL), s.TookMs)
	return s
}

func TestRealInspect_TiDB(t *testing.T) {
	conn := connFromEnv(t, "AEGISDB_TEST_TIDB", "TiDB 7.5", "")
	s := inspectAndKill(t, conn, strings.SplitN(conn.Username, "@", 2)[0], []string{"CREATE DATABASE IF NOT EXISTS insp_it"}, "insp_it.k")
	if s.Dialect != "tidb" || s.UptimeSec == nil || s.ReadOnly == nil {
		t.Errorf("TiDB 指标: %+v", s)
	}
	var idle bool
	for _, x := range s.Sessions {
		idle = idle || x.Kind == "idle-trx"
	}
	if !idle {
		t.Errorf("持锁的会话在事务中空闲: %+v", s.Sessions)
	}
	if len(s.TopSQL) == 0 {
		t.Error("应有语句统计")
	}
}

// 执行计划:跑一条全表扫描的 SELECT,按语句统计里它的摘要取计划,还原成树并标出全表扫描。
func explainTopSQL(t *testing.T, conn *model.Connection, setup []string, query, marker string) *ExplainResult {
	t.Helper()
	rawExec(t, conn, setup...)
	for range 30 {
		rawExec(t, conn, query)
	}
	s, err := RealInspect(context.Background(), conn)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range s.TopSQL {
		if l := strings.ToLower(q.SQL); strings.HasPrefix(l, "select") && strings.Contains(l, marker) && q.Digest != "" {
			res, err := RealExplainDigest(context.Background(), conn, q.Digest)
			if err != nil {
				t.Fatalf("取计划: %v", err)
			}
			return res
		}
	}
	t.Fatalf("语句统计里没找到 %q: %+v", marker, s.TopSQL)
	return nil
}

// explainDigest:按摘要直接取计划(测试语句太快、挤不进前 10 时用)。
func explainDigest(t *testing.T, conn *model.Connection, digestSQL string) *ExplainResult {
	t.Helper()
	drv, dsn, _ := engineDriver(conn)
	db, err := sql.Open(drv, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var dg string
	if err := db.QueryRow(digestSQL).Scan(&dg); err != nil {
		t.Fatalf("找摘要: %v", err)
	}
	res, err := RealExplainDigest(context.Background(), conn, dg)
	if err != nil {
		t.Fatalf("取计划: %v", err)
	}
	return res
}

func hasWarn(n *PlanNode, w string) bool {
	if n == nil {
		return false
	}
	for _, x := range n.Warn {
		if x == w {
			return true
		}
	}
	for _, c := range n.Children {
		if hasWarn(c, w) {
			return true
		}
	}
	return false
}

func TestRealExplain_TiDB(t *testing.T) {
	conn := connFromEnv(t, "AEGISDB_TEST_TIDB", "TiDB 7.5", "")
	res := explainTopSQL(t, conn, []string{"CREATE DATABASE IF NOT EXISTS insp_it", "DROP TABLE IF EXISTS insp_it.e",
		"CREATE TABLE insp_it.e (id int PRIMARY KEY, phone varchar(20))"},
		"SELECT * FROM insp_it.e WHERE phone = '13800138000'", "phone")
	if res.Plan == nil || !hasWarn(res.Plan, "full-scan") || res.Plan.Op == "plan" {
		t.Fatalf("计划: %+v", res.Plan)
	}
	t.Logf("plan root %s, sql %s", res.Plan.Op, res.SQL)
}

func TestRealInspect_OceanBase(t *testing.T) {
	conn := connFromEnv(t, "AEGISDB_TEST_OCEANBASE", "OceanBase 4.2", "")
	s := inspectAndKill(t, conn, strings.SplitN(conn.Username, "@", 2)[0], []string{"CREATE DATABASE IF NOT EXISTS insp_it"}, "insp_it.k")
	if s.Dialect != "oceanbase" || s.ReadOnly == nil {
		t.Errorf("OceanBase 指标: %+v", s)
	}
}

func TestRealExplain_OceanBase(t *testing.T) {
	conn := connFromEnv(t, "AEGISDB_TEST_OCEANBASE", "OceanBase 4.2", "")
	rawExec(t, conn, "CREATE DATABASE IF NOT EXISTS insp_it", "DROP TABLE IF EXISTS insp_it.e",
		"CREATE TABLE insp_it.e (id int PRIMARY KEY, phone varchar(20))", "SELECT * FROM insp_it.e WHERE phone = '13800138000'")
	res := explainDigest(t, conn, `SELECT SQL_ID FROM oceanbase.GV$OB_PLAN_CACHE_PLAN_STAT WHERE QUERY_SQL LIKE '%insp_it.e WHERE phone%' LIMIT 1`)
	if res.Plan == nil || !hasWarn(res.Plan, "full-scan") {
		t.Fatalf("计划: %+v", res.Plan)
	}
}

// AEGISDB_TEST_MSSQL_INSPECT=host:port/user/password(用 master 建 insp_it 库)
func TestRealInspect_MSSQL(t *testing.T) {
	conn := connFromEnv(t, "AEGISDB_TEST_MSSQL_INSPECT", "SQL Server 2022", "master")
	rawExec(t, conn, "IF DB_ID('insp_it') IS NULL CREATE DATABASE insp_it")
	conn.Database = "insp_it"
	s := inspectAndKillBegin(t, conn, conn.Username, nil, "dbo.k", "BEGIN TRANSACTION")
	if s.Dialect != "mssql" || s.UptimeSec == nil || s.CacheHitPct == nil || s.ReadOnly == nil {
		t.Errorf("SQL Server 指标: %+v", s)
	}
	var idle bool
	for _, x := range s.Sessions {
		idle = idle || x.Kind == "idle-trx"
	}
	if !idle {
		t.Errorf("持锁的会话在事务中空闲: %+v", s.Sessions)
	}
}

func TestRealExplain_MSSQL(t *testing.T) {
	conn := connFromEnv(t, "AEGISDB_TEST_MSSQL_INSPECT", "SQL Server 2022", "master")
	rawExec(t, conn, "IF DB_ID('insp_it') IS NULL CREATE DATABASE insp_it")
	conn.Database = "insp_it"
	rawExec(t, conn, "DROP TABLE IF EXISTS dbo.e", "CREATE TABLE dbo.e (id int PRIMARY KEY, phone varchar(20))",
		"SELECT * FROM dbo.e WHERE phone = '13800138000'")
	res := explainDigest(t, conn, `SELECT TOP 1 CONVERT(varchar(34), qs.query_hash, 1) FROM sys.dm_exec_query_stats qs
		CROSS APPLY sys.dm_exec_sql_text(qs.sql_handle) t WHERE t.text LIKE '%[[]phone]%' AND t.text LIKE '%[[]e]%' AND t.text NOT LIKE '%dm_exec%'`)
	if res.Plan == nil || !hasWarn(res.Plan, "full-scan") || res.Plan.Op == "" {
		t.Fatalf("计划: %+v", res.Plan)
	}
	t.Logf("plan root %s / %+v", res.Plan.Op, res.Plan.Children)
}

// AEGISDB_TEST_ORACLE_INSPECT=host:port/user/password(库名固定 FREEPDB1;账号要有 SELECT_CATALOG_ROLE、ALTER SYSTEM)。
// go-ora 在显式事务外逐条自动提交,所以持锁的一方用 BeginTx。
func TestRealInspect_Oracle(t *testing.T) {
	conn := connFromEnv(t, "AEGISDB_TEST_ORACLE_INSPECT", "Oracle", "FREEPDB1")
	old := inspectSlowSec
	inspectSlowSec = 1
	t.Cleanup(func() { inspectSlowSec = old })
	rawExec(t, conn, "DROP TABLE IF EXISTS insp_k", "CREATE TABLE insp_k (id int PRIMARY KEY, v varchar2(20))", "INSERT INTO insp_k VALUES (1, 'x')")
	drv, dsn, _ := engineDriver(conn)
	db, err := sql.Open(drv, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE insp_k SET v = '13800138000' WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _, _ = db.ExecContext(ctx, "UPDATE insp_k SET v = 'b' WHERE id = 1"); close(done) }()
	time.Sleep(2500 * time.Millisecond)

	s, err := RealInspect(context.Background(), conn)
	if err != nil {
		t.Fatal(err)
	}
	if s.Dialect != "oracle" || s.Version == "" || s.UptimeSec == nil || s.Connections == nil || s.CacheHitPct == nil || s.ReadOnly == nil {
		t.Errorf("Oracle 指标: %+v skipped=%+v", s, s.Skipped)
	}
	if len(s.Blocked) == 0 {
		t.Errorf("应看到等锁的会话: %+v skipped=%+v", s.Blocked, s.Skipped)
	}
	user := strings.ToUpper(conn.Username)
	assertLockGraphUser(t, s, user)
	root := s.LockEdges[0].Blocker
	if !strings.Contains(root, ",") || s.LockEdges[0].Object != user+".INSP_K" {
		t.Errorf("会话号应是 sid,serial#、对象是表: %+v", s.LockEdges[0])
	}
	p, err := RealSessionPrint(context.Background(), conn, root)
	if err != nil || !p.Exists || p.Blocked != 1 || p.User != user || p.TrxSec < 1 || p.System {
		t.Fatalf("阻塞源指纹: %v %+v", err, p)
	}
	stmt, _ := KillStatement(conn.Engine, root)
	if !strings.HasPrefix(stmt, "ALTER SYSTEM KILL SESSION '") {
		t.Errorf("止血语句: %s", stmt)
	}
	if err := RealKillSession(context.Background(), conn, root); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("终止阻塞源之后,等锁的语句应能继续")
	}
	p, err = RealSessionPrint(context.Background(), conn, root)
	if err != nil || p.Exists {
		t.Errorf("终止之后不该还在: %v %+v", err, p)
	}
	_ = tx.Rollback()
	for _, bad := range []string{"12", "12,34; DROP", "a,b"} {
		if _, err := KillStatement(conn.Engine, bad); err != ErrBadSessionID {
			t.Errorf("%q 应被拒: %v", bad, err)
		}
	}
	t.Logf("skipped: %+v; health %+v; topSQL %d; took %dms", s.Skipped, s.Health, len(s.TopSQL), s.TookMs)
}

func TestRealExplain_Oracle(t *testing.T) {
	conn := connFromEnv(t, "AEGISDB_TEST_ORACLE_INSPECT", "Oracle", "FREEPDB1")
	rawExec(t, conn, "DROP TABLE IF EXISTS insp_e", "CREATE TABLE insp_e (id int PRIMARY KEY, phone varchar2(20))",
		"SELECT * FROM insp_e WHERE phone = '13800138000'")
	res := explainDigest(t, conn, `SELECT sql_id FROM v$sqlarea WHERE sql_text LIKE 'SELECT * FROM insp_e WHERE phone%' AND ROWNUM = 1`)
	if res.Plan == nil || !hasWarn(res.Plan, "full-scan") {
		t.Fatalf("计划: %+v", res.Plan)
	}
	t.Logf("plan root %s / children %d", res.Plan.Op, len(res.Plan.Children))
}
