package sqlutil

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// Oracle 方言(#397)。
func TestParseDML_Oracle(t *testing.T) {
	for _, c := range []struct {
		sql, verb, schema, table, alias, where string
		cols                                   []string
	}{
		{sql: "update hr.employees e set e.salary = e.salary * 1.1, note = q'[it's; a]' where e.dept_id = 10",
			verb: "UPDATE", schema: "HR", table: "EMPLOYEES", alias: "e", where: "e.dept_id = 10", cols: []string{"salary", "note"}},
		{sql: `DELETE "Hr"."Emp" WHERE id IN (1, 2) -- 注释`, verb: "DELETE", schema: "Hr", table: "Emp", where: "id IN (1, 2)"},
		{sql: "DELETE FROM emp x WHERE x.name = N'中文' AND x.tag = nq'{a}'", verb: "DELETE", table: "EMP", alias: "x", where: "x.name = N'中文' AND x.tag = nq'{a}'"},
		{sql: "DELETE /*+ INDEX(t) */ FROM t WHERE a = 1", verb: "DELETE", table: "T", where: "a = 1"},
		{sql: "UPDATE t SET a# = 1 WHERE b = 'x''y'", verb: "UPDATE", table: "T", where: "b = 'x''y'", cols: []string{"a#"}},
	} {
		got, err := ParseDML(c.sql, DMLOracle)
		if err != nil {
			t.Errorf("%s: %v", c.sql, err)
			continue
		}
		if got.Verb != c.verb || got.Schema != c.schema || got.Table != c.table || got.Alias != c.alias || got.Where != c.where || !slices.Equal(got.SetCols, c.cols) {
			t.Errorf("%s:\n  %+v", c.sql, *got)
		}
	}
	ins, err := ParseDML("INSERT INTO hr.emp e (id, name) VALUES (7, q'(a,b)')", DMLOracle)
	if err != nil || ins.Table != "EMP" || ins.Alias != "e" || len(ins.InsertRows) != 1 || ins.InsertRows[0][1] != "q'(a,b)'" {
		t.Errorf("Oracle INSERT: %+v %v", ins, err)
	}
	for sql, want := range map[string]string{
		"UPDATE t@remote SET a = 1":                       "@dblink",
		"UPDATE t SET a = 1 RETURNING a INTO :x":          "RETURNING",
		"DELETE FROM t WHERE a = 1 RETURN a INTO :x":      "RETURNING",
		"DELETE FROM t WHERE a = 1 LOG ERRORS INTO e":     "LOG ERRORS",
		"INSERT ALL INTO t VALUES (1) SELECT * FROM dual": "认不出",
		"UPDATE t SET a = 1 WHERE b = 2 ORDER BY c":       "ORDER BY",
	} {
		_, err := ParseDML(sql, DMLOracle)
		var u *ErrDMLUnsupported
		if !errors.As(err, &u) || !strings.Contains(u.Reason, want) {
			t.Errorf("%s: 应认不出(%s),实际 %v", sql, want, err)
		}
	}
	for sql, vol := range map[string]string{
		"DELETE FROM t WHERE ROWNUM <= 1000":        "ROWNUM",
		"UPDATE t SET a = 1 WHERE d < SYSDATE - 7":  "SYSDATE",
		"DELETE FROM t WHERE r < DBMS_RANDOM.VALUE": "DBMS_RANDOM",
	} {
		got, err := ParseDML(sql, DMLOracle)
		if err != nil || got.Volatile != vol {
			t.Errorf("%s: 易变应为 %s,实际 %+v %v", sql, vol, got, err)
		}
	}
}
