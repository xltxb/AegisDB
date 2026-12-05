package osc

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"
)

func batchMeta(name string, cols ...column) *tableMeta {
	return &tableMeta{Table: name, Columns: cols, Indexes: []index{{Name: "PRIMARY", Unique: true, Cols: []string{cols[0].Name}}}}
}

func batchApplier(t *testing.T, src, dst *tableMeta) *applier {
	t.Helper()
	cm, bs := newColMap(src, dst, nil)
	if len(bs) > 0 {
		t.Fatalf("colMap: %v", bs)
	}
	return newApplier(cm, "_t_gho")
}

type countingExec struct{ stmts []string }

func (c *countingExec) ExecContext(_ context.Context, q string, args ...any) (sql.Result, error) {
	if n := strings.Count(q, "?"); n != len(args) {
		return nil, fmt.Errorf("占位符 %d 个,参数 %d 个: %s", n, len(args), q)
	}
	c.stmts = append(c.stmts, q)
	return driverResult(1), nil
}

type driverResult int64

func (r driverResult) LastInsertId() (int64, error) { return 0, nil }
func (r driverResult) RowsAffected() (int64, error) { return int64(r), nil }

// #194:一批 500 行以前要约 2000 次往返,现在是一条 DELETE 加一条 INSERT。
func TestApplyBatch_AFullBatchIsTwoStatements(t *testing.T) {
	cols := []column{{Name: "id", DataType: "bigint"}, {Name: "v", DataType: "varchar", Charset: "utf8mb4", Collation: "utf8mb4_0900_ai_ci"}}
	a := batchApplier(t, batchMeta("t", cols...), batchMeta("_t_gho", cols...))
	if !a.batchable {
		t.Fatal("整数主键、没有新列的表应当走批量")
	}
	var rcs []RowChange
	for i := 0; i < 500; i++ {
		id := int64(i % 300)
		switch i % 3 {
		case 0:
			rcs = append(rcs, RowChange{Kind: RowInsert, After: []any{id, "x"}})
		case 1:
			rcs = append(rcs, RowChange{Kind: RowUpdate, Before: []any{id, "x"}, After: []any{id + 1000, "y"}})
		default:
			rcs = append(rcs, RowChange{Kind: RowDelete, Before: []any{id, "y"}})
		}
	}
	ex := &countingExec{}
	if err := a.applyBatch(context.Background(), ex, rcs); err != nil {
		t.Fatal(err)
	}
	if len(ex.stmts) != 2 || !strings.HasPrefix(ex.stmts[0], "DELETE") || !strings.HasPrefix(ex.stmts[1], "INSERT") {
		t.Fatalf("应当一条 DELETE、一条 INSERT,实际 %d 条: %.80q", len(ex.stmts), ex.stmts)
	}
}

// 宽表、大字段要切成多条语句:占位符不超过 65535,语句不超过 max_allowed_packet。
func TestApplyBatch_SplitsOversizedStatements(t *testing.T) {
	cols := []column{{Name: "id", DataType: "int"}, {Name: "b", DataType: "blob"}}
	a := batchApplier(t, batchMeta("t", cols...), batchMeta("_t_gho", cols...))
	big := strings.Repeat("z", 300<<10)
	var rcs []RowChange
	for i := 0; i < 10; i++ {
		rcs = append(rcs, RowChange{Kind: RowInsert, After: []any{int32(i), big}})
	}
	ex := &countingExec{}
	if err := a.applyBatch(context.Background(), ex, rcs); err != nil {
		t.Fatal(err)
	}
	if ins := len(ex.stmts) - 1; ins < 3 {
		t.Fatalf("3MB 的数据应切成至少 3 条 INSERT,实际 %d 条", ins)
	}
}

