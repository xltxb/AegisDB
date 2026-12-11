package gateway

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"aegisdb/internal/rollback"
)

// 专用会话(审批单、发布执行)里语句自己开了事务时不做快照,且不打断那个事务(#413)。
func TestRollbackSession_UserTxnNoSnapshot(t *testing.T) {
	ok := func(*rollback.Snapshot) error { return nil }
	for name, conn := range rbConns(t) {
		t.Run(name, func(t *testing.T) {
			rawExec(t, conn, "DROP TABLE IF EXISTS rb_stx", "CREATE TABLE rb_stx (id INT PRIMARY KEY, a INT)", "INSERT INTO rb_stx VALUES (1, 0)")
			sess, err := OpenExecSession(conn)
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()
			ctx := WithExecSession(context.Background(), sess)
			if _, err := sess.db.ExecContext(ctx, "BEGIN"); err != nil {
				t.Fatal(err)
			}
			_, _, err = RunWithRollbackSnapshot(ctx, conn, "UPDATE rb_stx SET a = 1 WHERE id = 1", 100, 30*time.Second, ok)
			var ns *NoSnapshotError
			if !errors.As(err, &ns) {
				t.Fatalf("会话在事务里时应算做不了快照: %v", err)
			}
			if _, err := sess.db.ExecContext(ctx, "ROLLBACK"); err != nil {
				t.Fatal(err)
			}
			// 收掉事务后照常做快照
			if _, snap, err := RunWithRollbackSnapshot(ctx, conn, "UPDATE rb_stx SET a = 2 WHERE id = 1", 100, 30*time.Second, ok); err != nil || snap == nil {
				t.Fatalf("事务收掉后应照常做快照: %v %v", snap, err)
			}
		})
	}
}

// PG 关掉 track_activities 时也认得出会话在事务里(#413)。需要超级用户权限,没有就跳过。
func TestRollbackPG_TxnDetectWithoutTrackActivities(t *testing.T) {
	conn, ok := rbConns(t)["PostgreSQL"]
	if !ok {
		t.Skip("没有 PG")
	}
	db, release, err := openConn(conn)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.ExecContext(ctx, "SET track_activities = off"); err != nil {
		t.Skipf("没有权限关 track_activities: %v", err)
	}
	defer func() { _, _ = c.ExecContext(ctx, "RESET track_activities") }()
	if in, err := connInTransaction(ctx, c, conn.Engine); err != nil || in {
		t.Fatalf("不在事务里: %v %v", in, err)
	}
	if _, err := c.ExecContext(ctx, "BEGIN"); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = c.ExecContext(ctx, "ROLLBACK") }()
	if in, err := connInTransaction(ctx, c, conn.Engine); err != nil || !in {
		t.Fatalf("BEGIN 之后应认出在事务里: %v %v", in, err)
	}
}

// 网关侧:COMMIT / ROLLBACK AND CHAIN 之后仍在事务里(#413)。
func TestTermTxn_AndChainStaysInTxn(t *testing.T) {
	for _, q := range []string{"COMMIT AND CHAIN", "rollback work and chain", "COMMIT AND CHAIN;"} {
		if !termTxChainRe.MatchString(q) {
			t.Errorf("%s 应算仍在事务里", q)
		}
	}
	for _, q := range []string{"COMMIT", "COMMIT AND NO CHAIN", "ROLLBACK"} {
		if termTxChainRe.MatchString(q) {
			t.Errorf("%s 不该算仍在事务里", q)
		}
	}
}

