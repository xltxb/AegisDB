package bootstrap

// AI 辅助的设置与测试连接(.scratch/ai-assist 工单 02,ADR 0025)。

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeClaude 是一个假的 Claude Messages 接口:answer 是模型回答的 JSON 文本,只认 key 这一个密钥。
func fakeClaude(t *testing.T, key string, answer func(system, user string) string) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		got := r.Header.Get("X-Api-Key") + r.Header.Get("Authorization")
		if !strings.Contains(got, key) {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
			return
		}
		var req struct {
			System []struct {
				Text string `json:"text"`
			} `json:"system"`
			Messages []struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var sys, user string
		if len(req.System) > 0 {
			sys = req.System[0].Text
		}
		if len(req.Messages) > 0 && len(req.Messages[0].Content) > 0 {
			user = req.Messages[0].Content[0].Text
		}
		text, _ := json.Marshal(answer(sys, user))
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"msg_t","type":"message","role":"assistant","model":"claude-opus-5-5",
			"content":[{"type":"text","text":`+string(text)+`}],"stop_reason":"end_turn",
			"usage":{"input_tokens":10,"output_tokens":5}}`)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestAISettings_SaveValidatesAndHidesTheKey(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	put := func(body map[string]any) apiResp {
		return app.do(http.MethodPut, "/api/v1/settings", admin, body)
	}
	// 开关打开却没有密钥:整体拒绝,否则每次判定都会悄悄落回规则
	if r := put(map[string]any{"ai.enabled": true}); r.Code == 0 || !strings.Contains(r.Msg, "密钥") {
		t.Fatalf("没有密钥不能打开: %+v", r)
	}
	if r := put(map[string]any{"ai.enabled": true, "ai.provider": "openai", "ai.apiKey": "sk-x"}); r.Code == 0 || !strings.Contains(r.Msg, "地址") {
		t.Fatalf("OpenAI 兼容接口缺地址与模型名不能打开: %+v", r)
	}
	if r := put(map[string]any{"ai.provider": "gemini"}); r.Code == 0 {
		t.Fatal("不认识的提供方应被拒")
	}
	if r := put(map[string]any{"ai.baseUrl": "http://169.254.169.254/v1"}); r.Code == 0 {
		t.Fatal("指向云元数据的地址应被拒")
	}
	if r := put(map[string]any{"ai.timeoutSec": 1}); r.Code == 0 {
		t.Fatal("超时下限是 3 秒")
	}
	r := put(map[string]any{"ai.enabled": true, "ai.apiKey": "  sk-ant-secret\n", "ai.riskJudge": true, "ai.riskTiers": "prod, uat"})
	eq(t, r.Code, 0, "保存:"+r.Msg)

	// 存的是密文,GET 不回显,只告诉界面"已设置"
	raw, _ := app.repo.GetSetting("ai.apiKey")
	if strings.Contains(raw, "sk-ant-secret") {
		t.Fatalf("密钥应加密存储: %s", raw)
	}
	g := app.do(http.MethodGet, "/api/v1/settings", admin, nil)
	if strings.Contains(string(g.Data), "sk-ant-secret") || !strings.Contains(string(g.Data), `"ai.apiKey":true`) {
		t.Fatalf("GET 不应回显密钥,但应标明已设置: %s", g.Data)
	}
	// 留空保存 = 不改;审计里只有"已修改",没有值
	eq(t, put(map[string]any{"ai.apiKey": "", "ai.enabled": true}).Code, 0, "留空保存")
	if app.svc.AISettingsNow().APIKey != "sk-ant-secret" {
		t.Fatal("留空保存不应清掉已存的密钥")
	}
	var leaked int64
	app.repo.DB().Table("tbl_audit_log").Where("command LIKE ?", "%ai.apiKey%enc:%").Count(&leaked)
	if leaked != 0 {
		t.Fatal("审计里不应出现密钥的值(哪怕是密文)")
	}
	c := app.svc.AISettingsNow()
	if !c.Enabled || c.APIKey != "sk-ant-secret" || c.Model != "claude-opus-5-5" || strings.Join(c.RiskTiers, "|") != "prod|uat" {
		t.Fatalf("读出来的设置不对: %+v", c)
	}
}

func TestAISettings_TestConnection(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	srv, calls := fakeClaude(t, "sk-good", func(_, _ string) string { return `{"ok":true}` })
	eq(t, app.do(http.MethodPut, "/api/v1/settings", admin, map[string]any{"ai.apiKey": "sk-good"}).Code, 0, "存密钥")

	// 地址只在请求里给(还没保存),密钥用已保存的
	r := app.do(http.MethodPost, "/api/v1/settings/ai/test", admin, map[string]any{"baseUrl": srv.URL})
	eq(t, r.Code, 0, "测试连接:"+r.Msg)
	var out struct {
		OK          bool   `json:"ok"`
		Model       string `json:"model"`
		InputTokens int64  `json:"inputTokens"`
	}
	_ = json.Unmarshal(r.Data, &out)
	if !out.OK || out.Model != "claude-opus-5-5" || out.InputTokens != 10 || calls.Load() != 1 {
		t.Fatalf("应调通并带回模型与用量: %+v calls=%d", out, calls.Load())
	}

	// 密钥不对:报错里带着对方的原话,管理员才知道错在哪
	r = app.do(http.MethodPost, "/api/v1/settings/ai/test", admin, map[string]any{"baseUrl": srv.URL, "apiKey": "sk-wrong"})
	if r.Code == 0 || !strings.Contains(r.Msg, "401") {
		t.Fatalf("密钥不对应报错并带上状态: %+v", r)
	}
	// 只有管理员能测(它会带着密钥往外发请求)
	dba := app.login("chenhao@aegisdb.io", "aegisdb123")
	if r := app.do(http.MethodPost, "/api/v1/settings/ai/test", dba, map[string]any{"baseUrl": srv.URL}); r.Code == 0 {
		t.Fatal("非管理员不能测试 AI 设置")
	}
}
