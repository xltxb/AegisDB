package bootstrap

// AI 辅助规范审查(.scratch/ai-assist 工单 04,ADR 0025)。

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
)

type aiReviewOut struct {
	Instance string `json:"instance"`
	Result   struct {
		Passed   bool `json:"passed"`
		Errors   int  `json:"errors"`
		Warnings int  `json:"warnings"`
		Infos    int  `json:"infos"`
		Findings []struct {
			Code     string `json:"code"`
			Name     string `json:"name"`
			Level    string `json:"level"`
			Category string `json:"category"`
			Stmt     int    `json:"stmt"`
			SQL      string `json:"sql"`
			Message  string `json:"message"`
		} `json:"findings"`
	} `json:"result"`
	AI *struct {
		Ran      bool   `json:"ran"`
		Model    string `json:"model"`
		Findings int    `json:"findings"`
		Error    string `json:"error"`
	} `json:"ai"`
}

func (o aiReviewOut) aiFindings() (n int) {
	for _, f := range o.Result.Findings {
		if strings.HasPrefix(f.Code, "ai.review.") {
			n++
		}
	}
	return
}

func setupAIReview(t *testing.T, reply string) (*testApp, string, *[]string, func() int64) {
	t.Helper()
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	var mu sync.Mutex
	var seen []string
	srv, calls := fakeClaude(t, "sk-r", func(_, user string) string {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, user)
		return reply
	})
	eq(t, app.do(http.MethodPut, "/api/v1/settings", admin, map[string]any{
		"ai.enabled": true, "ai.baseUrl": srv.URL, "ai.apiKey": "sk-r", "ai.reviewAssist": true, "ai.timeoutSec": 5,
	}).Code, 0, "打开 AI 辅助审查")
	return app, admin, &seen, calls.Load
}

const aiReviewReply = `{"findings":[
	{"stmt":1,"level":"warn","title":"可能全表扫描","message":"status 上没有索引,建议加索引或改用主键条件"},
	{"stmt":0,"level":"error","title":"缺少回滚脚本","message":"建议同时准备回滚语句"},
	{"stmt":99,"level":"info","title":"","message":"空标题的应丢弃"}
]}`

func TestAIReview_AddsWarnAndInfoButNeverDecidesPassed(t *testing.T) {
	app, admin, seen, calls := setupAIReview(t, aiReviewReply)
	sql := "UPDATE orders SET phone = '13800138000' WHERE status = 'new';"
	r := app.do(http.MethodPost, "/api/v1/sql-review/check", admin, map[string]any{"dialect": "mysql", "sql": sql, "ai": true})
	eq(t, r.Code, 0, "审查:"+r.Msg)
	var out aiReviewOut
	_ = json.Unmarshal(r.Data, &out)
	if out.AI == nil || !out.AI.Ran || out.AI.Findings != 2 || out.AI.Model != "claude-opus-5-5" {
		t.Fatalf("AI 应跑过并追加 2 条(空标题的丢弃): %+v", out.AI)
	}
	if out.aiFindings() != 2 {
		t.Fatalf("结果里应有 2 条 AI 意见: %+v", out.Result.Findings)
	}
	for _, f := range out.Result.Findings {
		if !strings.HasPrefix(f.Code, "ai.review.") {
			continue
		}
		if f.Level == "error" || f.Category != "ai" || !strings.HasPrefix(f.Name, "AI · ") {
			t.Fatalf("AI 意见只到 warn / info,分类 ai,名字带 AI 前缀: %+v", f)
		}
		if f.Code == "ai.review.1" && (f.Stmt != 1 || strings.Contains(f.SQL, "13800138000")) {
			t.Fatalf("针对第 1 条语句,摘录也是抹过的: %+v", f)
		}
	}
	// 规则没有 error 时,AI 的意见不会让它不通过
	if out.Result.Errors == 0 && !out.Result.Passed {
		t.Fatal("passed 只由规则决定")
	}
	if calls() != 1 || strings.Contains((*seen)[0], "13800138000") || !strings.Contains((*seen)[0], "phone = '?'") {
		t.Fatalf("应只问一次、发出抹过字面量的语句: %v", *seen)
	}
	// 不要求 AI 时不问
	app.do(http.MethodPost, "/api/v1/sql-review/check", admin, map[string]any{"dialect": "mysql", "sql": sql})
	if calls() != 1 {
		t.Fatal("没带 ai 的审查不该调用模型")
	}
	// 审查页据此显示开关
	var cat struct {
		AIReview bool `json:"aiReview"`
	}
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/sql-review/catalog", admin, nil).Data, &cat)
	if !cat.AIReview {
		t.Fatal("目录应告诉审查页 AI 审查开着")
	}
}

