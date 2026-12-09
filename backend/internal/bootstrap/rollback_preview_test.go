package bootstrap

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// 回滚快照的列表与预览接口(#379):预览按脱敏规则打码。
func TestRollback_ListAndPreview(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	dev, prod := app.sameDBConns(admin, "rb-pv")
	for _, q := range []string{"CREATE TABLE t_pv (id int PRIMARY KEY, phone text, v text)", "INSERT INTO t_pv VALUES (1, '13800001111', 'a'), (2, '13900002222', 'b')"} {
		if r := app.execSQL(admin, dev, q); r.Code != 0 {
			t.Fatalf("%s: %s", q, r.Msg)
		}
	}
	app.addSensitiveColumn(admin, "t_pv", "phone", "full")
	done := app.runOwnTicket(admin, prod, "DELETE FROM t_pv WHERE id >= 1")
	if done.ExecStatus == "failed" {
		t.Fatalf("执行失败: %+v", done)
	}
	ap := app.approvalByNo(admin, done.ApNo)

	r := app.do(http.MethodGet, "/api/v1/rollback-snapshots?sourceKind=approval&sourceId="+itoa(ap.ID), admin, nil)
	var list []struct {
		ID       int64  `json:"id"`
		Verb     string `json:"verb"`
		RowCount int    `json:"rowCount"`
		Status   string `json:"status"`
	}
	_ = json.Unmarshal(r.Data, &list)
	if r.Code != 0 || len(list) != 1 || list[0].Verb != "DELETE" || list[0].RowCount != 2 || list[0].Status != "available" {
		t.Fatalf("快照列表不对: code=%d %s", r.Code, r.Data)
	}

	r = app.do(http.MethodGet, "/api/v1/rollback-snapshots/"+itoa(list[0].ID)+"/preview", admin, nil)
	var pv struct {
		Total int `json:"total"`
		Steps []struct {
			Kind    string `json:"kind"`
			Preview string `json:"preview"`
		} `json:"steps"`
	}
	_ = json.Unmarshal(r.Data, &pv)
	if r.Code != 0 || pv.Total != 2 || len(pv.Steps) != 2 || pv.Steps[0].Kind != "insert" {
		t.Fatalf("预览不对: code=%d msg=%s %s", r.Code, r.Msg, r.Data)
	}
	all := pv.Steps[0].Preview + pv.Steps[1].Preview
	if strings.Contains(all, "13800001111") || !strings.Contains(all, "'******'") || !strings.Contains(all, "'a'") {
		t.Errorf("预览应按规则打码: %s", all)
	}
	if r := app.do(http.MethodGet, "/api/v1/rollback-snapshots?sourceKind=bogus&sourceId=1", admin, nil); r.Code == 0 {
		t.Error("来源类型不对应报错")
	}
	if r := app.do(http.MethodGet, "/api/v1/rollback-snapshots/999999/preview", admin, nil); r.Code == 0 {
		t.Error("不存在的快照应报错")
	}
}
