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

// 整单回滚(#389):先 UPDATE 再 DELETE 同一批行,两份快照按执行的倒序在一个事务里回滚,正好回到执行前;
// 顺序反了,UPDATE 的回滚找不到行(行已删)被跳过 —— 顺序确实要紧。
func TestRunRollbackMany_ReverseOrder(t *testing.T) {
	for name, conn := range rbConns(t) {
		t.Run(name, func(t *testing.T) {
			rawExec(t, conn, "DROP TABLE IF EXISTS rb_many", "CREATE TABLE rb_many (id INT PRIMARY KEY, v VARCHAR(8))",
				"INSERT INTO rb_many VALUES (1, 'a'), (2, 'b'), (3, 'c')")
			before := rbQuery(t, conn, "SELECT * FROM rb_many ORDER BY id")
			ok := func(*rollback.Snapshot) error { return nil }
			ctx := context.Background()
			_, upd, err := RunWithRollbackSnapshot(ctx, conn, "UPDATE rb_many SET v = 'x' WHERE id <= 2", 100, 30*time.Second, ok)
			if err != nil {
				t.Fatal(err)
			}
			_, del, err := RunWithRollbackSnapshot(ctx, conn, "DELETE FROM rb_many WHERE id <= 2", 100, 30*time.Second, ok)
			if err != nil {
				t.Fatal(err)
			}
			res, err := RunRollbackMany(ctx, conn, []*rollback.Snapshot{del, upd}, 30*time.Second)
			if err != nil || res[0].Done != 2 || res[1].Done != 2 || len(res[0].Skipped)+len(res[1].Skipped) != 0 {
				t.Fatalf("倒序回滚: %+v %v", res, err)
			}
			if got := rbQuery(t, conn, "SELECT * FROM rb_many ORDER BY id"); !rbSame(got, before) {
				t.Fatalf("倒序回滚后不一致:\n%v\n%v", got, before)
			}
			// 再来一次,顺序反过来:UPDATE 的回滚改不到(行还没插回),被跳过
			_, upd, _ = RunWithRollbackSnapshot(ctx, conn, "UPDATE rb_many SET v = 'x' WHERE id <= 2", 100, 30*time.Second, ok)
			_, del, _ = RunWithRollbackSnapshot(ctx, conn, "DELETE FROM rb_many WHERE id <= 2", 100, 30*time.Second, ok)
			res, err = RunRollbackMany(ctx, conn, []*rollback.Snapshot{upd, del}, 30*time.Second)
			if err != nil || len(res[0].Skipped) != 2 {
				t.Errorf("正序回滚时 UPDATE 的两行应被跳过: %+v %v", res, err)
			}
		})
	}
}

// 第二版验收:INSERT / UPDATE / DELETE 交错改同一批行(插入的行又被改、又被删),三份快照按执行的倒序整单回滚,
// 正好回到执行前;插入的行被删回去,原有行的改动与删除都恢复。
func TestRunRollbackMany_InterleavedInsertUpdateDelete(t *testing.T) {
	for name, conn := range rbConns(t) {
		t.Run(name, func(t *testing.T) {
			rawExec(t, conn, "DROP TABLE IF EXISTS rb_mix", "CREATE TABLE rb_mix (id INT PRIMARY KEY, v VARCHAR(8))",
				"INSERT INTO rb_mix VALUES (1, 'a'), (2, 'b'), (3, 'c')")
			before := rbQuery(t, conn, "SELECT * FROM rb_mix ORDER BY id")
			ok := func(*rollback.Snapshot) error { return nil }
			ctx := context.Background()
			var snaps []*rollback.Snapshot
			for _, q := range []string{
				"INSERT INTO rb_mix VALUES (4, 'd'), (5, 'e')",
				"UPDATE rb_mix SET v = 'y' WHERE id IN (1, 4)",
				"DELETE FROM rb_mix WHERE id IN (2, 5)",
			} {
				_, s, err := RunWithRollbackSnapshot(ctx, conn, q, 100, 30*time.Second, ok)
				if err != nil || s == nil {
					t.Fatalf("%s: %v %v", q, s, err)
				}
				snaps = append(snaps, s)
			}
			rev := []*rollback.Snapshot{snaps[2], snaps[1], snaps[0]}
			res, err := RunRollbackMany(ctx, conn, rev, 30*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			for i, r := range res {
				if len(r.Skipped) != 0 || r.Done != 2 {
					t.Errorf("第 %d 份: %+v", i, r)
				}
			}
			if got := rbQuery(t, conn, "SELECT * FROM rb_mix ORDER BY id"); !rbSame(got, before) {
				t.Fatalf("交错改动倒序回滚后不一致:\n%v\n%v", got, before)
			}
		})
	}
}
