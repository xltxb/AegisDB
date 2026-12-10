package sqlutil

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestParseDML_Insert(t *testing.T) {
	for _, c := range []struct {
		d     DMLDialect
		sql   string
		table string
		cols  []string
		kind  string
		rows  [][]string
	}{
		{DMLPostgres, `INSERT INTO public."T" (id, v) VALUES (1, 'a,b'), (2, f(1, 2))`, "T", []string{"id", "v"}, "values", [][]string{{"1", "'a,b'"}, {"2", "f(1, 2)"}}},
		{DMLPostgres, "INSERT INTO t AS x SELECT * FROM s JOIN u ON s.id = u.id", "t", nil, "select", nil},
		{DMLPostgres, "INSERT INTO t OVERRIDING SYSTEM VALUE VALUES (1)", "t", nil, "values", [][]string{{"1"}}},
		{DMLPostgres, "INSERT INTO t DEFAULT VALUES", "t", nil, "default", nil},
		{DMLMySQL, "insert low_priority into `db`.`t` (`id`, name) value (1, now())", "t", []string{"id", "name"}, "values", [][]string{{"1", "now()"}}},
		{DMLMySQL, "INSERT t SET id = 3, v = concat('a', 'b')", "t", []string{"id", "v"}, "set", [][]string{{"3", "concat('a', 'b')"}}},
		{DMLMySQL, "INSERT INTO t (a) (SELECT a FROM s)", "t", []string{"a"}, "select", nil},
	} {
		got, err := ParseDML(c.sql, c.d)
		if err != nil {
			t.Errorf("%s: %v", c.sql, err)
			continue
		}
		if got.Verb != "INSERT" || got.Table != c.table || !slices.Equal(got.InsertCols, c.cols) || got.InsertKind != c.kind || len(got.InsertRows) != len(c.rows) {
			t.Errorf("%s:\n  %+v", c.sql, *got)
			continue
		}
		for i := range c.rows {
			if !slices.Equal(got.InsertRows[i], c.rows[i]) {
				t.Errorf("%s 第 %d 行: %q", c.sql, i, got.InsertRows[i])
			}
		}
	}
	for _, c := range []struct {
		d         DMLDialect
		sql, want string
	}{
		{DMLMySQL, "INSERT IGNORE INTO t VALUES (1)", "IGNORE"},
		{DMLMySQL, "INSERT INTO t VALUES (1) ON DUPLICATE KEY UPDATE v = 2", "ON DUPLICATE"},
		{DMLMySQL, "INSERT INTO t VALUES (1) AS n ON DUPLICATE KEY UPDATE v = n.v", "ON DUPLICATE"},
		{DMLMySQL, "INSERT INTO t PARTITION (p1) VALUES (1)", "PARTITION"},
		{DMLMySQL, "INSERT INTO t VALUES ROW(1), ROW(2)", "认不出"},
		{DMLMySQL, "INSERT INTO t TABLE s", "认不出"},
		{DMLPostgres, "INSERT INTO t VALUES (1) ON CONFLICT DO NOTHING", "ON CONFLICT"},
		{DMLPostgres, "INSERT INTO t VALUES (1) RETURNING id", "RETURNING"},
		{DMLPostgres, "INSERT INTO t WITH x AS (SELECT 1) SELECT * FROM x", "WITH"},
		{DMLPostgres, "INSERT t VALUES (1)", "认不出"},
		{DMLPostgres, "WITH x AS (SELECT 1) INSERT INTO t SELECT * FROM x", "WITH"},
	} {
		_, err := ParseDML(c.sql, c.d)
		var u *ErrDMLUnsupported
		if !errors.As(err, &u) || !strings.Contains(u.Reason, c.want) {
			t.Errorf("%s: 应认不出(%s),实际 %v", c.sql, c.want, err)
		}
	}
}

// MySQL 的 -- 后跟控制字符也是注释(服务器把 0x00-0x20、0x7F 都当分隔),解析器要和它一致(#405)。
func TestParseDML_MySQLDashDashControl(t *testing.T) {
	d, err := ParseDML("INSERT INTO t (v, id) VALUES ('n' --\x01 '\n, 100) #', 7)", DMLMySQL)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.InsertRows) != 1 || len(d.InsertRows[0]) != 2 || strings.TrimSpace(d.InsertRows[0][1]) != "100" {
		t.Fatalf("应按注释读成 ('n', 100): %+v", d.InsertRows)
	}
	if d, err := ParseDML("UPDATE t SET a = 1--1 WHERE id = 2", DMLMySQL); err != nil || !strings.Contains(d.Where, "id = 2") {
		t.Fatalf("1--1 仍是减负一: %+v %v", d, err)
	}
}
