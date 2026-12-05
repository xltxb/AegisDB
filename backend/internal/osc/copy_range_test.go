package osc

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func rangeCopier(t *testing.T, cols ...column) *copier {
	t.Helper()
	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = c.Name
	}
	meta := func(name string) *tableMeta {
		all := append(append([]column{}, cols...), column{Name: "v", DataType: "int", Nullable: true})
		return &tableMeta{Table: name, Columns: all, Indexes: []index{{Name: "PRIMARY", Unique: true, Cols: names}}}
	}
	cm, bs := newColMap(meta("t"), meta("_t_gho"), nil)
	if len(bs) > 0 {
		t.Fatal(bs)
	}
	return newCopier(cm, "_t_gho", 100)
}

// #198:多列键的上下界写成展开形式,MySQL 才会做范围扫描。
func TestCopier_KeyRangeIsExpanded(t *testing.T) {
	one := rangeCopier(t, column{Name: "id", DataType: "bigint"})
	if got := one.keyRange(">"); got != "(`id` > ?)" {
		t.Errorf("单列: %s", got)
	}
	three := rangeCopier(t, column{Name: "a", DataType: "int"}, column{Name: "b", DataType: "int"}, column{Name: "c", DataType: "int"})
	for op, want := range map[string]string{
		">":  "((`a` > ?) OR (`a` = ? AND `b` > ?) OR (`a` = ? AND `b` = ? AND `c` > ?))",
		">=": "((`a` > ?) OR (`a` = ? AND `b` > ?) OR (`a` = ? AND `b` = ? AND `c` >= ?))",
		"<=": "((`a` < ?) OR (`a` = ? AND `b` < ?) OR (`a` = ? AND `b` = ? AND `c` <= ?))",
	} {
		if got := three.keyRange(op); got != want {
			t.Errorf("%s:\n got %s\nwant %s", op, got, want)
		}
	}
	if got := fmt.Sprint(three.keyArgs([]any{1, 2, 3})); got != "[1 1 2 1 2 3]" {
		t.Errorf("参数顺序: %s", got)
	}
	for i, q := range append(three.copySQL[:], three.boundSQL[:]...) {
		if strings.Contains(q, "(`a`, `b`, `c`) >") || strings.Count(q, "?") != 12 {
			t.Errorf("语句 %d 应是展开形式、12 个占位符: %s", i, q)
		}
	}
}

// 在真 MySQL 上确认:多列键的分块边界查询与拷贝语句走的是索引范围扫描,而不是从头扫。
func TestMySQL_CompositeKeyChunksUseARangeScan(t *testing.T) {
	db, schema := mysqlDB(t)
	ctx := context.Background()
	mustExec(t, db, "CREATE TABLE t (id BIGINT NOT NULL, ct DATETIME NOT NULL, v INT, PRIMARY KEY (id, ct))")
	var vals []string
	for i := 1; i <= 5000; i++ {
		vals = append(vals, fmt.Sprintf("(%d, '2026-01-01 00:00:00' + INTERVAL %d SECOND, %d)", i, i, i))
	}
	mustExec(t, db, "INSERT INTO t VALUES "+strings.Join(vals, ","))
	mustExec(t, db, "CREATE TABLE _t_gho LIKE t")
	mustExec(t, db, "ANALYZE TABLE t")
	src, _, _ := loadMeta(ctx, db, schema, "t")
	dst, _, _ := loadMeta(ctx, db, schema, "_t_gho")
	cm, _ := newColMap(src, dst, nil)
	cp := newCopier(cm, "_t_gho", 100)

	lower := []any{int64(4000), []byte("2026-01-01 01:06:40")}
	upper := []any{int64(5000), []byte("2026-01-01 01:23:20")}
	args := append(cp.keyArgs(lower), cp.keyArgs(upper)...)
	selectPart := cp.copySQL[1][strings.Index(cp.copySQL[1], "SELECT"):]
	for name, q := range map[string]string{"分块边界": cp.boundSQL[1], "拷贝": selectPart} {
		var plan string
		if err := db.QueryRowContext(ctx, "EXPLAIN FORMAT=JSON "+q, args...).Scan(&plan); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var p struct {
			QueryBlock struct {
				Table struct {
					AccessType string `json:"access_type"`
				} `json:"table"`
				OrderingOperation struct {
					Table struct {
						AccessType string `json:"access_type"`
					} `json:"table"`
				} `json:"ordering_operation"`
			} `json:"query_block"`
		}
		if err := json.Unmarshal([]byte(plan), &p); err != nil {
			t.Fatal(err)
		}
		access := p.QueryBlock.Table.AccessType + p.QueryBlock.OrderingOperation.Table.AccessType
		if access != "range" {
			t.Errorf("%s 应走索引范围扫描,实际 %q:\n%s", name, access, plan)
		}
	}
}

