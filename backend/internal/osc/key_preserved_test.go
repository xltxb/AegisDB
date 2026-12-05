package osc

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestKeyPreserved(t *testing.T) {
	dt := func(scale int) column { return column{Name: "k", DataType: "datetime", Scale: scale} }
	dec := func(p, s int) column { return column{Name: "k", DataType: "decimal", Precision: p, Scale: s} }
	txt := func(typ, coll string) column {
		return column{Name: "k", DataType: typ, Charset: "utf8mb4", Collation: coll}
	}
	cases := []struct {
		name string
		s, d column
		want bool
	}{
		{"不变", dt(3), dt(3), true},
		{"INT → BIGINT", column{Name: "k", DataType: "int"}, column{Name: "k", DataType: "bigint"}, true},
		{"INT → INT UNSIGNED", column{Name: "k", DataType: "int"}, column{Name: "k", DataType: "int", Unsigned: true}, true},
		{"YEAR → INT", column{Name: "k", DataType: "year"}, column{Name: "k", DataType: "int"}, false},
		{"DATETIME 加小数秒", dt(0), dt(3), true},
		{"DATETIME(3) → DATETIME", dt(3), dt(0), false},
		{"DATETIME → TIMESTAMP", dt(0), column{Name: "k", DataType: "timestamp"}, false},
		{"DECIMAL 加小数位", dec(10, 2), dec(12, 3), true},
		{"DECIMAL 少小数位", dec(10, 2), dec(10, 1), false},
		{"INT → DECIMAL", column{Name: "k", DataType: "int"}, dec(12, 0), true},
		{"VARCHAR 加长", txt("varchar", "utf8mb4_bin"), txt("varchar", "utf8mb4_bin"), true},
		{"换排序规则", txt("varchar", "utf8mb4_bin"), txt("varchar", "utf8mb4_0900_ai_ci"), false},
		{"VARCHAR → CHAR", txt("varchar", "utf8mb4_bin"), txt("char", "utf8mb4_bin"), false},
		{"VARCHAR → TEXT", txt("varchar", "utf8mb4_bin"), txt("text", "utf8mb4_bin"), true},
		{"VARBINARY → BINARY", column{Name: "k", DataType: "varbinary"}, column{Name: "k", DataType: "binary"}, false},
	}
	for _, c := range cases {
		if got := keyPreserved(c.s, c.d); got != c.want {
			t.Errorf("%s: %v,应为 %v", c.name, got, c.want)
		}
	}
}

// #200:把定位键改粗,原表两行会落到同一个键上、被拷贝静默合成一行 —— 前置检查要拦下。
func TestMySQL_CoarsenedKeyIsRefused(t *testing.T) {
	db, schema := mysqlDB(t)
	ctx := context.Background()
	mustExec(t, db, "CREATE TABLE t (id INT NOT NULL, ct DATETIME(3) NOT NULL, v INT, PRIMARY KEY (id, ct))")
	mustExec(t, db, "INSERT INTO t VALUES (1, '2026-01-01 00:00:00.300', 1), (1, '2026-01-01 00:00:00.400', 2)")
	m := New(db, &fakeBinlog{}, schema, "t", alterChange(t, "MODIFY ct DATETIME NOT NULL"), Config{CutOverRetryWait: 10 * time.Millisecond})
	err := m.Run(ctx)
	var be *BlockedError
	if !errors.As(err, &be) || be.Blockers[0].Code != "key_narrowed" {
		t.Fatalf("应以 key_narrowed 拦下: %v", err)
	}
	var n int
	db.QueryRow("SELECT COUNT(*) FROM t").Scan(&n)
	if n != 2 {
		t.Fatalf("原表不应被动: %d 行", n)
	}
	// 变宽照常放行
	m = New(db, &fakeBinlog{}, schema, "t", alterChange(t, "MODIFY ct DATETIME(6) NOT NULL"), Config{CutOverRetryWait: 10 * time.Millisecond})
	if err := m.Run(ctx); err != nil {
		t.Fatalf("键列变宽应能在线变更: %v", err)
	}
}
