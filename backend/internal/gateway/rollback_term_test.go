package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/rollback"
)

// 终端标签页里的回滚快照(#391):用户自己开了事务(或关了自动提交)时不做快照 —— 我们另开事务会把它提交掉;
// 用户收了事务之后恢复。快照照样落在这个标签的连接上。
func TestRollbackSnapshot_TerminalSessionTxn(t *testing.T) {
	for name, conn := range rbConns(t) {
		t.Run(name, func(t *testing.T) {
			rawExec(t, conn, "DROP TABLE IF EXISTS rb_term", "CREATE TABLE rb_term (id INT PRIMARY KEY, v VARCHAR(8))",
				"INSERT INTO rb_term VALUES (1, 'a'), (2, 'b')")
			id := fmt.Sprintf("rbterm-%d", time.Now().UnixNano())
			ctx := WithTermSession(context.Background(), 1, id)
			defer CloseTermSession(1, id)
			run := func(q string) {
				t.Helper()
				if _, err := RealRun(ctx, conn, q, 30*time.Second); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			ok := func(*rollback.Snapshot) error { return nil }
			var ns *NoSnapshotError
			snapshot := func(q string) error {
				_, _, err := RunWithRollbackSnapshot(ctx, conn, q, 100, 30*time.Second, ok)
				return err
			}

			// 没有用户事务:照常做快照
			if err := snapshot("UPDATE rb_term SET v = 'x' WHERE id = 1"); err != nil {
				t.Fatalf("没有用户事务时应能做快照: %v", err)
			}
			// 用户 BEGIN 了(还没发任何语句):不做快照
			run("BEGIN")
			if err := snapshot("UPDATE rb_term SET v = 'y' WHERE id = 1"); !errors.As(err, &ns) || !strings.Contains(ns.Reason, "事务") {
				t.Fatalf("BEGIN 之后应不做快照: %v", err)
			}
			run("UPDATE rb_term SET v = 'z' WHERE id = 2")
			run("ROLLBACK")
			if got := rbQuery(t, conn, "SELECT v FROM rb_term WHERE id = 2"); got[0][0] != "b" {
				t.Fatalf("用户的 ROLLBACK 应撤销事务里的改动(说明没被我们提交掉): %v", got)
			}
			// 收了事务:恢复
			if err := snapshot("UPDATE rb_term SET v = 'w' WHERE id = 1"); err != nil {
				t.Fatalf("ROLLBACK 之后应恢复做快照: %v", err)
			}
			if name != "PostgreSQL" {
				run("SET autocommit = 0")
				if err := snapshot("UPDATE rb_term SET v = 'v' WHERE id = 1"); !errors.As(err, &ns) {
					t.Fatalf("关了自动提交应不做快照: %v", err)
				}
				run("SET autocommit = 1")
				if err := snapshot("UPDATE rb_term SET v = 'u' WHERE id = 1"); err != nil {
					t.Fatalf("开回自动提交后应恢复: %v", err)
				}
			}
		})
	}
}

// 数据库侧的检查单独成立(#391):网关没记下事务控制语句(比如在存储过程里开的),数据库侧也查得出来。
func TestConnInTransaction(t *testing.T) {
	for name, conn := range rbConns(t) {
		t.Run(name, func(t *testing.T) {
			rawExec(t, conn, "DROP TABLE IF EXISTS rb_intx", "CREATE TABLE rb_intx (id INT PRIMARY KEY)")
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
			if in, err := connInTransaction(ctx, c, conn.Engine); err != nil || in {
				t.Fatalf("空闲连接不该判成在事务里: %v %v", in, err)
			}
			if _, err := c.ExecContext(ctx, "BEGIN"); err != nil {
				t.Fatal(err)
			}
			if _, err := c.ExecContext(ctx, "INSERT INTO rb_intx VALUES (1)"); err != nil {
				t.Fatal(err)
			}
			if in, err := connInTransaction(ctx, c, conn.Engine); err != nil || !in {
				t.Errorf("BEGIN 并写过之后应判成在事务里: %v %v", in, err)
			}
			_, _ = c.ExecContext(ctx, "ROLLBACK")
			if in, err := connInTransaction(ctx, c, conn.Engine); err != nil || in {
				t.Errorf("ROLLBACK 之后不该在事务里: %v %v", in, err)
			}
			// 只发了 BEGIN、还没发语句:MySQL / MariaDB / PG 数据库侧也认得出(TiDB 的事务懒启动,靠网关侧的记录)
			if name != "TiDB" {
				if _, err := c.ExecContext(ctx, "BEGIN"); err != nil {
					t.Fatal(err)
				}
				if in, err := connInTransaction(ctx, c, conn.Engine); err != nil || !in {
					t.Errorf("只发了 BEGIN 也应判成在事务里: %v %v", in, err)
				}
				_, _ = c.ExecContext(ctx, "ROLLBACK")
			}
		})
	}
}
