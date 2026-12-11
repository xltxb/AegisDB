package service

// 网关自己的定期巡检与智能诊断(.scratch/db-inspect)。
//
// 巡检:采集快照(gateway.RealInspect)→ 抹字面量 → 规则出问题与分数 → (开着就)请 AI 写诊断 →
// 生成 HTML → 与外部系统推来的报告存进同一张表(APIClientID = 0 表示网关自巡)。一实例一天一份,
// 同一天再巡就覆盖。
//
// 定时:与连通性巡检同一套规矩 —— 默认关着(打开它意味着网关每天登录你的每一台生产库),启动时
// 不补跑(重启不该有副作用),跳过维护态、无凭据、上次认证失败的实例(skipAutoCheck)。
//
// 诊断:按需对一台实例现采一份快照,连同使用者描述的现象交给 AI 分析根因。结果只返回、记审计,不入报告表。
// AI 的建议 SQL 只展示,网关不执行。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"aegisdb/internal/ai"
	"aegisdb/internal/apimsg"
	"aegisdb/internal/engines"
	"aegisdb/internal/gateway"
	"aegisdb/internal/model"
)

// 设置键。没有种子数据:读不到就用默认值。
const (
	SettingInspectEnabled     = "inspect.enabled"
	SettingInspectDailyAt     = "inspect.dailyAt"
	SettingInspectConcurrency = "inspect.concurrency"
	SettingAIInspectAssist    = "ai.inspectAssist"

	DefaultInspectDailyAt = "03:00"
)

// inspectState 挂在 Services 上:定时巡检今天跑过没有。
type inspectState struct {
	mu      sync.Mutex
	lastDay string
	running bool
}

// InspectEnabled 定期巡检开着没有。
func (s *Services) InspectEnabled() bool { return s.settingBool(SettingInspectEnabled, false) }

// inspectDailyAt 每天几点巡检(服务器时区),返回当天的小时、分钟。设置坏了就用默认值。
func (s *Services) inspectDailyAt() (int, int) {
	if h, m, ok := ParseHHMM(s.settingString(SettingInspectDailyAt, DefaultInspectDailyAt)); ok {
		return h, m
	}
	h, m, _ := ParseHHMM(DefaultInspectDailyAt)
	return h, m
}

// ParseHHMM 解析 "HH:MM"(00:00 – 23:59)。
func ParseHHMM(v string) (int, int, bool) {
	t, err := time.Parse("15:04", strings.TrimSpace(v))
	if err != nil {
		return 0, 0, false
	}
	return t.Hour(), t.Minute(), true
}

func (s *Services) inspectConcurrency() int {
	return min(max(s.settingInt(SettingInspectConcurrency, 2), 1), 8)
}

func (s *Services) aiInspectOn() bool {
	c := s.AISettingsNow()
	return c.Enabled && s.settingBool(SettingAIInspectAssist, false)
}

// InspectSchedule 是巡检页顶部显示的定时巡检状态。
type InspectSchedule struct {
	Enabled bool   `json:"enabled"`
	DailyAt string `json:"dailyAt"`
	AI      bool   `json:"ai"` // 巡检与诊断时会请 AI 分析
}

// InspectScheduleInfo 读当前的定时巡检设置。
func (s *Services) InspectScheduleInfo() InspectSchedule {
	h, m := s.inspectDailyAt()
	return InspectSchedule{Enabled: s.InspectEnabled(), DailyAt: fmt.Sprintf("%02d:%02d", h, m), AI: s.aiInspectOn()}
}

// RunInspectSchedule 每分钟看一眼是否到点。main.go 起一个 goroutine 挂着它。
func (s *Services) RunInspectSchedule(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	s.InspectTick(time.Now()) // 只为记下"启动时已过点",不会跑
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			s.InspectTick(now)
		}
	}
}

// InspectTick 到点且今天还没跑就跑一轮,返回这次是否跑了。
//
// 进程第一次看到的"今天"如果已经过了点,记为已跑:启动时不补跑。
func (s *Services) InspectTick(now time.Time) bool {
	st := &s.inspect
	h, m := s.inspectDailyAt()
	at := time.Date(now.Year(), now.Month(), now.Day(), h, m, 0, 0, now.Location())
	today := now.Format("2006-01-02")
	st.mu.Lock()
	first := st.lastDay == ""
	due := !now.Before(at) && st.lastDay != today
	if first && !now.Before(at) {
		st.lastDay = today
		due = false
	} else if first {
		st.lastDay = now.AddDate(0, 0, -1).Format("2006-01-02")
	}
	if !due || !s.InspectEnabled() || st.running {
		st.mu.Unlock()
		return false
	}
	st.lastDay, st.running = today, true
	st.mu.Unlock()
	defer func() { st.mu.Lock(); st.running = false; st.mu.Unlock() }()
	s.SweepInspections(context.Background())
	return true
}

