package gateway

import (
	"slices"
	"strings"
	"testing"

	"aegisdb/internal/model"
)

const chEngine = "ClickHouse"

// ClickHouse 的词法(实测 24.8):嵌套注释、# 注释、反斜杠转义、heredoc、标识符里的 $。
func TestCH_Pieces(t *testing.T) {
	cases := []struct {
		sql  string
		exec []string
	}{
		{"SELECT 1", []string{"SELECT 1"}},
		{"SELECT 1; SELECT 2;", []string{"SELECT 1", "SELECT 2"}},
		{"SELECT 'a;b'; SELECT 2", []string{"SELECT 'a;b'", "SELECT 2"}},
		{`SELECT 'a\';' , 1; SELECT 2`, []string{`SELECT 'a\';' , 1`, "SELECT 2"}},
		{"SELECT 'a'';' ; SELECT 2", []string{"SELECT 'a'';'", "SELECT 2"}},
		{"SELECT 1 /* a /* ; */ ; */ + 1; SELECT 2", []string{"SELECT 1 /* a /* ; */ ; */ + 1", "SELECT 2"}},
		{"SELECT $$;$$; SELECT 2", []string{"SELECT $$;$$", "SELECT 2"}},
		{"SELECT $a b$;$a b$; SELECT 2", []string{"SELECT $a b$;$a b$", "SELECT 2"}},
		{"SELECT x$$; SELECT 2$$", []string{"SELECT x$$", "SELECT 2$$"}}, // x$$ 是标识符
		{"SELECT 1 -- ;\n; SELECT 2", []string{"SELECT 1 -- ;", "SELECT 2"}},
		{"SELECT 1 # ;\n; SELECT 2", []string{"SELECT 1 # ;", "SELECT 2"}},
		{"SELECT `a;b`, \"c;d\"; SELECT 2", []string{"SELECT `a;b`, \"c;d\"", "SELECT 2"}},
		{";; -- 只有注释\n", nil},
	}
	for _, c := range cases {
		if got := chExecUnits(c.sql); !slices.Equal(got, c.exec) {
			t.Errorf("%q 下发 %q,应为 %q", c.sql, got, c.exec)
		}
	}
	// 规范化之后共用的判断读不出歧义:注释没了,字面量里没有反斜杠与引号
	for sql, want := range map[string]string{
		`SELECT 'a\'b' /* x /* y */ z */ FROM t # c`: "SELECT 'a/_b'   FROM t",
		"SELECT $t$it's$t$, \"col\"":                 "SELECT 'it_s', `col`",
		"DELETE FROM t WHERE a = 1 --x":              "DELETE FROM t WHERE a = 1",
	} {
		if got := chNorm(sql); got != want {
			t.Errorf("规范化 %q = %q,应为 %q", sql, got, want)
		}
	}
	// 判定看两种读法:不认 heredoc 时 $$ 后面的引号开了一个字符串;认的时候 DROP 是代码
	units := chJudgeUnits("SELECT $$ ' $$; DROP TABLE t; -- '")
	if !slices.ContainsFunc(units, func(u string) bool { return strings.HasPrefix(u, "DROP") }) {
		t.Errorf("两种读法都要看: %q", units)
	}
}

