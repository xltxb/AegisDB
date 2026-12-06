package gateway

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/model"
)

const sfEngine = "Snowflake"

// Snowflake 的词法:反斜杠转义、$$ 字符串、// 注释、"…" 标识符、标识符里的 $、匿名块。
func TestSF_Pieces(t *testing.T) {
	cases := []struct {
		sql  string
		exec []string
	}{
		{"SELECT 1", []string{"SELECT 1"}},
		{"SELECT 1; SELECT 2;", []string{"SELECT 1", "SELECT 2"}},
		{"SELECT 'a;b'; SELECT 2", []string{"SELECT 'a;b'", "SELECT 2"}},
		{`SELECT 'a\';' , 1; SELECT 2`, []string{`SELECT 'a\';' , 1`, "SELECT 2"}},
		{"SELECT 'a'';' ; SELECT 2", []string{"SELECT 'a'';'", "SELECT 2"}},
		{"SELECT 1 /* ; */ + 1; SELECT 2", []string{"SELECT 1 /* ; */ + 1", "SELECT 2"}},
		{"SELECT $$;$$; SELECT 2", []string{"SELECT $$;$$", "SELECT 2"}},
		{"SELECT x$$; SELECT 2$$", []string{"SELECT x$$", "SELECT 2$$"}}, // x$$ 是标识符
		{"SELECT 1 -- ;\n; SELECT 2", []string{"SELECT 1 -- ;", "SELECT 2"}},
		{"SELECT 1 // ;\n; SELECT 2", []string{"SELECT 1 // ;", "SELECT 2"}},
		{`SELECT "a;b", "c"";d"; SELECT 2`, []string{`SELECT "a;b", "c"";d"`, "SELECT 2"}},
		{"SELECT 1; BEGIN; SELECT 2; COMMIT;", []string{"SELECT 1", "BEGIN", "SELECT 2", "COMMIT"}},
		{"BEGIN TRANSACTION; DELETE FROM t WHERE id = 1; COMMIT", []string{"BEGIN TRANSACTION", "DELETE FROM t WHERE id = 1", "COMMIT"}},
		// 匿名块:块里的分号不分句
		{"SELECT 1; DECLARE x INT; BEGIN x := 1; RETURN x; END;", []string{"SELECT 1", "DECLARE x INT; BEGIN x := 1; RETURN x; END;"}},
		{"BEGIN\n  DELETE FROM t WHERE id = 1;\nEND;", []string{"BEGIN\n  DELETE FROM t WHERE id = 1;\nEND;"}},
		{"EXECUTE IMMEDIATE $$ SELECT 1; SELECT 2 $$", []string{"EXECUTE IMMEDIATE $$ SELECT 1; SELECT 2 $$"}},
		{";; -- 只有注释\n// 也是注释", nil},
	}
	for _, c := range cases {
		if got := sfExecUnits(c.sql); !slices.Equal(got, c.exec) {
			t.Errorf("%q 下发 %q,应为 %q", c.sql, got, c.exec)
		}
	}
	for sql, want := range map[string]string{
		`SELECT 'a\'b' /* x */ FROM t // c`: "SELECT 'a_b'   FROM t",
		`SELECT $$it's C:\x$$, "col"`:       `SELECT 'it_s C:/x', "col"`,
		"DELETE FROM t WHERE a = 1 --x":     "DELETE FROM t WHERE a = 1",
	} {
		if got := sfNorm(sql); got != want {
			t.Errorf("规范化 %q = %q,应为 %q", sql, got, want)
		}
	}
	// 判定看每种读法:不认反斜杠转义时 \' 之后的分号是代码
	units := sfJudgeUnits(`SELECT 'a\'; DROP TABLE t; --'`)
	if !slices.ContainsFunc(units, func(u string) bool { return strings.HasPrefix(u, "DROP") }) {
		t.Errorf("每种读法都要看: %q", units)
	}
	// EXECUTE IMMEDIATE 的字符串里的语句也要判
	units = sfJudgeUnits(`EXECUTE IMMEDIATE 'DELETE FROM t'`)
	if !slices.Contains(units, "DELETE FROM t") {
		t.Errorf("EXECUTE IMMEDIATE 的语句: %q", units)
	}
}

