package bootstrap

// AI 风险判定:只能加严(.scratch/ai-assist 工单 03,ADR 0025)。

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"aegisdb/internal/model"
	"aegisdb/internal/testpg"
	"aegisdb/pkg/resp"
)

type aiRiskEnv struct {
	app   *testApp
	admin string
	conn  int64
	db    string
	mu    sync.Mutex
	seen  []string // 模型收到的 user 文本
	reply string   // 模型的回答
	calls func() int64
}

// newAIRiskEnv:开发环境的一个 PostgreSQL 目标库(orders 表),管理员在开发环境可以直接写;
// AI 开着、风险判定只在 dev 分层生效,模型由假服务器扮演。
func newAIRiskEnv(t *testing.T, tiers string) *aiRiskEnv {
	t.Helper()
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	e := &aiRiskEnv{app: app, admin: admin, reply: `{"highRisk":false,"risk":"low","reason":"按主键更新单行"}`}
	srv, calls := fakeClaude(t, "sk-ai", func(_, user string) string {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.seen = append(e.seen, user)
		return e.reply
	})
	e.calls = calls.Load
	e.conn, e.db = app.newPGConn(admin, "ai-dev", "dev",
		`CREATE TABLE orders (id INTEGER PRIMARY KEY, phone TEXT, amount INTEGER, status TEXT)`,
		`INSERT INTO orders VALUES (1, '13800138000', 10, 'new')`)
	eq(t, app.do(http.MethodPut, "/api/v1/settings", admin, map[string]any{
		"ai.enabled": true, "ai.baseUrl": srv.URL, "ai.apiKey": "sk-ai", "ai.riskJudge": true, "ai.riskTiers": tiers, "ai.timeoutSec": 5,
	}).Code, 0, "打开 AI 风险判定")
	return e
}

func (e *aiRiskEnv) answer(s string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reply = s
}

func (e *aiRiskEnv) exec(sql string) apiResp {
	return e.app.do(http.MethodPost, "/api/v1/terminal/exec", e.admin, map[string]any{"connectionId": e.conn, "sql": sql, "reason": "AI 用例"})
}

func (e *aiRiskEnv) check(sql string) (requires bool, ruleCode string) {
	r := e.app.do(http.MethodPost, "/api/v1/risk/check", e.admin, map[string]any{"connectionId": e.conn, "sql": sql})
	var out struct {
		RequiresApproval bool           `json:"requiresApproval"`
		MatchedRuleRef   *model.RuleRef `json:"matchedRuleRef"`
	}
	_ = json.Unmarshal(r.Data, &out)
	if out.MatchedRuleRef != nil {
		ruleCode = out.MatchedRuleRef.Code
	}
	return out.RequiresApproval, ruleCode
}

func TestAIRisk_HighRiskWriteNeedsApproval(t *testing.T) {
	e := newAIRiskEnv(t, "dev")
	e.answer(`{"highRisk":true,"risk":"high","reason":"按非唯一的状态列批量更新,可能改动大量行"}`)
	stmt := "UPDATE orders SET phone = '13900139000' WHERE status = 'new'"

	// 预检就说要审批(终端据此先弹审批理由框),执行时同一个回答 —— 只问一次模型
	req, code := e.check(stmt)
	if !req || code != model.RuleAIRisk {
		t.Fatalf("预检应因 AI 判定要审批: requires=%v code=%s", req, code)
	}
	r := e.exec(stmt)
	eq(t, r.Code, resp.CodeIntercepted, "执行应被拦下转审批:"+r.Msg)
	var out struct {
		ApprovalNo string         `json:"approvalNo"`
		Risk       string         `json:"risk"`
		Rule       string         `json:"rule"`
		RuleRef    *model.RuleRef `json:"ruleRef"`
	}
	_ = json.Unmarshal(r.Data, &out)
	if out.ApprovalNo == "" || out.Risk != "high" || !strings.Contains(out.Rule, "可能改动大量行") || out.RuleRef == nil || out.RuleRef.Code != model.RuleAIRisk {
		t.Fatalf("审批单应写明是 AI 判定及其理由: %+v", out)
	}
	if n := e.calls(); n != 1 {
		t.Fatalf("预检与执行应共用一次模型调用,实际 %d 次", n)
	}
	// 没有执行
	db, err := sql.Open("pgx", testpg.Server(t).DSN(e.db))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var phone string
	_ = db.QueryRow("SELECT phone FROM orders WHERE id = 1").Scan(&phone)
	if phone != "13800138000" {
		t.Fatal("被拦下的语句不应执行")
	}
	// 发出去的内容里没有任何字面量值,但带着表结构
	e.mu.Lock()
	sent := strings.Join(e.seen, "\n")
	e.mu.Unlock()
	if strings.Contains(sent, "13900139000") || strings.Contains(sent, "'new'") {
		t.Fatalf("字面量不应发给模型: %s", sent)
	}
	if !strings.Contains(sent, "UPDATE orders SET phone = '?' WHERE status = '?'") {
		t.Fatalf("应发出抹过字面量的语句: %s", sent)
	}
}

