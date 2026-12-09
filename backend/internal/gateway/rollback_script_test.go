package gateway

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/rollback"
)

func rbVal(t *testing.T, v any) rollback.Value {
	t.Helper()
	x, err := rollback.Of(v)
	if err != nil {
		t.Fatal(err)
	}
	return x
}

// 生成的语句与预览(#379):DELETE 逐行插回并先查主键;UPDATE 只改回值变了的列,条件带后像;预览按规则打码。
func TestRollbackSteps_Shapes(t *testing.T) {
	snap := &rollback.Snapshot{Engine: "MySQL 8.0", Schema: "shop", Table: "orders", Verb: "UPDATE",
		Columns: []string{"id", "phone", "note", "updated"}, PK: []string{"id"}, SetCols: []string{"note"},
		Pre:  [][]rollback.Value{{rbVal(t, "1"), rbVal(t, "13800001111"), rbVal(t, "it's"), rbVal(t, "a")}, {rbVal(t, "2"), rbVal(t, "1"), rbVal(t, nil), rbVal(t, "a")}},
		Post: [][]rollback.Value{{rbVal(t, "1"), rbVal(t, "13800001111"), rbVal(t, `x\y`), rbVal(t, "b")}, {rbVal(t, "2"), rbVal(t, "1"), rbVal(t, nil), rbVal(t, "a")}},
	}
	steps, err := RollbackSteps(snap, RollbackStepOptions{Rules: []SensitiveRule{{Table: "orders", Column: "note", Style: MaskFull}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 1 {
		t.Fatalf("值没变的行不该有回滚语句: %+v", steps)
	}
	s := steps[0]
	want := "UPDATE `shop`.`orders` SET `note` = ?, `updated` = ? WHERE `id` = ? AND `note` <=> ? AND `updated` <=> ?"
	if s.SQL != want || len(s.Args) != 5 || s.Args[0] != "it's" || s.Args[2] != "1" {
		t.Errorf("UPDATE 语句不对:\n%s\n%v", s.SQL, s.Args)
	}
	if !strings.Contains(s.Preview, "`note` = '******'") || strings.Contains(s.Preview, "it''s") || !strings.Contains(s.Preview, "`updated` = 'a'") {
		t.Errorf("预览应按规则打码: %s", s.Preview)
	}

	snap.Verb, snap.Post, snap.Engine = "DELETE", nil, "PostgreSQL 16"
	steps, err = RollbackSteps(snap, RollbackStepOptions{Skip: map[string]bool{"updated": true}})
	if err != nil || len(steps) != 2 {
		t.Fatalf("%v %+v", err, steps)
	}
	if steps[0].Check != `SELECT COUNT(*) FROM "shop"."orders" WHERE "id" = $1` ||
		steps[0].SQL != `INSERT INTO "shop"."orders" ("id", "phone", "note") VALUES ($1, $2, $3)` {
		t.Errorf("DELETE 的回滚不对:\n%s\n%s", steps[0].Check, steps[0].SQL)
	}
	if !strings.Contains(steps[1].Preview, "NULL") || !strings.Contains(steps[0].Preview, "'it''s'") {
		t.Errorf("预览字面量不对: %s / %s", steps[0].Preview, steps[1].Preview)
	}
}

// 真实库上:执行 → 按快照回滚 → 数据与执行前逐列一致;回滚之前别人又改过 / 插回的行被跳过。
func TestRollbackSteps_RestoreOnRealDB(t *testing.T) {
	for name, conn := range rbConns(t) {
		t.Run(name, func(t *testing.T) {
			pg := name == "PostgreSQL"
			blob, ts, dbl, extra := "VARBINARY(16)", "DATETIME(6)", "DOUBLE", "flag TINYINT(1)"
			if pg {
				blob, ts, dbl, extra = "BYTEA", "TIMESTAMP(6)", "DOUBLE PRECISION", "flag BOOLEAN"
			}
			rawExec(t, conn, "DROP TABLE IF EXISTS rb_restore",
				"CREATE TABLE rb_restore (id INT, k VARCHAR(8), amt DECIMAL(12,4), note VARCHAR(64), bin "+blob+", ts "+ts+", f "+dbl+", "+extra+", PRIMARY KEY (id, k))")
			ins := "INSERT INTO rb_restore VALUES (1, 'a', 1.2500, 'it''s 中文', X'00ff', '2026-12-09 10:11:12.123456', 0.1, 1), (2, 'b', NULL, NULL, NULL, NULL, NULL, NULL), (3, 'c', -3.5000, 'x', X'01', '2026-01-01 00:00:00', 2.5, 0)"
			if pg {
				ins = strings.NewReplacer("X'00ff'", `'\x00ff'::bytea`, "X'01'", `'\x01'::bytea`, ", 1)", ", true)", ", 0)", ", false)").Replace(ins)
			}
			rawExec(t, conn, ins)
			before := rbQuery(t, conn, "SELECT * FROM rb_restore ORDER BY id")

			apply := func(snap *rollback.Snapshot) (done, skipped int) {
				steps, err := RollbackSteps(snap, RollbackStepOptions{})
				if err != nil {
					t.Fatal(err)
				}
				drv, dsn, _ := engineDriver(conn)
				db, _ := sql.Open(drv, strings.Replace(dsn, "sslmode=require", "sslmode=disable", 1))
				defer db.Close()
				for _, st := range steps {
					if st.Check != "" {
						var n int
						if err := db.QueryRow(st.Check, st.CheckArgs...).Scan(&n); err != nil {
							t.Fatalf("%s: %v", st.Check, err)
						}
						if n > 0 {
							skipped++
							continue
						}
					}
					res, err := db.Exec(st.SQL, st.Args...)
					if err != nil {
						t.Fatalf("%s: %v", st.SQL, err)
					}
					if n, _ := res.RowsAffected(); n == 0 {
						skipped++
						continue
					}
					done++
				}
				return
			}
			ok := func(*rollback.Snapshot) error { return nil }

			// UPDATE 后回滚
			_, snap, err := RunWithRollbackSnapshot(context.Background(), conn, "UPDATE rb_restore SET amt = 9, note = 'n', bin = NULL, ts = NULL, f = 1.5 WHERE id <= 3", 100, 30*time.Second, ok)
			if err != nil {
				t.Fatal(err)
			}
			if d, s := apply(snap); d != 3 || s != 0 {
				t.Fatalf("UPDATE 回滚: 回滚 %d 跳过 %d", d, s)
			}
			if got := rbQuery(t, conn, "SELECT * FROM rb_restore ORDER BY id"); !rbSame(got, before) {
				t.Fatalf("UPDATE 回滚后与执行前不一致:\n%v\n%v", got, before)
			}

			// DELETE 后回滚
			_, snap, err = RunWithRollbackSnapshot(context.Background(), conn, "DELETE FROM rb_restore WHERE id >= 1", 100, 30*time.Second, ok)
			if err != nil {
				t.Fatal(err)
			}
			if d, s := apply(snap); d != 3 || s != 0 {
				t.Fatalf("DELETE 回滚: 回滚 %d 跳过 %d", d, s)
			}
			if got := rbQuery(t, conn, "SELECT * FROM rb_restore ORDER BY id"); !rbSame(got, before) {
				t.Fatalf("DELETE 回滚后与执行前不一致:\n%v\n%v", got, before)
			}

			// 冲突:UPDATE 之后有人又改了第 1 行;DELETE 之后有人插回了第 2 行
			_, snap, _ = RunWithRollbackSnapshot(context.Background(), conn, "UPDATE rb_restore SET note = 'u' WHERE id <= 2", 100, 30*time.Second, ok)
			rawExec(t, conn, "UPDATE rb_restore SET note = 'someone' WHERE id = 1")
			if d, s := apply(snap); d != 1 || s != 1 {
				t.Errorf("被别人改过的行应跳过: 回滚 %d 跳过 %d", d, s)
			}
			if got := rbQuery(t, conn, "SELECT note FROM rb_restore WHERE id = 1"); got[0][0] != "someone" {
				t.Errorf("别人后来的修改不应被覆盖: %v", got)
			}
			_, snap, _ = RunWithRollbackSnapshot(context.Background(), conn, "DELETE FROM rb_restore WHERE id >= 2", 100, 30*time.Second, ok)
			rawExec(t, conn, "INSERT INTO rb_restore (id, k, note) VALUES (2, 'b', 'again')")
			if d, s := apply(snap); d != 1 || s != 1 {
				t.Errorf("被插回的行应跳过: 回滚 %d 跳过 %d", d, s)
			}
			if got := rbQuery(t, conn, "SELECT note FROM rb_restore WHERE id = 2"); got[0][0] != "again" {
				t.Errorf("别人插回的行不应被覆盖: %v", got)
			}
		})
	}
}

func rbSame(a, b [][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if strings.Join(a[i], "\x00") != strings.Join(b[i], "\x00") {
			return false
		}
	}
	return true
}