// SweepInspections 巡检一轮:每台支持巡检、不在跳过之列的实例各出一份今天的报告。
func (s *Services) SweepInspections(ctx context.Context) {
	if s.InspectionSavePath() == "" {
		slog.Warn("inspect: 巡检报告保存路径未配置,本轮跳过")
		return
	}
	started := time.Now()
	tally, err := s.forEachRealConn(s.inspectConcurrency(), func(c *model.Connection) bool {
		if !gateway.SupportsInspect(c) {
			return true
		}
		if _, err := s.runInspection(ctx, c, nil); err != nil {
			slog.Warn("inspect: instance failed", "conn", c.Name, "err", err)
			return false
		}
		return true
	})
	if err != nil {
		slog.Warn("inspect: list connections failed", "err", err)
		return
	}
	slog.Info("inspect finished", "ok", tally.ok, "bad", tally.bad, "skipped", tally.skipped, "took", time.Since(started).String())
}

// ErrInspectFailed 包着采集失败的原因。
var ErrInspectFailed = errors.New("巡检失败")

// InspectNow 立即巡检一台实例(巡检页的按钮),出今天的报告并记审计。
func (s *Services) InspectNow(ctx context.Context, u *model.User, connID int64) (*InspectionReportView, error) {
	conn, err := s.Repo.GetConnection(connID)
	if err != nil {
		return nil, ErrNotFound
	}
	if err := gateway.RequireFeature(conn, engines.FeatInspect); err != nil {
		return nil, err
	}
	if s.InspectionSavePath() == "" {
		return nil, ErrInspectionPathUnset
	}
	rep, err := s.runInspection(ctx, conn, u)
	if err != nil {
		return nil, err
	}
	v := inspectionView(rep, true)
	return &v, nil
}

// runInspection 巡检一台实例并存报告。actor 为空表示定时巡检(不记审计,与连通性巡检一样只记日志)。
//
// 连不上也出一份报告(严重:无法连接):巡检的总览要能看出哪台出了事,而不是那台今天没有报告。
func (s *Services) runInspection(ctx context.Context, conn *model.Connection, actor *model.User) (*model.InspectionReport, error) {
	now := time.Now()
	snap, err := gateway.RealInspect(ctx, conn)
	var findings []model.InspectionFinding
	var aiv *InspectAIView
	if err != nil {
		if gateway.IsFeatureErr(err) || !gateway.RealExecSupported(conn) {
			return nil, err
		}
		findings = []model.InspectionFinding{{Severity: "critical", Category: "connections", Title: "巡检无法连接实例",
			Detail: clipRunes(err.Error(), 500)}}
	} else {
		sanitizeSnapshot(conn.Engine, snap)
		findings = inspectFindings(snap)
		if s.aiInspectOn() {
			aiv = s.aiInspect(ctx, conn, snap, findings, "")
			findings = append(findings, aiv.asFindings()...)
		}
	}
	score, level, crit, warn, info := inspectScore(findings)
	if aiv != nil {
		// 分数只看规则(见 inspect_rules.go 顶部):AI 的问题计入条数与级别,不扣分
		score, _, _, _, _ = inspectScore(ruleOnly(findings))
	}
	date := now.Format("2006-01-02")
	html, herr := renderInspectHTML(inspectPage{Conn: conn, Date: date, At: now, Score: score, Level: level,
		Findings: findings, Snap: snap, AI: aiv, Err: errText(err)})
	if herr != nil {
		return nil, herr
	}
	rel := filepath.Join(inspectionInstanceDir(conn.ID, conn.Name), date[:4], date+".html.gz")
	base := s.InspectionSavePath()
	if base == "" {
		return nil, ErrInspectionPathUnset
	}
	if err := writeGzipAtomic(filepath.Join(base, rel), html); err != nil {
		return nil, apimsg.Errorf("保存巡检报告失败: %w", err)
	}
	fj, _ := json.Marshal(findings)
	sum := sha256.Sum256(html)
	topSQL := ""
	if err == nil && snap != nil {
		topSQL = inspectTopSQLJSON(snap.TopSQL) // 已在 sanitizeSnapshot 里抹过字面量(#456)
	}
	rep := &model.InspectionReport{
		ConnectionID: conn.ID, InstanceName: conn.Name, ReportDate: date, InspectedAt: &now,
		Score: &score, Level: level, CriticalCount: crit, WarningCount: warn, InfoCount: info,
		Findings: string(fj), FilePath: filepath.ToSlash(rel), SizeBytes: int64(len(html)), SHA256: hex.EncodeToString(sum[:]),
		TopSQL: topSQL,
	}
	if _, err := s.Repo.UpsertInspectionReport(rep); err != nil {
		return nil, err
	}
	if actor != nil {
		s.recordAudit(actor, conn, fmt.Sprintf("inspection.run 立即巡检 #%d:%s %s · 结论 %s · 健康分 %d · 严重 %d / 警告 %d / 提示 %d",
			rep.ID, conn.Name, date, level, score, crit, warn, info), model.RiskLow, model.ResultExecuted, "", "")
	}
	return rep, nil
}