// SQL Server 做完快照后,会话的隔离级别恢复成原来的(#413)。
func TestRollbackMSSQL_RestoresIsolation(t *testing.T) {
	conn, _ := msConn(t)
	rawExec(t, conn, "DROP TABLE IF EXISTS rb_iso", "CREATE TABLE rb_iso (id INT PRIMARY KEY, a INT)", "INSERT INTO rb_iso VALUES (1, 0)")
	sess, err := OpenExecSession(conn)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	ctx := WithExecSession(context.Background(), sess)
	c, err := sess.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	level := func() int {
		var n int
		if err := c.QueryRowContext(ctx, "SELECT transaction_isolation_level FROM sys.dm_exec_sessions WHERE session_id = @@SPID").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := level()
	c.Close()
	if _, snap, err := RunWithRollbackSnapshot(ctx, conn, "UPDATE rb_iso SET a = 1 WHERE id = 1", 100, 30*time.Second, func(*rollback.Snapshot) error { return nil }); err != nil || snap == nil {
		t.Fatalf("%v %v", snap, err)
	}
	c, err = sess.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if after := level(); after != before {
		t.Errorf("隔离级别应恢复成 %d,实际 %d", before, after)
	}
}

// SQL Server 的独占会话(终端标签、执行会话)不在每条语句前重置连接(#415):事务、临时表跨得过下一条语句;
// 会话在事务里时也就认得出、不做快照。
func TestMSSQLSession_KeepsStateAcrossStatements(t *testing.T) {
	conn, _ := msConn(t)
	rawExec(t, conn, "DROP TABLE IF EXISTS rb_keep", "CREATE TABLE rb_keep (id INT PRIMARY KEY, v NVARCHAR(8))", "INSERT INTO rb_keep VALUES (1, N'a')")
	sess, err := OpenExecSession(conn)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	ctx := WithExecSession(context.Background(), sess)
	for _, q := range []string{"BEGIN TRAN", "UPDATE rb_keep SET v = N'b' WHERE id = 1"} {
		if _, err := sess.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// 会话在事务里:不做快照
	_, _, err = RunWithRollbackSnapshot(ctx, conn, "UPDATE rb_keep SET v = N'c' WHERE id = 1", 100, 30*time.Second, func(*rollback.Snapshot) error { return nil })
	var ns *NoSnapshotError
	if !errors.As(err, &ns) {
		t.Errorf("会话在事务里时应算做不了快照: %v", err)
	}
	if _, err := sess.db.ExecContext(ctx, "ROLLBACK TRAN"); err != nil {
		t.Fatalf("ROLLBACK TRAN 应找得到 BEGIN TRAN: %v", err)
	}
	if got := rbQuery(t, conn, "SELECT v FROM rb_keep WHERE id = 1"); got[0][0] != "a" {
		t.Errorf("回滚后应还是 a: %v", got)
	}
	// 临时表跨语句
	if _, err := sess.db.ExecContext(ctx, "CREATE TABLE #keep (n INT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.db.ExecContext(ctx, "INSERT INTO #keep VALUES (1)"); err != nil {
		t.Errorf("临时表应在下一条语句里还在: %v", err)
	}
}

// 快照路径超时时报的是超时(#424):驱动原样的报错(PG 的 canceling statement、Oracle 的 ORA-01013)包一层,
// 上层 errors.Is 得出 context.DeadlineExceeded。
func TestRollbackSnapshot_TimeoutIsReported(t *testing.T) {
	conn, ok := rbConns(t)["PostgreSQL"]
	if !ok {
		t.Skip("没有 PG")
	}
	rawExec(t, conn, "DROP TABLE IF EXISTS rb_slow", "CREATE TABLE rb_slow (id INT PRIMARY KEY, a INT)", "INSERT INTO rb_slow VALUES (1, 0)")
	// 另一条连接先锁住这一行:锁读等不到锁,超时
	db, release, err := openConn(conn)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx := context.Background()
	holder, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.ExecContext(ctx, "SELECT 1 FROM rb_slow WHERE id = 1 FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	_, _, err = RunWithRollbackSnapshot(ctx, conn, "UPDATE rb_slow SET a = 1 WHERE id = 1", 100, 300*time.Millisecond, func(*rollback.Snapshot) error { return nil })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("应认得出是超时: %v", err)
	}
}

// 网关侧的事务记号(#448):Oracle 的 PL/SQL 块(BEGIN … END; / DECLARE …)不算开事务;别的引擎的 BEGIN 照旧算。
func TestTermTxn_OraclePLSQLBlockIsNotTxn(t *testing.T) {
	lease := func() *termLease {
		ts := &termSession{opens: new(atomic.Int64)}
		ts.opens.Store(1)
		return &termLease{ts: ts}
	}
	for _, c := range []struct {
		engine, q string
		inTxn     bool
	}{
		{"Oracle 23ai", "BEGIN NULL; END;", false},
		{"Oracle 23ai", "DECLARE n NUMBER; BEGIN n := 1; END;", false},
		{"Oracle 23ai", "SAVEPOINT a", true},
		{"MySQL 8.0", "BEGIN", true},
		{"PostgreSQL 16", "BEGIN ISOLATION LEVEL SERIALIZABLE", true},
	} {
		l := lease()
		l.noteTermTxn(c.engine, c.q)
		if l.userTxn() != c.inTxn {
			t.Errorf("%s %q: 在事务里应为 %v", c.engine, c.q, c.inTxn)
		}
	}
}
