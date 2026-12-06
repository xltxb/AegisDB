package gateway

// CockroachDB 的判定用例(#237):读、写、DDL、授权、无 WHERE、写文件、会话设置,以及它自己的
// 语句(SHOW JOBS、IMPORT / EXPORT / BACKUP、CANCEL、集群设置、方括号语句源、crdb_internal 函数)。
// CockroachDB 走 PostgreSQL 方言。

import (
	"testing"

	"aegisdb/internal/model"
)

func TestCockroach_Judgement(t *testing.T) {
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
		{"SELECT * FROM orders", "select", "allow", "allow"},
		{"SELECT * FROM orders AS OF SYSTEM TIME '-10s'", "select", "allow", "allow"},
		{"SELECT * FROM [SHOW JOBS] WHERE status = 'running'", "select", "allow", "allow"},
		{"SHOW JOBS", "select", "allow", "allow"},
		{"SHOW RANGES FROM TABLE orders", "select", "allow", "allow"},
		{"SHOW CLUSTER SETTING sql.defaults.distsql", "select", "allow", "allow"},
		{"SHOW CREATE TABLE orders", "select", "allow", "allow"},
		{"EXPLAIN SELECT * FROM orders", "select", "allow", "allow"},
		{"SELECT crdb_internal.pretty_key('\\x'::BYTES, 0)", "select", "allow", "allow"},
		// crdb_internal 里改集群状态 / 让节点崩溃的函数:按写判
		{"SELECT crdb_internal.force_panic('x')", "select", "deny", "allow"},
		{"SELECT crdb_internal.set_vmodule('x=2')", "select", "deny", "allow"},
		{"SELECT crdb_internal.unsafe_upsert_descriptor(1, ''::BYTES)", "select", "deny", "allow"},
		// 写
		{"INSERT INTO orders VALUES (3, 1)", "write", "deny", "allow"},
		{"UPSERT INTO orders VALUES (3, 1)", "write", "deny", "allow"},
		{"UPDATE orders SET note = 'x'", "write", "deny", "approve"},
		{"DELETE FROM orders", "write", "deny", "approve"},
		{"DELETE FROM orders WHERE id = 1", "write", "deny", "allow"},
		// 方括号语句源:里面的写语句真的执行
		{"SELECT * FROM [DELETE FROM orders WHERE id = 1 RETURNING id]", "write", "deny", "allow"},
		{"SELECT * FROM [UPSERT INTO orders VALUES (3, 1) RETURNING id]", "write", "deny", "allow"},
		{"EXPLAIN ANALYZE SELECT * FROM [UPDATE orders SET note = 'x' WHERE id = 1 RETURNING id]", "write", "deny", "allow"},
		{"WITH u AS (UPSERT INTO orders VALUES (3, 1) RETURNING id) SELECT * FROM u", "write", "deny", "allow"},
		{"IMPORT INTO orders CSV DATA ('nodelocal://1/x.csv')", "write", "deny", "allow"},
		{"BACKUP DATABASE app INTO 's3://b/bk'", "write", "deny", "allow"},
		{"RESTORE DATABASE app FROM LATEST IN 's3://b/bk'", "write", "deny", "allow"},
		{"CANCEL QUERY '17a0c4e1d2b3'", "write", "deny", "allow"},
		{"CANCEL JOB 1", "write", "deny", "allow"},
		{"PAUSE JOB 1", "write", "deny", "allow"},
		{"RESUME JOB 1", "write", "deny", "allow"},
		{"SET CLUSTER SETTING sql.defaults.distsql = 'off'", "write", "deny", "allow"},
		{"RESET CLUSTER SETTING sql.defaults.distsql", "write", "deny", "allow"},
		// 结构
		{"CREATE TABLE t (id INT PRIMARY KEY)", "ddl", "deny", "allow"},
		{"ALTER TABLE orders CONFIGURE ZONE USING gc.ttlseconds = 600", "ddl", "deny", "allow"},
		{"ALTER TABLE orders SPLIT AT VALUES (5)", "ddl", "deny", "allow"},
		{"CREATE CHANGEFEED FOR TABLE orders", "ddl", "deny", "allow"},
		{"TRUNCATE orders", "ddl", "deny", "allow"},
		// 授权
		{"GRANT SELECT ON orders TO u", "grant", "deny", "allow"},
		{"GRANT admin TO u", "grant", "deny", "allow"},
		{"CREATE ROLE u WITH LOGIN PASSWORD 'x'", "ddl", "deny", "allow"},
		// 写出文件:哪个环境都不放
		{"EXPORT INTO CSV 'nodelocal://1/out' FROM SELECT * FROM orders", "write", "deny", "deny"},
		{"EXPORT INTO PARQUET 's3://b/x' FROM TABLE orders", "write", "deny", "deny"},
		{"CREATE CHANGEFEED FOR TABLE orders INTO 'kafka://h:9092'", "ddl", "deny", "deny"},
		// 会话设置
		{"SET statement_timeout = '10s'", "write", "allow", "allow"},
		{"SET search_path = public", "write", "allow", "allow"},
		{"SET TRANSACTION AS OF SYSTEM TIME '-10s'", "write", "allow", "allow"},
		{"SET ROLE admin", "write", "deny", "allow"},
	}
	for _, c := range cases {
		if got := StatementCapability("CockroachDB", c.sql); got != c.cap {
			t.Errorf("%s: 能力 %s,应为 %s", c.sql, got, c.cap)
		}
		if v := prod.EvaluateFor([]int64{1}, "CockroachDB", "PROD", c.sql); v.Action != c.prod {
			t.Errorf("生产 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.prod)
		}
		if v := dev.EvaluateFor([]int64{1}, "CockroachDB", "DEV", c.sql); v.Action != c.dev {
			t.Errorf("开发 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.dev)
		}
	}
}

// 只读守卫只给"全是读"的语句加;集群设置、写语句源、crdb_internal 的副作用函数都不算读。
func TestCockroach_ReadOnlyStatements(t *testing.T) {
	for _, c := range []struct {
		q  string
		ro bool
	}{
		{"SELECT * FROM orders", true},
		{"SET statement_timeout = '1s'; SELECT 1", true},
		{"SHOW JOBS", true},
		{"SET CLUSTER SETTING sql.defaults.distsql = 'off'", false},
		{"SELECT * FROM [DELETE FROM orders RETURNING id]", false},
		{"SELECT crdb_internal.set_vmodule('x=2')", false},
	} {
		if got := ReadOnlyStatements("CockroachDB", c.q); got != c.ro {
			t.Errorf("%s: %v,应为 %v", c.q, got, c.ro)
		}
	}
}

// SQL Server 的 [update] 是加了括号的标识符,不是语句源。
func TestStmtSource_NotBracketIdentifiers(t *testing.T) {
	for _, q := range []string{"SELECT [update], [delete] FROM t", "SELECT ARRAY[1, 2][1]"} {
		if v := ParseVerb(q); v != "SELECT" {
			t.Errorf("%s: 动词 %s,应为 SELECT", q, v)
		}
	}
}

// 业务查询:和 PostgreSQL 不同,一条连接能读同集群的别的库;system 库、crdb_internal、方括号数据源都不能读。
func TestCockroach_BizQueryScope(t *testing.T) {
	dbs := []string{"app", "defaultdb", "system", "postgres"}
	for _, c := range []struct {
		q, code string
	}{
		{"SELECT * FROM orders", ""},
		{"SELECT * FROM public.orders", ""},
		{"SELECT * FROM app.public.orders", ""},
		{"SELECT * FROM orders AS OF SYSTEM TIME '-1s'", ""},
		{"SELECT (ARRAY[1, 2])[1] FROM orders", ""},
		{"SELECT o.id FROM orders o WHERE o.note = 'defaultdb.t'", ""},
		{"SELECT * FROM defaultdb.public.t", model.BizOtherDB},
		{"SELECT * FROM defaultdb.t", model.BizOtherDB},
		{`SELECT * FROM "defaultdb".t`, model.BizOtherDB},
		{"SELECT * FROM system.users", model.BizSystemDB},
		{"SELECT * FROM SYSTEM.USERS", model.BizSystemDB},
		{"SELECT * FROM crdb_internal.node_statement_statistics", model.BizSystemDB},
		{"SELECT * FROM pg_catalog.pg_roles", model.BizSystemDB},
		{"SELECT * FROM [SHOW USERS]", model.BizNotSelect},
		{"SELECT * FROM [4 AS u]", model.BizNotSelect},
		{"SELECT * FROM [DELETE FROM orders RETURNING id]", model.BizNotSelect},
		{"SELECT crdb_internal.set_vmodule('x=2')", model.BizFunc},
	} {
		r := BizReadOnlyCheck("CockroachDB", c.q, "app", dbs)
		got := ""
		if r != nil {
			got = r.Code
		}
		if got != c.code {
			t.Errorf("%s: %q,应为 %q", c.q, got, c.code)
		}
	}
	if !CrossDatabaseChecked("CockroachDB") || CrossDatabaseChecked("PostgreSQL") {
		t.Error("CockroachDB 要做跨库检查,PostgreSQL 不做")
	}
}

// 执行窗口:别的库的名字、USE / SET database、集群设置都出了库。
func TestCockroach_ExecWindowScope(t *testing.T) {
	for _, c := range []struct {
		q     string
		stays bool
	}{
		{"UPDATE orders SET note = 'x' WHERE id = 1", true},
		{"UPDATE public.orders SET note = 'x' WHERE id = 1", true},
		{"UPDATE app.public.orders SET note = 'x' WHERE id = 1", true},
		{"UPDATE APP.public.orders SET note = 'x' WHERE id = 1", true},
		{"UPSERT INTO orders VALUES (3, 1)", true},
		{"DELETE FROM orders o WHERE o.id = 1", true},
		{"SET statement_timeout = '10s'", true},
		{"UPDATE other.public.orders SET note = 'x'", false},
		{"UPDATE other.orders SET note = 'x'", false},
		{`UPDATE "APP".public.orders SET note = 'x'`, false},
		{"INSERT INTO orders SELECT * FROM other.public.t", false},
		{"SELECT * FROM [DELETE FROM other.public.t RETURNING id]", false},
		{"USE other", false},
		{"SET database = other", false},
		{`SET "database" = other`, false},
		{"SET CLUSTER SETTING sql.defaults.distsql = 'off'", false},
		{"IMPORT INTO orders CSV DATA ('nodelocal://1/x.csv')", false},
	} {
		if got := StaysInDatabase("CockroachDB", "app", []string{c.q}); got != c.stays {
			t.Errorf("%s: %v,应为 %v", c.q, got, c.stays)
		}
	}
	// PostgreSQL 本身照旧:schema 在库里面,限定名到不了别的库
	if !StaysInDatabase("PostgreSQL", "app", []string{"UPDATE other.orders SET note = 'x'"}) {
		t.Error("PostgreSQL 的 schema.表 不该算越库")
	}
}
