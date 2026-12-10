package sqlutil

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// SQL Server 方言(#399)。
func TestParseDML_MSSQL(t *testing.T) {
	for _, c := range []struct {
		sql, verb, schema, table, where string
		cols                            []string
	}{
		{sql: "UPDATE [dbo].[Order Items] SET [qty] = qty + 1, note = N'中文''s', s = CASE WHEN a = 1 THEN 1 ELSE 2 END WHERE id IN (SELECT id FROM x)",
			verb: "UPDATE", schema: "dbo", table: "Order Items", where: "id IN (SELECT id FROM x)", cols: []string{"qty", "note", "s"}},
		{sql: "DELETE dbo.t WHERE a = 1;", verb: "DELETE", schema: "dbo", table: "t", where: "a = 1"},
		{sql: `DELETE FROM "t" WHERE b = 'x' -- c`, verb: "DELETE", table: "t", where: "b = 'x'"},
	} {
		got, err := ParseDML(c.sql, DMLMSSQL)
		if err != nil {
			t.Errorf("%s: %v", c.sql, err)
			continue
		}
		if got.Verb != c.verb || got.Schema != c.schema || got.Table != c.table || got.Where != c.where || !slices.Equal(got.SetCols, c.cols) {
			t.Errorf("%s:\n  %+v", c.sql, *got)
		}
	}
	ins, err := ParseDML("INSERT dbo.t (id, v) VALUES (1, N'a'), (2, 'b')", DMLMSSQL)
	if err != nil || ins.InsertKind != "values" || len(ins.InsertRows) != 2 || ins.InsertBodyPos != strings.Index("INSERT dbo.t (id, v) VALUES (1, N'a'), (2, 'b')", "VALUES") {
		t.Errorf("SQL Server INSERT: %+v %v", ins, err)
	}
	if ins, err := ParseDML("INSERT INTO t (v) SELECT v FROM s WHERE x = 1", DMLMSSQL); err != nil || ins.InsertKind != "select" {
		t.Errorf("INSERT … SELECT: %+v %v", ins, err)
	}
	for sql, want := range map[string]string{
		"UPDATE t SET a = 1 WHERE id = 1\nUPDATE t2 SET b = 2": "一条语句",
		"DELETE FROM t WHERE id = 1 EXEC sp_who":               "一条语句",
		"UPDATE t SET a = 1 WHERE id = 1 DECLARE @x INT":       "一条语句",
		"UPDATE TOP (10) t SET a = 1":                          "TOP",
		"DELETE TOP (5) FROM t":                                "TOP",
		"UPDATE t WITH (ROWLOCK) SET a = 1":                    "WITH",
		"UPDATE t SET a = 1 OUTPUT inserted.a WHERE id = 1":    "OUTPUT",
		"DELETE FROM t WHERE id = 1 OPTION (MAXDOP 1)":         "OPTION",
		"UPDATE a SET a.x = 1 FROM t a JOIN u ON a.id = u.id":  "FROM",
		"INSERT INTO t VALUES (1) INSERT INTO t VALUES (2)":    "一条语句",
		"INSERT INTO t OUTPUT inserted.id VALUES (1)":          "OUTPUT",
		"INSERT INTO t EXEC p":                                 "一条语句",
	} {
		_, err := ParseDML(sql, DMLMSSQL)
		var u *ErrDMLUnsupported
		if !errors.As(err, &u) || !strings.Contains(u.Reason, want) {
			t.Errorf("%q: 应认不出(%s),实际 %v", sql, want, err)
		}
	}
	if got, _ := ParseDML("DELETE FROM t WHERE d < GETDATE()", DMLMSSQL); got == nil || got.Volatile != "GETDATE" {
		t.Errorf("GETDATE 应算易变: %+v", got)
	}
}