func TestAIRisk_SafeOrUnavailableKeepsTheRuleVerdict(t *testing.T) {
	e := newAIRiskEnv(t, "dev")
	// 模型说安全:照常执行
	r := e.exec("UPDATE orders SET amount = 20 WHERE id = 1")
	eq(t, r.Code, 0, "AI 认为安全应照常执行:"+r.Msg)

	// 模型回答不合格式 / 拒答 / 出错:都按规则结论,照常执行
	for _, bad := range []string{`{"highRisk":true,"risk":"catastrophic","reason":"x"}`, `not json`} {
		e.answer(bad)
		r = e.exec("UPDATE orders SET amount = amount + 1 WHERE id = 1 AND status <> '" + bad[:3] + "'")
		eq(t, r.Code, 0, "AI 回答不合格式时按规则放行:"+r.Msg)
	}
	// 模型服务不可达
	eq(t, e.app.do(http.MethodPut, "/api/v1/settings", e.admin, map[string]any{"ai.baseUrl": "http://127.0.0.1:1"}).Code, 0, "改成不可达的地址")
	start := time.Now()
	r = e.exec("UPDATE orders SET amount = 30 WHERE id = 1")
	eq(t, r.Code, 0, "AI 不可用时按规则放行:"+r.Msg)
	if time.Since(start) > 20*time.Second {
		t.Fatal("AI 不可用不应拖住执行")
	}
}

func TestAIRisk_OnlyAsksWhenItCouldMatter(t *testing.T) {
	e := newAIRiskEnv(t, "dev")
	e.answer(`{"highRisk":true,"risk":"high","reason":"测试"}`)

	// 只读语句:不问
	r := e.exec("SELECT * FROM orders WHERE phone = '13800138000'")
	eq(t, r.Code, 0, "SELECT:"+r.Msg)
	if e.calls() != 0 {
		t.Fatal("只读语句不该调用模型")
	}
	// 规则已经判审批的(生产环境的 DROP TABLE,高危命令字典):不问 —— AI 不能让它更松,也不需要它更严
	eq(t, e.app.do(http.MethodPut, "/api/v1/settings", e.admin, map[string]any{"ai.riskTiers": "dev,prod"}).Code, 0, "prod 也判")
	prod := e.app.connIDByEnv(e.admin, "prod")
	r = e.app.do(http.MethodPost, "/api/v1/risk/check", e.admin, map[string]any{"connectionId": prod, "sql": "DROP TABLE orders"})
	var pre struct {
		RequiresApproval bool           `json:"requiresApproval"`
		MatchedRuleRef   *model.RuleRef `json:"matchedRuleRef"`
	}
	_ = json.Unmarshal(r.Data, &pre)
	if !pre.RequiresApproval || pre.MatchedRuleRef == nil || pre.MatchedRuleRef.Code == model.RuleAIRisk {
		t.Fatalf("生产 DROP 应由规则判审批,不经 AI: %+v", pre)
	}
	if e.calls() != 0 {
		t.Fatalf("规则已判审批 / 拒绝的不该调用模型,实际 %d 次", e.calls())
	}
	// 分层不在列表里:不问
	eq(t, e.app.do(http.MethodPut, "/api/v1/settings", e.admin, map[string]any{"ai.riskTiers": "prod"}).Code, 0, "只在 prod 判")
	eq(t, e.exec("UPDATE orders SET amount = 40 WHERE id = 1").Code, 0, "dev 不判")
	// 风险判定关着 / AI 关着:不问
	eq(t, e.app.do(http.MethodPut, "/api/v1/settings", e.admin, map[string]any{"ai.riskTiers": "dev", "ai.riskJudge": false}).Code, 0, "关风险判定")
	eq(t, e.exec("UPDATE orders SET amount = 41 WHERE id = 1").Code, 0, "风险判定关着")
	eq(t, e.app.do(http.MethodPut, "/api/v1/settings", e.admin, map[string]any{"ai.riskJudge": true, "ai.enabled": false}).Code, 0, "关 AI")
	eq(t, e.exec("UPDATE orders SET amount = 42 WHERE id = 1").Code, 0, "AI 关着")
	if e.calls() != 0 {
		t.Fatalf("上面这些情况都不该调用模型,实际 %d 次", e.calls())
	}
}

