package gateway

import (
	"context"
	"testing"
	"time"

	"aegisdb/internal/rollback"
)

// 回滚单的执行器(#381):事务里逐行回滚,跳过生成列,PG 的 GENERATED ALWAYS 标识列照原值插回;冲突行跳过。
func TestRunRollback_GeneratedAndIdentity(t *testing.T) {
	for name, conn := range rbConns(t) {
		t.Run(name, func(t *testing.T) {
			ddl := "CREATE TABLE rb_gen (id INT PRIMARY KEY, a INT, b INT AS (a + 1) STORED, note VARCHAR(16))"
			if name == "PostgreSQL" {
				ddl = "CREATE TABLE rb_gen (id INT GENERATED ALWAYS AS IDENTITY PRIMARY KEY, a INT, b INT GENERATED ALWAYS AS (a + 1) STORED, note VARCHAR(16))"
			}
			seed := "INSERT INTO rb_gen (id, a, note) VALUES (1, 1, 'x'), (2, 2, 'y'), (3, 3, 'z')"
			if name == "PostgreSQL" {
				seed = "INSERT INTO rb_gen (a, note) VALUES (1, 'x'), (2, 'y'), (3, 'z')"
			}
			rawExec(t, conn, "DROP TABLE IF EXISTS rb_gen", ddl, seed)
			before := rbQuery(t, conn, "SELECT * FROM rb_gen ORDER BY id")
			ok := func(*rollback.Snapshot) error { return nil }
			ctx := context.Background()

			// UPDATE 改了 a,生成列 b 跟着变:回滚只改回 a,b 由数据库重新算
			_, snap, err := RunWithRollbackSnapshot(ctx, conn, "UPDATE rb_gen SET a = a * 10, note = 'u' WHERE id <= 3", 100, 30*time.Second, ok)
			if err != nil {
				t.Fatal(err)
			}
			if snap.Schema == "" || snap.Database == "" {
				t.Errorf("快照应带上解析出的库与 schema: %q %q", snap.Database, snap.Schema)
			}
			res, err := RunRollback(ctx, conn, snap, 30*time.Second)
			if err != nil || res.Done != 3 || len(res.Skipped) != 0 {
				t.Fatalf("UPDATE 回滚: %+v %v", res, err)
			}
			if got := rbQuery(t, conn, "SELECT * FROM rb_gen ORDER BY id"); !rbSame(got, before) {
				t.Fatalf("UPDATE 回滚后不一致:\n%v\n%v", got, before)
			}

			// DELETE:插回时不写生成列,标识列按原值插回;其中一行在回滚前被人插回了
			_, snap, err = RunWithRollbackSnapshot(ctx, conn, "DELETE FROM rb_gen WHERE id >= 1", 100, 30*time.Second, ok)
			if err != nil {
				t.Fatal(err)
			}
			ins := "INSERT INTO rb_gen (id, a, note) VALUES (2, 2, 'y')"
			if name == "PostgreSQL" {
				ins = "INSERT INTO rb_gen (id, a, note) OVERRIDING SYSTEM VALUE VALUES (2, 2, 'y')"
			}
			rawExec(t, conn, ins)
			res, err = RunRollback(ctx, conn, snap, 30*time.Second)
			if err != nil || res.Done != 2 || len(res.Skipped) != 1 || res.Skipped[0] != "id=2" {
				t.Fatalf("DELETE 回滚: %+v %v", res, err)
			}
			if got := rbQuery(t, conn, "SELECT * FROM rb_gen ORDER BY id"); !rbSame(got, before) {
				t.Fatalf("DELETE 回滚后不一致:\n%v\n%v", got, before)
			}
		})
	}
}