func ruleOnly(fs []model.InspectionFinding) []model.InspectionFinding {
	var out []model.InspectionFinding
	for _, f := range fs {
		if f.Category != "ai" {
			out = append(out, f)
		}
	}
	return out
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// ---- 智能诊断 ----

// DiagnoseResult 是一次智能诊断的结果。
type DiagnoseResult struct {
	ConnectionID int64                     `json:"connectionId"`
	Instance     string                    `json:"instance"`
	Engine       string                    `json:"engine"`
	Score        int                       `json:"score"`
	Level        string                    `json:"level"`
	Findings     []model.InspectionFinding `json:"findings"`
	Snapshot     *gateway.InspectSnapshot  `json:"snapshot"`
	AI           *InspectAIView            `json:"ai"`
}

// Diagnose 现采一份快照,按规则给出问题,再请 AI 结合使用者描述的现象分析根因。
// AI 没开或失败时照样返回规则结论(AI.Error 说明原因)。
func (s *Services) Diagnose(ctx context.Context, u *model.User, connID int64, question string) (*DiagnoseResult, error) {
	conn, err := s.Repo.GetConnection(connID)
	if err != nil {
		return nil, ErrNotFound
	}
	if err := gateway.RequireFeature(conn, engines.FeatInspect); err != nil {
		return nil, err
	}
	question = clipRunes(strings.TrimSpace(question), 1000)
	snap, err := gateway.RealInspect(ctx, conn)
	if err != nil {
		if gateway.IsFeatureErr(err) {
			return nil, err
		}
		return nil, fmt.Errorf("%w:%w", ErrInspectFailed, err)
	}
	sanitizeSnapshot(conn.Engine, snap)
	findings := inspectFindings(snap)
	score, level, _, _, _ := inspectScore(findings)
	res := &DiagnoseResult{ConnectionID: conn.ID, Instance: conn.Name, Engine: conn.Engine,
		Score: score, Level: level, Findings: findings, Snapshot: snap}
	if s.aiInspectOn() {
		res.AI = s.aiInspect(ctx, conn, snap, findings, question)
	} else {
		res.AI = inspectAIFailed(apimsg.T("AI 巡检诊断未开启(管理后台 · 系统设置 · AI 辅助)"))
	}
	aiNote := "AI 未参与"
	if res.AI.Ran {
		aiNote = "AI " + res.AI.Model
	}
	s.recordAudit(u, conn, fmt.Sprintf("inspection.diagnose 智能诊断:%s · 结论 %s · 健康分 %d · %s · 问题描述 %s",
		conn.Name, level, score, aiNote, orDash(clipRunes(question, 200))), model.RiskLow, model.ResultExecuted, "", "")
	return res, nil
}

// ---- AI ----

// InspectAIView 是 AI 对一份快照的分析。
type InspectAIView struct {
	Ran   bool   `json:"ran"`
	Model string `json:"model,omitempty"`
	// Category 根因分类(AIRootCauses 之一)、Confidence 置信度 0–1、KeyObjects 根因涉及的关键对象。
	// 置信度只决定展示(低于 0.7 降级为"纯参考"),不参与任何判定(.scratch/ai-incident)。
	Category   string   `json:"category,omitempty"`
	Confidence *float64 `json:"confidence,omitempty"`
	KeyObjects []string `json:"keyObjects,omitempty"`
	// 这次调用的用量与耗时:诊断单时间轴上"AI 推理"那一步显示。
	InputTokens  int64 `json:"inputTokens,omitempty"`
	OutputTokens int64 `json:"outputTokens,omitempty"`
	TookMs       int64 `json:"tookMs,omitempty"`

	Summary         string                    `json:"summary,omitempty"`
	RootCause       string                    `json:"rootCause,omitempty"`
	Findings        []model.InspectionFinding `json:"findings,omitempty"`
	Recommendations []InspectAdvice           `json:"recommendations,omitempty"`
	Error           string                    `json:"error,omitempty"`
	ErrorRef        *model.RuleRef            `json:"errorRef,omitempty"` // Error 的机器可读身份,界面按读者语言显示
}

func inspectAIFailed(m apimsg.M) *InspectAIView { return &InspectAIView{Error: m.S, ErrorRef: m.Ref} }

// InspectAdvice 是一条处理建议。SQL 只供参考,网关不执行。
type InspectAdvice struct {
	Priority string `json:"priority"` // high | medium | low
	Title    string `json:"title"`
	Detail   string `json:"detail"`
	SQL      string `json:"sql,omitempty"`
	// Action 是这条建议的类别(AdviceActions 之一),Target 是它针对的会话号(只对 kill_session 有意义)。
	// 二期据此判风险级别(incident_plan.go);可执行的语句由网关自己拼,不用 SQL 字段。
	Action string `json:"action,omitempty"`
	Target string `json:"target,omitempty"`
}

// AdviceActions 是处置建议的类别。
var AdviceActions = []string{"kill_session", "ddl", "config", "restart", "failover", "other", "none"}

// asFindings 把 AI 的问题并进报告:分类 ai,级别最高到 warning(AI 不能判"严重")。
func (v *InspectAIView) asFindings() []model.InspectionFinding {
	if v == nil {
		return nil
	}
	out := make([]model.InspectionFinding, 0, len(v.Findings))
	for _, f := range v.Findings {
		out = append(out, model.InspectionFinding{Severity: f.Severity, Category: "ai", Title: "AI · " + f.Title, Object: f.Object, Detail: f.Detail})
	}
	return out
}

const (
	aiInspectMaxRunes    = 40000
	aiInspectMaxFindings = 8
	aiInspectMaxAdvice   = 8
)

var aiInspectSchema = map[string]any{
	"type":                 "object",
	"additionalProperties": false,
	"required":             []string{"summary", "category", "confidence", "keyObjects", "rootCause", "findings", "recommendations"},
	"properties": map[string]any{
		"category": map[string]any{"type": "string", "enum": AIRootCauses,
			"description": "最主要的根因分类;实例健康时填 NO_ISSUE,证据不足以归类时填 UNKNOWN"},
		"confidence": map[string]any{"type": "number", "description": "对根因判断的把握,0 到 1;证据不足、只能推测时给低值"},
		"keyObjects": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
			"description": "根因涉及的关键对象(表名、会话号、索引名),按快照里的原样写出,最多 8 个"},
		"summary":   map[string]any{"type": "string", "description": "不超过 200 字的中文总体结论"},
		"rootCause": map[string]any{"type": "string", "description": "针对使用者描述的现象或最主要问题的根因分析,中文,不超过 400 字;没有明显问题时填空串"},
		"findings": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"severity", "title", "object", "detail"},
				"properties": map[string]any{
					"severity": map[string]any{"type": "string", "enum": []string{"warning", "info"}},
					"title":    map[string]any{"type": "string", "description": "不超过 20 字的中文标题"},
					"object":   map[string]any{"type": "string", "description": "涉及的对象(表、会话、库),没有填空串"},
					"detail":   map[string]any{"type": "string", "description": "不超过 150 字的中文说明"},
				},
			},
		},
		"recommendations": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"priority", "title", "detail", "sql", "action", "target"},
				"properties": map[string]any{
					"action": map[string]any{"type": "string", "enum": AdviceActions,
						"description": "kill_session 终止会话;ddl 建索引 / 改表结构;config 改参数;restart 重启;failover 主从切换;other 其他需要人工的操作;none 只是观察"},
					"target":   map[string]any{"type": "string", "description": "action 为 kill_session 时,要终止的会话号(快照 lockNodes 里的 id);其余填空串"},
					"priority": map[string]any{"type": "string", "enum": []string{"high", "medium", "low"}},
					"title":    map[string]any{"type": "string", "description": "不超过 20 字的中文标题"},
					"detail":   map[string]any{"type": "string", "description": "不超过 200 字的中文操作说明,包括风险与执行时机"},
					"sql":      map[string]any{"type": "string", "description": "可参考的语句(诊断或处理用),没有填空串"},
				},
			},
		},
	},
}

