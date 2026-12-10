package bootstrap

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"aegisdb/internal/model"
)

// 整单回滚(#389):一张审批单里先 UPDATE 再 DELETE,两份快照一张回滚单按倒序回滚,数据回到执行前。
func TestRollback_WholeTicket(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	approver := app.login("zhangwei@aegisdb.io", "aegisdb123")
	dev, prod := app.sameDBConns(admin, "rb-whole")
	for _, q := range []string{"CREATE TABLE t_wh (id int PRIMARY KEY, v text)", "INSERT INTO t_wh VALUES (1, 'a'), (2, 'b'), (3, 'c')"} {
		if r := app.execSQL(admin, dev, q); r.Code != 0 {
			t.Fatalf("%s: %s", q, r.Msg)
		}
	}
	data := func() string { // 只比数据:整段回执里带着耗时,两次查询不会一样
		var v struct {
			Data [][]string `json:"data"`
		}
		_ = json.Unmarshal(app.execSQL(admin, dev, "SELECT id, v FROM t_wh ORDER BY id").Data, &v)
		b, _ := json.Marshal(v.Data)
		return string(b)
	}
	before := data()
	done := app.runOwnTicket(admin, prod, "UPDATE t_wh SET v = 'x' WHERE id <= 2;\nDELETE FROM t_wh WHERE id <= 2;")
	if done.ExecStatus == "failed" {
		t.Fatalf("执行失败: %+v", done)
	}
	src := app.approvalByNo(admin, done.ApNo)
	var snaps []model.RollbackSnapshot
	app.repo.DB().Where("source_kind = ? AND source_id = ?", model.RollbackFromApproval, src.ID).Order("stmt_pos").Find(&snaps)
	if len(snaps) != 2 {
		t.Fatalf("应有两份快照: %+v", snaps)
	}

	body := map[string]any{"sourceKind": "approval", "sourceId": src.ID, "reason": "整单撤回"}
	r := app.do(http.MethodPost, "/api/v1/rollback-tickets", admin, body)
	var c struct {
		ApprovalNo string `json:"approvalNo"`
	}
	_ = json.Unmarshal(r.Data, &c)
	if r.Code != 0 {
		t.Fatalf("发起整单回滚: %s", r.Msg)
	}
	if r := app.do(http.MethodPost, "/api/v1/rollback-snapshots/"+itoa(snaps[0].ID)+"/rollback", admin, map[string]any{"reason": "单份"}); r.Code == 0 {
		t.Error("已挂在整单回滚上的快照不能再单独发起")
	}
	ap := app.approvalByNo(admin, c.ApprovalNo)
	eq(t, app.do(http.MethodPost, "/api/v1/approvals/"+itoa(ap.ID)+"/approve", approver, nil).Code, 0, "批准")
	r = app.do(http.MethodPost, "/api/v1/approvals/"+itoa(ap.ID)+"/execute", admin, nil)
	var out struct {
		Output string `json:"output"`
	}
	_ = json.Unmarshal(r.Data, &out)
	if r.Code != 0 || !strings.Contains(out.Output, "全部回滚") || !strings.Contains(out.Output, "2 份快照") {
		t.Fatalf("执行整单回滚: code=%d %s %s", r.Code, r.Msg, out.Output)
	}
	if got := data(); got != before {
		t.Errorf("整单回滚后应与执行前一致:\n%s\n%s", got, before)
	}
	app.repo.DB().Where("source_kind = ? AND source_id = ?", model.RollbackFromApproval, src.ID).Find(&snaps)
	for _, s := range snaps {
		if s.Status != model.RollbackRolledBack {
			t.Errorf("快照应标已回滚: %+v", s)
		}
	}
	if r := app.do(http.MethodPost, "/api/v1/rollback-tickets", admin, body); r.Code == 0 || !strings.Contains(r.Msg, "没有还能回滚") {
		t.Errorf("都回滚过了应拒绝: code=%d %s", r.Code, r.Msg)
	}
}