// 删了再插与原地更新不等价的表,只能逐行。
func TestApplyBatch_FallsBackWhereDeleteInsertIsNotAnUpdate(t *testing.T) {
	id := column{Name: "id", DataType: "int"}
	v := column{Name: "v", DataType: "int", Nullable: true}
	text := column{Name: "id", DataType: "varchar", Charset: "utf8mb4", Collation: "utf8mb4_0900_ai_ci"}
	cases := []struct {
		name     string
		src, dst []column
		want     bool
	}{
		{"整数键", []column{id, v}, []column{id, v}, true},
		{"新加常量默认值列", []column{id, v}, []column{id, v, {Name: "n", DataType: "int", HasDefault: true}}, true},
		{"新加生成列", []column{id, v}, []column{id, v, {Name: "g", DataType: "int", Generated: true}}, true},
		{"字符串键", []column{text, v}, []column{text, v}, false},
		{"新加自增列", []column{id, v}, []column{id, v, {Name: "n", DataType: "int", AutoInc: true}}, false},
		{"新加 CURRENT_TIMESTAMP 列", []column{id, v}, []column{id, v, {Name: "ts", DataType: "timestamp", HasDefault: true, VolatileDefault: true}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := batchApplier(t, batchMeta("t", c.src...), batchMeta("_t_gho", c.dst...)).batchable; got != c.want {
				t.Fatalf("batchable = %v,应为 %v", got, c.want)
			}
		})
	}
}