func TestSF_Judgement(t *testing.T) {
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
		{`SELECT $$it's$$, 'a\'b', "Col" FROM db.s.t`, "select", "allow", "allow"},
		{"SELECT * FROM TABLE(RESULT_SCAN(LAST_QUERY_ID()))", "select", "allow", "allow"},
		{"SHOW TABLES IN SCHEMA db.s", "select", "allow", "allow"},
		{"DESCRIBE TABLE t", "select", "allow", "allow"},
		{"LIST @my_stage", "select", "allow", "allow"},
		{"LS @~", "select", "allow", "allow"},
		{"EXPLAIN USING TEXT SELECT * FROM t", "select", "allow", "allow"},
		{"EXPLAIN DELETE FROM t", "write", "allow", "allow"}, // 只出计划,不执行
		{"SELECT SYSTEM$CLUSTERING_INFORMATION('t')", "select", "allow", "allow"},
		{"BEGIN TRANSACTION", "select", "allow", "allow"},
		{"COMMIT", "select", "allow", "allow"},
		// 会话设置:换库 / schema / 仓库、会话参数、会话变量
		{"USE WAREHOUSE wh", "select", "allow", "allow"},
		{"USE SCHEMA db.s", "select", "allow", "allow"},
		{"ALTER SESSION SET QUERY_TAG = 'x'", "ddl", "allow", "allow"},
		{"SET v = 1", "write", "allow", "allow"},
		{"UNSET v", "select", "allow", "allow"},
		// 写
		{"INSERT INTO t VALUES (1, 'a')", "write", "deny", "allow"},
		{"UPDATE t SET a = 1 WHERE id = 1", "write", "deny", "allow"},
		{"DELETE FROM t WHERE id = 1", "write", "deny", "allow"},
		{"MERGE INTO t USING s ON t.id = s.id WHEN MATCHED THEN UPDATE SET t.a = s.a", "write", "deny", "allow"},
		{"COPY INTO t FROM @my_stage FILE_FORMAT = (TYPE = CSV)", "write", "deny", "allow"},
		// 无 WHERE / 恒真条件的写:严格模式
		{"DELETE FROM t", "write", "deny", "approve"},
		{"UPDATE t SET a = 1", "write", "deny", "approve"},
		{"DELETE FROM t WHERE 1 = 1", "write", "deny", "approve"},
		// DDL
		{"CREATE TABLE t (a INT)", "ddl", "deny", "allow"},
		{"CREATE OR REPLACE VIEW v AS SELECT 1 AS x", "ddl", "deny", "allow"},
		{"ALTER TABLE t ADD COLUMN b STRING", "ddl", "deny", "allow"},
		{"DROP TABLE t", "ddl", "deny", "allow"},
		{"UNDROP TABLE t", "ddl", "deny", "allow"},
		{"TRUNCATE TABLE t", "ddl", "deny", "allow"},
		{"COMMENT ON TABLE t IS 'x'", "ddl", "deny", "allow"},
		{"REMOVE @my_stage/x.csv", "ddl", "deny", "allow"},
		{"CREATE WAREHOUSE wh WAREHOUSE_SIZE = XSMALL", "ddl", "deny", "allow"},
		{"EXECUTE TASK tk", "ddl", "deny", "allow"},
		// 授权、角色、策略
		{"GRANT SELECT ON TABLE t TO ROLE r", "grant", "deny", "allow"},
		{"REVOKE ROLE r FROM USER u", "grant", "deny", "allow"},
		{"CREATE USER u PASSWORD = 'x'", "grant", "deny", "allow"},
		{"ALTER USER u SET DEFAULT_ROLE = r", "grant", "deny", "allow"},
		{"CREATE DATABASE ROLE db.r", "grant", "deny", "allow"},
		{"USE ROLE ACCOUNTADMIN", "grant", "deny", "allow"},
		{"USE SECONDARY ROLES ALL", "grant", "deny", "allow"},
		{"CREATE MASKING POLICY mp AS (v STRING) RETURNS STRING -> v", "grant", "deny", "allow"},
		{"CREATE OR REPLACE NETWORK POLICY np ALLOWED_IP_LIST = ('10.0.0.1')", "grant", "deny", "allow"},
		{"CREATE SECRET s TYPE = PASSWORD USERNAME = 'u' PASSWORD = 'p'", "grant", "deny", "allow"},
		// 越出数据库:至少高危审批
		{"CREATE STAGE s URL = 's3://bucket/path' CREDENTIALS = (AWS_KEY_ID = 'x' AWS_SECRET_KEY = 'y')", "ddl", "deny", "approve"},
		{"COPY INTO t FROM 's3://bucket/x' CREDENTIALS = (AWS_KEY_ID = 'x')", "write", "deny", "approve"},
		{"CREATE STORAGE INTEGRATION si TYPE = EXTERNAL_STAGE STORAGE_PROVIDER = 'S3' ENABLED = TRUE", "grant", "deny", "approve"},
		{"CREATE SHARE sh", "grant", "deny", "approve"},
		{"ALTER SHARE sh ADD ACCOUNTS = org.acct", "grant", "deny", "approve"},
		{"ALTER ACCOUNT SET NETWORK_POLICY = np", "grant", "deny", "approve"},
		{"CREATE EXTERNAL FUNCTION f(a INT) RETURNS INT API_INTEGRATION = ai AS 'https://h/x'", "ddl", "deny", "approve"},
		{"CREATE FUNCTION f() RETURNS STRING LANGUAGE PYTHON RUNTIME_VERSION = '3.11' HANDLER = 'h' EXTERNAL_ACCESS_INTEGRATIONS = (eai) AS $$def h(): return 'x'$$", "ddl", "deny", "approve"},
		{"ALTER DATABASE db ENABLE REPLICATION TO ACCOUNTS org.a", "ddl", "deny", "approve"},
		// 写文件:禁止
		{"COPY INTO @my_stage/out/ FROM t", "write", "deny", "deny"},
		{"COPY INTO 's3://b/out/' FROM t STORAGE_INTEGRATION = si", "write", "deny", "deny"},
		{"PUT file:///etc/passwd @~", "write", "deny", "deny"},
		{"GET @my_stage file:///tmp/", "write", "deny", "deny"},
		{"COPY FILES INTO @s2 FROM @s1", "write", "deny", "deny"},
		{"CREATE TASK tk WAREHOUSE = wh SCHEDULE = '1 minute' AS COPY INTO @s FROM t", "ddl", "deny", "deny"},
		{"EXECUTE IMMEDIATE 'COPY INTO @s FROM t'", capUnknown, "deny", "deny"},
		// 有副作用的函数:读语句里调用,按写
		{"SELECT SYSTEM$CANCEL_QUERY('01a2b3')", "select", "deny", "allow"},
		{"SELECT SYSTEM$ABORT_SESSION(123)", "select", "deny", "allow"},
		{"SELECT SYSTEM$SEND_EMAIL('i', 'a@b.c', 's', 'b')", "select", "deny", "allow"},
		{"SELECT seq1.NEXTVAL", "select", "deny", "allow"},
		// 存储过程、匿名块、动态 SQL:里面做什么看不见,按最严
		{"CALL p(1)", capUnknown, "deny", "allow"},
		{"EXECUTE IMMEDIATE 'SELECT 1'", capUnknown, "deny", "allow"},
		{"EXECUTE IMMEDIATE $$DELETE FROM t$$", capUnknown, "deny", "approve"},
		{"DECLARE x INT; BEGIN x := 1; DELETE FROM t WHERE id = :x; END;", capUnknown, "deny", "allow"},
		{"BEGIN\n DELETE FROM t WHERE id = 1;\nEND;", capUnknown, "deny", "allow"},
		// 字符串、注释里的不算
		{"SELECT 'COPY INTO @s', 'PUT x' FROM t", "select", "allow", "allow"},
		{"SELECT 1 /* ; DROP TABLE t */ FROM t", "select", "allow", "allow"},
		{`SELECT "a;b" FROM t; SELECT 2`, "select", "allow", "allow"},
		// 藏在词法差异里的
		{`SELECT 'a\'; DELETE FROM t; --'`, "write", "deny", "approve"},
		{"SELECT 1 // ; DELETE FROM t\n", "write", "deny", "approve"},
		{"SELECT $$ ' $$; DROP TABLE t; -- '", "ddl", "deny", "allow"},
		{"SELECT 1; DELETE FROM t WHERE 1 = 1", "write", "deny", "approve"},
	}
	for _, c := range cases {
		if got := StatementCapability(sfEngine, c.sql); got != c.cap {
			t.Errorf("%s: 能力 %s,应为 %s", c.sql, got, c.cap)
		}
		if v := prod.EvaluateFor([]int64{1}, sfEngine, "PROD", c.sql); v.Action != c.prod {
			t.Errorf("生产 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.prod)
		}
		if v := dev.EvaluateFor([]int64{1}, sfEngine, "DEV", c.sql); v.Action != c.dev {
			t.Errorf("开发 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.dev)
		}
	}
	if op := SFHighRisk("COPY INTO t FROM 'S3://b/x'"); op != "S3://" {
		t.Errorf("高危操作名 %q", op)
	}
}

// 只读语句的认定(只读用户、导出)与判定同一套拆法。
func TestSF_ReadOnlyStatements(t *testing.T) {
	for sql, want := range map[string]bool{
		"SELECT * FROM t":                       true,
		"SHOW TABLES":                           true,
		"LIST @s":                               true,
		"EXPLAIN SELECT 1":                      true,
		"ALTER SESSION SET TIMEZONE = 'UTC'":    true,
		"USE WAREHOUSE wh":                      true,
		"USE ROLE ACCOUNTADMIN":                 false,
		"SELECT SYSTEM$CANCEL_QUERY('x')":       false,
		"CALL p()":                              false,
		"PUT file:///x @~":                      false,
		"COPY INTO @s FROM t":                   false,
		`SELECT 'a\'; DELETE FROM t; --'`:       false,
		"SELECT 1 // ; DELETE FROM t WHERE 1=1": false,
	} {
		if got := ReadOnlyStatements(sfEngine, sql); got != want {
			t.Errorf("%s: %v,应为 %v", sql, got, want)
		}
	}
}

// 网关自己拒绝的:多条语句、PUT / GET(驱动会在网关主机上读写文件)。
func TestSF_Refuse(t *testing.T) {
	for sql, refused := range map[string]bool{
		"SELECT 1":                      false,
		"SELECT 1;":                     false,
		"BEGIN DELETE FROM t; END;":     false, // 匿名块是一条
		"SELECT 1; SELECT 2":            true,
		"PUT file:///etc/passwd @~":     true,
		"get @s file:///tmp/":           true,
		"/* x */ GET @s file:///tmp/":   true,
		"SELECT 'PUT file:///x @~'":     false,
		"SELECT 1 // x\n; DROP TABLE t": true,
	} {
		if got := sfRefuse(sql) != nil; got != refused {
			t.Errorf("%q: 拒绝 %v,应为 %v", sql, got, refused)
		}
	}
}

// 导出的字面量能被 Snowflake 原样读回(INSERT … SELECT 的形状:VALUES 里不能写函数)。
func TestSF_Literal(t *testing.T) {
	for _, c := range []struct {
		cell Cell
		want string
	}{
		{Cell{Text: "it's C:\\new\nline\x01"}, `'it''s C:\\new\nline\x01'`},
		{Cell{Text: "42", Kind: KindNumber}, "42"},
		{Cell{Text: "12.340", Kind: KindNumber}, "12.340"},
		{Cell{Text: "NaN", Kind: KindNumber}, "'NaN'::FLOAT"},
		{Cell{Text: "******", Kind: KindNumber}, "'******'"},
		{Cell{Text: "true", Kind: KindBool}, "TRUE"},
		{Cell{Text: "AB", Kind: KindBinary}, "TO_BINARY('4142', 'HEX')"},
		{Cell{Text: `{"k":"it's"}`, Kind: KindRaw}, `PARSE_JSON('{"k":"it''s"}')`},
		{Cell{Text: "2024-01-02 03:04:05.678", Kind: KindTime}, "'2024-01-02 03:04:05.678'"},
		{Cell{Null: true}, "NULL"},
	} {
		if got := SQLLiteral(sfEngine, c.cell); got != c.want {
			t.Errorf("%+v = %s,应为 %s", c.cell, got, c.want)
		}
	}
	if got := QuoteIdent(sfEngine, `db.my"t`); got != `"db"."my""t"` {
		t.Errorf("标识符 %s", got)
	}
	if got := QuoteTableName(sfEngine, "orders"); got != `"ORDERS"` {
		t.Errorf("表名 %s", got)
	}
	got := InsertStatements(sfEngine, "t", []string{"ID", "S"}, [][]Cell{
		{{Text: "1", Kind: KindNumber}, {Text: "x"}},
		{{Text: "2", Kind: KindNumber}, {Null: true}},
	})
	if want := "INSERT INTO \"T\" (\"ID\", \"S\")\nSELECT 1, 'x' UNION ALL\nSELECT 2, NULL;\n"; got != want {
		t.Errorf("INSERT:\n%s\n应为\n%s", got, want)
	}
	if s, ok := sfCellString(time.Date(2024, 1, 2, 3, 4, 5, 678000000, time.UTC), sfTypeTag+"TIMESTAMP_NTZ"); !ok || s != "2024-01-02 03:04:05.678" {
		t.Errorf("TIMESTAMP_NTZ %q", s)
	}
	if k := cellKind("12.34", sfTypeTag+"FIXED"); k != KindNumber {
		t.Errorf("FIXED 的种类 %v", k)
	}
	if got := sfSignatureTypes("(A NUMBER, B VARCHAR, C ARRAY)"); got != "(NUMBER, VARCHAR, ARRAY)" {
		t.Errorf("签名 %s", got)
	}
}

// sfShowDriver 是只回一张固定结果集的桩:SHOW USER FUNCTIONS IN ACCOUNT 的几列。
type sfShowDriver struct{}

var sfShowRows [][]driver.Value

func (sfShowDriver) Open(string) (driver.Conn, error) { return sfShowConn{}, nil }

type sfShowConn struct{}

func (sfShowConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("不支持") }
func (sfShowConn) Close() error                        { return nil }
func (sfShowConn) Begin() (driver.Tx, error)           { return nil, errors.New("不支持") }
func (sfShowConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &sfShowResult{rows: sfShowRows}, nil
}

type sfShowResult struct{ rows [][]driver.Value }

func (*sfShowResult) Columns() []string {
	return []string{"created_on", "name", "schema_name", "is_builtin", "catalog_name", "is_external_function",
		"language", "secrets", "external_access_integrations"}
}
func (*sfShowResult) Close() error { return nil }
func (r *sfShowResult) Next(dest []driver.Value) error {
	if len(r.rows) == 0 {
		return io.EOF
	}
	copy(dest, r.rows[0])
	r.rows = r.rows[1:]
	return nil
}

func init() { sql.Register("aegis-sfshow", sfShowDriver{}) }

// 只读守卫:账号下的外部函数、带外部访问集成(能联网)的函数一律拒绝,别的照常。
func TestSF_HiddenEffect(t *testing.T) {
	db, err := sql.Open("aegis-sfshow", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	fn := func(name, ext, eai string) []driver.Value {
		return []driver.Value{"2026-12-01", name, "PUBLIC", "N", "DB", ext, "PYTHON", nil, eai}
	}
	for _, c := range []struct {
		rows [][]driver.Value
		want string
	}{
		{nil, ""},
		{[][]driver.Value{fn("F1", "N", ""), fn("F2", "N", "[]")}, ""},
		{[][]driver.Value{fn("F1", "N", ""), fn("CALL_OUT", "Y", "")}, "DB.PUBLIC.CALL_OUT"},
		{[][]driver.Value{fn("FETCH_URL", "N", "[MY_EAI]")}, "DB.PUBLIC.FETCH_URL"},
	} {
		sfShowRows = c.rows
		ref, err := sfHiddenEffect(context.Background(), db)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		if ref != nil {
			if ref.Code != model.BizUDF {
				t.Fatalf("%v: %+v", c.rows, ref)
			}
			got = ref.Args["name"]
		}
		if got != c.want {
			t.Errorf("%v: 拒绝 %q,想要 %q", c.rows, got, c.want)
		}
	}
}
