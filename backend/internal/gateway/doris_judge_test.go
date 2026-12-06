package gateway

// Apache Doris 的判定用例(#235):读、写、DDL、授权、无 WHERE、写文件、会话设置,以及它自己的
// 语句与表函数(local / file / s3 / hdfs / http / query)。Doris 走 MySQL 方言。

import (
	"testing"

	"aegisdb/internal/model"
)

func TestDoris_Judgement(t *testing.T) {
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
		{"SELECT * FROM internal.app.orders", "select", "allow", "allow"},
		{"SHOW PROC '/'", "select", "allow", "allow"},
		{"SHOW EXPORT", "select", "allow", "allow"},
		{"DESC orders", "select", "allow", "allow"},
		{"EXPLAIN SELECT * FROM orders", "select", "allow", "allow"},
		// 库外表函数:读文件、发请求、把 SQL 交给外部库 —— 按写判
		{"SELECT * FROM local('file_path'='log/be.out','backend_id'='1','format'='csv')", "select", "deny", "allow"},
		{"SELECT * FROM file('file_path'='/etc/passwd','backend_id'='1','format'='csv')", "select", "deny", "allow"},
		{"SELECT * FROM s3('uri'='s3://b/x','format'='csv')", "select", "deny", "allow"},
		{"SELECT * FROM hdfs('uri'='hdfs://nn/x','format'='csv')", "select", "deny", "allow"},
		{"SELECT * FROM http('uri'='http://10.0.0.1/x','format'='csv')", "select", "deny", "allow"},
		{"SELECT * FROM query('catalog'='mysql_cat','query'='delete from t')", "select", "deny", "allow"},
		{"DESC FUNCTION s3('uri'='s3://b/x','format'='csv')", "select", "deny", "allow"},
		// 写
		{"INSERT INTO orders VALUES (3, 1, NULL, NOW())", "write", "deny", "allow"},
		{"INSERT OVERWRITE TABLE orders SELECT * FROM staging", "write", "deny", "allow"},
		{"INSERT INTO orders WITH LABEL l1 SELECT * FROM staging", "write", "deny", "allow"},
		{"CALL EXECUTE_STMT('jdbc_cat', 'delete from t')", "write", "deny", "allow"},
		{"UPDATE orders SET note = 'x'", "write", "deny", "approve"},
		{"DELETE FROM orders", "write", "deny", "approve"},
		// 结构
		{"CREATE TABLE t (id INT) UNIQUE KEY(id) DISTRIBUTED BY HASH(id) BUCKETS 1 PROPERTIES('replication_num'='3')", "ddl", "deny", "allow"},
		{"ALTER TABLE orders ADD ROLLUP r(id)", "ddl", "deny", "allow"},
		{"CREATE CATALOG hive_cat PROPERTIES('type'='hms')", "ddl", "deny", "allow"},
		{"CREATE JOB j ON SCHEDULE EVERY 1 DAY DO INSERT INTO t SELECT * FROM s", "ddl", "deny", "allow"},
		{"RECOVER TABLE orders", "ddl", "deny", "allow"},
		// 授权
		{"GRANT SELECT_PRIV ON internal.app.* TO 'u'@'%'", "grant", "deny", "allow"},
		{"CREATE USER 'u'@'%' IDENTIFIED BY 'x'", "ddl", "deny", "allow"},
		// 写出文件:哪个环境都不放
		{"SELECT * FROM orders INTO OUTFILE 's3://b/x' FORMAT AS CSV", "select", "deny", "deny"},
		{"EXPORT TABLE orders TO 's3://b/x/' PROPERTIES('format'='csv') WITH S3('s3.endpoint'='x')", "write", "deny", "deny"},
		{"INSERT INTO local('file_path'='/tmp/x','backend_id'='1','format'='csv') SELECT * FROM orders", "write", "deny", "deny"},
		{"INSERT INTO s3('uri'='s3://b/x','format'='csv') SELECT * FROM orders", "write", "deny", "deny"},
		// 会话设置
		{"SET query_timeout = 60", "write", "allow", "allow"},
		{"SET enable_profile = true", "write", "allow", "allow"},
		{"SET GLOBAL query_timeout = 60", "write", "deny", "allow"},
	}
	for _, c := range cases {
		if got := StatementCapability("Apache Doris", c.sql); got != c.cap {
			t.Errorf("%s: 能力 %s,应为 %s", c.sql, got, c.cap)
		}
		if v := prod.EvaluateFor([]int64{1}, "Apache Doris", "PROD", c.sql); v.Action != c.prod {
			t.Errorf("生产 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.prod)
		}
		if v := dev.EvaluateFor([]int64{1}, "Apache Doris", "DEV", c.sql); v.Action != c.dev {
			t.Errorf("开发 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.dev)
		}
	}
}

// 这些表函数名太常见:只有后面紧跟引号的参数才算。别的引擎上同名的表、列、Oracle 的分区索引不受影响。
func TestExternalTableFunc_OnlyWithQuotedArguments(t *testing.T) {
	for _, q := range []string{
		"INSERT INTO local (id) VALUES (1)",
		"SELECT query, file FROM s3 WHERE http = 1",
		"CREATE INDEX i ON t (c) LOCAL (PARTITION p1, PARTITION p2)",
		"SELECT * FROM t WHERE query (1) = 1",
	} {
		if n := ExternalTableFunc(q); n != "" {
			t.Errorf("%s 被当成了表函数 %s", q, n)
		}
		if WritesServerFile(q) {
			t.Errorf("%s 被当成了写文件", q)
		}
	}
	for _, q := range []string{
		"SELECT * FROM `local`('file_path'='x')",
		"SELECT * FROM S3 ( \"uri\" = \"s3://b/x\" )",
		"SELECT * FROM t JOIN query('catalog'='c','query'='select 1') q ON 1=1",
	} {
		if ExternalTableFunc(q) == "" {
			t.Errorf("%s 没认出表函数", q)
		}
	}
}

// 业务查询:internal.库.表 的库名在第二段;外部 catalog、表函数、__internal_schema 不能读。
func TestDoris_BizQueryScope(t *testing.T) {
	dbs := []string{"app", "other"}
	for _, c := range []struct {
		q, code string
	}{
		{"SELECT * FROM orders", ""},
		{"SELECT * FROM internal.app.orders", ""},
		{"SELECT * FROM internal.other.t", model.BizOtherDB},
		{"SELECT * FROM hive_cat.sales.t", model.BizOtherDB},
		{"SELECT * FROM __internal_schema.column_statistics", model.BizSystemDB},
		{"SELECT * FROM local('file_path'='log/be.out','backend_id'='1','format'='csv')", model.BizFunc},
		{"SELECT * FROM query('catalog'='mysql_cat','query'='select 1')", model.BizFunc},
	} {
		r := BizReadOnlyCheck("Apache Doris", c.q, "app", dbs)
		got := ""
		if r != nil {
			got = r.Code
		}
		if got != c.code {
			t.Errorf("%s: %q,应为 %q", c.q, got, c.code)
		}
	}
}

// 执行窗口:三段式名字、换 catalog、库外表函数都出了库。
func TestDoris_ExecWindowScope(t *testing.T) {
	for _, c := range []struct {
		q     string
		stays bool
	}{
		{"UPDATE orders SET note = 'x' WHERE id = 1", true},
		{"INSERT OVERWRITE TABLE app.orders SELECT * FROM app.staging", true},
		{"INSERT INTO app.orders SELECT * FROM internal.other.t", false},
		{"INSERT INTO app.orders SELECT * FROM s3('uri'='s3://b/x','format'='csv')", false},
		{"INSERT INTO app.orders SELECT * FROM query('catalog'='c','query'='select 1')", false},
		{"SWITCH hive_cat", false},
	} {
		if got := StaysInDatabase("Apache Doris", "app", []string{c.q}); got != c.stays {
			t.Errorf("%s: %v,应为 %v", c.q, got, c.stays)
		}
	}
}
