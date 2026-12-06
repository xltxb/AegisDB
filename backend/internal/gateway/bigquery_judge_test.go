package gateway

import (
	"regexp"
	"slices"
	"testing"

	"aegisdb/internal/model"
)

const bqEngine = "BigQuery"

// 下发单元:没有脚本语句时逐条;有脚本语句时整段一个作业。
func TestBigQuery_ExecUnits(t *testing.T) {
	cases := []struct {
		sql  string
		exec []string
	}{
		{"SELECT 1", []string{"SELECT 1"}},
		{"SELECT 1;", []string{"SELECT 1"}},
		{"SELECT 1; SELECT 2;", []string{"SELECT 1", "SELECT 2"}},
		{"SELECT 'a;b' FROM `proj-1.ds.t`; SELECT 2", []string{"SELECT 'a;b' FROM `proj-1.ds.t`", "SELECT 2"}},
		{"DECLARE x INT64 DEFAULT 1; SELECT x;", []string{"DECLARE x INT64 DEFAULT 1; SELECT x;"}},
		{"BEGIN SELECT 1; SELECT 2; END;", []string{"BEGIN SELECT 1; SELECT 2; END;"}},
		{"SELECT 1; IF TRUE THEN SELECT 2; END IF", []string{"SELECT 1; IF TRUE THEN SELECT 2; END IF"}},
		{"lbl: LOOP BREAK lbl; END LOOP lbl", []string{"lbl: LOOP BREAK lbl; END LOOP lbl"}},
		{"SELECT 1 # ;\n; SELECT 2", []string{"SELECT 1 # ;", "SELECT 2"}},
	}
	for _, c := range cases {
		if got := bqExecUnits(c.sql); !slices.Equal(got, c.exec) {
			t.Errorf("%q 下发 %q,应为 %q", c.sql, got, c.exec)
		}
	}
	if bqScript("SELECT 1; SELECT 2") || !bqScript("SET x = 1") {
		t.Error("脚本认定不对")
	}
}

// 判定单元:控制结构剥开,条件包成 SELECT,EXECUTE IMMEDIATE 的字符串展开。
func TestBigQuery_JudgeUnits(t *testing.T) {
	cases := []struct {
		sql   string
		units []string
	}{
		{"IF x > 0 THEN DELETE FROM t WHERE TRUE; ELSEIF y THEN SELECT 1; ELSE UPDATE t SET a = 1 WHERE b; END IF",
			[]string{"SELECT x > 0", "DELETE FROM t WHERE TRUE", "SELECT y", "SELECT 1", "UPDATE t SET a = 1 WHERE b", "END"}},
		{"BEGIN INSERT INTO t VALUES (1); EXCEPTION WHEN ERROR THEN SELECT @@error.message; END",
			[]string{"INSERT INTO t VALUES (1)", "SELECT @@error.message", "END"}},
		{"WHILE (SELECT COUNT(*) FROM t) > 0 DO DELETE FROM t WHERE id IN (SELECT MIN(id) FROM t); END WHILE",
			[]string{"SELECT (SELECT COUNT(*) FROM t) > 0", "DELETE FROM t WHERE id IN (SELECT MIN(id) FROM t)", "END"}},
		{"FOR r IN (SELECT id FROM t) DO INSERT INTO u VALUES (r.id); END FOR",
			[]string{"SELECT * FROM (SELECT id FROM t)", "INSERT INTO u VALUES (r.id)", "END"}},
		{"REPEAT SET i = i + 1; UNTIL i > 3 END REPEAT", []string{"SET i = i + 1", "SELECT i > 3", "END"}},
		{"CASE WHEN a THEN DROP TABLE t; WHEN CASE WHEN b THEN 1 END = 1 THEN SELECT 1; END CASE",
			[]string{"SELECT a", "DROP TABLE t", "SELECT CASE WHEN b THEN 1 END = 1", "SELECT 1", "END"}},
		{"outer_loop: LOOP LEAVE outer_loop; END LOOP", []string{"LEAVE outer_loop", "END"}},
		{"BEGIN; DELETE FROM t WHERE a = 1; COMMIT", []string{"BEGIN", "DELETE FROM t WHERE a = 1", "COMMIT"}},
		{"BEGIN TRANSACTION", []string{"BEGIN TRANSACTION"}},
		{`EXECUTE IMMEDIATE 'DELETE FROM t WHERE TRUE'`, []string{"EXECUTE IMMEDIATE '…'", "DELETE FROM t WHERE TRUE"}},
		{`EXECUTE IMMEDIATE "INSERT INTO t VALUES ('a')" `, []string{"EXECUTE IMMEDIATE '…'", "INSERT INTO t VALUES ('…')"}},
		{`EXECUTE IMMEDIATE """DROP TABLE t; SELECT 1"""`, []string{"EXECUTE IMMEDIATE '…'", "DROP TABLE t", "SELECT 1"}},
	}
	for _, c := range cases {
		got := bqJudgeUnits(c.sql)
		for i := range got {
			got[i] = chSanitizeUnitForTest(got[i])
		}
		if !slices.Equal(got, c.units) {
			t.Errorf("%q 判定单元 %q,应为 %q", c.sql, got, c.units)
		}
	}
}

