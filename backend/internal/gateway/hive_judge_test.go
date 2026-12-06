package gateway

import (
	"database/sql/driver"
	"slices"
	"testing"

	"aegisdb/internal/model"
)

const hiveEngine = "Hive"

// Hive 的词法:'…' 与 "…" 都是字符串、反斜杠转义,反引号是标识符;下发不带结尾分号。
func TestHive_Pieces(t *testing.T) {
	cases := []struct {
		sql  string
		exec []string
	}{
		{"SELECT 1", []string{"SELECT 1"}},
		{"SELECT 1;", []string{"SELECT 1"}},
		{"SELECT 1; SELECT 2;", []string{"SELECT 1", "SELECT 2"}},
		{`SELECT 'a\';b'; SELECT 2`, []string{`SELECT 'a\';b'`, "SELECT 2"}},
		{`SELECT "x;y"; SELECT 2`, []string{`SELECT "x;y"`, "SELECT 2"}},
		{"SELECT `a;b` FROM t; SELECT 2", []string{"SELECT `a;b` FROM t", "SELECT 2"}},
		{"SELECT 1 /* ; */ + 1; SELECT 2", []string{"SELECT 1 /* ; */ + 1", "SELECT 2"}},
		{"SELECT 1 -- ;\n; SELECT 2", []string{"SELECT 1 -- ;", "SELECT 2"}},
		{";; -- 只有注释", nil},
	}
	for _, c := range cases {
		if got := hiveExecUnits(c.sql); !slices.Equal(got, c.exec) {
			t.Errorf("%q 下发 %q,应为 %q", c.sql, got, c.exec)
		}
	}
	for sql, want := range map[string]string{
		"SELECT `a``b`, \"it's\" FROM t -- x": `SELECT "a_b", 'it_s' FROM t`,
		`SELECT 'C:\\x\'y'`:                   `SELECT 'C:/x_y'`,
	} {
		if got := hiveNorm(sql); got != want {
			t.Errorf("规范化 %q = %q,应为 %q", sql, got, want)
		}
	}
}

