package gateway

import (
	"slices"
	"testing"

	"aegisdb/internal/model"
)

const dbxEngine = "Databricks"

// 下发单元:逐条;复合语句从开头到结尾整段一个单元。
func TestDatabricks_ExecUnits(t *testing.T) {
	cases := []struct {
		sql  string
		exec []string
	}{
		{"SELECT 1", []string{"SELECT 1"}},
		{"SELECT 1;", []string{"SELECT 1"}},
		{"SELECT 1; SELECT 2;", []string{"SELECT 1", "SELECT 2"}},
		{"SELECT 'a;b', \"c;d\", `e;f` FROM main.sales.t; SELECT 2", []string{"SELECT 'a;b', \"c;d\", `e;f` FROM main.sales.t", "SELECT 2"}},
		{`SELECT 'a\';b'; SELECT 2`, []string{`SELECT 'a\';b'`, "SELECT 2"}},
		{`SELECT r'a\';b'`, []string{`SELECT r'a\'`, "b'"}},
		{"SELECT 1 /* ; /* ; */ ; */; SELECT 2", []string{"SELECT 1 /* ; /* ; */ ; */", "SELECT 2"}},
		{"SELECT 1 -- ;\n; SELECT 2", []string{"SELECT 1 -- ;", "SELECT 2"}},
		{"CREATE FUNCTION f() RETURNS INT LANGUAGE PYTHON AS $$ x = 1; return x $$; SELECT 1",
			[]string{"CREATE FUNCTION f() RETURNS INT LANGUAGE PYTHON AS $$ x = 1; return x $$", "SELECT 1"}},
		{"SELECT 1; BEGIN SELECT 2; SELECT 3; END;", []string{"SELECT 1", "BEGIN SELECT 2; SELECT 3; END"}},
		{"lbl: BEGIN DECLARE x INT; END", []string{"lbl: BEGIN DECLARE x INT; END"}},
		{"BEGIN TRANSACTION; SELECT 1", []string{"BEGIN TRANSACTION", "SELECT 1"}},
		{"BEGIN; SELECT 1", []string{"BEGIN", "SELECT 1"}},
	}
	for _, c := range cases {
		if got := dbxExecUnits(c.sql); !slices.Equal(got, c.exec) {
			t.Errorf("%q 下发 %q,应为 %q", c.sql, got, c.exec)
		}
	}
	if dbxScript("SELECT 1; SELECT 2") || dbxScript("BEGIN TRANSACTION") || !dbxScript("BEGIN SELECT 1; END") {
		t.Error("复合语句认定不对")
	}
}

// 判定单元:控制结构剥开,条件包成 SELECT,EXECUTE IMMEDIATE 的字符串展开。
func TestDatabricks_JudgeUnits(t *testing.T) {
	cases := []struct {
		sql   string
		units []string
	}{
		{"BEGIN IF x > 0 THEN DELETE FROM t WHERE true; ELSEIF y THEN SELECT 1; ELSE UPDATE t SET a = 1 WHERE b; END IF; END",
			[]string{"SELECT x > 0", "DELETE FROM t WHERE true", "SELECT y", "SELECT 1", "UPDATE t SET a = 1 WHERE b", "END", "END"}},
		{"BEGIN DECLARE EXIT HANDLER FOR SQLEXCEPTION, NOT FOUND INSERT INTO log VALUES (1); DELETE FROM t WHERE a = 1; END",
			[]string{"INSERT INTO log VALUES (1)", "DELETE FROM t WHERE a = 1", "END"}},
		{"BEGIN WHILE (SELECT COUNT(*) FROM t) > 0 DO DELETE FROM t WHERE id = 1; END WHILE; END",
			[]string{"SELECT (SELECT COUNT(*) FROM t) > 0", "DELETE FROM t WHERE id = 1", "END", "END"}},
		{"BEGIN FOR r AS SELECT id FROM t DO INSERT INTO u VALUES (r.id); END FOR; END",
			[]string{"SELECT id FROM t", "INSERT INTO u VALUES (r.id)", "END", "END"}},
		{"BEGIN REPEAT SET VAR i = i + 1; UNTIL i > 3 END REPEAT; END", []string{"SET VAR i = i + 1", "SELECT i > 3", "END", "END"}},
		{"BEGIN CASE x WHEN 1 THEN DROP TABLE t; ELSE SELECT 1; END CASE; END",
			[]string{"SELECT x", "SELECT 1", "DROP TABLE t", "SELECT 1", "END", "END"}},
		{"BEGIN lbl: LOOP LEAVE lbl; END LOOP lbl; END", []string{"LEAVE lbl", "END", "END"}},
		{"BEGIN TRANSACTION", []string{"BEGIN TRANSACTION"}},
		{`EXECUTE IMMEDIATE 'DELETE FROM t WHERE true'`, []string{"EXECUTE IMMEDIATE '…'", "DELETE FROM t WHERE true"}},
		{`EXECUTE IMMEDIATE "INSERT INTO t VALUES ('a')"`, []string{"EXECUTE IMMEDIATE '…'", "INSERT INTO t VALUES ('…')"}},
	}
	for _, c := range cases {
		got := dbxJudgeUnits(c.sql)
		for i := range got {
			got[i] = chSanitizeUnitForTest(got[i])
		}
		if !slices.Equal(got, c.units) {
			t.Errorf("%q 判定单元 %q,应为 %q", c.sql, got, c.units)
		}
	}
}

