package gateway

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"

	"aegisdb/internal/model"
)

// 按需 EXPLAIN(.scratch/ai-incident):按快照里的摘要标识回库取样本,只取计划,标出全表扫描。

// digestOf 直接在库里按语句文本找摘要标识(Top SQL 只取前 10,测试语句不一定排得进去)。
func digestOf(t *testing.T, conn *model.Connection, q string, like string) string {
	t.Helper()
	drv, dsn, _ := engineDriver(conn)
	db, err := sql.Open(drv, strings.Replace(dsn, "sslmode=require", "sslmode=disable", 1))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var d string
	if err := db.QueryRow(q, like).Scan(&d); err != nil {
		t.Fatalf("找摘要 %s: %v", like, err)
	}
	return d
}

const (
	myDigestQ = `SELECT DIGEST FROM performance_schema.events_statements_summary_by_digest WHERE DIGEST_TEXT LIKE ? ORDER BY LAST_SEEN DESC LIMIT 1`
	pgDigestQ = `SELECT queryid::text FROM pg_stat_statements WHERE query LIKE $1 LIMIT 1`
)

func TestRealExplainDigest_MySQL(t *testing.T) {
	conn := tcMySQL(t)
	rawExec(t, conn, "CREATE DATABASE IF NOT EXISTS insp_ex", "DROP TABLE IF EXISTS insp_ex.big",
		"CREATE TABLE insp_ex.big (id INT PRIMARY KEY, phone VARCHAR(20), v INT, KEY idx_phone (phone))",
		"TRUNCATE performance_schema.events_statements_summary_by_digest")
	c := *conn
	c.Database = "insp_ex" // Top SQL 不看系统库(mysql)里跑的语句
	conn = &c
	for i := 0; i < 3; i++ {
		rawExec(t, conn, "SELECT * FROM insp_ex.big WHERE phone = 13800138000 AND v > 5")
	}
	res, err := RealExplainDigest(context.Background(), conn, digestOf(t, conn, myDigestQ, "SELECT * FROM `insp_ex` . `big` WHERE `phone`%"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Plan == nil || !strings.Contains(res.SQL, "13800138000") {
		t.Fatalf("应取回样本(字面量由 service 抹)与计划: %+v", res)
	}
	var scan bool
	var walk func(n *PlanNode)
	walk = func(n *PlanNode) {
		if slices.Contains(n.Warn, "full-scan") && n.Table == "big" {
			scan = true
		}
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(res.Plan)
	if !scan {
		t.Errorf("phone 上没有索引:应标出全表扫描 %+v", res.Plan)
	}
	if len(res.Warnings) == 0 || !slices.Contains(res.Plan.Warn, "implicit-conversion") {
		t.Errorf("VARCHAR 与数字比较:应有类型转换提示 %+v %+v", res.Warnings, res.Plan.Warn)
	}

	// 写语句不取计划
	rawExec(t, conn, "UPDATE insp_ex.big SET v = 1 WHERE id = 99", "UPDATE insp_ex.big SET v = 1 WHERE id = 98")
	if _, err := RealExplainDigest(context.Background(), conn, digestOf(t, conn, myDigestQ, "UPDATE `insp_ex` . `big`%")); err != ErrExplainNotSelect {
		t.Errorf("UPDATE 应拒绝: %v", err)
	}
	if _, err := RealExplainDigest(context.Background(), conn, "deadbeef"); err != ErrExplainNoSample {
		t.Errorf("没有样本: %v", err)
	}
}

func TestRealExplainDigest_Postgres(t *testing.T) {
	conn := inspectPG(t)
	rawExec(t, conn, "DROP TABLE IF EXISTS insp_ex_big", "CREATE TABLE insp_ex_big (id int PRIMARY KEY, phone text, v int)",
		"SELECT pg_stat_statements_reset()")
	for i := 0; i < 3; i++ {
		rawExec(t, conn, "SELECT * FROM insp_ex_big WHERE phone = '13800138000' AND v > 5")
	}
	res, err := RealExplainDigest(context.Background(), conn, digestOf(t, conn, pgDigestQ, "SELECT * FROM insp_ex_big WHERE phone%"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Plan == nil || res.Plan.Op != "Seq Scan" || !slices.Contains(res.Plan.Warn, "full-scan") || res.Plan.Table != "insp_ex_big" {
		t.Fatalf("应是顺序扫描: %+v", res.Plan)
	}
}

func TestStripMSSQLParamDecl(t *testing.T) {
	for in, want := range map[string]string{
		"(@1 varchar(8000))SELECT * FROM [dbo].[e] WHERE [phone]=@1": "SELECT * FROM [dbo].[e] WHERE [phone]=@1",
		"(@P1 nvarchar(4000),@P2 int) SELECT 1":                      "SELECT 1",
		"SELECT (1)":                                                 "SELECT (1)",
	} {
		if got := stripMSSQLParamDecl(in); got != want {
			t.Errorf("%q → %q, want %q", in, got, want)
		}
	}
}

// #281:各方言的止血语句只由会话号拼出;Oracle 是 sid,serial#。
func TestKillStatementByDialect(t *testing.T) {
	for _, tc := range []struct{ engine, id, want string }{
		{"MySQL 8.0", "42", "KILL 42"},
		{"TiDB 7.5", "2097158", "KILL 2097158"},
		{"OceanBase", "3221487639", "KILL 3221487639"},
		{"SQL Server 2022", "57", "KILL 57"},
		{"PostgreSQL 16", "99", "SELECT pg_terminate_backend(99)"},
		{"Oracle", "61,23352", "ALTER SYSTEM KILL SESSION '61,23352' IMMEDIATE"},
	} {
		got, err := KillStatement(tc.engine, tc.id)
		if err != nil || got != tc.want {
			t.Errorf("%s %s → %q %v, want %q", tc.engine, tc.id, got, err, tc.want)
		}
	}
	for _, bad := range []struct{ engine, id string }{{"Oracle", "61"}, {"Oracle", "61,1' IMMEDIATE --"}, {"MySQL 8.0", "61,1"}} {
		if _, err := KillStatement(bad.engine, bad.id); err != ErrBadSessionID {
			t.Errorf("%s %q 应被拒: %v", bad.engine, bad.id, err)
		}
	}
}

func TestNormalizeSessionTarget(t *testing.T) {
	for _, tc := range []struct{ engine, raw, want string }{
		{"Oracle", "会话 61, 23352(根阻塞源)", "61,23352"},
		{"Oracle", "会话 61", ""},
		{"MySQL 8.0", "会话 100", "100"},
		{"SQL Server 2022", "spid 57", "57"},
	} {
		if got := NormalizeSessionTarget(tc.engine, tc.raw); got != tc.want {
			t.Errorf("%s %q → %q, want %q", tc.engine, tc.raw, got, tc.want)
		}
	}
}

func TestOracleInterval(t *testing.T) {
	if v := oracleInterval("+00 00:01:05"); v == nil || *v != 65 {
		t.Errorf("+00 00:01:05 → %v", v)
	}
	if v := oracleInterval("+01 02:00:00"); v == nil || *v != 93600 {
		t.Errorf("+01 02:00:00 → %v", v)
	}
	if v := oracleInterval(""); v != nil {
		t.Errorf("空值应为 nil: %v", *v)
	}
}