// AIRootCauses 是诊断的根因分类。
var AIRootCauses = []string{"LOCK_CONTENTION", "LONG_TRANSACTION", "SLOW_QUERY", "CONNECTION_EXHAUSTION",
	"REPLICATION_LAG", "CACHE_PRESSURE", "STORAGE_BLOAT", "CONFIGURATION", "NO_ISSUE", "UNKNOWN"}

const aiInspectSystem = `你是资深 DBA,在为一台数据库实例做健康巡检与故障诊断。

你会拿到网关从系统视图采集的运行快照(JSON)和确定性规则已经给出的问题。快照里 SQL 的字面量已替换为 ?(出于隐私),
这是正常的,不要就此提意见。会话 ID、对象名都是真实的,可以直接引用。

请:
1. 用一段话给出总体结论(summary)。
2. 如果使用者描述了现象,围绕现象分析最可能的根因;否则分析当前最主要的问题(rootCause)。要结合多项指标推理,
   例如长事务导致锁等待与表膨胀、无索引语句导致缓存命中率下降。证据不足时明说,不要编造快照里没有的数据。
3. 补充规则没有指出的问题(findings),不要重复规则已报的问题(快照里的 health 是采集器按引擎给出的健康结论,规则已列入)。最多 8 条;没有就返回空数组,不要凑数。
4. 给出根因分类(category)、置信度(confidence,0–1,证据不足时如实给低值)与关键对象(keyObjects)。
   快照里的 lockEdges 是"等待者 → 阻塞者"的锁等待边,lockNodes 是这些会话的详情:沿边找到不再等待任何人的
   根阻塞源,结合它的事务时长、状态(如 idle in transaction)判断。快照的 killScope 为 runaway 时(MongoDB、Redis
   没有锁图),lockNodes 是运行过久的业务操作 / 阻塞很久或占用大量输出缓冲的连接,kill_session 的目标只能从中选。
5. 每条建议标出类别(action)与目标会话(target,只对 kill_session):网关据此决定风险级别与能否一键止血,
   终止会话的语句由网关自己生成,你给的 SQL 只作参考展示。
6. 给出按优先级排序的处理建议(recommendations),最多 8 条。可以附上诊断或处理用的 SQL;会终止会话、改结构、
   改参数的操作要写明风险与建议的执行时机。

全部用中文。`

