package gateway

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

// 巡检采集(.scratch/db-inspect)。连真实库(AEGISDB_TEST_MYSQL / AEGISDB_TEST_PG),没设就跳过。

func inspectPG(t *testing.T) *model.Connection {
	t.Helper()
	v := os.Getenv("AEGISDB_TEST_PG")
	if v == "" {
		t.Skip("未设置 AEGISDB_TEST_PG,跳过")
	}
	parts := strings.SplitN(v, "/", 3)
	hp := strings.SplitN(parts[0], ":", 2)
	port, _ := strconv.Atoi(hp[1])
	return &model.Connection{Name: "pg-inspect", Engine: "PostgreSQL 16", Host: hp[0], Port: port, Username: parts[1], Password: parts[2], Database: "postgres"}
}

// holdLock 在一个连接里开事务锁住一行,再让另一个连接去改同一行而等锁;返回收尾函数。
func holdLock(t *testing.T, conn *model.Connection, setup []string, lock, wait string) func() {
	t.Helper()
	return holdLockBegin(t, conn, setup, "BEGIN", lock, wait)
}

// holdLockBegin 同 holdLock,开事务的语句由调用方给(T-SQL 是 BEGIN TRANSACTION)。
func holdLockBegin(t *testing.T, conn *model.Connection, setup []string, begin, lock, wait string) func() {
	t.Helper()
	rawExec(t, conn, setup...)
	drv, dsn, _ := engineDriver(conn)
	dsn = strings.Replace(dsn, "sslmode=require", "sslmode=disable", 1)
	db, err := sql.Open(drv, dsn)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	holder, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.ExecContext(ctx, begin); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.ExecContext(ctx, lock); err != nil {
		t.Fatal(err)
	}
	waiter, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _, _ = waiter.ExecContext(ctx, wait); close(done) }()
	time.Sleep(2500 * time.Millisecond) // 过 1 秒的门槛
	return func() {
		_, _ = holder.ExecContext(context.Background(), "ROLLBACK")
		<-done
		cancel()
		holder.Close()
		waiter.Close()
		db.Close()
	}
}

func TestRealInspect_MySQL(t *testing.T) {
	conn := tcMySQL(t)
	old := inspectSlowSec
	inspectSlowSec = 1
	t.Cleanup(func() { inspectSlowSec = old })
	done := holdLock(t, conn,
		[]string{"CREATE DATABASE IF NOT EXISTS insp_it", "DROP TABLE IF EXISTS insp_it.t", "DROP TABLE IF EXISTS insp_it.nopk",
			"CREATE TABLE insp_it.t (id INT PRIMARY KEY, v VARCHAR(20))", "CREATE TABLE insp_it.nopk (a INT)",
			"INSERT INTO insp_it.t VALUES (1, 'x')"},
		"UPDATE insp_it.t SET v = '13800138000' WHERE id = 1",
		"UPDATE insp_it.t SET v = 'y' WHERE id = 1")
	defer done()

	s, err := RealInspect(context.Background(), conn)
	if err != nil {
		t.Fatal(err)
	}
	if s.Family != "mysql" || s.Version == "" || s.UptimeSec == nil || s.Connections == nil || s.MaxConnections == nil || s.CacheHitPct == nil {
		t.Fatalf("基础指标没采到: %+v", s)
	}
	if len(s.Blocked) == 0 || s.Blocked[0].Kind != "lock-wait" {
		t.Errorf("应看到等锁的会话: %+v", s.Blocked)
	}
	var trx bool
	for _, x := range s.Sessions {
		trx = trx || x.Kind == "trx"
	}
	if !trx {
		t.Errorf("应看到长事务: %+v", s.Sessions)
	}
	assertLockGraph(t, s)
	if !slices.Contains(s.NoPKTables, "insp_it.nopk") || slices.Contains(s.NoPKTables, "insp_it.t") {
		t.Errorf("无主键表: %v", s.NoPKTables)
	}
	if len(s.Tables) == 0 {
		t.Error("应有大表列表")
	}
	t.Logf("skipped: %+v; topSQL %d; took %dms", s.Skipped, len(s.TopSQL), s.TookMs)
}