func TestCH_Judgement(t *testing.T) {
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
		{"SELECT count() FROM events WHERE dt >= today() - 7", "select", "allow", "allow"},
		{"WITH 1 AS x SELECT x FROM numbers(10)", "select", "allow", "allow"},
		{"SELECT * FROM system.parts FINAL", "select", "allow", "allow"},
		{"SHOW TABLES FROM db", "select", "allow", "allow"},
		{"SHOW CREATE TABLE db.t", "select", "allow", "allow"},
		{"DESCRIBE TABLE t", "select", "allow", "allow"},
		{"EXISTS TABLE t", "select", "allow", "allow"},
		{"CHECK TABLE t", "select", "allow", "allow"},
		{"EXPLAIN SELECT * FROM t", "select", "allow", "allow"},
		{"EXPLAIN PIPELINE SELECT * FROM t", "select", "allow", "allow"},
		{"EXPLAIN AST ALTER TABLE t DELETE WHERE 1", "write", "allow", "allow"}, // 只解析,不执行
		{"SELECT 1 SETTINGS max_threads = 1", "select", "allow", "allow"},
		{"USE db", "select", "allow", "allow"},
		{"SELECT dictGet('d', 'v', toUInt64(1))", "select", "allow", "allow"},
		// 写
		{"INSERT INTO t VALUES (1, 'a')", "write", "deny", "allow"},
		{"INSERT INTO t SELECT * FROM s", "write", "deny", "allow"},
		{"ALTER TABLE t DELETE WHERE id = 1", "write", "deny", "allow"},
		{"ALTER TABLE db.t ON CLUSTER c UPDATE v = 1 WHERE id = 1", "write", "deny", "allow"},
		{"ALTER TABLE t DELETE IN PARTITION 202612 WHERE id = 1", "write", "deny", "allow"},
		{"DELETE FROM t WHERE id = 1", "write", "deny", "allow"},
		{"KILL QUERY WHERE query_id = 'x'", "write", "deny", "allow"},
		// 无 WHERE / 恒真条件的写:严格模式
		{"ALTER TABLE t DELETE WHERE 1", "write", "deny", "approve"},
		{"ALTER TABLE t UPDATE v = 0 WHERE 1 = 1", "write", "deny", "approve"},
		{"ALTER TABLE t DELETE WHERE id = 1, DELETE WHERE true", "write", "deny", "approve"},
		{"DELETE FROM t WHERE 1", "write", "deny", "approve"},
		// DDL
		{"CREATE TABLE t (a Int8) ENGINE = MergeTree ORDER BY a", "ddl", "deny", "allow"},
		{"ALTER TABLE t ADD COLUMN b String", "ddl", "deny", "allow"},
		{"ALTER TABLE t DELETE WHERE id = 1, DROP COLUMN b", "ddl", "deny", "allow"},
		{"DROP TABLE t", "ddl", "deny", "allow"},
		{"TRUNCATE TABLE t", "ddl", "deny", "allow"},
		{"OPTIMIZE TABLE t FINAL", "ddl", "deny", "allow"},
		{"SYSTEM FLUSH LOGS", "ddl", "deny", "allow"},
		{"ATTACH TABLE t", "ddl", "deny", "allow"},
		{"DETACH TABLE t", "ddl", "deny", "allow"},
		{"EXCHANGE TABLES a AND b", "ddl", "deny", "allow"},
		{"RENAME TABLE a TO b", "ddl", "deny", "allow"},
		{"CREATE FUNCTION f AS (x) -> x + 1", "ddl", "deny", "allow"},
		// 授权
		{"GRANT SELECT ON db.* TO u", "grant", "deny", "allow"},
		{"REVOKE ALL ON *.* FROM u", "grant", "deny", "allow"},
		{"CREATE USER u IDENTIFIED BY 'x'", "grant", "deny", "allow"},
		{"ALTER USER u SETTINGS readonly = 0", "grant", "deny", "allow"},
		{"DROP ROLE r", "grant", "deny", "allow"},
		{"CREATE ROW POLICY p ON t USING 1 TO u", "grant", "deny", "allow"},
		{"CREATE SETTINGS PROFILE p SETTINGS readonly = 0 TO u", "grant", "deny", "allow"},
		{"SET DEFAULT ROLE r TO u", "grant", "deny", "allow"},
		// 写文件:禁止
		{"SELECT * FROM t INTO OUTFILE 'x.csv'", "select", "deny", "deny"},
		{"INSERT INTO FUNCTION file('x.csv', 'CSV') SELECT * FROM t", "write", "deny", "deny"},
		{"INSERT INTO TABLE FUNCTION s3('https://b/x', 'CSV') SELECT 1", "write", "deny", "deny"},
		{"INSERT INTO FUNCTION url('http://h/x', 'CSV') SELECT 1", "write", "deny", "deny"},
		{"BACKUP TABLE t TO Disk('backups', 'x.zip')", "write", "deny", "deny"},
		// 有副作用的函数:读语句里调用,按写,并且高危
		{"SELECT * FROM url('http://169.254.169.254/latest/meta-data', 'TSV')", "select", "deny", "approve"},
		{"SELECT * FROM file('/etc/passwd', 'LineAsString')", "select", "deny", "approve"},
		{"SELECT file('x.txt')", "select", "deny", "approve"},
		{"SELECT * FROM remote('10.0.0.1', db.t, 'u', 'p')", "select", "deny", "approve"},
		{"SELECT * FROM mysql('h:3306', 'db', 't', 'u', 'p')", "select", "deny", "approve"},
		{"SELECT * FROM executable('x.sh', 'TSV', 'a String')", "select", "deny", "approve"},
		{"SELECT * FROM `url`('http://h/', 'TSV')", "select", "deny", "approve"},
		{"SELECT * FROM URL('http://h/', 'TSV')", "select", "deny", "approve"},
		{"INSERT INTO FUNCTION remote('h', db.t) SELECT 1", "write", "deny", "approve"},
		{"CREATE TABLE x (a String) ENGINE = URL('http://h/', 'TSV')", "ddl", "deny", "approve"},
		{"CREATE TABLE x ENGINE = MergeTree ORDER BY a AS SELECT * FROM s3('https://b/x')", "ddl", "deny", "approve"},
		{"CREATE DICTIONARY d (k UInt64) PRIMARY KEY k SOURCE(HTTP(url 'http://h/' format 'TSV')) LAYOUT(FLAT()) LIFETIME(0)", "ddl", "deny", "approve"},
		{"SYSTEM SHUTDOWN", "ddl", "deny", "approve"},
		{"SYSTEM STOP MERGES", "ddl", "deny", "approve"},
		// 字符串、注释里的不算
		{"SELECT 'url(x)', 'INTO OUTFILE' FROM t", "select", "allow", "allow"},
		{"SELECT 1 /* remote( */ FROM t", "select", "allow", "allow"},
		// 藏在词法差异里的
		{`SELECT 'a\'', 1 INTO OUTFILE 'x' -- '`, "select", "deny", "deny"},
		{"SELECT 1 /* a /* b */ DROP TABLE t */ ; DROP TABLE t", "ddl", "deny", "allow"},
		{"SELECT $$ ' $$, * FROM url('http://h/', 'TSV') -- '", "select", "deny", "approve"},
		{"SELECT 1 #!x\n, * FROM url('http://h/', 'TSV')", "select", "deny", "approve"},
		{"SELECT 1; DELETE FROM t WHERE 1", "write", "deny", "approve"},
		// 会话设置
		{"SET max_threads = 4", "write", "allow", "allow"},
		{"SET allow_experimental_object_type = 1", "write", "allow", "allow"},
	}
	for _, c := range cases {
		if got := StatementCapability(chEngine, c.sql); got != c.cap {
			t.Errorf("%s: 能力 %s,应为 %s", c.sql, got, c.cap)
		}
		if v := prod.EvaluateFor([]int64{1}, chEngine, "PROD", c.sql); v.Action != c.prod {
			t.Errorf("生产 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.prod)
		}
		if v := dev.EvaluateFor([]int64{1}, chEngine, "DEV", c.sql); v.Action != c.dev {
			t.Errorf("开发 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.dev)
		}
	}
}

// 只读语句的认定(只读用户、导出)与判定同一套拆法。
func TestCH_ReadOnlyStatements(t *testing.T) {
	for sql, want := range map[string]bool{
		"SELECT * FROM t":                              true,
		"SHOW TABLES":                                  true,
		"EXPLAIN SELECT 1":                             true,
		"SET max_threads = 1":                          true,
		"SELECT * FROM url('http://h/', 'TSV')":        false,
		"SELECT 1 /* /* */ ; DELETE FROM t WHERE 1 */": true,
		"SELECT 1 /* /* */ */ ; DELETE FROM t WHERE 1": false,
		"SELECT $$ ' $$; DROP TABLE t; -- '":           false,
		"INSERT INTO t VALUES (1)":                     false,
		"OPTIMIZE TABLE t":                             false,
	} {
		if got := ReadOnlyStatements(chEngine, sql); got != want {
			t.Errorf("%s: %v,应为 %v", sql, got, want)
		}
	}
}

// 导出的字面量能被 ClickHouse 原样读回(集成用例里实际导回一遍)。
func TestCH_Literal(t *testing.T) {
	for _, c := range []struct {
		cell Cell
		want string
	}{
		{Cell{Text: "it's C:\\new\nline\x01"}, `'it\'s C:\\new\nline\x01'`},
		{Cell{Text: "42", Kind: KindNumber}, "42"},
		{Cell{Text: "nan", Kind: KindNumber}, "nan"},
		{Cell{Text: "******", Kind: KindNumber}, "'******'"},
		{Cell{Text: "true", Kind: KindBool}, "true"},
		{Cell{Text: "['a', 'b']", Kind: KindRaw}, "['a', 'b']"},
		{Cell{Text: "******", Kind: KindRaw}, "'******'"},
		{Cell{Null: true}, "NULL"},
	} {
		if got := SQLLiteral(chEngine, c.cell); got != c.want {
			t.Errorf("%+v = %s,应为 %s", c.cell, got, c.want)
		}
	}
	if got := QuoteIdent(chEngine, "db.my`t"); got != "`db`.`my\\`t`" {
		t.Errorf("标识符 %s", got)
	}
	if s, ok := chComposite([]any{int32(1), "t'", []string{"x"}, map[string]int32{"b": 2, "a": 1}, nil}, "TUPLE(INT32, STRING)"); !ok ||
		s != `(1, 't\'', ['x'], {'a': 1, 'b': 2}, NULL)` {
		t.Errorf("复合值 %s", s)
	}
}