func TestAIRisk_SendsCachedTableStructure(t *testing.T) {
	e := newAIRiskEnv(t, "dev")
	// 元数据缓存里有 orders 的结构(生产上由元数据同步写入)
	cols := []model.MetaColumn{
		{ConnectionID: e.conn, DBName: e.db, SchemaName: "public", TableName_: "orders", Ordinal: 1, Name: "id", DataType: "integer", IsPK: true},
		{ConnectionID: e.conn, DBName: e.db, SchemaName: "public", TableName_: "orders", Ordinal: 2, Name: "phone", DataType: "text", Nullable: true, Comment: "手机号,如 13800138000"},
	}
	tables := []model.MetaTable{{ConnectionID: e.conn, DBName: e.db, SchemaName: "public", Name: "orders", Kind: "table", SyncedAt: time.Now()}}
	if err := e.app.repo.ReplaceMetadata(e.conn, tables, cols); err != nil {
		t.Fatal(err)
	}
	eq(t, e.exec("DELETE FROM orders WHERE amount > 100").Code, 0, "执行")
	e.mu.Lock()
	sent := strings.Join(e.seen, "\n")
	e.mu.Unlock()
	if !strings.Contains(sent, "phone text") || !strings.Contains(sent, "id integer 主键") {
		t.Fatalf("应带上缓存里的表结构: %s", sent)
	}
	if strings.Contains(sent, "13800138000") {
		t.Fatalf("列注释里的数据也要抹掉: %s", sent)
	}
}

// 只在提交时问 AI:审批通过后执行时只按规则复判,不会被模型的另一个回答挡下(ADR 0025)。
func TestAIRisk_ApprovedTicketRunsWithoutAskingAgain(t *testing.T) {
	e := newAIRiskEnv(t, "dev")
	e.answer(`{"highRisk":true,"risk":"mid","reason":"批量更新"}`)
	r := e.exec("UPDATE orders SET status = 'done' WHERE amount > 5")
	eq(t, r.Code, resp.CodeIntercepted, "AI 判高风险转审批")
	var out struct {
		ApprovalNo string `json:"approvalNo"`
		Risk       string `json:"risk"`
	}
	_ = json.Unmarshal(r.Data, &out)
	eq(t, out.Risk, "mid", "风险等级取 AI 给的")
	ap := e.app.approvalByNoFull(e.admin, out.ApprovalNo)
	approver := e.app.login("zhangwei@aegisdb.io", "aegisdb123")
	eq(t, e.app.do(http.MethodPost, "/api/v1/approvals/"+itoa(ap.ID)+"/approve", approver, nil).Code, 0, "审批通过")

	// 执行前模型换了口径(而且根本连不上):不影响已经批了的单子
	e.answer(`{"highRisk":true,"risk":"high","reason":"另一个回答"}`)
	before := e.calls()
	eq(t, e.app.do(http.MethodPost, "/api/v1/approvals/"+itoa(ap.ID)+"/execute", e.admin, nil).Code, 0, "执行")
	done := e.app.waitApprovalExec(ap.ApNo)
	if done.ExecStatus != model.ExecStatusSuccess {
		t.Fatalf("审批通过的单子应照常执行: %+v", done)
	}
	if e.calls() != before {
		t.Fatal("执行复核不该再问模型")
	}
}