func TestRealInspect_Postgres(t *testing.T) {
	conn := inspectPG(t)
	old := inspectSlowSec
	inspectSlowSec = 1
	t.Cleanup(func() { inspectSlowSec = old })
	done := holdLock(t, conn,
		[]string{"DROP TABLE IF EXISTS insp_it_t", "DROP TABLE IF EXISTS insp_it_nopk",
			"CREATE TABLE insp_it_t (id int PRIMARY KEY, v text)", "CREATE TABLE insp_it_nopk (a int)",
			"INSERT INTO insp_it_t VALUES (1, 'x')"},
		"UPDATE insp_it_t SET v = '13800138000' WHERE id = 1",
		"UPDATE insp_it_t SET v = 'y' WHERE id = 1")
	defer done()

	s, err := RealInspect(context.Background(), conn)
	if err != nil {
		t.Fatal(err)
	}
	if s.Family != "postgres" || s.Version == "" || s.UptimeSec == nil || s.Connections == nil || s.MaxConnections == nil ||
		s.CacheHitPct == nil || s.XIDAge == nil || s.ReadOnly == nil || *s.ReadOnly {
		t.Fatalf("基础指标没采到: %+v", s)
	}
	if len(s.Blocked) == 0 || s.Blocked[0].Blockers == "" {
		t.Errorf("应看到被阻塞的会话及阻塞者: %+v", s.Blocked)
	}
	var idle bool
	for _, x := range s.Sessions {
		idle = idle || x.Kind == "idle-trx"
	}
	if !idle {
		t.Errorf("持锁的会话在事务中空闲: %+v", s.Sessions)
	}
	assertLockGraph(t, s)
	if !slices.Contains(s.NoPKTables, "public.insp_it_nopk") || slices.Contains(s.NoPKTables, "public.insp_it_t") {
		t.Errorf("无主键表: %v", s.NoPKTables)
	}
	if len(s.Databases) == 0 {
		t.Error("应有库大小")
	}
	t.Logf("skipped: %+v; took %dms", s.Skipped, s.TookMs)
}

// 不支持的引擎在采集之前就被拒。
func TestRealInspect_UnsupportedEngine(t *testing.T) {
	_, err := RealInspect(context.Background(), &model.Connection{Engine: "ClickHouse", Host: "x", Username: "u", Password: "p"})
	if !IsFeatureErr(err) {
		t.Fatalf("ClickHouse 应按能力矩阵拒绝: %v", err)
	}
}

// 锁等待图:一条"等待者 → 阻塞者"的边,两端的会话都有详情(账号、客户端),都不是系统线程。
func assertLockGraph(t *testing.T, s *InspectSnapshot) { assertLockGraphUser(t, s, "it") }

func assertLockGraphUser(t *testing.T, s *InspectSnapshot, user string) {
	t.Helper()
	if len(s.LockEdges) == 0 {
		t.Fatalf("应有锁等待边: %+v skipped=%+v", s.LockEdges, s.Skipped)
	}
	e := s.LockEdges[0]
	if e.Waiter == e.Blocker || e.Object == "" || e.LockMode == "" {
		t.Errorf("边: %+v", e)
	}
	nodes := map[string]InspectLockNode{}
	for _, n := range s.LockNodes {
		nodes[n.ID] = n
	}
	for _, id := range []string{e.Waiter, e.Blocker} {
		n, ok := nodes[id]
		if !ok || n.User != user || n.System {
			t.Errorf("会话 %s 的详情: %+v (all %+v)", id, n, s.LockNodes)
		}
	}
	if nodes[e.Blocker].TrxSec < 1 {
		t.Errorf("阻塞者的事务时长: %+v", nodes[e.Blocker])
	}
}

// 二期止血:现场指纹认得出阻塞源;终止它之后,等锁的会话能继续。
func TestRealSessionPrintAndKill(t *testing.T) {
	for _, tc := range []struct {
		name string
		conn func(*testing.T) *model.Connection
		tbl  string
	}{
		{"mysql", tcMySQL, "insp_it.k"},
		{"postgres", inspectPG, "insp_it_k"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := tc.conn(t)
			setup := []string{"DROP TABLE IF EXISTS " + tc.tbl, "CREATE TABLE " + tc.tbl + " (id int PRIMARY KEY, v varchar(20))", "INSERT INTO " + tc.tbl + " VALUES (1, 'x')"}
			if tc.name == "mysql" {
				setup = append([]string{"CREATE DATABASE IF NOT EXISTS insp_it"}, setup...)
			}
			done := holdLock(t, conn, setup, "UPDATE "+tc.tbl+" SET v = 'a' WHERE id = 1", "UPDATE "+tc.tbl+" SET v = 'b' WHERE id = 1")
			defer done()
			s, err := RealInspect(context.Background(), conn)
			if err != nil || len(s.LockEdges) == 0 {
				t.Fatalf("锁图: %v %+v", err, s)
			}
			root := s.LockEdges[0].Blocker
			p, err := RealSessionPrint(context.Background(), conn, root)
			if err != nil || !p.Exists || p.Blocked != 1 || p.User != "it" || p.TrxSec < 1 || p.System {
				t.Fatalf("阻塞源指纹: %v %+v", err, p)
			}
			if err := RealKillSession(context.Background(), conn, root); err != nil {
				t.Fatal(err)
			}
			time.Sleep(500 * time.Millisecond)
			p, err = RealSessionPrint(context.Background(), conn, root)
			if err != nil || p.Exists || p.Blocked != 0 {
				t.Fatalf("终止之后不该还在: %v %+v", err, p)
			}
			if _, err := KillStatement(conn.Engine, "1; DROP TABLE x"); err != ErrBadSessionID {
				t.Errorf("会话号只认整数: %v", err)
			}
		})
	}
}