func TestDatabricks_Judgement(t *testing.T) {
	prod := NewRiskEngine(&fakeStore{caps: map[string]string{
		"select|prod": model.LevelAllow, "write|prod": model.LevelDeny,
		"ddl|prod": model.LevelDeny, "grant|prod": model.LevelDeny,
	}, strict: true})
	dev := NewRiskEngine(&fakeStore{strict: true})

	cases := []struct {
		sql, cap  string
		prod, dev string
	}{
		// 读(Unity Catalog 三段名)
		{"SELECT * FROM main.sales.orders WHERE id = 1", "select", "allow", "allow"},
		{"SELECT * FROM `main`.`sales`.`orders` VERSION AS OF 3", "select", "allow", "allow"},
		{"WITH a AS (SELECT 1 AS x) SELECT x FROM a", "select", "allow", "allow"},
		{"FROM main.sales.orders SELECT id", "select", "allow", "allow"},
		{"(SELECT 1) UNION ALL (SELECT 2)", "select", "allow", "allow"},
		{"VALUES (1, 2)", "select", "allow", "allow"},
		{"TABLE main.sales.orders", "select", "allow", "allow"},
		{`SELECT 'a\'b', "c", r'\d+', X'00' FROM t`, "select", "allow", "allow"},
		{"SHOW TABLES IN main.sales", "select", "allow", "allow"},
		{"SHOW GRANTS ON TABLE main.sales.orders", "select", "allow", "allow"},
		{"DESCRIBE TABLE EXTENDED main.sales.orders", "select", "allow", "allow"},
		{"DESCRIBE HISTORY main.sales.orders", "select", "allow", "allow"},
		{"LIST VOLUMES IN main.sales", "select", "allow", "allow"},
		{"EXPLAIN SELECT * FROM t", "select", "allow", "allow"},
		{"EXPLAIN EXTENDED SELECT * FROM t", "select", "allow", "allow"},
		{"EXPLAIN INSERT INTO t VALUES (1)", "write", "allow", "allow"}, // 只出计划,不执行
		// 会话设置
		{"USE CATALOG main", "select", "allow", "allow"},
		{"USE main.sales", "select", "allow", "allow"},
		{"DECLARE VARIABLE x INT DEFAULT 1; SET VAR x = 2; SELECT x", "select", "allow", "allow"},
		{"RESET", "select", "allow", "allow"},
		{"SET spark.sql.ansi.enabled = true", "write", "allow", "allow"}, // 只改这个会话(连接不回池)
		{"CACHE TABLE c AS SELECT * FROM t", "select", "allow", "allow"},
		{"CLEAR CACHE", "select", "allow", "allow"},
		// 写
		{"INSERT INTO main.sales.orders (id, note) VALUES (1, 'a')", "write", "deny", "allow"},
		{"INSERT OVERWRITE main.sales.orders SELECT * FROM s", "write", "deny", "allow"},
		{"INSERT INTO t REPLACE WHERE d = '2024-01-01' SELECT * FROM s", "write", "deny", "allow"},
		{"UPDATE main.sales.orders SET note = 'x' WHERE id = 1", "write", "deny", "allow"},
		{"DELETE FROM main.sales.orders WHERE id = 1", "write", "deny", "allow"},
		{"MERGE INTO t USING s ON t.id = s.id WHEN MATCHED THEN UPDATE SET * WHEN NOT MATCHED THEN INSERT *", "write", "deny", "allow"},
		{"TRUNCATE TABLE main.sales.orders", "ddl", "deny", "allow"},
		{"WITH s AS (SELECT 1) INSERT INTO t SELECT * FROM s", "write", "deny", "allow"},
		{"FROM s INSERT INTO a SELECT x INSERT INTO b SELECT y", "write", "deny", "allow"},
		{"OPTIMIZE main.sales.orders ZORDER BY (id)", "write", "deny", "allow"},
		{"VACUUM main.sales.orders RETAIN 168 HOURS", "write", "deny", "allow"},
		{"RESTORE TABLE main.sales.orders TO VERSION AS OF 1", "write", "deny", "allow"},
		{"ANALYZE TABLE t COMPUTE STATISTICS", "write", "deny", "allow"},
		{"REFRESH TABLE t", "write", "deny", "allow"},
		{"MSCK REPAIR TABLE t", "write", "deny", "allow"},
		{"CALL main.sales.do_it(1)", "write", "deny", "allow"},
		// 复合语句里藏着的写
		{"BEGIN DECLARE n INT; IF n IS NULL THEN DELETE FROM t WHERE id = 1; END IF; END", "write", "deny", "allow"},
		{"BEGIN SELECT 1; INSERT INTO t VALUES (1); END", "write", "deny", "allow"},
		{"BEGIN FOR r AS SELECT id FROM t DO DELETE FROM u WHERE id = r.id; END FOR; END", "write", "deny", "allow"},
		{`EXECUTE IMMEDIATE 'INSERT INTO t VALUES (1)'`, "write", "deny", "allow"},
		// 动态语句读不出要执行什么:最严
		{"EXECUTE IMMEDIATE sql_text", "", "deny", "allow"},
		{"EXECUTE IMMEDIATE 'SELECT ' || 'x'", "", "deny", "allow"},
		// 无 WHERE / 恒真条件:严格模式
		{"DELETE FROM t", "write", "deny", "approve"},
		{"UPDATE t SET a = 1 WHERE 1 = 1", "write", "deny", "approve"},
		{"BEGIN IF true THEN DELETE FROM t; END IF; END", "write", "deny", "approve"},
		{`EXECUTE IMMEDIATE "DELETE FROM t"`, "write", "deny", "approve"},
		// DDL
		{"CREATE TABLE main.sales.t (id INT, note STRING) USING DELTA", "ddl", "deny", "allow"},
		{"CREATE OR REPLACE TABLE main.sales.t AS SELECT 1 AS id", "ddl", "deny", "allow"},
		{"REPLACE TABLE main.sales.t AS SELECT 1 AS id", "ddl", "deny", "allow"},
		{"CREATE VIEW main.sales.v AS SELECT id FROM main.sales.t", "ddl", "deny", "allow"},
		{"CREATE SCHEMA main.sales2", "ddl", "deny", "allow"},
		{"CREATE CATALOG c2", "ddl", "deny", "allow"},
		{"CREATE FUNCTION main.sales.f(x INT) RETURNS INT RETURN x * 2", "ddl", "deny", "allow"},
		{"CREATE TEMPORARY VIEW tv AS SELECT 1", "ddl", "deny", "allow"},
		{"ALTER TABLE main.sales.t ADD COLUMN c STRING", "ddl", "deny", "allow"},
		{"COMMENT ON TABLE main.sales.t IS 'x'", "ddl", "deny", "allow"},
		{"DROP TABLE main.sales.t", "ddl", "deny", "allow"},
		{"UNDROP TABLE main.sales.t", "ddl", "deny", "allow"},
		// 授权、属主、行过滤与列掩码
		{"GRANT SELECT ON TABLE main.sales.t TO `analysts`", "grant", "deny", "allow"},
		{"REVOKE SELECT ON SCHEMA main.sales FROM `analysts`", "grant", "deny", "allow"},
		{"DENY SELECT ON TABLE t TO `u`", "grant", "deny", "allow"},
		{"ALTER TABLE main.sales.t OWNER TO `admins`", "grant", "deny", "allow"},
		{"ALTER SCHEMA main.sales SET OWNER TO `admins`", "grant", "deny", "allow"},
		{"ALTER TABLE t SET ROW FILTER main.f.region ON (region)", "grant", "deny", "allow"},
		{"ALTER TABLE t ALTER COLUMN ssn SET MASK main.f.mask", "grant", "deny", "allow"},
		// 写文件:一律禁止
		{"INSERT OVERWRITE DIRECTORY 's3://b/out' USING parquet SELECT * FROM t", "write", "deny", "deny"},
		{"INSERT OVERWRITE LOCAL DIRECTORY '/tmp/out' SELECT * FROM t", "write", "deny", "deny"},
		{"FROM t INSERT OVERWRITE DIRECTORY '/x' SELECT *", "write", "deny", "deny"},
		{"PUT '/etc/passwd' INTO '/Volumes/main/s/v/p'", "write", "deny", "deny"},
		{"GET '/Volumes/main/s/v/p' TO '/tmp/p'", "write", "deny", "deny"},
		{"REMOVE '/Volumes/main/s/v/p'", "write", "deny", "deny"},
		{"CREATE TABLE t (a INT) LOCATION 'file:/tmp/t'", "ddl", "deny", "deny"},
		{`EXECUTE IMMEDIATE "INSERT OVERWRITE DIRECTORY '/x' SELECT 1"`, "write", "deny", "deny"},
		// 越出这次查询:至少高危审批
		{"COPY INTO main.sales.t FROM 's3://b/in' FILEFORMAT = CSV", "write", "deny", "approve"},
		{"CREATE TABLE ext (a INT) LOCATION 's3://b/ext'", "ddl", "deny", "approve"},
		{"CREATE EXTERNAL LOCATION l URL 's3://b' WITH (STORAGE CREDENTIAL c)", "ddl", "deny", "approve"},
		{"CREATE STORAGE CREDENTIAL c WITH (AWS_IAM_ROLE 'arn')", "ddl", "deny", "approve"},
		{"CREATE CONNECTION pg TYPE postgresql OPTIONS (host 'h')", "ddl", "deny", "approve"},
		{"CREATE FOREIGN CATALOG fc USING CONNECTION pg OPTIONS (database 'd')", "ddl", "deny", "approve"},
		{"CREATE CATALOG sc USING SHARE prov.share1", "ddl", "deny", "approve"},
		{"CREATE SHARE s1", "ddl", "deny", "approve"},
		{"CREATE RECIPIENT r1", "ddl", "deny", "approve"},
		{"GRANT SELECT ON SHARE s1 TO RECIPIENT r1", "grant", "deny", "approve"},
		{"CREATE FUNCTION f(x INT) RETURNS INT LANGUAGE PYTHON AS $$ return x $$", "ddl", "deny", "approve"},
		{"CREATE FUNCTION f AS 'com.x.F' USING JAR 's3://b/f.jar'", "ddl", "deny", "approve"},
		{"ADD JAR 's3://b/f.jar'", "ddl", "deny", "approve"},
		{"LIST 's3://b/in'", "select", "approve", "approve"},
		// 有副作用的函数:读语句里调用,按写,并且高危
		{"SELECT ai_query('endpoint', 'hi')", "select", "deny", "approve"},
		{"SELECT ai_summarize(note) FROM t", "select", "deny", "approve"},
		{"SELECT http_request(conn => 'c', method => 'GET', path => '/')", "select", "deny", "approve"},
		{"SELECT secret('scope', 'key')", "select", "deny", "approve"},
		{"SELECT reflect('java.lang.Runtime', 'getRuntime')", "select", "deny", "approve"},
		{"SELECT * FROM read_files('s3://b/in', format => 'csv')", "select", "deny", "approve"},
		{"SELECT * FROM remote_query('pg', database => 'd', query => 'SELECT 1')", "select", "deny", "approve"},
		{"SELECT * FROM vector_search(index => 'i', query => 'x')", "select", "deny", "approve"},
		{"SELECT * FROM parquet.`s3://b/x.parquet`", "select", "deny", "approve"},
		{"SELECT TRANSFORM(a) USING 'cat' FROM t", "select", "deny", "approve"},
		{"BEGIN IF (SELECT ai_query('e', 'x')) = 'y' THEN SELECT 1; END IF; END", "select", "deny", "approve"},
		// 字符串、注释里的不算
		{"SELECT 'ai_query(x)', 'DELETE FROM t' FROM t", "select", "allow", "allow"},
		{"SELECT 1 /* ; DROP TABLE t; /* nested */ */ FROM t", "select", "allow", "allow"},
		{"SELECT my_ai_query(1), t.secret FROM t", "select", "allow", "allow"},
		// 藏在词法差异里的
		{`SELECT 'a\'; DELETE FROM t; --'`, "select", "allow", "allow"},
		{`SELECT "a\"; DELETE FROM t; --"`, "select", "allow", "allow"},
		{"SELECT `a``; DELETE FROM t; --` FROM t", "select", "allow", "allow"},
		{"SELECT 1 /* /* */ ; DELETE FROM t; */", "select", "allow", "allow"},
		{`SELECT r'a\'; DELETE FROM t WHERE id = 1; --'`, "write", "deny", "allow"},
		{"SELECT 1; DELETE FROM t", "write", "deny", "approve"},
	}
	for _, c := range cases {
		if got := StatementCapability(dbxEngine, c.sql); got != c.cap && !(c.cap == "" && got == capUnknown) {
			t.Errorf("%s: 能力 %s,应为 %s", c.sql, got, c.cap)
		}
		if v := prod.EvaluateFor([]int64{1}, dbxEngine, "PROD", c.sql); v.Action != c.prod {
			t.Errorf("生产 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.prod)
		}
		if v := dev.EvaluateFor([]int64{1}, dbxEngine, "DEV", c.sql); v.Action != c.dev {
			t.Errorf("开发 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.dev)
		}
	}
}

// 只读语句的认定(只读用户、导出)与判定同一套拆法。
func TestDatabricks_ReadOnlyStatements(t *testing.T) {
	for sql, want := range map[string]bool{
		"SELECT * FROM main.sales.t":         true,
		"FROM t SELECT id":                   true,
		"EXPLAIN SELECT 1":                   true,
		"SHOW TABLES":                        true,
		"SELECT ai_query('e', 'x')":          false,
		"SELECT * FROM read_files('s3://b')": false,
		"INSERT INTO t (id) VALUES (1)":      false,
		"BEGIN IF true THEN DELETE FROM t WHERE id = 1; END IF; END": false,
		"EXECUTE IMMEDIATE x":                  false,
		"SELECT 1; DELETE FROM t WHERE id = 1": false,
	} {
		if got := ReadOnlyStatements(dbxEngine, sql); got != want {
			t.Errorf("%s: %v,应为 %v", sql, got, want)
		}
	}
}

// 会话标记:改会话的语句执行过,连接不回池;复合语句里的变量只在块里有效。
func TestDatabricks_TouchesSession(t *testing.T) {
	for sql, want := range map[string]bool{
		"USE CATALOG main":                          true,
		"SET spark.sql.ansi.enabled = true":         true,
		"DECLARE VARIABLE x INT":                    true,
		"CREATE TEMPORARY VIEW v AS SELECT 1":       true,
		"CREATE OR REPLACE TEMP VIEW v AS SELECT 1": true,
		"DROP TEMPORARY FUNCTION f":                 true,
		"CACHE TABLE t":                             true,
		"SELECT 1":                                  false,
		"CREATE VIEW v AS SELECT 1":                 false,
		"BEGIN DECLARE x INT; SET x = 1; END":       false,
		"SELECT 'USE x'":                            false,
	} {
		if got := dbxTouchesSession(sql); got != want {
			t.Errorf("%s: %v,应为 %v", sql, got, want)
		}
	}
}

// 字面量:导出的 INSERT 语句能原样插回 Databricks。
func TestDatabricks_Literal(t *testing.T) {
	cases := []struct {
		c    Cell
		want string
	}{
		{Cell{Null: true}, "NULL"},
		{Cell{Kind: KindNumber, Text: "42"}, "42"},
		{Cell{Kind: KindText, Text: `it's \ ok`}, `'it\'s \\ ok'`},
		{Cell{Kind: KindBinary, Text: "\x00\xff"}, "X'00FF'"},
	}
	for _, c := range cases {
		if got := SQLLiteral(dbxEngine, c.c); got != c.want {
			t.Errorf("%+v: %s,应为 %s", c.c, got, c.want)
		}
	}
	if s, ok := dbxCellString(1.5, "DBX:DOUBLE"); !ok || s != "1.5" {
		t.Errorf("DOUBLE: %q %v", s, ok)
	}
	if _, ok := dbxCellString(1.5, "DOUBLE"); ok {
		t.Error("不带 DBX: 前缀的不该接手")
	}
}
