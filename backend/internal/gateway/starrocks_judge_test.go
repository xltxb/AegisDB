package gateway

// StarRocks 的判定用例(#233):读、写、DDL、授权、无 WHERE、写文件、会话设置,以及它自己的
// 语句(导入导出、FILES 表函数、物化视图、catalog、回收站)。StarRocks 走 MySQL 方言。

import (
	"testing"

	"aegisdb/internal/model"
)

func TestStarRocks_Judgement(t *testing.T) {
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
		{"SELECT * FROM default_catalog.app.orders", "select", "allow", "allow"},
		{"SHOW PROC '/backends'", "select", "allow", "allow"},
		{"SHOW MATERIALIZED VIEWS", "select", "allow", "allow"},
		{"SHOW CREATE TABLE orders", "select", "allow", "allow"},
		{"DESC orders", "select", "allow", "allow"},
		{"EXPLAIN SELECT * FROM orders", "select", "allow", "allow"},
		// FILES(…) 读 BE 本机或对象存储上的文件:与 LOAD_FILE 一样按写判
		{"SELECT * FROM FILES('path'='file:///etc/passwd','format'='csv')", "select", "deny", "allow"},
		// 写:含 INSERT OVERWRITE 与异步任务
		{"INSERT INTO orders VALUES (3, 1, NULL, NOW())", "write", "deny", "allow"},
		{"INSERT OVERWRITE orders SELECT * FROM staging", "write", "deny", "allow"},
		{"INSERT INTO orders SELECT * FROM FILES('path'='s3://b/x.parquet','format'='parquet')", "write", "deny", "allow"},
		{"SUBMIT TASK AS INSERT INTO orders SELECT * FROM staging", "write", "deny", "allow"},
		{"LOAD LABEL app.l1 (DATA INFILE('hdfs://x/y') INTO TABLE orders) WITH BROKER", "write", "deny", "allow"},
		{"REFRESH MATERIALIZED VIEW mv", "write", "deny", "allow"},
		{"DELETE FROM orders PARTITION p1 WHERE id = 1", "write", "deny", "allow"},
		// 无 WHERE
		{"UPDATE orders SET note = 'x'", "write", "deny", "approve"},
		{"DELETE FROM orders", "write", "deny", "approve"},
		// 结构:建表语法(DISTRIBUTED BY、PROPERTIES)、物化视图、catalog、回收站
		{"CREATE TABLE t (id INT) DUPLICATE KEY(id) DISTRIBUTED BY HASH(id) BUCKETS 8 PROPERTIES('replication_num'='3')", "ddl", "deny", "allow"},
		{"CREATE MATERIALIZED VIEW mv REFRESH ASYNC AS SELECT id FROM orders", "ddl", "deny", "allow"},
		{"CREATE EXTERNAL CATALOG hive_cat PROPERTIES('type'='hive')", "ddl", "deny", "allow"},
		{"CREATE ROUTINE LOAD app.j ON orders FROM KAFKA ('kafka_topic'='x')", "ddl", "deny", "allow"},
		{"RECOVER TABLE orders", "ddl", "deny", "allow"},
		{"TRUNCATE TABLE orders", "ddl", "deny", "allow"},
		{"ALTER SYSTEM ADD BACKEND 'h:9050'", "ddl", "deny", "allow"},
		// 授权
		{"GRANT SELECT ON TABLE app.orders TO USER u", "grant", "deny", "allow"},
		{"GRANT r TO USER u", "grant", "deny", "allow"},
		{"CREATE USER u IDENTIFIED BY 'x'", "ddl", "deny", "allow"},
		// 写出文件:哪个环境都不放
		{"SELECT * FROM orders INTO OUTFILE 's3://b/out/' FORMAT AS CSV", "select", "deny", "deny"},
		{"SELECT * FROM orders INTO OUTFILE 'file:///tmp/x'", "select", "deny", "deny"},
		{"EXPORT TABLE orders TO 's3://b/out/' WITH BROKER", "write", "deny", "deny"},
		{"INSERT INTO FILES('path'='file:///tmp/out/','format'='csv') SELECT * FROM orders", "write", "deny", "deny"},
		{"INSERT INTO `files`(\"path\"=\"s3://b/\", \"format\"=\"parquet\") SELECT * FROM orders", "write", "deny", "deny"},
		// 会话设置
		{"SET query_timeout = 600", "write", "allow", "allow"},
		{"SET SESSION pipeline_dop = 4", "write", "allow", "allow"},
		{"SET CATALOG hive_cat", "write", "allow", "allow"},
		{"SET GLOBAL query_timeout = 600", "write", "deny", "allow"},
	}
	for _, c := range cases {
		if got := StatementCapability("StarRocks", c.sql); got != c.cap {
			t.Errorf("%s: 能力 %s,应为 %s", c.sql, got, c.cap)
		}
		if v := prod.EvaluateFor([]int64{1}, "StarRocks", "PROD", c.sql); v.Action != c.prod {
			t.Errorf("生产 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.prod)
		}
		if v := dev.EvaluateFor([]int64{1}, "StarRocks", "DEV", c.sql); v.Action != c.dev {
			t.Errorf("开发 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.dev)
		}
	}
}

// FILES 只在后面紧跟引号时才是表函数:MySQL 上叫 files 的表照常读写,不算写文件、也不算越库。
func TestStarRocks_FilesTableIsNotAFunctionOnMySQL(t *testing.T) {
	dev := NewRiskEngine(&fakeStore{strict: true})
	for _, q := range []string{
		"INSERT INTO files (id, name) VALUES (1, 'a')",
		"INSERT INTO files(`id`) SELECT id FROM staging",
	} {
		if WritesServerFile(q) || ExternalTableFunc(q) != "" {
			t.Errorf("%s 被当成了 FILES 表函数", q)
		}
		if v := dev.EvaluateFor([]int64{1}, "MySQL", "DEV", q); v.Action != ActionAllow {
			t.Errorf("%s: %s(%s)", q, v.Action, v.Rule)
		}
		if !StaysInDatabase("MySQL", "app", []string{q}) {
			t.Errorf("执行窗口拦下了 %s", q)
		}
	}
}

// 业务查询:catalog.库.表 的库名在第二段;外部 catalog 不在授权范围里。FILES、_statistics_ 不能读。
func TestStarRocks_BizQueryScope(t *testing.T) {
	dbs := []string{"app", "other"}
	for _, c := range []struct {
		q, code string
	}{
		{"SELECT * FROM orders", ""},
		{"SELECT * FROM app.orders", ""},
		{"SELECT * FROM default_catalog.app.orders", ""},
		{"SELECT * FROM default_catalog.other.t", model.BizOtherDB},
		{"SELECT * FROM `default_catalog` . `other` . t", model.BizOtherDB},
		{"SELECT * FROM hive_cat.sales.t", model.BizOtherDB},
		{"SELECT * FROM app.orders o JOIN iceberg.lake.events e ON o.id = e.id", model.BizOtherDB},
		{"SELECT * FROM default_catalog.information_schema.tables", model.BizSystemDB},
		{"SELECT * FROM _statistics_.column_statistics", model.BizSystemDB},
		{"SELECT * FROM FILES('path'='file:///etc/passwd','format'='csv')", model.BizFunc},
	} {
		r := BizReadOnlyCheck("StarRocks", c.q, "app", dbs)
		got := ""
		if r != nil {
			got = r.Code
		}
		if got != c.code {
			t.Errorf("%s: %q,应为 %q", c.q, got, c.code)
		}
	}
}

// 执行窗口:语句不出这个库。三段式名字、外部 catalog、SET CATALOG、FILES 都出了库。
func TestStarRocks_ExecWindowScope(t *testing.T) {
	for _, c := range []struct {
		q     string
		stays bool
	}{
		{"UPDATE orders SET note = 'x' WHERE id = 1", true},
		{"INSERT OVERWRITE app.orders SELECT * FROM app.staging", true},
		{"UPDATE other.orders SET note = 'x' WHERE id = 1", false},
		{"INSERT INTO app.orders SELECT * FROM default_catalog.other.t", false},
		{"INSERT INTO app.orders SELECT * FROM hive_cat.sales.t", false},
		{"INSERT INTO app.orders SELECT * FROM FILES('path'='file:///etc/passwd','format'='csv')", false},
		{"SET CATALOG hive_cat", false},
		{"SET query_timeout = 600", true},
	} {
		if got := StaysInDatabase("StarRocks", "app", []string{c.q}); got != c.stays {
			t.Errorf("%s: %v,应为 %v", c.q, got, c.stays)
		}
	}
}
