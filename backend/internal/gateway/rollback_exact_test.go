package gateway

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"aegisdb/internal/model"
	"aegisdb/internal/rollback"
)

// 冲突检查按精确值比(#417):别人后来只改了大小写,回滚时也要当成"改过了"跳过,不覆盖。
func TestRollback_ConflictCheckIsExact(t *testing.T) {
	ok := func(*rollback.Snapshot) error { return nil }
	conns := rbConns(t)
	if ms, _ := msConnMaybe(t); ms != nil {
		conns["SQLServer"] = ms
	}
	for name, conn := range conns {
		t.Run(name, func(t *testing.T) {
			rawExec(t, conn, "DROP TABLE IF EXISTS rb_ci", "CREATE TABLE rb_ci (id INT PRIMARY KEY, v VARCHAR(16))", "INSERT INTO rb_ci VALUES (1, 'old')")
			ctx := context.Background()
			_, snap, err := RunWithRollbackSnapshot(ctx, conn, "UPDATE rb_ci SET v = 'new' WHERE id = 1", 100, 30*time.Second, ok)
			if err != nil || snap == nil {
				t.Fatal(err)
			}
			rawExec(t, conn, "UPDATE rb_ci SET v = 'NEW' WHERE id = 1") // 别人只改了大小写
			res, err := RunRollbackMany(ctx, conn, []*rollback.Snapshot{snap}, 30*time.Second)
			if err != nil || len(res[0].Skipped) != 1 {
				t.Fatalf("只改了大小写也应算改过、跳过: %+v %v", res, err)
			}
			if got := rbQuery(t, conn, "SELECT v FROM rb_ci WHERE id = 1"); got[0][0] != "NEW" {
				t.Errorf("别人的修改不该被覆盖: %v", got)
			}
		})
	}
}

// MySQL 系按做快照时的会话时区回滚(#417):快照在 +08:00 的会话里做,回滚在默认时区的新连接上执行,TIMESTAMP 不平移。
func TestRollbackMySQL_TimeZone(t *testing.T) {
	for name, conn := range rbConns(t) {
		if name == "PostgreSQL" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			rawExec(t, conn, "DROP TABLE IF EXISTS rb_tz", "CREATE TABLE rb_tz (id INT PRIMARY KEY, ts TIMESTAMP NULL)",
				"INSERT INTO rb_tz VALUES (1, '2026-12-10 08:00:00')")
			before := rbQuery(t, conn, "SELECT UNIX_TIMESTAMP(ts) FROM rb_tz WHERE id = 1")
			sess, err := OpenExecSession(conn)
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()
			ctx := WithExecSession(context.Background(), sess)
			if _, err := sess.db.ExecContext(ctx, "SET time_zone = '+08:00'"); err != nil {
				t.Fatal(err)
			}
			_, snap, err := RunWithRollbackSnapshot(ctx, conn, "DELETE FROM rb_tz WHERE id = 1", 100, 30*time.Second, func(*rollback.Snapshot) error { return nil })
			if err != nil || snap == nil {
				t.Fatal(err)
			}
			if _, err := RunRollbackMany(context.Background(), conn, []*rollback.Snapshot{snap}, 30*time.Second); err != nil {
				t.Fatal(err)
			}
			if got := rbQuery(t, conn, "SELECT UNIX_TIMESTAMP(ts) FROM rb_tz WHERE id = 1"); !rbSame(got, before) {
				t.Errorf("回滚后时间平移了: %v → %v", before, got)
			}
		})
	}
}

// msConnMaybe:设了 SQL Server 就给连接,没设返回 nil(不跳过整个用例)。
func msConnMaybe(t *testing.T) (*model.Connection, *sql.DB) {
	if os.Getenv("AEGISDB_TEST_MSSQL") == "" {
		return nil, nil
	}
	return msConn(t)
}
