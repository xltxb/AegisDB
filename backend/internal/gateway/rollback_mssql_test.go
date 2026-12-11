package gateway

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/rollback"
)

// SQL Server 的回滚快照(#399,真实 SQL Server 2022):UPDATE / DELETE / INSERT(VALUES 与 SELECT)做快照,倒序回滚后
// 与执行前一致;计算列、rowversion 不写不改;标识列插回用 IDENTITY_INSERT;uniqueidentifier、decimal、datetime2、
// varbinary、NULL;冲突行跳过;一批里没写分号的第二条、带触发器的 INSERT、xml 列的表不做快照,原语句不执行。
func TestRollback_MSSQL(t *testing.T) {
	conn, _ := msConn(t)
	ok := func(*rollback.Snapshot) error { return nil }
	ctx := context.Background()
	rawExec(t, conn,
		"DROP TABLE IF EXISTS rb_ms", "DROP TABLE IF EXISTS rb_ms_xml", "DROP TABLE IF EXISTS rb_ms_trg", "DROP TABLE IF EXISTS rb_ms_src",
		`CREATE TABLE rb_ms (id INT IDENTITY(1,1) PRIMARY KEY, g UNIQUEIDENTIFIER, n DECIMAL(18,4), v NVARCHAR(20), d DATETIME2(7),
			b VARBINARY(8), c AS (n * 2), rv ROWVERSION)`,
		"INSERT INTO rb_ms (g, n, v, d, b) VALUES ('6F9619FF-8B86-D011-B42D-00C04FC964FF', 12.3456, N'it''s 中文', '2026-12-09 10:11:12.1234567', 0x00FF)",
		"INSERT INTO rb_ms (g, n, v) VALUES (NULL, -1.5, NULL)",
		"INSERT INTO rb_ms (n, v) VALUES (0, N'x')",
		"CREATE TABLE rb_ms_src (v NVARCHAR(20))", "INSERT INTO rb_ms_src VALUES (N's1'), (N's2')",
		"CREATE TABLE rb_ms_xml (id INT PRIMARY KEY, x XML)", "INSERT INTO rb_ms_xml VALUES (1, '<a/>')",
		"CREATE TABLE rb_ms_trg (id INT PRIMARY KEY, v INT)",
		"CREATE TRIGGER rb_ms_trg_t ON rb_ms_trg AFTER INSERT AS SET NOCOUNT ON")
	cols := "id, g, n, v, d, b, c"
	before := rbQuery(t, conn, "SELECT "+cols+" FROM rb_ms ORDER BY id")
	var snaps []*rollback.Snapshot
	take := func(q string) *rollback.Snapshot {
		t.Helper()
		_, s, err := RunWithRollbackSnapshot(ctx, conn, q, 100, 30*time.Second, ok)
		if err != nil || s == nil {
			t.Fatalf("%s: %+v %v", q, s, err)
		}
		snaps = append([]*rollback.Snapshot{s}, snaps...)
		return s
	}
	take("UPDATE [rb_ms] SET n = n + 1, v = N'u', d = NULL, b = NULL, g = NEWID() WHERE id <= 2")
	take("DELETE rb_ms WHERE id = 3")
	if s := take("INSERT INTO rb_ms (n, v) VALUES (1, N'a'), (2, N'b')"); len(s.Post) != 2 {
		t.Fatalf("多行 INSERT 应取回 2 行: %+v", s.Post)
	}
	take("INSERT INTO rb_ms (v) SELECT v FROM rb_ms_src")

	var ns *NoSnapshotError
	for q, why := range map[string]string{
		"UPDATE rb_ms SET v = N'z' WHERE id = 1\nUPDATE rb_ms SET v = N'zz' WHERE id = 2": "一条语句",
		"INSERT INTO rb_ms_trg VALUES (1, 1)":                                             "触发器",
		"UPDATE rb_ms_xml SET x = '<b/>' WHERE id = 1":                                    "xml",
	} {
		if _, _, err := RunWithRollbackSnapshot(ctx, conn, q, 100, 30*time.Second, ok); !errors.As(err, &ns) || !strings.Contains(ns.Reason, why) {
			t.Errorf("%q: 应做不了快照(%s),实际 %v", q, why, err)
		}
	}
	if got := rbQuery(t, conn, "SELECT v FROM rb_ms WHERE id = 1"); got[0][0] != "u" {
		t.Errorf("做不了快照时原语句不应执行: %v", got)
	}
	if got := rbQuery(t, conn, "SELECT COUNT(*) FROM rb_ms_trg"); got[0][0] != "0" {
		t.Errorf("做不了快照时原语句不应执行: %v", got)
	}

	// 别人改了插入的一行:回滚时跳过
	rawExec(t, conn, "UPDATE rb_ms SET v = N'changed' WHERE v = N's1'")
	res, err := RunRollbackMany(ctx, conn, snaps, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	skipped := 0
	for _, r := range res {
		skipped += len(r.Skipped)
	}
	if skipped != 1 {
		t.Errorf("应跳过 1 行: %+v", res)
	}
	rawExec(t, conn, "DELETE FROM rb_ms WHERE v = N'changed'")
	if got := rbQuery(t, conn, "SELECT "+cols+" FROM rb_ms ORDER BY id"); !rbSame(got, before) {
		t.Errorf("回滚后不一致:\n%v\n%v", got, before)
	}
}

// SQL Server 的会话事务检测(#399):@@TRANCOUNT 与 IMPLICIT_TRANSACTIONS。
func TestConnInTransaction_MSSQL(t *testing.T) {
	conn, _ := msConn(t)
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
	check := func(want bool, what string) {
		t.Helper()
		if in, err := connInTransaction(ctx, c, conn.Engine); err != nil || in != want {
			t.Errorf("%s: 应为 %v,实际 %v %v", what, want, in, err)
		}
	}
	check(false, "空闲")
	_, _ = c.ExecContext(ctx, "BEGIN TRANSACTION")
	check(true, "BEGIN TRANSACTION 之后")
	_, _ = c.ExecContext(ctx, "ROLLBACK")
	check(false, "ROLLBACK 之后")
	_, _ = c.ExecContext(ctx, "SET IMPLICIT_TRANSACTIONS ON")
	check(true, "IMPLICIT_TRANSACTIONS ON")
	_, _ = c.ExecContext(ctx, "SET IMPLICIT_TRANSACTIONS OFF")
	check(false, "IMPLICIT_TRANSACTIONS OFF")
}

// SQL Server 的 UPDATE 核对实际改到的行(#452):拿一份条件不同的计划去跑(模拟解析与服务器理解不一致),
// 改到的不是锁读出的那一行时核对失败。
func TestRollbackMSSQL_UpdateVerifiesActualRows(t *testing.T) {
	conn, _ := msConn(t)
	rawExec(t, conn, "DROP TABLE IF EXISTS rb_ms_vf", "CREATE TABLE rb_ms_vf (id INT PRIMARY KEY, a INT)", "INSERT INTO rb_ms_vf VALUES (1, 0), (2, 0)")
	plan, err := RollbackPlan(conn.Engine, "UPDATE rb_ms_vf SET a = 1 WHERE id = 1")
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
	if _, _, err := r.run("UPDATE rb_ms_vf SET a = 1 WHERE id = 2", 100); err == nil {
		t.Fatal("实际改到的不是锁读出的行,核对应失败")
	}
}