// aiInspect 请 AI 分析快照。失败不影响规则结论:Error 说明原因。
func (s *Services) aiInspect(ctx context.Context, conn *model.Connection, snap *gateway.InspectSnapshot, rules []model.InspectionFinding, question string, cases ...string) *InspectAIView {
	c := s.AISettingsNow()
	// 诊断要读一大份快照、写一段推理,比判定慢得多:单次时限取设置的 4 倍,60 – 180 秒。
	c.Timeout = min(max(4*c.Timeout, 60*time.Second), 180*time.Second)
	p, err := ai.New(c.config())
	if err != nil {
		return inspectAIFailed(apimsg.FromErr(aiUserError(err)))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "实例引擎:%s\n版本:%s\n", conn.Engine, snap.Version)
	if conn.Env != "" {
		fmt.Fprintf(&b, "环境:%s\n", conn.Env)
	}
	if question != "" {
		// 使用者描述里常贴着报错原文或语句,同样抹掉字面量
		fmt.Fprintf(&b, "\n使用者描述的现象:\n%s\n", ai.Sanitize(conn.Engine, question))
	}
	// 三期知识库:历史相似案例(人工确认过的根因与结论,已抹字面量)
	if len(cases) > 0 && strings.TrimSpace(cases[0]) != "" {
		b.WriteString("\n历史相似案例(DBA 人工确认的根因与结论,仅供参考,以本次快照为准):\n")
		b.WriteString(cases[0])
	}
	b.WriteString("\n规则已报:\n")
	if len(rules) == 0 {
		b.WriteString("(无)\n")
	}
	for _, f := range rules {
		fmt.Fprintf(&b, "- [%s] %s %s:%s\n", f.Severity, f.Title, f.Object, clipRunes(f.Detail, 300))
	}
	js, _ := json.Marshal(forModel(snap))
	b.WriteString("\n运行快照:\n")
	b.Write(js)
	cctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	started := time.Now()
	out, err := p.Complete(cctx, ai.Request{System: aiInspectSystem, User: clipRunes(b.String(), aiInspectMaxRunes),
		Schema: aiInspectSchema, MaxTokens: 16000, Effort: "high"})
	if err != nil {
		slog.Warn("inspect: AI analysis failed", "conn", conn.Name, "err", err)
		return inspectAIFailed(apimsg.FromErr(aiUserError(err)))
	}
	var ans struct {
		Summary         string                    `json:"summary"`
		Category        string                    `json:"category"`
		Confidence      *float64                  `json:"confidence"`
		KeyObjects      []string                  `json:"keyObjects"`
		RootCause       string                    `json:"rootCause"`
		Findings        []model.InspectionFinding `json:"findings"`
		Recommendations []InspectAdvice           `json:"recommendations"`
	}
	if err := json.Unmarshal(out.JSON, &ans); err != nil {
		return inspectAIFailed(apimsg.FromErr(aiUserError(ai.ErrBadOutput)))
	}
	v := &InspectAIView{Ran: true, Model: out.Model, Summary: clipRunes(strings.TrimSpace(ans.Summary), 600),
		RootCause: clipRunes(strings.TrimSpace(ans.RootCause), 1200)}
	if v.Model == "" {
		v.Model = p.Model()
	}
	v.InputTokens, v.OutputTokens, v.TookMs = out.InputTokens, out.OutputTokens, time.Since(started).Milliseconds()
	v.Category = "UNKNOWN"
	if slices.Contains(AIRootCauses, ans.Category) {
		v.Category = ans.Category
	}
	if ans.Confidence != nil {
		c := min(max(*ans.Confidence, 0), 1) // 兼容接口不保证遵守 schema
		v.Confidence = &c
	}
	for _, o := range ans.KeyObjects {
		if o = clipRunes(strings.TrimSpace(o), 100); o != "" && len(v.KeyObjects) < 8 {
			v.KeyObjects = append(v.KeyObjects, o)
		}
	}
	for _, f := range ans.Findings {
		if len(v.Findings) >= aiInspectMaxFindings {
			break
		}
		f.Title, f.Detail = clipRunes(strings.TrimSpace(f.Title), 40), clipRunes(strings.TrimSpace(f.Detail), 400)
		if f.Title == "" {
			continue
		}
		if f.Severity != "info" {
			f.Severity = "warning" // 兼容接口不保证遵守 schema:"critical" 之类一律压到 warning
		}
		f.Category, f.Object = "", clipRunes(strings.TrimSpace(f.Object), 100)
		v.Findings = append(v.Findings, f)
	}
	for _, r := range ans.Recommendations {
		if len(v.Recommendations) >= aiInspectMaxAdvice {
			break
		}
		r.Title, r.Detail, r.SQL = clipRunes(strings.TrimSpace(r.Title), 40), clipRunes(strings.TrimSpace(r.Detail), 600), clipRunes(strings.TrimSpace(r.SQL), 2000)
		if r.Title == "" {
			continue
		}
		switch r.Priority {
		case "high", "medium", "low":
		default:
			r.Priority = "medium"
		}
		if !slices.Contains(AdviceActions, r.Action) {
			r.Action = "other" // 认不出的类别按"需要人工"算,只会更严
		}
		r.Target = clipRunes(strings.TrimSpace(r.Target), 32)
		v.Recommendations = append(v.Recommendations, r)
	}
	return v
}

