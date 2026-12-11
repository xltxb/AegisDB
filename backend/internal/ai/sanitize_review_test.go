package ai

import (
	"strings"
	"testing"
)

// 安全复查补的几种写法(#485):PG 的 E'…' 转义字符串、PG 嵌套块注释、Cosmos 的双引号字符串。
func TestSanitize_ReviewCases(t *testing.T) {
	for _, c := range []struct{ engine, sql, leak string }{
		{"PostgreSQL", `UPDATE t SET name=E'O\'Brien', ssn='123-45-6789'`, "123-45-6789"},
		{"PostgreSQL", `UPDATE t SET name=E'O\'Brien', ssn='123-45-6789'`, "Brien"},
		{"PostgreSQL", `SELECT 1 /* a /* b */ password hunter2 */ FROM t`, "hunter2"},
		{"Cosmos DB", `SELECT * FROM o WHERE o.email = "alice@example.com"`, "alice@example.com"},
	} {
		if got := Sanitize(c.engine, c.sql); strings.Contains(got, c.leak) {
			t.Errorf("%s %q → %q,漏了 %q", c.engine, c.sql, got, c.leak)
		}
	}
	// 不该误伤:PG 普通标识符与列名里的 e、MySQL 双引号照旧
	if got := Sanitize("PostgreSQL", `SELECT name FROM "users" WHERE note = 'x'`); !strings.Contains(got, `"users"`) || !strings.Contains(got, "name") {
		t.Errorf("PG 标识符不应被抹: %q", got)
	}
	if got := Sanitize("PostgreSQL", `SELECT e'a', type FROM t`); strings.Contains(got, "e'a'") || !strings.Contains(got, "type") {
		t.Errorf("小写 e'' 也是转义字符串: %q", got)
	}
}