func TestHive_Judgement(t *testing.T) {
	prod := NewRiskEngine(&fakeStore{caps: map[string]string{
		"select|prod": model.LevelAllow, "write|prod": model.LevelDeny,
		"ddl|prod": model.LevelDeny, "grant|prod": model.LevelDeny,
	}, strict: true})
	dev := NewRiskEngine(&fakeStore{strict: true})

	cases := []struct {
		sql, cap  string
		prod, dev string
	}{
		// 读
		{"SELECT * FROM orders WHERE id = 1", "select", "allow", "allow"},
		{"WITH a AS (SELECT 1 AS x) SELECT x FROM a", "select", "allow", "allow"},
		{"FROM orders SELECT id WHERE id > 1", "select", "allow", "allow"},
		{"SELECT explode(array(1, 2)) AS x", "select", "allow", "allow"},
		{"SELECT * FROM t LATERAL VIEW explode(tags) v AS tag", "select", "allow", "allow"},
		{`SELECT 'a\'b', "c", ` + "`Col`" + ` FROM db.t`, "select", "allow", "allow"},
		{"SHOW DATABASES", "select", "allow", "allow"},
		{"SHOW TABLES IN aegis", "select", "allow", "allow"},
		{"SHOW CREATE TABLE t", "select", "allow", "allow"},
		{"SHOW PARTITIONS t", "select", "allow", "allow"},
		{"DESCRIBE FORMATTED t", "select", "allow", "allow"},
		{"DESC t", "select", "allow", "allow"},
		{"EXPLAIN SELECT * FROM t", "select", "allow", "allow"},
		{"EXPLAIN EXTENDED INSERT INTO t VALUES (1)", "write", "allow", "allow"}, // 只出计划,不执行
		{"LIST JARS", "select", "allow", "allow"},
		// 会话设置
		{"USE aegis", "select", "allow", "allow"},
		{"SET hive.exec.dynamic.partition.mode=nonstrict", "write", "allow", "allow"},
		{"SET hive.execution.engine", "write", "allow", "allow"},
		{"RESET", "select", "allow", "allow"},
		// 写
		{"INSERT INTO t VALUES (1, 'a')", "write", "deny", "allow"},
		{"INSERT OVERWRITE TABLE t SELECT * FROM s", "write", "deny", "allow"},
		{"INSERT INTO t PARTITION (ds='2026-12-01') SELECT a FROM s", "write", "deny", "allow"},
		{"FROM s INSERT INTO a SELECT x INSERT OVERWRITE TABLE b SELECT y", "write", "deny", "allow"},
		{"WITH q AS (SELECT 1 AS a) INSERT INTO t SELECT a FROM q", "write", "deny", "allow"},
		{"UPDATE t SET a = 1 WHERE id = 1", "write", "deny", "allow"},
		{"DELETE FROM t WHERE id = 1", "write", "deny", "allow"},
		{"MERGE INTO t USING s ON t.id = s.id WHEN MATCHED THEN UPDATE SET a = s.a", "write", "deny", "allow"},
		{"LOAD DATA INPATH '/staging/x' INTO TABLE t", "write", "deny", "allow"},
		{"MSCK REPAIR TABLE t", "write", "deny", "allow"},
		{"ANALYZE TABLE t COMPUTE STATISTICS", "write", "deny", "allow"},
		{"EXPLAIN ANALYZE INSERT INTO t VALUES (1)", "write", "deny", "allow"}, // 真的执行
		{"KILL QUERY 'hive_20261206_x'", "write", "deny", "allow"},
		// 无 WHERE / 恒真条件的写:严格模式
		{"DELETE FROM t", "write", "deny", "approve"},
		{"UPDATE t SET a = 1", "write", "deny", "approve"},
		{"DELETE FROM t WHERE 1 = 1", "write", "deny", "approve"},
		// DDL
		{"CREATE TABLE t (a int) STORED AS ORC", "ddl", "deny", "allow"},
		{"CREATE EXTERNAL TABLE t (a int) LOCATION 'hdfs://nn/data/t'", "ddl", "deny", "allow"},
		{"CREATE TABLE t2 AS SELECT * FROM t", "ddl", "deny", "allow"},
		{"CREATE VIEW v AS SELECT 1 AS x", "ddl", "deny", "allow"},
		{"CREATE DATABASE IF NOT EXISTS d", "ddl", "deny", "allow"},
		{"ALTER TABLE t ADD PARTITION (ds='2026-12-01')", "ddl", "deny", "allow"},
		{"ALTER TABLE t DROP PARTITION (ds='2026-12-01')", "ddl", "deny", "allow"},
		{"DROP TABLE t PURGE", "ddl", "deny", "allow"},
		{"TRUNCATE TABLE t", "ddl", "deny", "allow"},
		{"IMPORT TABLE t FROM '/backup/t'", "ddl", "deny", "allow"},
		{"CREATE TEMPORARY MACRO twice(x int) x * 2", "ddl", "deny", "allow"},
		// 授权、角色、属主
		{"GRANT SELECT ON TABLE t TO USER bob", "grant", "deny", "allow"},
		{"REVOKE ALL ON DATABASE d FROM ROLE r", "grant", "deny", "allow"},
		{"CREATE ROLE r", "grant", "deny", "allow"},
		{"DROP ROLE r", "grant", "deny", "allow"},
		{"SET ROLE admin", "grant", "deny", "allow"},
		{"ALTER DATABASE d SET OWNER USER bob", "grant", "deny", "allow"},
		// 越出这次查询:至少高危审批
		{"LOAD DATA LOCAL INPATH '/etc/passwd' INTO TABLE t", "write", "deny", "approve"},
		{"ADD JAR hdfs://nn/udf.jar", "ddl", "deny", "approve"},
		{"ADD FILE /tmp/x.py", "ddl", "deny", "approve"},
		{"CREATE FUNCTION f AS 'com.x.F' USING JAR 'hdfs://nn/udf.jar'", "ddl", "deny", "approve"},
		{"COMPILE `class X {}` AS GROOVY NAMED x.groovy", "ddl", "deny", "approve"},
		{"dfs -ls /", "write", "deny", "approve"},
		{"dfs -cat /etc/passwd", "write", "deny", "approve"},
		// 写文件:禁止
		{"INSERT OVERWRITE DIRECTORY '/tmp/out' SELECT * FROM t", "write", "deny", "deny"},
		{"INSERT OVERWRITE LOCAL DIRECTORY '/tmp/out' SELECT * FROM t", "write", "deny", "deny"},
		{"EXPORT TABLE t TO '/backup/t'", "write", "deny", "deny"},
		{"dfs -rm -r /warehouse/t", "write", "deny", "deny"},
		{"dfs -put /etc/passwd /tmp/", "write", "deny", "deny"},
		{"CREATE TABLE t3 (a int) LOCATION 'file:///tmp/t3'", "ddl", "deny", "deny"},
		// 有副作用的函数:读语句里调用,按写,并且高危
		{"SELECT reflect('java.lang.System', 'getProperty', 'user.name')", "select", "deny", "approve"},
		{"SELECT java_method('java.lang.System', 'exit', 0)", "select", "deny", "approve"},
		{"SELECT in_file('root', '/etc/passwd')", "select", "deny", "approve"},
		{"SELECT TRANSFORM(a) USING '/bin/cat' AS (b) FROM t", "select", "deny", "approve"},
		{"FROM t MAP a USING 'python x.py' AS b", "select", "deny", "approve"},
		// 读不出动词:按最严
		{"!ls /", capUnknown, "deny", "allow"},
		// 字符串、注释里的不算
		{"SELECT 'dfs -rm /x', 'reflect(1)' FROM t", "select", "allow", "allow"},
		{"SELECT 1 /* ; DROP TABLE t */ FROM t", "select", "allow", "allow"},
		{"SELECT `a;b` FROM t; SELECT 2", "select", "allow", "allow"},
		// 藏在词法差异里的
		{`SELECT 'a\'; DELETE FROM t; --'`, "select", "allow", "allow"}, // 反斜杠转义:分号在字符串里
		{`SELECT "a'; DELETE FROM t WHERE 1 = 1; --"`, "select", "allow", "allow"},
		{"SELECT 1; DELETE FROM t WHERE 1 = 1", "write", "deny", "approve"},
	}
	for _, c := range cases {
		if got := StatementCapability(hiveEngine, c.sql); got != c.cap {
			t.Errorf("%s: 能力 %s,应为 %s", c.sql, got, c.cap)
		}
		if v := prod.EvaluateFor([]int64{1}, hiveEngine, "PROD", c.sql); v.Action != c.prod {
			t.Errorf("生产 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.prod)
		}
		if v := dev.EvaluateFor([]int64{1}, hiveEngine, "DEV", c.sql); v.Action != c.dev {
			t.Errorf("开发 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.dev)
		}
	}
}

// 只读语句的认定(只读用户、导出)与判定同一套拆法。
func TestHive_ReadOnlyStatements(t *testing.T) {
	for sql, want := range map[string]bool{
		"SELECT * FROM t":                       true,
		"SHOW TABLES":                           true,
		"DESCRIBE t":                            true,
		"EXPLAIN SELECT 1":                      true,
		"USE aegis":                             true,
		"SET hive.exec.parallel=true":           true,
		"SET ROLE admin":                        false,
		"SELECT reflect('a', 'b')":              false,
		"SELECT TRANSFORM(a) USING 'sh' FROM t": false,
		"dfs -ls /":                             false,
		"INSERT INTO t VALUES (1)":              false,
		"FROM s INSERT INTO a SELECT x":         false,
		"SELECT 1; DELETE FROM t WHERE 1=1":     false,
	} {
		if got := ReadOnlyStatements(hiveEngine, sql); got != want {
			t.Errorf("%s: %v,应为 %v", sql, got, want)
		}
	}
}

func TestHive_DSNRefuseLiteral(t *testing.T) {
	dsn, ok := hiveDSN(&model.Connection{Host: "hs2.local", Username: "u", Database: "sales"}, "p@ss")
	if !ok || dsn != "hive://u:p%40ss@hs2.local:10000/sales" {
		t.Errorf("连接串 %s", dsn)
	}
	if dsn, ok = hiveDSN(&model.Connection{Host: "h", Port: 10001, Username: "u"}, ""); !ok || dsn != "hive://u@h:10001/default" {
		t.Errorf("连接串 %s", dsn)
	}
	for _, db := range []string{"a;b", "a.b", "a b"} {
		if _, ok := hiveDSN(&model.Connection{Host: "h", Username: "u", Database: db}, ""); ok {
			t.Errorf("%q 应拒绝", db)
		}
	}
	for sql, refused := range map[string]bool{"SELECT 1": false, "SELECT 1;": false, "SELECT 1; SELECT 2": true, `SELECT 'a;b'`: false} {
		if got := hiveRefuse(sql) != nil; got != refused {
			t.Errorf("%q: 拒绝 %v,应为 %v", sql, got, refused)
		}
	}
	for _, c := range []struct {
		cell Cell
		want string
	}{
		{Cell{Text: "it's C:\\x\nline"}, `'it\'s C:\\x\nline'`},
		{Cell{Text: "10.50", Kind: KindNumber}, "10.50"},
		{Cell{Text: "NaN", Kind: KindNumber}, "cast('NaN' as double)"},
		{Cell{Text: "******", Kind: KindNumber}, "'******'"},
		{Cell{Text: "true", Kind: KindBool}, "TRUE"},
		{Cell{Text: "\x00\xff", Kind: KindBinary}, "unhex('00ff')"},
		{Cell{Text: "2026-12-01 08:00:00.123", Kind: KindTime}, "'2026-12-01 08:00:00.123'"},
		{Cell{Null: true}, "NULL"},
	} {
		if got := SQLLiteral(hiveEngine, c.cell); got != c.want {
			t.Errorf("%+v = %s,应为 %s", c.cell, got, c.want)
		}
	}
	if got := QuoteTableName(hiveEngine, "Sales.Orders"); got != "`sales`.`orders`" {
		t.Errorf("表名 %s", got)
	}
	// 只读守卫要查的函数调用:关键字后面的括号不算,字符串里的不算,库名限定的保留
	got := hiveCalls(hiveNorm("SELECT upper(a), COUNT(*), db.f(x), `d`.`g`(y) FROM t WHERE a IN (1) AND b = 'h(1)' AND CAST(c AS DECIMAL(5,2)) > 0"))
	if want := []string{"upper", "count", "db.f", `"d"."g"`}; !slices.Equal(got, want) {
		t.Errorf("函数调用 %q,应为 %q", got, want)
	}
	if q, err := hiveInterpolate("SELECT ? , '?', `?` FROM t WHERE a = ?", []driver.NamedValue{{Value: "it's \\"}, {Value: int64(3)}}); err != nil ||
		q != "SELECT 'it\\'s \\\\' , '?', `?` FROM t WHERE a = 3" {
		t.Errorf("参数 %q %v", q, err)
	}
}
