package bootstrap

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"aegisdb/internal/model"
)

// 审批单执行时 UPDATE / DELETE 先做回滚快照(#373);做不了时按分层的「回滚脚本可缺」拦下或照常执行。
func TestRollback_ApprovalExecution(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	eq(t, app.do(http.MethodPut, "/api/v1/settings", admin, map[string]any{"rollback.savePath": t.TempDir()}).Code, 0, "快照目录")
	dev, prod := app.sameDBConns(admin, "rb-ap")
	for _, q := range []string{
		"CREATE TABLE t_rb (id int PRIMARY KEY, v text)",
		"INSERT INTO t_rb VALUES (1, 'a'), (2, 'b'), (3, 'c')",
		"CREATE TABLE t_rb_nopk (a int)", "INSERT INTO t_rb_nopk VALUES (1)",
	} {
		if r := app.execSQL(admin, dev, q); r.Code != 0 {
			t.Fatalf("%s: %s", q, r.Msg)
		}
	}
	approver := app.login("zhangwei@aegisdb.io", "aegisdb123")
	ticket := func(sql string) apWithSteps {
		ap := app.interceptedTicket(admin, prod, sql)
		eq(t, app.do(http.MethodPost, "/api/v1/approvals/"+itoa(ap.ID)+"/approve", approver, nil).Code, 0, "批准")
		return ap
	}
	execute := func(ap apWithSteps) apiResp {
		return app.do(http.MethodPost, "/api/v1/approvals/"+itoa(ap.ID)+"/execute", admin, nil)
	}
	output := func(r apiResp) string {
		var v struct {
			Output string `json:"output"`
		}
		_ = json.Unmarshal(r.Data, &v)
		return v.Output
	}

	// 1. 能做快照:执行成功,结果写明快照,记录可用
	ap := ticket("UPDATE t_rb SET v = 'x' WHERE id <= 2")
	r := execute(ap)
	if r.Code != 0 || !strings.Contains(output(r), "已生成回滚快照 1 份") {
		t.Fatalf("应执行成功并生成快照: code=%d msg=%s out=%s", r.Code, r.Msg, output(r))
	}
	var snaps []model.RollbackSnapshot
	app.repo.DB().Where("source_kind = ? AND source_id = ?", model.RollbackFromApproval, ap.ID).Find(&snaps)
	if len(snaps) != 1 || snaps[0].Status != model.RollbackAvailable || snaps[0].RowCount != 2 || snaps[0].Verb != "UPDATE" || snaps[0].StmtPos != 1 {
		t.Fatalf("快照记录不对: %+v", snaps)
	}

	// 2. 生产分层默认拦下:没有主键的表,语句不执行,单子仍是已批准
	ap2 := ticket("UPDATE t_rb_nopk SET a = 2")
	r = execute(ap2)
	if r.Code == 0 || !strings.Contains(r.Msg, "做不了回滚快照") || !strings.Contains(r.Msg, "没有主键") {
		t.Fatalf("生产分层应拦下: code=%d msg=%s", r.Code, r.Msg)
	}
	if got := app.ticketByNo(admin, ap2.ApNo); got.ExecutedAt != nil || got.ExecStatus != "" {
		t.Errorf("拦下后单子应退回已批准、可再执行: %+v", got)
	}
	if r := app.execSQL(admin, dev, "SELECT a FROM t_rb_nopk"); !strings.Contains(string(r.Data), "1") || strings.Contains(string(r.Data), "2") {
		t.Errorf("拦下时语句不应执行: %s", r.Data)
	}

	// 3. 管理员打开生产分层的「回滚脚本可缺」后,同一张单照常执行并写明没有回滚脚本
	app.setTierSwitch(admin, "prod", "rollbackOptional", true)
	r = execute(ap2)
	if r.Code != 0 || !strings.Contains(output(r), "没有回滚脚本") {
		t.Fatalf("分层允许时应照常执行: code=%d msg=%s out=%s", r.Code, r.Msg, output(r))
	}
	if r := app.execSQL(admin, dev, "SELECT a FROM t_rb_nopk"); !strings.Contains(string(r.Data), "2") {
		t.Errorf("照常执行后应已生效: %s", r.Data)
	}
}
