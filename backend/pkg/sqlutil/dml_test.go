package sqlutil

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestParseDML_Supported(t *testing.T) {
	for _, c := range []struct {
		d                                 DMLDialect
		sql                               string
		verb, schema, table, alias, where string
		cols                              []string
		order, limit, volatile, tableSQL  string
	}{
		{d: DMLMySQL, sql: "UPDATE t_order SET status = 'x', amt = amt + 1 WHERE id = 3;",
			verb: "UPDATE", table: "t_order", where: "id = 3", cols: []string{"status", "amt"}, tableSQL: "t_order"},
		{d: DMLMySQL, sql: "update `shop`.`t order` o set o.`s` = 1 where o.id in (select id from x where y = 'a;b') order by o.id limit 10",
			verb: "UPDATE", schema: "shop", table: "t order", alias: "o", where: "o.id in (select id from x where y = 'a;b')",
			cols: []string{"s"}, order: "o.id", limit: "10", tableSQL: "`shop`.`t order`"},
		{d: DMLMySQL, sql: "DELETE LOW_PRIORITY FROM t WHERE created < '2026-01-01' -- 清理\n ORDER BY id LIMIT 1000",
			verb: "DELETE", table: "t", where: "created < '2026-01-01'", order: "id", limit: "1000", tableSQL: "t"},
		{d: DMLMySQL, sql: "DELETE FROM t", verb: "DELETE", table: "t", tableSQL: "t"},
		{d: DMLMySQL, sql: "UPDATE t SET a = 1 WHERE b = 2--x", verb: "UPDATE", table: "t", where: "b = 2--x", cols: []string{"a"}, tableSQL: "t"},
		{d: DMLMySQL, sql: "UPDATE t SET a = 1 WHERE ts < NOW()", verb: "UPDATE", table: "t", where: "ts < NOW()", cols: []string{"a"}, volatile: "NOW", tableSQL: "t"},
		{d: DMLMySQL, sql: "UPDATE t SET updated = NOW() WHERE id = 1", verb: "UPDATE", table: "t", where: "id = 1", cols: []string{"updated"}, tableSQL: "t"},
		{d: DMLMySQL, sql: "UPDATE t SET a = 1 WHERE now = 1", verb: "UPDATE", table: "t", where: "now = 1", cols: []string{"a"}, tableSQL: "t"},
		{d: DMLPostgres, sql: `UPDATE ONLY public."Order" AS o SET "Status" = E'it\'s', n = $tag$a;b$tag$ WHERE o.id = $1`,
			verb: "UPDATE", schema: "public", table: "Order", alias: "o", where: "o.id = $1", cols: []string{"Status", "n"}, tableSQL: `public."Order"`},
		{d: DMLPostgres, sql: `DELETE FROM t WHERE note = 'a\' AND x = 1`, verb: "DELETE", table: "t", where: `note = 'a\' AND x = 1`, tableSQL: "t"},
		{d: DMLPostgres, sql: "DELETE FROM t WHERE ts < CURRENT_TIMESTAMP", verb: "DELETE", table: "t", where: "ts < CURRENT_TIMESTAMP", volatile: "CURRENT_TIMESTAMP", tableSQL: "t"},
	} {
		got, err := ParseDML(c.sql, c.d)
		if err != nil {
			t.Errorf("%s: %v", c.sql, err)
			continue
		}
		if got.Verb != c.verb || got.Schema != c.schema || got.Table != c.table || got.Alias != c.alias || got.Where != c.where ||
			!slices.Equal(got.SetCols, c.cols) || got.OrderBy != c.order || got.Limit != c.limit || got.Volatile != c.volatile ||
			got.TableSQL != c.tableSQL {
			t.Errorf("%s:\n  得到 %+v", c.sql, *got)
		}
	}
}

func TestParseDML_Unsupported(t *testing.T) {
	for _, c := range []struct {
		d    DMLDialect
		sql  string
		want string
	}{
		{DMLMySQL, "UPDATE a, b SET a.x = b.x WHERE a.id = b.id", "多表"},
		{DMLMySQL, "UPDATE a JOIN b ON a.id = b.id SET a.x = 1", "多表"},
		{DMLMySQL, "DELETE a FROM a JOIN b ON a.id = b.id", "多表 DELETE"},
		{DMLMySQL, "DELETE FROM a USING a JOIN b", "USING"},
		{DMLMySQL, "UPDATE IGNORE t SET a = 1", "IGNORE"},
		{DMLMySQL, "UPDATE t SET a = 'x\\'' WHERE id = 1", "反斜杠"},
		{DMLMySQL, "UPDATE /*+ NO_INDEX(t) */ t SET a = 1", "提示"},
		{DMLMySQL, "/*!40000 UPDATE t SET a = 1 */", "可执行注释"},
		{DMLMySQL, "UPDATE t SET a = 1; DELETE FROM t", "一条语句"},
		{DMLMySQL, "UPDATE t PARTITION (p1) SET a = 1", "PARTITION"},
		{DMLMySQL, "UPDATE t SET b.x = 1 WHERE id = 1", "别的表"},
		{DMLMySQL, "SELECT 1", "不是 UPDATE"},
		{DMLMySQL, "WITH x AS (SELECT 1) UPDATE t SET a = 1", "WITH"},
		{DMLPostgres, "UPDATE t SET a = x.a FROM x WHERE t.id = x.id", "FROM"},
		{DMLPostgres, "DELETE FROM t USING x WHERE t.id = x.id", "USING"},
		{DMLPostgres, "UPDATE t SET (a, b) = (1, 2) WHERE id = 1", "行构造"},
		{DMLPostgres, "DELETE FROM t WHERE id = 1 RETURNING *", "RETURNING"},
		{DMLPostgres, "UPDATE t SET a = 1 WHERE CURRENT OF c", "CURRENT OF"},
		{DMLPostgres, "UPDATE t SET a = 1 WHERE a IS DISTINCT FROM b", "FROM"},
		{DMLPostgres, "UPDATE t SET a = 1 WHERE id = 1 LIMIT 1", "LIMIT"},
		{DMLPostgres, "UPDATE a.b.c SET x = 1", "层级"},
	} {
		_, err := ParseDML(c.sql, c.d)
		var u *ErrDMLUnsupported
		if !errors.As(err, &u) || !strings.Contains(u.Reason, c.want) {
			t.Errorf("%s: 应认不出(%s),实际 %v", c.sql, c.want, err)
		}
	}
}
