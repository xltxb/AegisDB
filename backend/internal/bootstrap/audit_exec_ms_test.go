package bootstrap

import (
	"net/http"
	"testing"

	"aegisdb/internal/model"
)

// 审计记录执行耗时(#454):执行过的记下毫秒数(≥0),拦下没执行的记 -1。
func TestAudit_ExecMsRecordedForExecutions(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	dev, prod := app.sameDBConns(admin, "aud-ms")
	if r := app.execSQL(admin, dev, "SELECT 1"); r.Code != 0 {
		t.Fatalf("执行: %s", r.Msg)
	}
	var row model.AuditLog
	app.repo.DB().Where("connection_id = ? AND command = ?", dev, "SELECT 1").Order("id desc").First(&row)
	if row.ID == 0 || row.ExecMs < 0 {
		t.Errorf("执行过的应记下耗时: %+v", row.ExecMs)
	}
	// 生产上无条件删除:转审批,没有执行
	_ = app.do(http.MethodPost, "/api/v1/terminal/exec", admin, map[string]any{"connectionId": prod, "sql": "DELETE FROM t_none"})
	var held model.AuditLog
	app.repo.DB().Where("connection_id = ? AND command = ?", prod, "DELETE FROM t_none").Order("id desc").First(&held)
	if held.ID == 0 || held.ExecMs != -1 {
		t.Errorf("没执行的应记 -1: id=%d ms=%d", held.ID, held.ExecMs)
	}
}