// chSanitizeUnitForTest:规范化之后字符串的内容(引号、反斜杠被换掉)不用比,统一写成 '…'。
func chSanitizeUnitForTest(u string) string { return bqLitRe.ReplaceAllString(u, "'…'") }

var bqLitRe = regexp.MustCompile(`'[^']*'`)

func TestBigQuery_Judgement(t *testing.T) {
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
		{"SELECT * FROM `proj-1.sales.orders` WHERE id = 1", "select", "allow", "allow"},
		{"WITH a AS (SELECT 1 AS x) SELECT x FROM a", "select", "allow", "allow"},
		{"FROM sales.orders |> WHERE id > 1 |> SELECT id", "select", "allow", "allow"},
		{"SELECT * FROM sales.orders FOR SYSTEM_TIME AS OF TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL 1 HOUR)", "select", "allow", "allow"},
		{"SELECT * FROM `region-us`.INFORMATION_SCHEMA.JOBS", "select", "allow", "allow"},
		{"(SELECT 1) UNION ALL (SELECT 2)", "select", "allow", "allow"},
		{`SELECT 'a\'b', "c", r'\d+', b'\x00', '''x''' FROM t`, "select", "allow", "allow"},
		{"SELECT * FROM ML.EVALUATE(MODEL m)", "select", "allow", "allow"},
		{"SELECT ML.STANDARD_SCALER(x) OVER () FROM t", "select", "allow", "allow"},
		{"ASSERT (SELECT COUNT(*) FROM t) > 0 AS 'empty'", "select", "allow", "allow"},
		{"EXPLAIN SELECT * FROM t", "select", "allow", "allow"},
		{"EXPLAIN UPDATE t SET a = 1 WHERE id = 1", "write", "allow", "allow"}, // 只做 dry-run,不执行
		{"CREATE TEMP FUNCTION f(x INT64) AS (x + 1); SELECT f(1)", "select", "allow", "allow"},
		// 会话设置 / 脚本变量:只在这个作业里有效
		{"DECLARE x INT64 DEFAULT 1; SET x = x + 1; SELECT x", "select", "allow", "allow"},
		{"SET @@dataset_id = 'sales'; SELECT * FROM orders", "select", "allow", "allow"},
		{"DECLARE d DATE DEFAULT CURRENT_DATE(); IF d > '2020-01-01' THEN SELECT 1; END IF", "select", "allow", "allow"},
		{"BEGIN; DELETE FROM t WHERE id = 1; COMMIT", "write", "deny", "allow"},
		{"RAISE USING MESSAGE = 'x'", "select", "allow", "allow"},
		// 写
		{"INSERT INTO sales.orders (id, note) VALUES (1, 'a')", "write", "deny", "allow"},
		{"UPDATE sales.orders SET note = 'x' WHERE id = 1", "write", "deny", "allow"},
		{"DELETE FROM sales.orders WHERE id = 1", "write", "deny", "allow"},
		{"MERGE t USING s ON t.id = s.id WHEN MATCHED THEN UPDATE SET a = s.a WHEN NOT MATCHED THEN INSERT ROW", "write", "deny", "allow"},
		{"TRUNCATE TABLE sales.orders", "write", "deny", "allow"},
		{"CALL sales.do_it(1)", "write", "deny", "allow"},
		{"EXPLAIN ANALYZE DELETE FROM t WHERE id = 1", "write", "deny", "allow"},
		// 脚本里藏着的写
		{"DECLARE n INT64; IF n IS NULL THEN DELETE FROM t WHERE id = 1; END IF", "write", "deny", "allow"},
		{"BEGIN SELECT 1; INSERT INTO t VALUES (1); END", "write", "deny", "allow"},
		{"FOR r IN (SELECT id FROM t) DO DELETE FROM u WHERE id = r.id; END FOR", "write", "deny", "allow"},
		{`EXECUTE IMMEDIATE 'INSERT INTO t VALUES (1)'`, "write", "deny", "allow"},
		// 动态语句读不出要执行什么:最严(写、DDL、授权都要有才放行)
		{"EXECUTE IMMEDIATE sql_text", "", "deny", "allow"},
		{"EXECUTE IMMEDIATE FORMAT('DELETE FROM %s WHERE TRUE', t)", "", "deny", "allow"},
		{"EXECUTE IMMEDIATE 'SELECT ' || 'x'", "", "deny", "allow"},
		// 无 WHERE / 恒真条件(BigQuery 要求写 WHERE,全表就是 WHERE TRUE):严格模式
		{"DELETE FROM t WHERE TRUE", "write", "deny", "approve"},
		{"UPDATE t SET a = 1 WHERE 1 = 1", "write", "deny", "approve"},
		{"DELETE FROM t", "write", "deny", "approve"},
		{"IF TRUE THEN DELETE FROM t WHERE TRUE; END IF", "write", "deny", "approve"},
		{`EXECUTE IMMEDIATE "DELETE FROM t WHERE TRUE"`, "write", "deny", "approve"},
		// DDL
		{"CREATE TABLE sales.t (id INT64, note STRING) PARTITION BY DATE(_PARTITIONTIME)", "ddl", "deny", "allow"},
		{"CREATE OR REPLACE VIEW sales.v AS SELECT id FROM sales.t", "ddl", "deny", "allow"},
		{"CREATE MATERIALIZED VIEW sales.mv AS SELECT id FROM sales.t", "ddl", "deny", "allow"},
		{"CREATE SCHEMA sales2 OPTIONS (location = 'US')", "ddl", "deny", "allow"},
		{"CREATE FUNCTION sales.f(x INT64) AS (x * 2)", "ddl", "deny", "allow"},
		{"CREATE PROCEDURE sales.p() BEGIN SELECT 1; END", "ddl", "deny", "allow"},
		{"CREATE MODEL sales.m OPTIONS (model_type = 'linear_reg') AS SELECT x, y FROM t", "ddl", "deny", "allow"},
		{"CREATE SNAPSHOT TABLE sales.s CLONE sales.t", "ddl", "deny", "allow"},
		{"CREATE TEMP TABLE tmp AS SELECT 1 AS x", "ddl", "deny", "allow"},
		{"ALTER TABLE sales.t ADD COLUMN c STRING", "ddl", "deny", "allow"},
		{"DROP TABLE sales.t", "ddl", "deny", "allow"},
		{"DROP SCHEMA sales CASCADE", "ddl", "deny", "allow"},
		{"UNDROP SCHEMA sales", "ddl", "deny", "allow"},
		// 授权
		{"GRANT `roles/bigquery.dataViewer` ON SCHEMA sales TO 'user:a@example.com'", "grant", "deny", "allow"},
		{"REVOKE `roles/bigquery.dataViewer` ON SCHEMA sales FROM 'user:a@example.com'", "grant", "deny", "allow"},
		{"CREATE ROW ACCESS POLICY p ON sales.t GRANT TO ('user:a@example.com') FILTER USING (region = 'US')", "grant", "deny", "allow"},
		{"DROP ALL ROW ACCESS POLICIES ON sales.t", "grant", "deny", "allow"},
		// 写文件:一律禁止
		{"EXPORT DATA OPTIONS (uri = 'gs://b/x-*.csv', format = 'CSV') AS SELECT * FROM t", "write", "deny", "deny"},
		{"EXPORT MODEL sales.m OPTIONS (uri = 'gs://b/m')", "write", "deny", "deny"},
		{"IF TRUE THEN EXPORT DATA OPTIONS (uri = 'gs://b/x-*.csv', format = 'CSV') AS SELECT 1; END IF", "write", "deny", "deny"},
		{`EXECUTE IMMEDIATE "EXPORT DATA OPTIONS (uri = 'gs://b/*', format = 'CSV') AS SELECT 1"`, "write", "deny", "deny"},
		// 越出这次查询:至少高危审批
		{"LOAD DATA INTO sales.t FROM FILES (format = 'CSV', uris = ['gs://b/x.csv'])", "write", "deny", "approve"},
		{"CREATE EXTERNAL TABLE sales.e OPTIONS (format = 'CSV', uris = ['gs://b/*.csv'])", "ddl", "deny", "approve"},
		{"CREATE FUNCTION sales.rf(x STRING) RETURNS STRING REMOTE WITH CONNECTION `us.conn` OPTIONS (endpoint = 'https://x')", "ddl", "deny", "approve"},
		{"CREATE MODEL sales.llm REMOTE WITH CONNECTION `us.conn` OPTIONS (endpoint = 'gemini-pro')", "ddl", "deny", "approve"},
		{"CREATE CAPACITY `admin.region-us.c1` OPTIONS (slot_count = 100, plan = 'FLEX')", "ddl", "deny", "approve"},
		{"CREATE RESERVATION `admin.region-us.r1` OPTIONS (slot_capacity = 100)", "ddl", "deny", "approve"},
		{"ALTER PROJECT `proj-1` SET OPTIONS (`region-us.default_time_zone` = 'Asia/Shanghai')", "ddl", "deny", "approve"},
		// 有副作用的函数:读语句里调用,按写,并且高危
		{"SELECT * FROM ML.GENERATE_TEXT(MODEL sales.llm, (SELECT 'hi' AS prompt))", "select", "deny", "approve"},
		{"SELECT * FROM ML.PREDICT(MODEL sales.m, TABLE sales.t)", "select", "deny", "approve"},
		{"SELECT AI.GENERATE('hi', connection_id => 'us.conn').result", "select", "deny", "approve"},
		{"SELECT * FROM EXTERNAL_QUERY('us.pg', 'SELECT 1')", "select", "deny", "approve"},
		{"SELECT OBJ.GET_ACCESS_URL(ref, 'r') FROM sales.objs", "select", "deny", "approve"},
		{"SELECT * FROM SAFE.ML.GENERATE_EMBEDDING(MODEL m, TABLE t)", "select", "deny", "approve"},
		{"IF (SELECT COUNT(*) FROM ML.GENERATE_TEXT(MODEL m, TABLE t)) > 0 THEN SELECT 1; END IF", "select", "deny", "approve"},
		// 字符串、注释里的不算
		{"SELECT 'ML.GENERATE_TEXT(x)', 'DELETE FROM t' FROM t", "select", "allow", "allow"},
		{"SELECT 1 /* ; DROP TABLE t */ FROM t", "select", "allow", "allow"},
		{"SELECT my_ml.predict_x(1)", "select", "allow", "allow"},
		// 藏在词法差异里的
		{`SELECT 'a\'; DELETE FROM t WHERE TRUE; --'`, "select", "allow", "allow"},
		{`SELECT """a'; DELETE FROM t WHERE TRUE; --"""`, "select", "allow", "allow"},
		{"SELECT 1 # ; DELETE FROM t WHERE TRUE\n", "select", "allow", "allow"},
		{"SELECT 1; DELETE FROM t WHERE TRUE", "write", "deny", "approve"},
	}
	for _, c := range cases {
		if got := StatementCapability(bqEngine, c.sql); got != c.cap && !(c.cap == "" && got == capUnknown) {
			t.Errorf("%s: 能力 %s,应为 %s", c.sql, got, c.cap)
		}
		if v := prod.EvaluateFor([]int64{1}, bqEngine, "PROD", c.sql); v.Action != c.prod {
			t.Errorf("生产 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.prod)
		}
		if v := dev.EvaluateFor([]int64{1}, bqEngine, "DEV", c.sql); v.Action != c.dev {
			t.Errorf("开发 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.dev)
		}
	}
}

// 只读语句的认定(只读用户、导出)与判定同一套拆法。
func TestBigQuery_ReadOnlyStatements(t *testing.T) {
	for sql, want := range map[string]bool{
		"SELECT * FROM t":                                  true,
		"FROM t |> SELECT id":                              true,
		"EXPLAIN SELECT 1":                                 true,
		"DECLARE x INT64 DEFAULT 1; SELECT x":              true,
		"SELECT * FROM ML.GENERATE_TEXT(MODEL m, TABLE t)": false,
		"SELECT * FROM EXTERNAL_QUERY('c', 'SELECT 1')":    false,
		"INSERT INTO t (id) VALUES (1)":                    false,
		"IF TRUE THEN DELETE FROM t WHERE id = 1; END IF":  false,
		"EXECUTE IMMEDIATE x":                              false,
		"SELECT 1; DELETE FROM t WHERE TRUE":               false,
	} {
		if got := ReadOnlyStatements(bqEngine, sql); got != want {
			t.Errorf("%s: %v,应为 %v", sql, got, want)
		}
	}
}