// ---- HTML 报告 ----

type inspectPage struct {
	Conn     *model.Connection
	Date     string
	At       time.Time
	Score    int
	Level    string
	Findings []model.InspectionFinding
	Snap     *gateway.InspectSnapshot
	AI       *InspectAIView
	Err      string
}

var inspectTmpl = template.Must(template.New("r").Funcs(template.FuncMap{
	"sec":   humanSec,
	"bytes": func(b int64) string { return humanBytes(int(b)) },
	"deref": func(p *int64) int64 {
		if p == nil {
			return 0
		}
		return *p
	},
	"pct": func(p *float64) string {
		if p == nil {
			return "—"
		}
		return fmt.Sprintf("%.2f%%", *p)
	},
	"sev": func(s string) string {
		return map[string]string{"critical": "严重", "warning": "警告", "info": "提示"}[s]
	},
	"lvl": func(s string) string {
		return map[string]string{model.InspectionOK: "正常", model.InspectionWarning: "警告", model.InspectionCritical: "严重"}[s]
	},
	"prio": func(s string) string { return map[string]string{"high": "高", "medium": "中", "low": "低"}[s] },
	"kind": func(s string) string {
		return map[string]string{"query": "长查询", "trx": "长事务", "idle-trx": "事务中空闲", "lock-wait": "等锁"}[s]
	},
}).Parse(inspectHTML))

