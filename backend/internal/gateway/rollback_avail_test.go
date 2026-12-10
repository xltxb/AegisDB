package gateway

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/rollback"
)

// 快照可用性(#403):落盘失败按"做不了快照"处理且语句没有生效;值没变的 UPDATE 不留快照;
// 超过字节上限按"做不了快照"处理。
func TestRollbackSnapshot_Availability(t *testing.T) {
	for name, conn := range rbConns(t) {
		t.Run(name, func(t *testing.T) {
			rawExec(t, conn, "DROP TABLE IF EXISTS rb_av", "CREATE TABLE rb_av (id INT PRIMARY KEY, v VARCHAR(64))",
				"INSERT INTO rb_av VALUES (1, 'a'), (2, 'b')")
			ctx := context.Background()
			ok := func(*rollback.Snapshot) error { return nil }

			// 1. 落盘失败
			fail := func(*rollback.Snapshot) error { return errors.New("disk full") }
			_, _, err := RunWithRollbackSnapshot(ctx, conn, "UPDATE rb_av SET v = 'x' WHERE id = 1", 100, 30*time.Second, fail)
			var ns *NoSnapshotError
			if !errors.As(err, &ns) {
				t.Fatalf("落盘失败应算做不了快照: %v", err)
			}
			if got := rbQuery(t, conn, "SELECT v FROM rb_av WHERE id = 1"); got[0][0] != "a" {
				t.Fatalf("落盘失败时语句不该生效: %v", got)
			}

			// 2. 值没变:不留快照,照常执行
			_, snap, err := RunWithRollbackSnapshot(ctx, conn, "UPDATE rb_av SET v = v WHERE id <= 2", 100, 30*time.Second, ok)
			if err != nil || snap != nil {
				t.Fatalf("值没变的 UPDATE 不该留快照: %v %v", snap, err)
			}
			// 只有一行变了:快照里只剩那一行
			_, snap, err = RunWithRollbackSnapshot(ctx, conn, "UPDATE rb_av SET v = 'b' WHERE id <= 2", 100, 30*time.Second, ok)
			if err != nil || snap == nil || len(snap.Pre) != 1 || len(snap.Post) != 1 {
				t.Fatalf("只应留下值变了的那一行: %+v %v", snap, err)
			}

			// 3. 字节上限
			old := rbMaxSnapshotBytes
			rbMaxSnapshotBytes = 16
			defer func() { rbMaxSnapshotBytes = old }()
			_, _, err = RunWithRollbackSnapshot(ctx, conn, "UPDATE rb_av SET v = 'zzzzzzzzzzzzzzzzzzzzzz' WHERE id <= 2", 100, 30*time.Second, ok)
			if !errors.As(err, &ns) {
				t.Fatalf("超过字节上限应算做不了快照: %v", err)
			}
			if got := rbQuery(t, conn, "SELECT v FROM rb_av WHERE id = 2"); got[0][0] != "b" {
				t.Fatalf("超过上限时语句不该生效: %v", got)
			}
		})
	}
}