func TestAIReview_OffOrFailingLeavesRulesAlone(t *testing.T) {
	app, admin, _, calls := setupAIReview(t, `not json`)
	sql := "DELETE FROM orders;"
	base := app.do(http.MethodPost, "/api/v1/sql-review/check", admin, map[string]any{"dialect": "mysql", "sql": sql})
	var want aiReviewOut
	_ = json.Unmarshal(base.Data, &want)

	// 模型回答不合格式:规则结果原样,ai.error 说明原因
	r := app.do(http.MethodPost, "/api/v1/sql-review/check", admin, map[string]any{"dialect": "mysql", "sql": sql, "ai": true})
	eq(t, r.Code, 0, "AI 失败不应让审查失败:"+r.Msg)
	var out aiReviewOut
	_ = json.Unmarshal(r.Data, &out)
	if out.AI == nil || out.AI.Ran || out.AI.Error == "" || out.aiFindings() != 0 {
		t.Fatalf("应说明 AI 没跑成: %+v", out.AI)
	}
	if out.Result.Passed != want.Result.Passed || len(out.Result.Findings) != len(want.Result.Findings) {
		t.Fatalf("规则结果不应受影响: %+v vs %+v", out.Result, want.Result)
	}
	// 关掉 AI 辅助审查:请求了也不问,告诉调用方没开
	before := calls()
	eq(t, app.do(http.MethodPut, "/api/v1/settings", admin, map[string]any{"ai.reviewAssist": false}).Code, 0, "关 AI 审查")
	r = app.do(http.MethodPost, "/api/v1/sql-review/check", admin, map[string]any{"dialect": "mysql", "sql": sql, "ai": true})
	_ = json.Unmarshal(r.Data, &out)
	if calls() != before || out.AI == nil || !strings.Contains(out.AI.Error, "未开启") {
		t.Fatalf("没开时不调用模型,并说明: %+v", out.AI)
	}
}

func TestAIReview_OpenAPIGateGetsAIComments(t *testing.T) {
	app, admin, _, calls := setupAIReview(t, aiReviewReply)
	owner, _ := app.repo.GetRoleByCode("owner")
	sa := app.createServiceAccount(admin, "CI", []int64{owner.ID}, nil).Email
	token := app.issueClient(admin, "CI", sa, []string{"review:check"})
	r := app.do(http.MethodPost, "/api/v1/open/sql-review", token, map[string]any{"dialect": "mysql", "sql": "UPDATE t SET a = 1 WHERE b = 2;", "ai": true})
	eq(t, r.Code, 0, "开放接口审查:"+r.Msg)
	var out aiReviewOut
	_ = json.Unmarshal(r.Data, &out)
	if out.AI == nil || !out.AI.Ran || out.aiFindings() != 2 || calls() != 1 {
		t.Fatalf("开放接口也应带回 AI 意见: %+v", out.AI)
	}
	var n int64
	app.repo.DB().Table("tbl_audit_log").Where("command LIKE ?", "open.sqlreview%AI 意见 2 条%").Count(&n)
	if n != 1 {
		t.Fatal("审计里应记下 AI 意见条数")
	}
}