// 同一串随机变更,批量写到一张影子表、逐行写到另一张,两张表必须一模一样。
func TestMySQL_ApplyBatchMatchesRowByRow(t *testing.T) {
	db, schema := mysqlDB(t)
	ctx := context.Background()
	for _, tbl := range []string{"t", "g_batch", "g_row"} {
		mustExec(t, db, "CREATE TABLE "+tbl+" (id INT UNSIGNED NOT NULL PRIMARY KEY, k BIGINT NOT NULL, v VARCHAR(20), UNIQUE KEY uk (k))")
	}
	// 影子表新加一个常量默认值列:删了再插也要得到同样的值
	for _, tbl := range []string{"g_batch", "g_row"} {
		mustExec(t, db, "ALTER TABLE "+tbl+" ADD COLUMN extra INT NOT NULL DEFAULT 7")
	}
	load := func(name string) *tableMeta {
		m, ok, err := loadMeta(ctx, db, schema, name)
		if err != nil || !ok {
			t.Fatalf("loadMeta %s: %v", name, err)
		}
		return m
	}
	ab := newApplier(batchApplier(t, load("t"), load("g_batch")).cm, "g_batch")
	ar := newApplier(batchApplier(t, load("t"), load("g_row")).cm, "g_row")
	if !ab.batchable {
		t.Fatal("应当走批量")
	}

	rnd := rand.New(rand.NewSource(194))
	live := map[int64][]any{} // 模拟原表:id → 行镜像
	nextK := int64(1)
	for round := 0; round < 40; round++ {
		var rcs []RowChange
		for i := 0; i < 1+rnd.Intn(300); i++ {
			id := int64(rnd.Intn(200)) + 1
			if id > 150 {
				id += 4_000_000_000 - 150 // 无符号高位
			}
			cur, exists := live[id]
			img := func(id int64) []any {
				nextK++
				var v any = fmt.Sprintf("r%d-%d", round, i)
				if rnd.Intn(5) == 0 {
					v = nil
				}
				return []any{int32(uint32(id)), nextK, v}
			}
			switch {
			case !exists:
				row := img(id)
				live[id] = row
				rcs = append(rcs, RowChange{Kind: RowInsert, After: row})
			case rnd.Intn(4) == 0:
				delete(live, id)
				rcs = append(rcs, RowChange{Kind: RowDelete, Before: cur})
			case rnd.Intn(4) == 0: // 改主键
				nid := int64(rnd.Intn(200)) + 1
				if _, taken := live[nid]; taken {
					continue
				}
				row := img(nid)
				delete(live, id)
				live[nid] = row
				rcs = append(rcs, RowChange{Kind: RowUpdate, Before: cur, After: row})
			default:
				row := img(id)
				if rnd.Intn(3) == 0 {
					row[1] = cur[1] // 唯一键不变
				}
				live[id] = row
				rcs = append(rcs, RowChange{Kind: RowUpdate, Before: cur, After: row})
			}
		}
		tx, _ := db.BeginTx(ctx, nil)
		if err := ab.applyBatch(ctx, tx, rcs); err != nil {
			tx.Rollback()
			t.Fatalf("第 %d 批: %v", round, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		for _, rc := range rcs {
			if err := ar.apply(ctx, db, rc); err != nil {
				t.Fatalf("逐行: %v", err)
			}
		}
	}
	b, r := dumpTable(t, db, "g_batch"), dumpTable(t, db, "g_row")
	if strings.Join(b, "\n") != strings.Join(r, "\n") {
		t.Fatalf("批量与逐行结果不同:批量 %d 行,逐行 %d 行", len(b), len(r))
	}
	if len(b) != len(live) {
		t.Fatalf("影子表 %d 行,应为 %d 行", len(b), len(live))
	}
}

// 撞了别的唯一键:批量写法不能去删 / 改别的行,要交给逐行写法报 ErrUniqueConflict。
func TestMySQL_ApplyBatchNeverOverwritesAnotherRow(t *testing.T) {
	db, schema := mysqlDB(t)
	ctx := context.Background()
	mustExec(t, db, "CREATE TABLE t (id INT NOT NULL PRIMARY KEY, u INT)")
	mustExec(t, db, "CREATE TABLE g (id INT NOT NULL PRIMARY KEY, u INT, UNIQUE KEY uq_u (u))")
	mustExec(t, db, "INSERT INTO g VALUES (1, 10)")
	src, _, _ := loadMeta(ctx, db, schema, "t")
	dst, _, _ := loadMeta(ctx, db, schema, "g")
	cm, _ := newColMap(src, dst, nil)
	a := newApplier(cm, "g")
	tx, _ := db.BeginTx(ctx, nil)
	err := a.applyBatch(ctx, tx, []RowChange{{Kind: RowInsert, After: []any{int32(2), int32(10)}}})
	tx.Rollback()
	if err != errBatchFallback {
		t.Fatalf("应返回 errBatchFallback,实际 %v", err)
	}
	if got := dumpTable(t, db, "g"); len(got) != 1 {
		t.Fatalf("另一行不应被动过: %v", got)
	}
}

// #200:binlog 去掉了 BINARY(n) 末尾的 0x00。按 n 补回去,逐行与批量重放都要找得到这一行。
func TestMySQL_BinaryKeyWithTrailingZerosReplays(t *testing.T) {
	db, schema := mysqlDB(t)
	ctx := context.Background()
	mustExec(t, db, "CREATE TABLE t (k BINARY(4) NOT NULL PRIMARY KEY, v INT)")
	for _, g := range []string{"g_row", "g_batch"} {
		mustExec(t, db, "CREATE TABLE "+g+" LIKE t")
		mustExec(t, db, "INSERT INTO "+g+" VALUES (X'61620000', 1), (X'63000000', 1)")
	}
	// 真 binlog 里这一行的键是什么样
	mustExec(t, db, "INSERT INTO t VALUES (X'61620000', 1)")
	bl := realBinlog(t, db, schema, "t")
	head, _ := bl.Head(ctx)
	s, err := bl.Stream(ctx, head)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	mustExec(t, db, "UPDATE t SET v = 2")
	var upd RowChange
	for upd.Kind == 0 {
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		ev, err := s.Next(c)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if len(ev.Rows) > 0 {
			upd = ev.Rows[0]
		}
	}
	if k, _ := upd.Before[0].(string); k != "ab" {
		t.Logf("binlog 里的键是 %q(本测试假定末尾的 0x00 被去掉)", upd.Before[0])
	}
	del := RowChange{Kind: RowDelete, Before: []any{"c", int32(1)}}

	src, _, _ := loadMeta(ctx, db, schema, "t")
	for _, g := range []string{"g_row", "g_batch"} {
		dst, _, _ := loadMeta(ctx, db, schema, g)
		cm, _ := newColMap(src, dst, nil)
		a := newApplier(cm, g)
		if g == "g_row" {
			for _, rc := range []RowChange{upd, del} {
				if err := a.apply(ctx, db, rc); err != nil {
					t.Fatal(err)
				}
			}
		} else {
			tx, _ := db.BeginTx(ctx, nil)
			if err := a.applyBatch(ctx, tx, []RowChange{upd, del}); err != nil {
				tx.Rollback() // 不回滚就退出,清理时 DROP DATABASE 会一直等它的锁
				t.Fatal(err)
			}
			tx.Commit()
		}
		got := dumpBinary(t, db, g)
		if got != "61620000=2" {
			t.Errorf("%s: 应只剩改过的那一行,实际 %s", g, got)
		}
	}
}

func dumpBinary(t *testing.T, db *sql.DB, table string) string {
	t.Helper()
	rows, err := db.Query("SELECT HEX(k), v FROM " + table + " ORDER BY k")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		var v int
		rows.Scan(&k, &v)
		out = append(out, fmt.Sprintf("%s=%d", strings.ToLower(k), v))
	}
	return strings.Join(out, ",")
}
