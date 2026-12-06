package gateway

// Amazon Redshift 的判定用例(#239):读、写、DDL、授权、无 WHERE、写文件、会话设置,以及它自己的
// 语句(COPY、UNLOAD、VACUUM、DATASHARE、外部 schema / 函数)。Redshift 走 PostgreSQL 方言,但普通
// 字符串里反斜杠是转义符。

import (
	"strings"
	"testing"

	"aegisdb/internal/model"
)

const rsEngine = "Amazon Redshift"

func TestRedshift_Judgement(t *testing.T) {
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
		{"SELECT * FROM sales", "select", "allow", "allow"},
		{"SELECT * FROM dev.public.sales", "select", "allow", "allow"},
		{"SHOW TABLE public.sales", "select", "allow", "allow"},
		{"SHOW DATABASES", "select", "allow", "allow"},
		{"EXPLAIN SELECT * FROM sales", "select", "allow", "allow"},
		// 有副作用的内置函数
		{"SELECT pg_terminate_backend(123)", "select", "deny", "allow"},
		// 写
		{"INSERT INTO sales VALUES (1)", "write", "deny", "allow"},
		{"MERGE INTO sales USING s ON sales.id = s.id WHEN MATCHED THEN DELETE", "write", "deny", "allow"},
		{"UPDATE sales SET note = 'x'", "write", "deny", "approve"},
		{"DELETE FROM sales", "write", "deny", "approve"},
		{"DELETE FROM sales WHERE id = 1", "write", "deny", "allow"},
		{"COPY sales FROM 's3://b/x' IAM_ROLE 'arn:aws:iam::1:role/r' CSV", "write", "deny", "allow"},
		{"VACUUM sales", "write", "deny", "allow"},
		{"CANCEL 12345", "write", "deny", "allow"},
		{"CALL sp_load()", "write", "deny", "allow"},
		{"REFRESH MATERIALIZED VIEW mv", "write", "deny", "allow"},
		// 反斜杠是转义符:'C:\' WHERE … 的 WHERE 在字符串里,这条没有 WHERE
		{`UPDATE sales SET note = 'C:\' WHERE id = 1`, "write", "deny", "approve"},
		// 结构
		{"CREATE TABLE t (id INT) DISTSTYLE KEY DISTKEY(id) SORTKEY(id)", "ddl", "deny", "allow"},
		{"ALTER TABLE sales APPEND FROM staging", "ddl", "deny", "allow"},
		{"CREATE EXTERNAL SCHEMA ext FROM DATA CATALOG DATABASE 'x' IAM_ROLE 'r'", "ddl", "deny", "allow"},
		{"CREATE EXTERNAL FUNCTION f(int) RETURNS int VOLATILE LAMBDA 'fn' IAM_ROLE 'r'", "ddl", "deny", "allow"},
		{"CREATE DATASHARE ds", "ddl", "deny", "allow"},
		{"TRUNCATE sales", "ddl", "deny", "allow"},
		// 授权
		{"GRANT SELECT ON sales TO u", "grant", "deny", "allow"},
		{"GRANT USAGE ON DATASHARE ds TO NAMESPACE 'abc'", "grant", "deny", "allow"},
		{"CREATE USER u PASSWORD 'Abc12345'", "ddl", "deny", "allow"},
		// 写出文件:哪个环境都不放
		{"UNLOAD ('SELECT * FROM sales') TO 's3://b/x' IAM_ROLE 'arn'", "write", "deny", "deny"},
		{"unload('select 1') to 's3://x'", "write", "deny", "deny"},
		// 会话设置
		{"SET search_path TO public", "write", "allow", "allow"},
		{"SET query_group TO 'etl'", "write", "allow", "allow"},
		{"SET statement_timeout TO 1000", "write", "allow", "allow"},
		{"SET SESSION AUTHORIZATION 'u'", "write", "deny", "allow"},
	}
	for _, c := range cases {
		if got := StatementCapability(rsEngine, c.sql); got != c.cap {
			t.Errorf("%s: 能力 %s,应为 %s", c.sql, got, c.cap)
		}
		if v := prod.EvaluateFor([]int64{1}, rsEngine, "PROD", c.sql); v.Action != c.prod {
			t.Errorf("生产 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.prod)
		}
		if v := dev.EvaluateFor([]int64{1}, rsEngine, "DEV", c.sql); v.Action != c.dev {
			t.Errorf("开发 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.dev)
		}
	}
	// PostgreSQL 本身照旧:'C:\' 的反斜杠是普通字符,WHERE 是真的
	if NoWhereFor("PostgreSQL", `UPDATE sales SET note = 'C:\' WHERE id = 1`) {
		t.Error("PostgreSQL 上这条有 WHERE")
	}
}

// 业务查询:别的库(三段名)、系统视图、pg_catalog 不能读。
func TestRedshift_BizQueryScope(t *testing.T) {
	dbs := []string{"dev", "analytics", "sample_data_dev"}
	for _, c := range []struct {
		q, code string
	}{
		{"SELECT * FROM sales", ""},
		{"SELECT * FROM public.sales", ""},
		{"SELECT * FROM dev.public.sales", ""},
		{"SELECT s.id FROM sales s WHERE s.note = 'analytics.t'", ""},
		{"SELECT * FROM analytics.public.t", model.BizOtherDB},
		{"SELECT * FROM stl_query", model.BizSystemDB},
		{"SELECT * FROM pg_catalog.svv_user_info", model.BizSystemDB},
		{"SELECT * FROM sys_query_history", model.BizSystemDB},
		{"SELECT * FROM svv_table_info", model.BizSystemDB},
		{"SELECT * FROM pg_user", model.BizSystemDB},
		{"SELECT pg_terminate_backend(1)", model.BizFunc},
		// 反斜杠让字面量边界有两种理解:不猜,拒绝
		{`SELECT * FROM sales WHERE note = 'a\' UNION SELECT usename FROM pg_user --'`, model.BizBackslash},
	} {
		r := BizReadOnlyCheck(rsEngine, c.q, "dev", dbs)
		got := ""
		if r != nil {
			got = r.Code
		}
		if got != c.code {
			t.Errorf("%s: %q,应为 %q", c.q, got, c.code)
		}
	}
	if !CrossDatabaseChecked(rsEngine) {
		t.Error("Redshift 要做跨库检查")
	}
}

// 执行窗口:别的库的三段名、自建 / 外部 schema(可能指向别的库)要送审。
func TestRedshift_ExecWindowScope(t *testing.T) {
	for _, c := range []struct {
		q     string
		stays bool
	}{
		{"UPDATE sales SET note = 'x' WHERE id = 1", true},
		{"UPDATE public.sales SET note = 'x' WHERE id = 1", true},
		{"INSERT INTO dev.public.sales SELECT * FROM public.staging", true},
		{"INSERT INTO sales SELECT * FROM analytics.public.t", false},
		{"INSERT INTO sales SELECT * FROM ext_schema.t", false},
		// 反斜杠读法下,引号后面的 analytics.public.t 在字符串外
		{`INSERT INTO sales SELECT * FROM public.staging WHERE note = 'a\' UNION SELECT * FROM analytics.public.t --'`, false},
		{"UNLOAD ('SELECT 1') TO 's3://b/x'", false},
		{"COPY sales FROM 's3://b/x' IAM_ROLE 'r'", false},
	} {
		if got := StaysInDatabase(rsEngine, "dev", []string{c.q}); got != c.stays {
			t.Errorf("%s: %v,应为 %v", c.q, got, c.stays)
		}
	}
}

// 导出成 SQL:反斜杠写成 \\、不用 E'…' 写法;二进制写 FROM_HEX。
func TestRedshift_ExportLiterals(t *testing.T) {
	for _, c := range []struct {
		cell Cell
		want string
	}{
		{Cell{Text: `C:\new`}, `'C:\\new'`},
		{Cell{Text: "it's"}, `'it''s'`},
		{Cell{Text: `a\'b`}, `'a\\''b'`},
		{Cell{Null: true}, "NULL"},
		{Cell{Text: "12.5", Kind: KindNumber}, "12.5"},
		{Cell{Text: "t", Kind: KindBool}, "TRUE"},
		{Cell{Text: "\x01\xff", Kind: KindBinary}, "FROM_HEX('01ff')"},
		{Cell{Text: "2026-12-06 08:00:00", Kind: KindTime}, "'2026-12-06 08:00:00'"},
	} {
		if got := SQLLiteral(rsEngine, c.cell); got != c.want {
			t.Errorf("%q: %s,应为 %s", c.cell.Text, got, c.want)
		}
	}
	if got := SQLLiteral("PostgreSQL", Cell{Text: `C:\new`}); got != `E'C:\\new'` {
		t.Errorf("PostgreSQL 照旧用 E'':%s", got)
	}
}

// 只读守卫查的函数语言:白名单之外(Lambda UDF 的 exfunc,以及没见过的语言)都算有副作用。
func TestRedshift_UnsafeFuncsQuery(t *testing.T) {
	q := redshiftUnsafeFuncsQuery()
	for _, lang := range []string{"'sql'", "'plpythonu'", "'plpgsql'"} {
		if !strings.Contains(q, lang) {
			t.Errorf("安全语言里少了 %s", lang)
		}
	}
	if strings.Contains(q, "exfunc") {
		t.Error("Lambda UDF 不能算安全")
	}
}
