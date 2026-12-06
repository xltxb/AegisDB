package gateway

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/model"
)

const trEngine = "Trino"

// Trino 的词法:反斜杠不转义、没有 // 注释与 $$ 字符串、SQL 函数体里的分号不分句、下发不带结尾分号。
func TestTR_Pieces(t *testing.T) {
	cases := []struct {
		sql  string
		exec []string
	}{
		{"SELECT 1", []string{"SELECT 1"}},
		{"SELECT 1;", []string{"SELECT 1"}},
		{"SELECT 1; SELECT 2;", []string{"SELECT 1", "SELECT 2"}},
		{"SELECT 'a;b'; SELECT 2", []string{"SELECT 'a;b'", "SELECT 2"}},
		{"SELECT 'a'';' ; SELECT 2", []string{"SELECT 'a'';'", "SELECT 2"}},
		{`SELECT 'a\'; SELECT 2`, []string{`SELECT 'a\'`, "SELECT 2"}}, // 反斜杠不转义
		{"SELECT 1 /* ; */ + 1; SELECT 2", []string{"SELECT 1 /* ; */ + 1", "SELECT 2"}},
		{"SELECT 1 -- ;\n; SELECT 2", []string{"SELECT 1 -- ;", "SELECT 2"}},
		{"SELECT 4 // 2; SELECT 2", []string{"SELECT 4 // 2", "SELECT 2"}}, // // 不是注释
		{`SELECT "a;b", "c"";d"; SELECT 2`, []string{`SELECT "a;b", "c"";d"`, "SELECT 2"}},
		// SQL 函数:函数体里的分号不分句,整块下发、不带结尾分号
		{"CREATE FUNCTION f(x int) RETURNS int BEGIN DECLARE y int DEFAULT 1; RETURN x + y; END;",
			[]string{"CREATE FUNCTION f(x int) RETURNS int BEGIN DECLARE y int DEFAULT 1; RETURN x + y; END"}},
		{"WITH FUNCTION g(x int) RETURNS int BEGIN DECLARE y int DEFAULT 2; RETURN x * y; END SELECT g(3)",
			[]string{"WITH FUNCTION g(x int) RETURNS int BEGIN DECLARE y int DEFAULT 2; RETURN x * y; END SELECT g(3)"}},
		{"WITH FUNCTION h(x int) RETURNS int RETURN x + 1 SELECT h(1); SELECT 2",
			[]string{"WITH FUNCTION h(x int) RETURNS int RETURN x + 1 SELECT h(1)", "SELECT 2"}},
		{";; -- 只有注释", nil},
	}
	for _, c := range cases {
		if got := trExecUnits(c.sql); !slices.Equal(got, c.exec) {
			t.Errorf("%q 下发 %q,应为 %q", c.sql, got, c.exec)
		}
	}
	// 函数体既逐段看,也整块看;EXECUTE IMMEDIATE 的字符串里的语句也要判
	units := trJudgeUnits("CREATE FUNCTION f() RETURNS int BEGIN DECLARE y int DEFAULT 1; RETURN y; END; DROP TABLE t")
	if !slices.ContainsFunc(units, func(u string) bool { return strings.HasPrefix(u, "DROP") }) {
		t.Errorf("函数体之后的语句: %q", units)
	}
	units = trJudgeUnits(`EXECUTE IMMEDIATE 'DELETE FROM t'`)
	if !slices.Contains(units, "DELETE FROM t") {
		t.Errorf("EXECUTE IMMEDIATE 的语句: %q", units)
	}
}

