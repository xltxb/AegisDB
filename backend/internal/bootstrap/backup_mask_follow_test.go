package bootstrap

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// 发布备份点的副本自动带上源表的脱敏规则(#363):备份一落地就受规则管,管理页里能看到是哪张发布单加的。
func TestBackupStage_CopyFollowsMaskingRules(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	stg := app.connIDByEnv(admin, "staging")
	app.addSensitiveColumn(admin, "tbl_order", "phone", "full")
	app.addSensitiveColumn(admin, "tbl_order", "address", "partial")
	// 目标上已有的规则(管理员停用了)不被改动
	pre := app.addSensitiveColumn(admin, "tbl_order_bak_m", "address", "hash")
	r := app.do(http.MethodPut, "/api/v1/sensitive-columns/"+itoa(pre.ID), admin, map[string]any{
		"tableName": "tbl_order_bak_m", "columnName": "address", "maskStyle": "hash", "enabled": false,
	})
	eq(t, r.Code, 0, "停用目标上已有的规则")

	pid := app.createPipeline(admin, "带规则跟随的备份", "", []map[string]any{
		{"name": "备份", "type": "backup",
			"config": `{"sql":"CREATE TABLE tbl_order_bak_m AS SELECT * FROM tbl_order;\nSELECT count(*) FROM tbl_order"}`},
		{"name": "执行变更", "type": "execute"},
	})
	r = app.submitRelease(admin, map[string]any{
		"title": "备份脱敏跟随", "pipelineId": pid, "connectionId": stg, "sql": "SELECT 1;", "reason": "#363",
	})
	eq(t, r.Code, 0, "submit release")
	var rel releaseView
	_ = json.Unmarshal(r.Data, &rel)
	done := app.confirmExecutionAndWait(admin, rel.ID)
	bk := stageByType(done, "backup")
	eq(t, bk.Status, "success", "backup ran")
	if !strings.Contains(bk.Log, "tbl_order_bak_m 已带上源的脱敏规则:phone") {
		t.Errorf("备份日志应写明跟上的规则:\n%s", bk.Log)
	}
	if !strings.Contains(bk.Log, "第 2 条认不出写到哪里,涉及带脱敏规则的表 tbl_order") {
		t.Errorf("认不出目标的语句应提示手工补:\n%s", bk.Log)
	}

	var rows []struct {
		TableName  string `json:"tableName"`
		ColumnName string `json:"columnName"`
		MaskStyle  string `json:"maskStyle"`
		Enabled    bool   `json:"enabled"`
		Note       string `json:"note"`
	}
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/sensitive-columns", admin, nil).Data, &rows)
	got := map[string]string{}
	for _, x := range rows {
		if x.TableName == "tbl_order_bak_m" {
			got[x.ColumnName] = x.MaskStyle
			if x.ColumnName == "phone" && (!x.Enabled || !strings.Contains(x.Note, "备份点自动添加")) {
				t.Errorf("跟上的规则应启用并写明来源: %+v", x)
			}
			if x.ColumnName == "address" && x.Enabled {
				t.Error("目标上已有的停用规则不应被改动")
			}
		}
	}
	eq(t, got["phone"], "full", "phone 跟上了源的打码方式")
	eq(t, got["address"], "hash", "address 保留管理员原来的设置")
}
