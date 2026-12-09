package bootstrap

import (
	"net/http"
	"testing"
)

// 分层开关「回滚脚本可缺」(#371):默认 dev / uat 开、其余关;回填只跑一次;新建分层沿用模板,可以指定;局部更新。
func TestRollbackOptional_TierDefaultsBackfillAndInherit(t *testing.T) {
	app := newTestApp(t)
	for code, want := range map[string]bool{"prod": false, "staging": false, "gli": false, "dev": true, "uat": true} {
		if got := tierOfCode(t, app, code).RollbackOptional; got != want {
			t.Errorf("%s:默认 回滚脚本可缺=%v,应为 %v", code, got, want)
		}
	}
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	app.setTierSwitch(admin, "uat", "rollbackOptional", false)
	if err := backfillTierRollbackOptional(app.repo.DB()); err != nil {
		t.Fatal(err)
	}
	if tierOfCode(t, app, "uat").RollbackOptional {
		t.Error("回填只能跑一次:重跑把运维关掉的 uat 又打开了")
	}
	if !tierOfCode(t, app, "uat").AutoExecute {
		t.Error("只改了回滚策略,允许自动执行不该跟着变")
	}
	create := func(code, tmpl string, extra map[string]any) {
		body := map[string]any{"code": code, "displayName": code, "templateCode": tmpl, "strictNoWhere": true}
		for k, v := range extra {
			body[k] = v
		}
		if r := app.do(http.MethodPost, "/api/v1/env-tiers", admin, body); r.Code != 0 {
			t.Fatalf("建分层 %s: %d %s", code, r.Code, r.Msg)
		}
	}
	create("prod-hk", "prod", nil)
	create("fat", "dev", nil)
	create("fat-2", "dev", map[string]any{"rollbackOptional": false})
	create("prod-x", "prod", map[string]any{"rollbackOptional": true})
	for code, want := range map[string]bool{"prod-hk": false, "fat": true, "fat-2": false, "prod-x": true} {
		if got := tierOfCode(t, app, code).RollbackOptional; got != want {
			t.Errorf("%s:回滚脚本可缺=%v,应为 %v", code, got, want)
		}
	}
}
