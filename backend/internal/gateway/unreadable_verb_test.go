package gateway

import "testing"

// 有内容却读不出动词的语句,做什么从文本上看不出来:不能落进空语句的 select,按 write / ddl / grant 里最严的判。
var unreadable = []struct{ engine, sql string }{
	{"MySQL", "(DELETE FROM t)"},
	{"PostgreSQL", "(DELETE FROM t)"},
	{"MySQL", "{call p()}"},
	{"Oracle", "{call p()}"},
	{"Oracle", "<<l>> BEGIN NULL; END;"},
	{"PostgreSQL", `\! ls`},
	{"TiDB", "/* c */ @x"},
}

func TestEvaluate_UnreadableVerbIsNotARead(t *testing.T) {
	readOnly := NewRiskEngine(&fakeStore{caps: map[string]string{"write|prod": "deny", "ddl|prod": "deny", "grant|prod": "deny"}})
	allowAll := NewRiskEngine(&fakeStore{})
	ddlNeedsApproval := NewRiskEngine(&fakeStore{caps: map[string]string{"ddl|prod": "approve"}})
	grantDenied := NewRiskEngine(&fakeStore{caps: map[string]string{"grant|prod": "deny"}})
	for _, c := range unreadable {
		if v := readOnly.EvaluateFor([]int64{1}, c.engine, "prod", c.sql); v.Action != ActionDeny {
			t.Errorf("只读角色 %s %q:%s", c.engine, c.sql, v.Action)
		}
		if v := allowAll.EvaluateFor([]int64{1}, c.engine, "prod", c.sql); v.Action != ActionAllow {
			t.Errorf("全权角色 %s %q:%s", c.engine, c.sql, v.Action)
		}
		if v := ddlNeedsApproval.EvaluateFor([]int64{1}, c.engine, "prod", c.sql); v.Action != ActionApprove {
			t.Errorf("DDL 要审批 %s %q:%s", c.engine, c.sql, v.Action)
		}
		if v := grantDenied.EvaluateFor([]int64{1}, c.engine, "prod", c.sql); v.Action != ActionDeny {
			t.Errorf("授权被拒 %s %q:%s", c.engine, c.sql, v.Action)
		}
		if ReadOnlyStatements(c.engine, c.sql) {
			t.Errorf("ReadOnlyStatements %s %q", c.engine, c.sql)
		}
		if got := StatementCapability(c.engine, c.sql); got != capUnknown {
			t.Errorf("StatementCapability %s %q = %q", c.engine, c.sql, got)
		}
	}
}

// 没有内容的语句(空白、只有注释)照旧是空操作;执行器改写后再下发的客户端命令按改写结果判。
func TestEvaluate_NoTextAndRewrittenClientCommandsStayReads(t *testing.T) {
	readOnly := NewRiskEngine(&fakeStore{caps: map[string]string{"write|prod": "deny", "ddl|prod": "deny", "grant|prod": "deny"}})
	for _, c := range []struct{ engine, sql string }{
		{"MySQL", "/* only a comment */"},
		{"MySQL", "1"},
		{"PostgreSQL", "42;"},
		{"Oracle", "-1.5e3"},
		{"MySQL", "# hash comment"},
		{"PostgreSQL", "-- c"},
		{"PostgreSQL", `\dt`},
		{"PostgreSQL", `\d orders`},
		{"DWS", `\dn`},
	} {
		if v := readOnly.EvaluateFor([]int64{1}, c.engine, "prod", c.sql); v.Action != ActionAllow {
			t.Errorf("%s %q:%s", c.engine, c.sql, v.Action)
		}
		if got := StatementCapability(c.engine, c.sql); got != "select" {
			t.Errorf("StatementCapability %s %q = %q", c.engine, c.sql, got)
		}
	}
	for _, c := range []struct{ engine, sql string }{{"PostgreSQL", `\dt`}, {"PostgreSQL", `\d orders`}} {
		if !ReadOnlyStatements(c.engine, c.sql) {
			t.Errorf("ReadOnlyStatements %s %q", c.engine, c.sql)
		}
	}
}