// PG 不加引号的大写表名(#407):快照记的是小写的真名,回滚找得到表。
func TestRollbackPG_UnquotedUpperTable(t *testing.T) {
	conn, ok := rbConns(t)["PostgreSQL"]
	if !ok {
		t.Skip("没有 PG")
	}
	rawExec(t, conn, "DROP TABLE IF EXISTS rb_up", "CREATE TABLE rb_up (id INT PRIMARY KEY, a INT)", "INSERT INTO rb_up VALUES (1, 1)")
	ctx := context.Background()
	_, snap, err := RunWithRollbackSnapshot(ctx, conn, "UPDATE RB_UP SET a = 5 WHERE id = 1", 100, 30*time.Second, func(*rollback.Snapshot) error { return nil })
	if err != nil || snap == nil || snap.Table != "rb_up" {
		t.Fatalf("%+v %v", snap, err)
	}
	if _, err := RunRollbackMany(ctx, conn, []*rollback.Snapshot{snap}, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	if got := rbQuery(t, conn, "SELECT a FROM rb_up WHERE id = 1"); got[0][0] != "1" {
		t.Fatalf("回滚后应恢复: %v", got)
	}
}

// PG 字符串里有反斜杠时核对 standard_conforming_strings(#407):会话里关掉了就不做快照,原语句不执行。
func TestRollbackPG_BackslashNeedsSCS(t *testing.T) {
	conn, ok := rbConns(t)["PostgreSQL"]
	if !ok {
		t.Skip("没有 PG")
	}
	rawExec(t, conn, "DROP TABLE IF EXISTS rb_scs", "CREATE TABLE rb_scs (id INT PRIMARY KEY, a TEXT)",
		"INSERT INTO rb_scs VALUES (1, 'x'), (2, 'y')", "DROP TABLE IF EXISTS rb_scs_log", "CREATE TABLE rb_scs_log (n INT)")
	sess, err := OpenExecSession(conn)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	ctx := WithExecSession(context.Background(), sess)
	if _, err := sess.db.ExecContext(ctx, "SET standard_conforming_strings = off"); err != nil {
		t.Fatal(err)
	}
	stmt := `UPDATE rb_scs SET a = 'z' WHERE id = 1 OR 'x' = '\''; INSERT INTO rb_scs_log VALUES (1); --'`
	_, _, err = RunWithRollbackSnapshot(ctx, conn, stmt, 100, 30*time.Second, func(*rollback.Snapshot) error { return nil })
	var ns *NoSnapshotError
	if !errors.As(err, &ns) {
		t.Fatalf("standard_conforming_strings 关着时应算做不了快照: %v", err)
	}
	if got := rbQuery(t, conn, "SELECT COUNT(*) FROM rb_scs_log"); got[0][0] != "0" {
		t.Fatalf("锁读里不该执行第二条语句: %v", got)
	}
}

// 回滚结果里列出的跳过行主键按脱敏规则打码(#409);规则表名带 schema 也认。
func TestRollbackMany_MasksSkippedKeys(t *testing.T) {
	for name, conn := range rbConns(t) {
		t.Run(name, func(t *testing.T) {
			rawExec(t, conn, "DROP TABLE IF EXISTS rb_mk2", "CREATE TABLE rb_mk2 (phone VARCHAR(20) PRIMARY KEY, v VARCHAR(8))",
				"INSERT INTO rb_mk2 VALUES ('13800001111', 'a')")
			ctx := context.Background()
			_, snap, err := RunWithRollbackSnapshot(ctx, conn, "DELETE FROM rb_mk2 WHERE phone = '13800001111'", 100, 30*time.Second, func(*rollback.Snapshot) error { return nil })
			if err != nil || snap == nil {
				t.Fatal(err)
			}
			rawExec(t, conn, "INSERT INTO rb_mk2 VALUES ('13800001111', 'b')") // 制造冲突:回滚时跳过
			rules := []SensitiveRule{{Table: "public.rb_mk2", Column: "phone", Style: MaskFull}}
			res, err := RunRollbackMany(ctx, conn, []*rollback.Snapshot{snap}, 30*time.Second, rules...)
			if err != nil || len(res[0].Skipped) != 1 {
				t.Fatalf("%+v %v", res, err)
			}
			if strings.Contains(res[0].Skipped[0], "13800001111") {
				t.Errorf("跳过行的主键应打码: %s", res[0].Skipped[0])
			}
		})
	}
}

// UPDATE 执行后的核对(#411):解析出的条件和实际执行的改到的行不同(改了别的行、行数相同)时,核对得出来。
// 这里直接拿一份条件不同的计划去跑,模拟解析与服务器理解不一致。
func TestRollbackUpdate_VerifiesActualRows(t *testing.T) {
	for name, conn := range rbConns(t) {
		t.Run(name, func(t *testing.T) {
			rawExec(t, conn, "DROP TABLE IF EXISTS rb_vf", "CREATE TABLE rb_vf (id INT PRIMARY KEY, a INT)", "INSERT INTO rb_vf VALUES (1, 0), (2, 0)")
			plan, err := RollbackPlan(conn.Engine, "UPDATE rb_vf SET a = 1 WHERE id = 1")
			if err != nil {
				t.Fatal(err)
			}
			db, release, err := openConn(conn)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			ctx := context.Background()
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			r := rbRun{ctx: ctx, tx: tx, engine: conn.Engine, plan: plan}
			if _, _, err := r.run("UPDATE rb_vf SET a = 1 WHERE id = 2", 100); err == nil {
				t.Fatal("实际改到的不是锁读出的行,核对应失败")
			}
		})
	}
}
