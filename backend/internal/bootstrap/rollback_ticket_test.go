package bootstrap

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"aegisdb/internal/model"
)

// 回滚单(#381):执行 → 发起回滚单 → 批准 → 执行回滚;回滚前被别人改过的行跳过;同一份快照只能成功回滚一次。
func TestRollback_TicketFlow(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	approver := app.login("zhangwei@aegisdb.io", "aegisdb123")
	dev, prod := app.sameDBConns(admin, "rb-tk")
	for _, q := range []string{"CREATE TABLE t_tk (id int PRIMARY KEY, v text)", "INSERT INTO t_tk VALUES (1, 'a'), (2, 'b'), (3, 'c')"} {
		if r := app.execSQL(admin, dev, q); r.Code != 0 {
			t.Fatalf("%s: %s", q, r.Msg)
		}
	}
	done := app.runOwnTicket(admin, prod, "UPDATE t_tk SET v = 'x' WHERE id <= 3")
	if done.ExecStatus == "failed" {
		t.Fatalf("执行失败: %+v", done)
	}
	src := app.approvalByNo(admin, done.ApNo)
	var snaps []model.RollbackSnapshot
	app.repo.DB().Where("source_kind = ? AND source_id = ?", model.RollbackFromApproval, src.ID).Find(&snaps)
	if len(snaps) != 1 {
		t.Fatalf("应有一份快照: %+v", snaps)
	}
	snapID := itoa(snaps[0].ID)
	// 别人在回滚前又改了第 2 行
	if r := app.execSQL(admin, dev, "UPDATE t_tk SET v = 'someone' WHERE id = 2"); r.Code != 0 {
		t.Fatal(r.Msg)
	}

	if r := app.do(http.MethodPost, "/api/v1/rollback-snapshots/"+snapID+"/rollback", admin, map[string]any{"reason": ""}); r.Code == 0 {
		t.Error("没写原因应拒绝")
	}
	r := app.do(http.MethodPost, "/api/v1/rollback-snapshots/"+snapID+"/rollback", admin, map[string]any{"reason": "改错了"})
	var created struct {
		ID         int64  `json:"id"`
		ApprovalNo string `json:"approvalNo"`
	}
	_ = json.Unmarshal(r.Data, &created)
	if r.Code != 0 || created.ID == 0 {
		t.Fatalf("发起回滚单: code=%d msg=%s", r.Code, r.Msg)
	}
	if r := app.do(http.MethodPost, "/api/v1/rollback-snapshots/"+snapID+"/rollback", admin, map[string]any{"reason": "再来一张"}); r.Code == 0 || !strings.Contains(r.Msg, created.ApprovalNo) {
		t.Errorf("已有回滚单时应拒绝并指出那张单: %s", r.Msg)
	}
	ap := app.approvalByNo(admin, created.ApprovalNo)
	var row model.Approval
	app.repo.DB().First(&row, ap.ID)
	if row.RiskLevel != model.RiskHigh || row.RollbackSnapshotID != snaps[0].ID || model.ApprovalType(&row) != model.ApTypeRollback {
		t.Errorf("回滚单应按高危、指向快照: %+v", row)
	}
	eq(t, app.do(http.MethodPost, "/api/v1/approvals/"+itoa(ap.ID)+"/approve", approver, nil).Code, 0, "批准回滚单")
	r = app.do(http.MethodPost, "/api/v1/approvals/"+itoa(ap.ID)+"/execute", admin, nil)
	var out struct {
		Output string `json:"output"`
		Rows   int    `json:"rows"`
	}
	_ = json.Unmarshal(r.Data, &out)
	if r.Code != 0 || out.Rows != 2 || !strings.Contains(out.Output, "跳过 1 行") || !strings.Contains(out.Output, "id=2") {
		t.Fatalf("执行回滚: code=%d msg=%s %+v", r.Code, r.Msg, out)
	}
	got := app.execSQL(admin, dev, "SELECT id, v FROM t_tk ORDER BY id")
	for _, want := range []string{`"a"`, `"someone"`, `"c"`} {
		if !strings.Contains(string(got.Data), want) {
			t.Errorf("回滚后的数据不对(应有 %s): %s", want, got.Data)
		}
	}
	var after model.RollbackSnapshot
	app.repo.DB().First(&after, snaps[0].ID)
	if after.Status != model.RollbackPartial || after.RollbackID != ap.ID {
		t.Errorf("快照应标部分回滚并指向回滚单: %+v", after)
	}
	if r := app.do(http.MethodPost, "/api/v1/rollback-snapshots/"+snapID+"/rollback", admin, map[string]any{"reason": "又一次"}); r.Code == 0 || !strings.Contains(r.Msg, "已经回滚过") {
		t.Errorf("回滚过的快照不能再发起: code=%d %s", r.Code, r.Msg)
	}
}