func TestTR_Judgement(t *testing.T) {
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
		{"SELECT * FROM hive.sales.orders o JOIN mysql.crm.users u ON o.uid = u.id", "select", "allow", "allow"},
		{"WITH a AS (SELECT 1 AS x) SELECT x FROM a", "select", "allow", "allow"},
		{`SELECT 'a\', "Col" FROM t`, "select", "allow", "allow"},
		{"SHOW CATALOGS", "select", "allow", "allow"},
		{"SHOW SCHEMAS FROM hive", "select", "allow", "allow"},
		{"SHOW CREATE TABLE t", "select", "allow", "allow"},
		{"DESCRIBE t", "select", "allow", "allow"},
		{"DESCRIBE OUTPUT q1", "select", "allow", "allow"},
		{"TABLE t", "select", "allow", "allow"},
		{"VALUES (1, 'a')", "select", "allow", "allow"},
		{"EXPLAIN SELECT * FROM t", "select", "allow", "allow"},
		{"EXPLAIN (TYPE VALIDATE) DELETE FROM t", "write", "allow", "allow"}, // 只出计划,不执行
		{"WITH FUNCTION h(x int) RETURNS int RETURN x + 1 SELECT h(1)", "select", "allow", "allow"},
		// 会话设置
		{"USE hive.sales", "select", "allow", "allow"},
		{"SET SESSION query_max_run_time = '10m'", "write", "allow", "allow"},
		{"RESET SESSION query_max_run_time", "select", "allow", "allow"},
		{"SET TIME ZONE 'Asia/Shanghai'", "write", "allow", "allow"},
		{"SET PATH hive.default", "write", "allow", "allow"},
		{"PREPARE q1 FROM SELECT * FROM t WHERE id = ?", "select", "allow", "allow"},
		{"DEALLOCATE PREPARE q1", "select", "allow", "allow"},
		{"COMMIT", "select", "allow", "allow"},
		// 写
		{"INSERT INTO t VALUES (1, 'a')", "write", "deny", "allow"},
		{"INSERT INTO hive.s.t SELECT * FROM mysql.crm.users", "write", "deny", "allow"},
		{"UPDATE t SET a = 1 WHERE id = 1", "write", "deny", "allow"},
		{"DELETE FROM t WHERE id = 1", "write", "deny", "allow"},
		{"MERGE INTO t USING s ON t.id = s.id WHEN MATCHED THEN UPDATE SET a = s.a", "write", "deny", "allow"},
		{"REFRESH MATERIALIZED VIEW mv", "write", "deny", "allow"},
		{"ANALYZE t", "write", "deny", "allow"},
		{"EXPLAIN ANALYZE INSERT INTO t VALUES (1)", "write", "deny", "allow"}, // 真的执行
		{"PREPARE q2 FROM DELETE FROM t WHERE id = ?", "write", "deny", "allow"},
		{"START TRANSACTION", "write", "deny", "allow"},
		// 无 WHERE / 恒真条件的写:严格模式
		{"DELETE FROM t", "write", "deny", "approve"},
		{"UPDATE t SET a = 1", "write", "deny", "approve"},
		{"DELETE FROM t WHERE 1 = 1", "write", "deny", "approve"},
		// DDL
		{"CREATE TABLE t (a int)", "ddl", "deny", "allow"},
		{"CREATE TABLE t2 AS SELECT * FROM t", "ddl", "deny", "allow"},
		{"CREATE OR REPLACE VIEW v AS SELECT 1 AS x", "ddl", "deny", "allow"},
		{"CREATE SCHEMA hive.s2", "ddl", "deny", "allow"},
		{"ALTER TABLE t ADD COLUMN b varchar", "ddl", "deny", "allow"},
		{"ALTER TABLE t EXECUTE optimize", "ddl", "deny", "allow"},
		{"DROP TABLE t", "ddl", "deny", "allow"},
		{"TRUNCATE TABLE t", "ddl", "deny", "allow"},
		{"COMMENT ON TABLE t IS 'x'", "ddl", "deny", "allow"},
		{"CREATE FUNCTION f(x int) RETURNS int BEGIN DECLARE y int DEFAULT 1; RETURN x + y; END", "ddl", "deny", "allow"},
		// 授权、角色、身份、属主
		{"GRANT SELECT ON t TO USER bob", "grant", "deny", "allow"},
		{"REVOKE SELECT ON t FROM ROLE r", "grant", "deny", "allow"},
		{"DENY DELETE ON t TO USER bob", "grant", "deny", "allow"},
		{"CREATE ROLE r", "grant", "deny", "allow"},
		{"DROP ROLE r", "grant", "deny", "allow"},
		{"SET ROLE admin", "grant", "deny", "allow"},
		{"SET SESSION AUTHORIZATION bob", "grant", "deny", "allow"},
		{"ALTER TABLE t SET AUTHORIZATION ROLE r", "grant", "deny", "allow"},
		// 越出这次查询:至少高危审批
		{"CREATE CATALOG pg USING postgresql WITH (\"connection-url\" = 'jdbc:postgresql://h/db')", "grant", "deny", "approve"},
		{"DROP CATALOG pg", "grant", "deny", "approve"},
		{"CREATE TABLE t3 (a int) WITH (external_location = 's3://bucket/path/')", "ddl", "deny", "approve"},
		{"CALL hive.system.register_partition('s', 't', ARRAY['ds'], ARRAY['1'], 'hdfs://nn/x')", capUnknown, "deny", "approve"},
		{"SELECT * FROM TABLE(pg.system.query(query => 'SELECT 1'))", "select", "deny", "approve"},
		{"SELECT * FROM TABLE(system.query(query => 'DELETE FROM t'))", "select", "deny", "approve"},
		{"SELECT * FROM TABLE(es.system.raw_query(schema => 's', index => 'i', query => '{}'))", "select", "deny", "approve"},
		// 写文件:位置指到 Trino 节点自己的磁盘
		{"CREATE TABLE t4 (a int) WITH (external_location = 'file:///tmp/x')", "ddl", "deny", "deny"},
		{"CREATE TABLE t5 WITH (location = 'local:///etc') AS SELECT 1 AS a", "ddl", "deny", "deny"},
		// 有副作用的函数:读语句里透传到数据源执行的表函数,按写
		{"SELECT count(*) FROM TABLE(mysql.system.query(query => 'SELECT 1'))", "select", "deny", "approve"},
		// 存储过程、预备语句、动态 SQL:里面做什么看不见,按最严
		{"CALL system.runtime.kill_query(query_id => '20240101_x')", capUnknown, "deny", "allow"},
		{"EXECUTE q1 USING 1", capUnknown, "deny", "allow"},
		{"EXECUTE IMMEDIATE 'SELECT 1'", capUnknown, "deny", "allow"},
		{"EXECUTE IMMEDIATE 'DELETE FROM t'", capUnknown, "deny", "approve"},
		// 字符串、注释里的不算
		{"SELECT 'DROP CATALOG x', 's3://b' FROM t", "select", "allow", "allow"},
		{"SELECT 1 /* ; DROP TABLE t */ FROM t", "select", "allow", "allow"},
		{`SELECT "a;b" FROM t; SELECT 2`, "select", "allow", "allow"},
		// 藏在词法差异里的
		{`SELECT 'a\'; DELETE FROM t; --'`, "write", "deny", "approve"},
		{"SELECT 4 // 2; DELETE FROM t WHERE 1 = 1", "write", "deny", "approve"},
		{"CREATE FUNCTION f() RETURNS int BEGIN DECLARE y int DEFAULT 1; RETURN y; END; DROP TABLE t", "ddl", "deny", "allow"},
	}
	for _, c := range cases {
		if got := StatementCapability(trEngine, c.sql); got != c.cap {
			t.Errorf("%s: 能力 %s,应为 %s", c.sql, got, c.cap)
		}
		if v := prod.EvaluateFor([]int64{1}, trEngine, "PROD", c.sql); v.Action != c.prod {
			t.Errorf("生产 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.prod)
		}
		if v := dev.EvaluateFor([]int64{1}, trEngine, "DEV", c.sql); v.Action != c.dev {
			t.Errorf("开发 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.dev)
		}
	}
	for sql, want := range map[string]string{
		"CREATE TABLE t (a int) WITH (location = 'S3A://b/x')": "S3A://",
		"select * from table(query(query => 'x'))":             "QUERY",
		"create catalog c using memory":                        "CREATE CATALOG",
		"SELECT 's3://b'":                                      "",
	} {
		if op := TrinoHighRisk(sql); op != want {
			t.Errorf("高危操作名 %s: %q,应为 %q", sql, op, want)
		}
	}
}

// 只读语句的认定(只读用户、导出)与判定同一套拆法。
func TestTR_ReadOnlyStatements(t *testing.T) {
	for sql, want := range map[string]bool{
		"SELECT * FROM t":                       true,
		"SHOW CATALOGS":                         true,
		"EXPLAIN SELECT 1":                      true,
		"USE hive.s":                            true,
		"SET SESSION query_max_run_time = '1m'": true,
		"SET ROLE admin":                        false,
		"SELECT * FROM TABLE(system.query(query => 'x'))": false,
		"CALL system.runtime.kill_query('x')":             false,
		"INSERT INTO t VALUES (1)":                        false,
		`SELECT 'a\'; DELETE FROM t; --'`:                 false,
	} {
		if got := ReadOnlyStatements(trEngine, sql); got != want {
			t.Errorf("%s: %v,应为 %v", sql, got, want)
		}
	}
}

// 网关自己拒绝的:多条语句。
func TestTR_Refuse(t *testing.T) {
	for sql, refused := range map[string]bool{
		"SELECT 1":           false,
		"SELECT 1;":          false,
		"SELECT 1; SELECT 2": true,
		"CREATE FUNCTION f() RETURNS int BEGIN DECLARE y int DEFAULT 1; RETURN y; END;": false,
		"SELECT 'a;b'": false,
	} {
		if got := trRefuse(sql) != nil; got != refused {
			t.Errorf("%q: 拒绝 %v,应为 %v", sql, got, refused)
		}
	}
}

// 只读守卫的拒绝分支:透传的表函数在开事务之前就拒绝。
func TestTR_ReadOnlyRefusesPassthrough(t *testing.T) {
	_, _, err := trReadOnlyTx(context.Background(), nil, nil, "SELECT * FROM TABLE(pg.system.query(query => 'SELECT 1'))")
	var ro *ErrReadOnlyRefused
	if !errors.As(err, &ro) || ro.Ref.Code != model.BizFunc || ro.Ref.Args["name"] != "QUERY" {
		t.Fatalf("应拒绝: %v", err)
	}
}

// 连接串:catalog[.schema],有密码时走 HTTPS。
func TestTR_DSN(t *testing.T) {
	dsn, ok := trDSN(&model.Connection{Host: "trino.local", Username: "u", Database: "hive.sales"}, "")
	if !ok || !strings.HasPrefix(dsn, "http://u@trino.local:8080?") || !strings.Contains(dsn, "catalog=hive") ||
		!strings.Contains(dsn, "schema=sales") || !strings.Contains(dsn, "source=AegisDB") {
		t.Errorf("连接串 %s", dsn)
	}
	dsn, ok = trDSN(&model.Connection{Host: "trino.local", Port: 8443, Username: "u", Database: "hive"}, "p@ss")
	if !ok || !strings.HasPrefix(dsn, "https://u:p%40ss@trino.local:8443?") {
		t.Errorf("连接串 %s", dsn)
	}
	for _, db := range []string{"hive;x", "a.b'c", "a b"} {
		if _, ok := trDSN(&model.Connection{Host: "h", Username: "u", Database: db}, ""); ok {
			t.Errorf("%q 应拒绝", db)
		}
	}
}

// 导出的字面量:按列类型写,Trino 能原样读回。
func TestTR_Literal(t *testing.T) {
	zone := time.FixedZone("", 8*3600)
	sh, _ := time.LoadLocation("Asia/Shanghai")
	for _, c := range []struct {
		v    any
		typ  string
		want string
	}{
		{int64(42), "BIGINT", "42"},
		{"10.50", "DECIMAL(10,2)", "10.50"},
		{1.5, "DOUBLE", "DOUBLE '1.5'"},
		{math.NaN(), "DOUBLE", "DOUBLE 'NaN'"},
		{math.Inf(-1), "REAL", "REAL '-Infinity'"},
		{true, "BOOLEAN", "TRUE"},
		{"it's", "VARCHAR", "'it''s'"},
		{`C:\x`, "VARCHAR(10)", `'C:\x'`},
		{[]byte("AB"), "VARBINARY", "X'4142'"},
		{`{"a":1}`, "JSON", `JSON '{"a":1}'`},
		{"6b1c0c3a-0000-4000-8000-000000000000", "UUID", "UUID '6b1c0c3a-0000-4000-8000-000000000000'"},
		{"2 00:00:00.000", "INTERVAL DAY TO SECOND", "INTERVAL '2 00:00:00.000' DAY TO SECOND"},
		{time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC), "DATE", "DATE '2024-01-02'"},
		{time.Date(0, 1, 1, 3, 4, 5, 120000000, time.UTC), "TIME(3)", "TIME '03:04:05.12'"},
		{time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC), "TIMESTAMP", "TIMESTAMP '2024-01-02 03:04:05'"},
		{time.Date(2024, 1, 2, 3, 4, 5, 0, sh), "TIMESTAMP WITH TIME ZONE", "TIMESTAMP '2024-01-02 03:04:05 Asia/Shanghai'"},
		{time.Date(2024, 1, 2, 3, 4, 5, 0, zone), "TIMESTAMP(3) WITH TIME ZONE", "TIMESTAMP '2024-01-02 03:04:05 +08:00'"},
		{[]any{int64(1), nil}, "ARRAY(INTEGER)", "ARRAY[1, NULL]"},
		{[]any{time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)}, "ARRAY(DATE)", "ARRAY[DATE '2024-01-02']"},
		{map[string]any{"b": int64(2), "a": int64(1)}, "MAP(VARCHAR, BIGINT)", "MAP(ARRAY['a', 'b'], ARRAY[1, 2])"},
		{map[string]any{"7": "x"}, "MAP(INTEGER, VARCHAR)", "MAP(ARRAY[7], ARRAY['x'])"},
		{nil, "VARCHAR", "NULL"},
	} {
		if got := trValueLiteral(c.v, trParseType(c.typ)); got != c.want {
			t.Errorf("%v (%s) = %s,应为 %s", c.v, c.typ, got, c.want)
		}
	}
	// ROW 的字段:名字 + 类型,或只有类型;TIMESTAMP WITH TIME ZONE 是一个类型
	rt := trParseType(`ROW(a INTEGER, "b c" VARCHAR, date DATE, TIMESTAMP(3) WITH TIME ZONE, ARRAY(ROW(x DOUBLE)))`)
	if heads := []string{rt.arg(0).head, rt.arg(1).head, rt.arg(2).head, rt.arg(3).head, rt.arg(4).head}; !slices.Equal(heads,
		[]string{"INTEGER", "VARCHAR", "DATE", "TIMESTAMP", "ARRAY"}) || !rt.arg(3).withZone() || rt.arg(4).arg(0).arg(0).head != "DOUBLE" {
		t.Errorf("ROW 的字段 %+v", rt)
	}
	// 扫描时写好的字面量优先;打码改写过的格子(Kind 改成文本)是一段文本
	for _, c := range []struct {
		cell Cell
		want string
	}{
		{Cell{Text: "[1, 2]", Kind: KindRaw, Lit: "ARRAY[1, 2]"}, "ARRAY[1, 2]"},
		{Cell{Text: "******", Kind: KindText, Lit: ""}, "'******'"},
		{Cell{Text: "42", Kind: KindNumber}, "42"},
		{Cell{Text: "AB", Kind: KindBinary}, "X'4142'"},
		{Cell{Null: true, Lit: "NULL"}, "NULL"},
	} {
		if got := SQLLiteral(trEngine, c.cell); got != c.want {
			t.Errorf("%+v = %s,应为 %s", c.cell, got, c.want)
		}
	}
	if got := QuoteTableName(trEngine, "Hive.Sales.Orders"); got != `"hive"."sales"."orders"` {
		t.Errorf("表名 %s", got)
	}
	// 显示的文本
	if s, ok := trCellString(time.Date(0, 1, 1, 3, 4, 5, 0, time.UTC), trTypeTag+"TIME(0)"); !ok || s != "03:04:05" {
		t.Errorf("TIME %q", s)
	}
	if s, ok := trCellString([]any{"a", int64(1)}, trTypeTag+"ARRAY(VARCHAR)"); !ok || s != `["a", 1]` {
		t.Errorf("ARRAY %q", s)
	}
	if k := cellKind("10.50", trTypeTag+"DECIMAL(10,2)"); k != KindNumber {
		t.Errorf("DECIMAL 的种类 %v", k)
	}
	if k := cellKind("x", trTypeTag+"MAP(VARCHAR, INTEGER)"); k != KindRaw {
		t.Errorf("MAP 的种类 %v", k)
	}
	if lit := trCellLiteral("x", "VARCHAR"); lit != "" {
		t.Errorf("别的引擎的列不写 Lit: %q", lit)
	}
}
