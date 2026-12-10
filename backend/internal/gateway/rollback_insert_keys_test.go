package gateway

import (
	"context"
	"errors"
	"testing"
	"time"

	"aegisdb/internal/rollback"
)

// INSERT 回滚的"插入行"认定从严(#405):认错了,回滚会删掉别人的行。
func TestRollbackInsert_KeyMisattribution(t *testing.T) {
	ok := func(*rollback.Snapshot) error { return nil }
	ctx := context.Background()
	for name, conn := range rbConns(t) {
		if name == "PostgreSQL" {
			continue // PG 用 RETURNING 取主键,不靠字面量
		}
		t.Run(name, func(t *testing.T) {
			// 1. -- 后跟控制字符:服务器当注释,解析器也得当注释
			rawExec(t, conn, "DROP TABLE IF EXISTS rb_ik", "CREATE TABLE rb_ik (id INT PRIMARY KEY, v VARCHAR(32))",
				"INSERT INTO rb_ik VALUES (7, 'victim')")
			_, snap, err := RunWithRollbackSnapshot(ctx, conn, "INSERT INTO rb_ik (v, id) VALUES ('n' --\x01 '\n, 100) #', 7)", 100, 30*time.Second, ok)
			if err == nil && snap != nil {
				for _, row := range snap.Post {
					for _, v := range row {
						if v.S == "victim" {
							t.Fatalf("快照把既有行认成了插入行: %+v", snap.Post)
						}
					}
				}
			}
			// 2. 字面量主键已经存在:不做快照(原语句不执行)
			var ns *NoSnapshotError
			_, _, err = RunWithRollbackSnapshot(ctx, conn, "INSERT INTO rb_ik (id, v) VALUES (7, 'dup')", 100, 30*time.Second, ok)
			if !errors.As(err, &ns) {
				t.Errorf("主键已存在时应算做不了快照: %v", err)
			}
			// 3. 自增列的零值写法
			rawExec(t, conn, "DROP TABLE IF EXISTS rb_ia", "CREATE TABLE rb_ia (id INT AUTO_INCREMENT PRIMARY KEY, v VARCHAR(8))")
			for _, lit := range []string{"0", "00", "'0'", "0.0", "-0", "'1'"} {
				_, _, err = RunWithRollbackSnapshot(ctx, conn, "INSERT INTO rb_ia (id, v) VALUES ("+lit+", 'z')", 100, 30*time.Second, ok)
				if !errors.As(err, &ns) {
					t.Errorf("自增列写 %s 应算做不了快照: %v", lit, err)
				}
			}
			if name == "TiDB" {
				return // TiDB 没有触发器
			}
			// 4. BEFORE INSERT 触发器改写主键
			rawExec(t, conn, "DROP TABLE IF EXISTS rb_it2", "CREATE TABLE rb_it2 (id INT PRIMARY KEY, v VARCHAR(32))",
				"INSERT INTO rb_it2 VALUES (7, 'victim')",
				"CREATE TRIGGER rb_it2_bi BEFORE INSERT ON rb_it2 FOR EACH ROW SET NEW.id = NEW.id + 1000")
			_, _, err = RunWithRollbackSnapshot(ctx, conn, "INSERT INTO rb_it2 (id, v) VALUES (8, 'x')", 100, 30*time.Second, ok)
			if !errors.As(err, &ns) {
				t.Errorf("有 INSERT 触发器时应算做不了快照: %v", err)
			}
			if got := rbQuery(t, conn, "SELECT COUNT(*) FROM rb_it2"); got[0][0] != "1" {
				t.Errorf("做不了快照时原语句不应执行: %v", got)
			}
		})
	}
}

// Oracle:主键取自字面量时,表上有 INSERT 触发器、或主键已存在,都不做快照(#405)。
func TestRollbackInsert_KeyMisattributionOracle(t *testing.T) {
	conn := testOracle(t)
	ok := func(*rollback.Snapshot) error { return nil }
	ctx := context.Background()
	rawExec(t, conn, "BEGIN EXECUTE IMMEDIATE 'DROP TABLE rb_ora_tg PURGE'; EXCEPTION WHEN OTHERS THEN NULL; END;",
		"CREATE TABLE rb_ora_tg (id NUMBER PRIMARY KEY, v VARCHAR2(20))",
		"INSERT INTO rb_ora_tg VALUES (7, 'victim')")
	var ns *NoSnapshotError
	if _, _, err := RunWithRollbackSnapshot(ctx, conn, "INSERT INTO rb_ora_tg (id, v) VALUES (7, 'dup')", 100, 30*time.Second, ok); !errors.As(err, &ns) {
		t.Errorf("主键已存在时应算做不了快照: %v", err)
	}
	rawExec(t, conn, "CREATE OR REPLACE TRIGGER rb_ora_tg_bi BEFORE INSERT ON rb_ora_tg FOR EACH ROW BEGIN :NEW.id := :NEW.id + 1000; END;")
	if _, _, err := RunWithRollbackSnapshot(ctx, conn, "INSERT INTO rb_ora_tg (id, v) VALUES (8, 'x')", 100, 30*time.Second, ok); !errors.As(err, &ns) {
		t.Errorf("有 INSERT 触发器时应算做不了快照: %v", err)
	}
	if got := rbQuery(t, conn, "SELECT COUNT(*) FROM rb_ora_tg"); got[0][0] != "1" {
		t.Errorf("做不了快照时原语句不应执行: %v", got)
	}
}
