package gateway

// OceanBase(MySQL 模式)的判定用例(#229):读、写、DDL、授权、无 WHERE、写服务器文件、
// 会话设置,以及 OceanBase 自己的语句(租户、资源池、ALTER SYSTEM、回收站、执行计划绑定)。
// OceanBase 走 MySQL 方言;这里钉住它的语句在同一条判定链上落到哪一档。

import (
	"testing"

	"aegisdb/internal/model"
)

func TestOceanBase_Judgement(t *testing.T) {
	// 生产:只读放行,写 / 结构 / 授权都禁;无 WHERE 的增删改拦。
	prod := NewRiskEngine(&fakeStore{caps: map[string]string{
		"select|prod": model.LevelAllow, "write|prod": model.LevelDeny,
		"ddl|prod": model.LevelDeny, "grant|prod": model.LevelDeny,
	}, strict: true})
	// 开发:能力全开,只剩语句自身的规则(无 WHERE、写服务器文件)。
	dev := NewRiskEngine(&fakeStore{strict: true})

	cases := []struct {
		sql, cap  string
		prod, dev string // 期望的 Action
	}{
		// 读:含 OceanBase 的 SHOW 与查询提示
		{"SELECT * FROM orders", "select", "allow", "allow"},
		{"SELECT /*+ query_timeout(1000000) */ * FROM orders", "select", "allow", "allow"},
		{"SHOW PARAMETERS LIKE 'memstore_limit_percentage'", "select", "allow", "allow"},
		{"SHOW TRACE", "select", "allow", "allow"},
		{"SHOW RECYCLEBIN", "select", "allow", "allow"},
		{"SHOW PROCESSLIST", "select", "allow", "allow"},
		{"DESC orders", "select", "allow", "allow"},
		{"EXPLAIN SELECT * FROM orders", "select", "allow", "allow"},
		// 写
		{"INSERT INTO orders VALUES (3, 1, NULL, NOW())", "write", "deny", "allow"},
		{"UPDATE orders SET note = 'x' WHERE id = 1", "write", "deny", "allow"},
		{"REPLACE INTO orders VALUES (1, 1, NULL, NOW())", "write", "deny", "allow"},
		// 无 WHERE:开发环境也要走审批(严格模式)
		{"UPDATE orders SET note = 'x'", "write", "deny", "approve"},
		{"DELETE FROM orders", "write", "deny", "approve"},
		// 结构
		{"CREATE TABLE t2 (id INT)", "ddl", "deny", "allow"},
		{"ALTER TABLE orders ADD c INT", "ddl", "deny", "allow"},
		{"DROP TABLE orders", "ddl", "deny", "allow"},
		{"TRUNCATE TABLE orders", "ddl", "deny", "allow"},
		// 回收站:救回与永久清除都是结构变更,不是"写"
		{"FLASHBACK TABLE orders TO BEFORE DROP", "ddl", "deny", "allow"},
		{"PURGE RECYCLEBIN", "ddl", "deny", "allow"},
		{"PURGE TABLE orders", "ddl", "deny", "allow"},
		// 集群 / 租户管理与执行计划绑定
		{"ALTER SYSTEM MAJOR FREEZE", "ddl", "deny", "allow"},
		{"ALTER SYSTEM SET memstore_limit_percentage = 70", "ddl", "deny", "allow"},
		{"CREATE TENANT t2 RESOURCE_POOL_LIST=('p')", "ddl", "deny", "allow"},
		{"CREATE RESOURCE POOL p UNIT='u'", "ddl", "deny", "allow"},
		{"ALTER TENANT t2 SET PRIMARY_ZONE='z'", "ddl", "deny", "allow"},
		{"CREATE OUTLINE o ON SELECT * FROM orders", "ddl", "deny", "allow"},
		// 授权与账号
		{"GRANT SELECT ON *.* TO u", "grant", "deny", "allow"},
		{"REVOKE SELECT ON *.* FROM u", "grant", "deny", "allow"},
		{"CREATE USER u IDENTIFIED BY 'x'", "ddl", "deny", "allow"},
		// 写数据库服务器上的文件:哪个环境都不放
		{"SELECT * FROM orders INTO OUTFILE '/tmp/x'", "select", "deny", "deny"},
		// 会话设置放行;改全局的不放
		{"SET ob_query_timeout = 1000000", "write", "allow", "allow"},
		{"SET SESSION ob_trx_timeout = 100000000", "write", "allow", "allow"},
		{"SET @@session.ob_query_timeout = 5", "write", "allow", "allow"},
		{"SET GLOBAL ob_query_timeout = 1", "write", "deny", "allow"},
		{"SET @@global.ob_query_timeout = 1", "write", "deny", "allow"},
	}
	for _, c := range cases {
		if got := StatementCapability("OceanBase", c.sql); got != c.cap {
			t.Errorf("%s: 能力 %s,应为 %s", c.sql, got, c.cap)
		}
		if v := prod.EvaluateFor([]int64{1}, "OceanBase", "PROD", c.sql); v.Action != c.prod {
			t.Errorf("生产 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.prod)
		}
		if v := dev.EvaluateFor([]int64{1}, "OceanBase", "DEV", c.sql); v.Action != c.dev {
			t.Errorf("开发 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.dev)
		}
	}
}