// 三列、混合类型(整数、时间、带排序规则的字符串)的键,分块很小,拷贝结果与原表一致。
func TestMySQL_CopyWithAThreeColumnKey(t *testing.T) {
	db, schema := mysqlDB(t)
	ctx := context.Background()
	mustExec(t, db, `CREATE TABLE t (g INT NOT NULL, ct DATETIME(3) NOT NULL, code VARCHAR(10) COLLATE utf8mb4_0900_ai_ci NOT NULL,
		v INT, PRIMARY KEY (g, ct, code))`)
	n := 0
	var vals []string
	for g := 0; g < 4; g++ {
		for s := 0; s < 6; s++ {
			for _, c := range []string{"a", "B", "é", "z"} {
				vals = append(vals, fmt.Sprintf("(%d, '2026-02-0%d 10:00:00.%03d', '%s', %d)", g, 1+s%3, s*111, c, n))
				n++
			}
		}
	}
	mustExec(t, db, "INSERT INTO t VALUES "+strings.Join(vals, ","))
	for _, chunk := range []int{1, 5, 1000} {
		m := New(db, &fakeBinlog{}, schema, "t", Change{Action: ActionAddIndex, Index: fmt.Sprintf("idx_v%d", chunk), Columns: []IndexColumn{{Name: "v"}}}, Config{ChunkSize: chunk})
		if err := m.Run(ctx); err != nil {
			t.Fatalf("块大小 %d: %v", chunk, err)
		}
		var a, b int
		var cs1, cs2 int64
		var name string
		db.QueryRow("SELECT COUNT(*) FROM t").Scan(&a)
		db.QueryRow("SELECT COUNT(*) FROM _t_del").Scan(&b)
		db.QueryRow("CHECKSUM TABLE t").Scan(&name, &cs1)
		db.QueryRow("CHECKSUM TABLE _t_del").Scan(&name, &cs2)
		if a != n || b != n || cs1 != cs2 {
			t.Fatalf("块大小 %d: 新表 %d 行、旧表 %d 行(应为 %d),校验和 %d / %d", chunk, a, b, n, cs1, cs2)
		}
		mustExec(t, db, "DROP TABLE _t_del")
	}
}

// #200:同一块重做(上一次提交其实成功了)时,进度按这一块覆盖的行数算,不因为"全都已经在了"而算成 0。
func TestMySQL_RedoneChunkStillCountsItsRows(t *testing.T) {
	db, schema := mysqlDB(t)
	ctx := context.Background()
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, v INT)")
	mustExec(t, db, "INSERT INTO t VALUES (1,1),(2,2),(3,3),(4,4),(5,5)")
	mustExec(t, db, "CREATE TABLE _t_gho LIKE t")
	src, _, _ := loadMeta(ctx, db, schema, "t")
	dst, _, _ := loadMeta(ctx, db, schema, "_t_gho")
	cm, _ := newColMap(src, dst, nil)
	m := New(db, nil, schema, "t", Change{}, Config{})
	conn, release, err := m.session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	cp := newCopier(cm, "_t_gho", 3)
	if err := cp.start(ctx, conn); err != nil {
		t.Fatal(err)
	}
	n1, err := cp.next(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	cp.lower, cp.done = nil, false // 当作没收到提交结果,重做同一块
	n2, err := cp.next(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	if n1 != 3 || n2 != 3 {
		t.Fatalf("两次都应算 3 行:第一次 %d,重做 %d", n1, n2)
	}
}