func renderInspectHTML(p inspectPage) ([]byte, error) {
	var buf bytes.Buffer
	if err := inspectTmpl.Execute(&buf, p); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

const inspectHTML = `<!DOCTYPE html>
<html lang="zh-CN"><head><meta charset="utf-8"><title>{{.Conn.Name}} 巡检报告 {{.Date}}</title>
<style>
body{font:14px/1.6 -apple-system,"PingFang SC","Microsoft YaHei",sans-serif;color:#1f2329;margin:24px auto;max-width:1100px;padding:0 16px}
h1{font-size:20px;margin:0 0 4px}h2{font-size:16px;margin:28px 0 8px;border-left:3px solid #3370ff;padding-left:8px}
.meta{color:#646a73}.score{font-size:32px;font-weight:600}.ok{color:#2ea121}.warning{color:#de7802}.critical{color:#f54a45}
table{border-collapse:collapse;width:100%;margin:6px 0}th,td{border:1px solid #dee0e3;padding:6px 8px;text-align:left;vertical-align:top}
th{background:#f5f6f7;font-weight:500}code,pre{font-family:Menlo,Consolas,monospace;font-size:12px;white-space:pre-wrap;word-break:break-all}
pre{background:#f5f6f7;padding:8px;border-radius:4px;margin:4px 0}.muted{color:#8f959e}.ai{background:#f0f4ff;padding:12px;border-radius:6px}
</style></head><body>
<h1>{{.Conn.Name}} · 数据库巡检报告</h1>
<div class="meta">{{.Conn.Engine}}{{if .Snap}} {{.Snap.Version}}{{end}} · {{.Conn.Env}} · 巡检时间 {{.At.Format "2006-01-02 15:04:05"}} · 由 AegisDB 网关采集</div>
<p><span class="score {{.Level}}">{{.Score}}</span> 分 · 结论 <b class="{{.Level}}">{{lvl .Level}}</b></p>
{{if .Err}}<p class="critical">无法连接实例:{{.Err}}</p>{{end}}

{{with .AI}}{{if .Ran}}<h2>AI 诊断</h2><div class="ai">
<p>{{.Summary}}</p>{{if .RootCause}}<p><b>主要问题分析:</b>{{.RootCause}}</p>{{end}}
{{if .Recommendations}}<table><tr><th>优先级</th><th>建议</th><th>说明</th></tr>
{{range .Recommendations}}<tr><td>{{prio .Priority}}</td><td>{{.Title}}</td><td>{{.Detail}}{{if .SQL}}<pre>{{.SQL}}</pre>{{end}}</td></tr>{{end}}</table>{{end}}
<p class="muted">模型 {{.Model}}。AI 建议仅供参考,执行前请评估影响;网关不会执行其中的语句。</p></div>
{{else if .Error}}<p class="muted">AI 诊断未完成:{{.Error}}</p>{{end}}{{end}}

<h2>问题({{len .Findings}})</h2>
{{if .Findings}}<table><tr><th>级别</th><th>分类</th><th>问题</th><th>对象</th><th>说明</th></tr>
{{range .Findings}}<tr><td class="{{.Severity}}">{{sev .Severity}}</td><td>{{.Category}}</td><td>{{.Title}}</td><td><code>{{.Object}}</code></td><td>{{.Detail}}</td></tr>{{end}}
</table>{{else}}<p class="ok">未发现问题。</p>{{end}}

{{with .Snap}}
<h2>运行概况</h2><table>
<tr><th>版本</th><td>{{.Version}}</td><th>运行时长</th><td>{{if .UptimeSec}}{{sec (deref .UptimeSec)}}{{else}}—{{end}}</td></tr>
<tr><th>连接数 / 上限</th><td>{{if .Connections}}{{deref .Connections}}{{else}}—{{end}} / {{if .MaxConnections}}{{deref .MaxConnections}}{{else}}—{{end}}</td>
<th>活动会话</th><td>{{if .ActiveSessions}}{{deref .ActiveSessions}}{{else}}—{{end}}</td></tr>
<tr><th>缓存命中率</th><td>{{pct .CacheHitPct}}</td><th>{{if eq .Family "postgres"}}事务号年龄{{else}}慢查询累计{{end}}</th>
<td>{{if eq .Family "postgres"}}{{if .XIDAge}}{{deref .XIDAge}}({{.XIDAgeDB}}){{else}}—{{end}}{{else}}{{if .SlowQueries}}{{deref .SlowQueries}}{{else}}—{{end}}{{end}}</td></tr>
</table>

{{if or .Sessions .Blocked}}<h2>值得注意的会话</h2><table><tr><th>类型</th><th>会话</th><th>库</th><th>时长</th><th>状态</th><th>语句(已抹字面量)</th></tr>
{{range .Blocked}}<tr><td>{{kind .Kind}}</td><td>{{.ID}}{{if .Blockers}}<br><span class="muted">被 {{.Blockers}} 阻塞</span>{{end}}</td><td>{{.DB}}</td><td>{{sec .Seconds}}</td><td>{{.State}}</td><td><code>{{.SQL}}</code></td></tr>{{end}}
{{range .Sessions}}<tr><td>{{kind .Kind}}</td><td>{{.ID}}</td><td>{{.DB}}</td><td>{{sec .Seconds}}</td><td>{{.State}}</td><td><code>{{.SQL}}</code></td></tr>{{end}}
</table>{{end}}

{{if .Replicas}}<h2>复制</h2><table><tr><th>链路</th><th>角色</th><th>IO</th><th>SQL / 回放</th><th>延迟</th><th>错误</th></tr>
{{range .Replicas}}<tr><td>{{.Name}}</td><td>{{if eq .Role "replica"}}本机为从库{{else}}下游从库{{end}}</td><td>{{.IORunning}}</td><td>{{.SQLRunning}}</td><td>{{if .LagSec}}{{sec (deref .LagSec)}}{{else}}—{{end}}</td><td>{{.LastError}}</td></tr>{{end}}
</table>{{end}}

{{if .TopSQL}}<h2>累计耗时最多的语句</h2><table><tr><th>库</th><th>次数</th><th>总耗时(秒)</th><th>平均(毫秒)</th><th>行数</th><th>语句</th></tr>
{{range .TopSQL}}<tr><td>{{.DB}}</td><td>{{.Calls}}</td><td>{{printf "%.1f" .TotalSec}}</td><td>{{printf "%.2f" .AvgMs}}</td><td>{{.Rows}}</td><td><code>{{.SQL}}</code></td></tr>{{end}}
</table>{{end}}

{{if .Databases}}<h2>库大小</h2><table><tr><th>库</th><th>大小</th></tr>{{range .Databases}}<tr><td>{{.Name}}</td><td>{{bytes .Bytes}}</td></tr>{{end}}</table>{{end}}
{{if .Tables}}<h2>最大的表</h2><table><tr><th>表</th><th>行数(估算)</th><th>大小</th><th>{{if eq .Family "postgres"}}死元组{{else}}可回收空间{{end}}</th></tr>
{{$pg := eq .Family "postgres"}}{{range .Tables}}<tr><td>{{.Schema}}.{{.Name}}</td><td>{{.Rows}}</td><td>{{bytes .Bytes}}</td><td>{{if $pg}}{{.FreeOrDead}}{{else}}{{bytes .FreeOrDead}}{{end}}</td></tr>{{end}}
</table>{{end}}
{{if .NoPKTables}}<h2>无主键的表</h2><p><code>{{range $i, $t := .NoPKTables}}{{if $i}}、{{end}}{{$t}}{{end}}</code>{{if .NoPKMore}} 等{{end}}</p>{{end}}
{{if .Skipped}}<h2>未采集的项目</h2><table><tr><th>项目</th><th>原因</th></tr>{{range .Skipped}}<tr><td>{{.Probe}}</td><td>{{.Error}}</td></tr>{{end}}</table>{{end}}
<p class="muted">采集耗时 {{.TookMs}} ms。</p>
{{end}}
</body></html>`

// inspectTopSQLMax / inspectTopSQLText:报告里存的 Top SQL 至多这么多条、每条语句至多这么多字,存储库里放得下。
const (
	inspectTopSQLMax  = 50
	inspectTopSQLText = 2000
)

// inspectTopSQLJSON 把快照里的 Top SQL 转成报告要存的 JSON(#456)。没有时为空串。
func inspectTopSQLJSON(stmts []gateway.InspectStmt) string {
	if len(stmts) == 0 {
		return ""
	}
	out := make([]model.InspectionTopSQL, 0, min(len(stmts), inspectTopSQLMax))
	for i, st := range stmts {
		if i >= inspectTopSQLMax {
			break
		}
		out = append(out, model.InspectionTopSQL{Digest: st.Digest, DB: st.DB, SQL: clipRunes(st.SQL, inspectTopSQLText),
			Calls: st.Calls, TotalSec: st.TotalSec, AvgMs: st.AvgMs, Rows: st.Rows})
	}
	b, _ := json.Marshal(out)
	return string(b)
}

// InspectionTopSQLBetween 取报告日期在 [from, to] 之间的各份巡检报告的 Top SQL(慢查询周报用,#456)。
// 解不开的那一份跳过(只记日志),不影响其余的。
func (s *Services) InspectionTopSQLBetween(from, to string) (map[int64]map[string][]model.InspectionTopSQL, error) {
	rows, err := s.Repo.InspectionTopSQLBetween(from, to)
	if err != nil {
		return nil, err
	}
	out := map[int64]map[string][]model.InspectionTopSQL{}
	for _, r := range rows {
		var stmts []model.InspectionTopSQL
		if err := json.Unmarshal([]byte(r.TopSQL), &stmts); err != nil {
			slog.Warn("inspection top sql: decode failed", "report", r.ID, "err", err)
			continue
		}
		if out[r.ConnectionID] == nil {
			out[r.ConnectionID] = map[string][]model.InspectionTopSQL{}
		}
		out[r.ConnectionID][r.ReportDate] = stmts
	}
	return out, nil
}
