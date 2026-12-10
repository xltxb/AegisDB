package bootstrap

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/gateway"
	"aegisdb/internal/model"
)

// 终端直接执行也做回滚快照(#391):结果里写明、带回快照挂在的审计记录;做不了时照常执行并写明原因;
// 标签页里用户自己开了事务时不做快照,用户的 ROLLBACK 照样撤得掉。
func TestRollback_TerminalExec(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	approver := app.login("zhangwei@aegisdb.io", "aegisdb123")
	// 标签会话按用户 ID 记在进程级的表里,不关会留给同包后面的用例(它们按连接数断言)
	uid := app.userIDByEmail(admin, "linwei@aegisdb.io")
	t.Cleanup(func() {
		gateway.CloseTermSessionsOf(uid)
		time.Sleep(300 * time.Millisecond)
	})
	dev, _ := app.sameDBConns(admin, "rb-term")
	for _, q := range []string{"CREATE TABLE t_te (id int PRIMARY KEY, v text)", "INSERT INTO t_te VALUES (1, 'a'), (2, 'b')",
		"CREATE TABLE t_te_nopk (a int)", "INSERT INTO t_te_nopk VALUES (1)"} {
		if r := app.execSQL(admin, dev, q); r.Code != 0 {
			t.Fatalf("%s: %s", q, r.Msg)
		}
	}
	type resp struct {
		Output           string `json:"output"`
		RollbackSourceID int64  `json:"rollbackSourceId"`
	}
	exec := func(sql, tab string) resp {
		body := map[string]any{"connectionId": dev, "sql": sql}
		if tab != "" {
			body["sessionId"] = tab
		}
		r := app.do(http.MethodPost, "/api/v1/terminal/exec", admin, body)
		if r.Code != 0 {
			t.Fatalf("%s: %s", sql, r.Msg)
		}
		var v resp
		_ = json.Unmarshal(r.Data, &v)
		return v
	}

	// 1. 做快照:结果写明,带回审计记录;按它列出快照、发起回滚、执行,数据回来
	out := exec("UPDATE t_te SET v = 'x' WHERE id = 1", "")
	if out.RollbackSourceID == 0 || !strings.Contains(out.Output, "已生成回滚快照 1 份") {
		t.Fatalf("终端执行应做快照: %+v", out)
	}
	r := app.do(http.MethodGet, "/api/v1/rollback-snapshots?sourceKind=terminal&sourceId="+itoa(out.RollbackSourceID), admin, nil)
	var snaps []model.RollbackSnapshot
	_ = json.Unmarshal(r.Data, &snaps)
	if len(snaps) != 1 || snaps[0].SourceKind != model.RollbackFromTerminal {
		t.Fatalf("按审计记录列快照: %s", r.Data)
	}
	r = app.do(http.MethodPost, "/api/v1/rollback-tickets", admin, map[string]any{"sourceKind": "terminal", "sourceId": out.RollbackSourceID, "reason": "手滑"})
	var c struct {
		ApprovalNo string `json:"approvalNo"`
	}
	_ = json.Unmarshal(r.Data, &c)
	if r.Code != 0 {
		t.Fatalf("发起回滚: %s", r.Msg)
	}
	ap := app.approvalByNo(admin, c.ApprovalNo)
	eq(t, app.do(http.MethodPost, "/api/v1/approvals/"+itoa(ap.ID)+"/approve", approver, nil).Code, 0, "批准")
	eq(t, app.do(http.MethodPost, "/api/v1/approvals/"+itoa(ap.ID)+"/execute", admin, nil).Code, 0, "执行回滚")
	if got := string(app.execSQL(admin, dev, "SELECT v FROM t_te WHERE id = 1").Data); !strings.Contains(got, `"a"`) {
		t.Errorf("回滚后应回到 a: %s", got)
	}

	// 2. 做不了快照:照常执行,写明原因
	out = exec("UPDATE t_te_nopk SET a = 2 WHERE a = 1", "")
	if out.RollbackSourceID != 0 || !strings.Contains(out.Output, "没有回滚脚本") || !strings.Contains(out.Output, "没有主键") {
		t.Errorf("没有主键时应照常执行并写明: %+v", out)
	}
	if got := string(app.execSQL(admin, dev, "SELECT a FROM t_te_nopk").Data); !strings.Contains(got, "2") {
		t.Errorf("照常执行后应已生效: %s", got)
	}

	// 3. 标签页里用户自己开了事务:不做快照,用户的 ROLLBACK 撤得掉
	tab := "rbterm-tab-1"
	exec("BEGIN", tab)
	out = exec("UPDATE t_te SET v = 'y' WHERE id = 2", tab)
	if out.RollbackSourceID != 0 || !strings.Contains(out.Output, "事务") {
		t.Errorf("用户事务里不该做快照: %+v", out)
	}
	exec("ROLLBACK", tab)
	if got := string(app.execSQL(admin, dev, "SELECT v FROM t_te WHERE id = 2").Data); !strings.Contains(got, `"b"`) {
		t.Errorf("用户的 ROLLBACK 应撤销改动(没被快照的事务提交掉): %s", got)
	}
}
