package service

// 诊断单(.scratch/ai-incident 一期,ADR 0045):发起 → 只读采集 → AI 推理 → 待处置 → 闭环。
//
// 一期没有任何执行能力:AI 的建议(含 SQL)只展示。发起即返回,采集与 AI 在后台跑,详情页轮询。
// 每张单子一个 trace_id,它的每一步都记一条带同一 trace 的审计行(哈希第七代),审计页按 trace 一次查全。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"aegisdb/internal/ai"
	"aegisdb/internal/apimsg"
	"aegisdb/internal/engines"
	"aegisdb/internal/gateway"
	"aegisdb/internal/model"
)

var (
	// ErrIncidentBusy:单子正在诊断中,或已闭环,不能再发起采集 / 闭环。
	ErrIncidentBusy = errors.New("诊断单正在诊断中或已闭环")
	// ErrIncidentCloseNote:闭环必须写说明。
	ErrIncidentCloseNote = errors.New("请填写处置说明")
	// ErrIncidentStmtUnknown:要取计划的语句不在这张单子的快照里。
	ErrIncidentStmtUnknown = errors.New("这条语句不在诊断快照里")
)

// IncidentStep 是时间轴上的一步。
type IncidentStep struct {
	// Step:created 发起 / collect 只读采集 / ai AI 推理 / pending 待处置 / rerun 重新采集 /
	// exec 止血 / recheck 自动复检 / transfer 转发布单 / closed 闭环
	Step   string    `json:"step"`
	At     time.Time `json:"at"`
	TookMs int64     `json:"tookMs,omitempty"`
	OK     bool      `json:"ok"`
	By     string    `json:"by,omitempty"`
	Note   string    `json:"note,omitempty"`
	// AI 那一步的模型与用量
	Model        string `json:"model,omitempty"`
	InputTokens  int64  `json:"inputTokens,omitempty"`
	OutputTokens int64  `json:"outputTokens,omitempty"`
}

// IncidentView 是诊断单的接口形态:列表只有元数据;详情带全部证据。
type IncidentView struct {
	model.Incident
	No       string                    `json:"no"`
	Snapshot *gateway.InspectSnapshot  `json:"snapshot,omitempty"`
	Findings []model.InspectionFinding `json:"findings,omitempty"`
	AI       *InspectAIView            `json:"ai,omitempty"`
	Timeline []IncidentStep            `json:"timeline,omitempty"`
	// Plan:二期的处置方案(级别、止血目标与语句、护栏、有效期)
	Plan *IncidentPlan `json:"plan,omitempty"`
	// Inspectable:实例现在还能采集(没被删、引擎支持、有凭据)—— 界面据此亮"重新采集诊断"。
	Inspectable bool `json:"inspectable"`
	// 值班通知(#289,只在详情里):发出的通知、此刻这个实例的值班人
	Pages  []model.IncidentPage `json:"pages,omitempty"`
	OnCall *OnCallNow           `json:"onCall,omitempty"`
}

// IncidentNo 是给人看的编号。
func IncidentNo(id int64) string { return fmt.Sprintf("INC-%d", id) }

func newTraceID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// traced 是盖了处置链路的操作人副本:用它写的审计行都带这张单子的 trace(AuditLog.TraceID)。
func traced(u *model.User, trace string) *model.User {
	c := *u
	c.AuditTrace = trace
	return &c
}

func (s *Services) incidentAudit(u *model.User, in *model.Incident, conn *model.Connection, cmd string) {
	if conn == nil {
		conn = &model.Connection{ID: in.ConnectionID, Name: in.InstanceName, Env: in.Env}
	}
	s.recordAudit(traced(u, in.TraceID), conn, fmt.Sprintf("incident.%s %s:%s", cmd, IncidentNo(in.ID), in.InstanceName),
		model.RiskLow, model.ResultExecuted, "", "")
}

func appendStep(in *model.Incident, st IncidentStep) {
	var tl []IncidentStep
	_ = json.Unmarshal([]byte(in.Timeline), &tl)
	tl = append(tl, st)
	b, _ := json.Marshal(tl)
	in.Timeline = string(b)
}

// CreateIncident 发起一次诊断:建单、记审计,后台开始采集与推理。
func (s *Services) CreateIncident(u *model.User, connID int64, question string) (*IncidentView, error) {
	conn, err := s.Repo.GetConnection(connID)
	if err != nil {
		return nil, ErrNotFound
	}
	in, err := s.startIncident(u, conn, question, "manual", nil)
	if err != nil {
		return nil, err
	}
	return s.incidentView(in, false), nil
}

// startIncident 建单、记审计、后台开始采集与推理。trigger = manual / alert;alert 不为空时第一步记下是哪条告警。
func (s *Services) startIncident(u *model.User, conn *model.Connection, question, trigger string, alert *model.Alert) (*model.Incident, error) {
	if err := gateway.RequireFeature(conn, engines.FeatInspect); err != nil {
		return nil, err
	}
	if !gateway.RealExecSupported(conn) {
		return nil, apimsg.Errorf("实例未配置真实执行凭据,无法巡检")
	}
	now := time.Now()
	in := &model.Incident{
		TraceID: newTraceID(), ConnectionID: conn.ID, InstanceName: conn.Name, Engine: conn.Engine, Env: conn.Env,
		Status: model.IncidentDiagnosing, Trigger: trigger, Question: clipRunes(strings.TrimSpace(question), 1000),
		CreatedBy: u.ID, CreatedByName: u.Name,
	}
	st := IncidentStep{Step: "created", At: now, OK: true, By: u.Name}
	if alert != nil {
		in.AlertCount = 1
		st.Note = alertNote(alert)
	}
	appendStep(in, st)
	if err := s.Repo.CreateIncident(in); err != nil {
		return nil, err
	}
	what := "create 发起诊断 · 问题描述 " + orDash(clipRunes(in.Question, 200))
	if alert != nil {
		what = "create 告警触发诊断 · " + alertNote(alert)
	}
	s.incidentAudit(u, in, conn, what)
	s.emitIncident(in)
	actor := *u
	go s.runIncident(in.ID, &actor)
	return in, nil
}

// RediagnoseIncident 重新采集诊断(覆盖快照与结论,时间轴追加)。
func (s *Services) RediagnoseIncident(u *model.User, id int64) (*IncidentView, error) {
	in, err := s.Repo.GetIncident(id)
	if err != nil {
		return nil, ErrNotFound
	}
	conn, err := s.Repo.GetConnection(in.ConnectionID)
	if err != nil {
		return nil, ErrNotFound
	}
	if err := gateway.RequireFeature(conn, engines.FeatInspect); err != nil {
		return nil, err
	}
	ok, err := s.Repo.ClaimIncidentRun(id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrIncidentBusy
	}
	in, _ = s.Repo.GetIncident(id)
	appendStep(in, IncidentStep{Step: "rerun", At: time.Now(), OK: true, By: u.Name})
	if err := s.saveIncident(in); err != nil {
		return nil, err
	}
	s.incidentAudit(u, in, conn, "rerun 重新采集诊断")
	actor := *u
	go s.runIncident(in.ID, &actor)
	return s.incidentView(in, true), nil
}

// incidentSlots 限制同时在后台跑的诊断数:一次诊断要连生产库、再等模型一两分钟。
var incidentSlots = make(chan struct{}, 4)

// incidentStuckAfter:停在"诊断中"超过这么久就算这一轮丢了(进程中途重启)。采集 90 秒、AI 最多 180 秒,留足余量。
const incidentStuckAfter = 10 * time.Minute

// runIncident 在后台跑一轮:只读采集 → (开着就)AI 推理 → 待处置。每一步记审计。
func (s *Services) runIncident(id int64, actor *model.User) {
	incidentSlots <- struct{}{}
	defer func() { <-incidentSlots }()
	defer func() {
		if r := recover(); r != nil {
			slog.Error("incident: run panicked", "id", id, "panic", r)
			_, _ = s.Repo.FailStuckIncidents(time.Now().Add(time.Minute), "诊断中途出错,请重新采集")
		}
	}()
	in, err := s.Repo.GetIncident(id)
	if err != nil {
		return
	}
	base := len(stepsOf(in)) // 这一轮追加的步骤从这里起;写回时并进最新的那一行(见 commitRun)
	conn, cerr := s.Repo.GetConnection(in.ConnectionID)
	ctx, cancel := context.WithTimeout(context.Background(), incidentStuckAfter-time.Minute)
	defer cancel()

	started := time.Now()
	var snap *gateway.InspectSnapshot
	if cerr != nil {
		err = ErrNotFound
	} else {
		snap, err = gateway.RealInspect(ctx, conn)
	}
	if err != nil {
		in.Error = clipRunes(err.Error(), 1000)
		appendStep(in, IncidentStep{Step: "collect", At: time.Now(), TookMs: time.Since(started).Milliseconds(), OK: false, Note: in.Error})
		appendStep(in, IncidentStep{Step: "pending", At: time.Now(), OK: true})
		in.Status, in.Runs = model.IncidentPending, in.Runs+1
		in.Plan, in.RiskLevel = "", "" // 没有快照就没有处置方案
		if serr := s.commitRun(in, base); serr != nil {
			slog.Warn("incident: save failed", "id", id, "err", serr)
		}
		s.incidentAudit(actor, in, conn, "collect 只读采集失败 · "+clipRunes(in.Error, 200))
		s.maybePageAfterRun(id) // 采集失败也要让值班人知道(#289)
		return
	}
	sanitizeSnapshot(conn.Engine, snap)
	findings := inspectFindings(snap)
	score, level, _, _, _ := inspectScore(findings)
	appendStep(in, IncidentStep{Step: "collect", At: time.Now(), TookMs: snap.TookMs, OK: true})
	s.incidentAudit(actor, in, conn, fmt.Sprintf("collect 只读采集 · 结论 %s · 健康分 %d · 问题 %d 条", level, score, len(findings)))

	var aiv *InspectAIView
	if s.aiInspectOn() {
		aiv = s.aiInspect(ctx, conn, snap, findings, in.Question, s.similarCasesText(in, findings))
		st := IncidentStep{Step: "ai", At: time.Now(), TookMs: aiv.TookMs, OK: aiv.Ran, Model: aiv.Model,
			InputTokens: aiv.InputTokens, OutputTokens: aiv.OutputTokens}
		if !aiv.Ran {
			st.Note = aiv.Error
		}
		appendStep(in, st)
		note := "AI 推理失败 · " + clipRunes(aiv.Error, 200)
		if aiv.Ran {
			conf := "—"
			if aiv.Confidence != nil {
				conf = fmt.Sprintf("%.2f", *aiv.Confidence)
			}
			note = fmt.Sprintf("AI 推理 · %s · 根因 %s · 置信度 %s", aiv.Model, aiv.Category, conf)
		}
		s.incidentAudit(actor, in, conn, "ai "+note)
	} else {
		aiv = inspectAIFailed(apimsg.T("AI 巡检诊断未开启(管理后台 · 系统设置 · AI 辅助)"))
		appendStep(in, IncidentStep{Step: "ai", At: time.Now(), OK: false, Note: aiv.Error})
	}

	sj, _ := json.Marshal(snap)
	fj, _ := json.Marshal(findings)
	aj, _ := json.Marshal(aiv)
	in.Snapshot, in.Findings, in.AI = string(sj), string(fj), string(aj)
	in.Level, in.Score, in.Error = level, &score, ""
	in.Symptoms = incidentSymptoms(findings)
	in.RootCause, in.Confidence = "", nil
	if aiv.Ran {
		in.RootCause = aiv.Category
		if aiv.Confidence != nil {
			pct := int(*aiv.Confidence*100 + 0.5)
			in.Confidence = &pct
		}
	}
	// 二期:网关按快照与 AI 首要建议判级别、拼止血方案(incident_plan.go)
	plan := buildIncidentPlan(conn, snap, aiv, s.incidentKillTTL())
	setPlan(in, plan)
	if plan.Kind == "kill_session" {
		s.incidentAudit(actor, in, conn, fmt.Sprintf("plan 处置方案 %s · 止血目标会话 %s · %s · 有效至 %s",
			plan.Level, plan.Target, plan.Statement, plan.ExpiresAt.Format("15:04:05")))
	}
	appendStep(in, IncidentStep{Step: "pending", At: time.Now(), OK: true})
	in.Status, in.Runs = model.IncidentPending, in.Runs+1
	if err := s.commitRun(in, base); err != nil {
		slog.Warn("incident: save failed", "id", id, "err", err)
	}
	s.maybePageAfterRun(id) // 告警触发的单子:通知值班人(#289)
}

func stepsOf(in *model.Incident) []IncidentStep {
	var tl []IncidentStep
	_ = json.Unmarshal([]byte(in.Timeline), &tl)
	return tl
}

// commitRun 把一轮采集诊断的结果写回。这一轮跑了一两分钟,期间可能有告警收敛进来(加了计数与时间轴),
// 所以不整行覆盖手里那份旧的:重新读最新的一行,只改这一轮产出的字段,把这一轮的步骤接在它的时间轴后面。
func (s *Services) commitRun(run *model.Incident, base int) error {
	fresh, err := s.Repo.GetIncident(run.ID)
	if err != nil {
		return err
	}
	fresh.Snapshot, fresh.Findings, fresh.AI = run.Snapshot, run.Findings, run.AI
	fresh.Level, fresh.Score, fresh.Error, fresh.Symptoms = run.Level, run.Score, run.Error, run.Symptoms
	fresh.RootCause, fresh.Confidence, fresh.Plan, fresh.RiskLevel = run.RootCause, run.Confidence, run.Plan, run.RiskLevel
	fresh.Status, fresh.Runs = run.Status, run.Runs
	tl := stepsOf(fresh)
	if added := stepsOf(run); len(added) > base {
		tl = append(tl, added[base:]...)
	}
	b, _ := json.Marshal(tl)
	fresh.Timeline = string(b)
	*run = *fresh
	return s.saveIncident(fresh)
}

// incidentSymptoms 是规则问题的分类(去重、按出现顺序),列表页的症状标签。
func incidentSymptoms(fs []model.InspectionFinding) string {
	var out []string
	for _, f := range fs {
		if f.Severity == "info" || f.Category == "" || f.Category == "ai" || strings.Contains(strings.Join(out, ","), f.Category) {
			continue
		}
		out = append(out, f.Category)
	}
	return clipRunes(strings.Join(out, ","), 255)
}

// SweepStuckIncidents:进程在采集中途重启,后台那一轮就没了 —— 停太久的单子改回"待处置"并说明。
func (s *Services) SweepStuckIncidents() {
	if n, err := s.Repo.FailStuckIncidents(time.Now().Add(-incidentStuckAfter), "诊断中断(网关重启或超时),请重新采集"); err == nil && n > 0 {
		slog.Warn("incident: stuck runs reset", "n", n)
	}
}

// CloseIncident 闭环:kind = resolved(已处置)/ ignored(忽略),必须写说明。
func (s *Services) CloseIncident(u *model.User, id int64, kind, note string) (*IncidentView, error) {
	note = clipRunes(strings.TrimSpace(note), 1000)
	if note == "" {
		return nil, ErrIncidentCloseNote
	}
	if kind != "resolved" && kind != "ignored" {
		kind = "resolved"
	}
	in, err := s.Repo.GetIncident(id)
	if err != nil {
		return nil, ErrNotFound
	}
	now := time.Now()
	ok, err := s.Repo.CloseIncident(id, kind, note, u.Name, now)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrIncidentBusy
	}
	in, _ = s.Repo.GetIncident(id)
	appendStep(in, IncidentStep{Step: "closed", At: now, OK: true, By: u.Name, Note: kind + ":" + note})
	if kind == "resolved" {
		autoArchive(in, now) // 三期知识库:已处置的归档为案例,根因先取 AI 分类,等人修正
	}
	_ = s.saveIncident(in)
	go s.settlePageCards(in, "✅ "+u.Name+" 已闭环") // 已发出的值班通知卡片收掉按钮(#289)
	verb := map[string]string{"resolved": "已处置", "ignored": "忽略"}[kind]
	s.incidentAudit(u, in, nil, fmt.Sprintf("close 闭环(%s)· %s", verb, clipRunes(note, 200)))
	return s.incidentView(in, true), nil
}

// GetIncident 取一张单子的全部证据。
func (s *Services) GetIncident(id int64) (*IncidentView, error) {
	in, err := s.Repo.GetIncident(id)
	if err != nil {
		return nil, ErrNotFound
	}
	return s.incidentView(in, true), nil
}

func (s *Services) incidentView(in *model.Incident, full bool) *IncidentView {
	v := &IncidentView{Incident: *in, No: IncidentNo(in.ID)}
	if full {
		v.Pages, _ = s.Repo.IncidentPages(in.ID)
		if conn, err := s.Repo.GetConnection(in.ConnectionID); err == nil && conn != nil {
			v.OnCall = s.OnCallForConnection(conn)
		}
		if in.Snapshot != "" {
			v.Snapshot = &gateway.InspectSnapshot{}
			if json.Unmarshal([]byte(in.Snapshot), v.Snapshot) != nil {
				v.Snapshot = nil
			}
		}
		_ = json.Unmarshal([]byte(in.Findings), &v.Findings)
		if in.AI != "" {
			v.AI = &InspectAIView{}
			if json.Unmarshal([]byte(in.AI), v.AI) != nil {
				v.AI = nil
			}
		}
		_ = json.Unmarshal([]byte(in.Timeline), &v.Timeline)
		v.Plan = planOf(in)
		if conn, err := s.Repo.GetConnection(in.ConnectionID); err == nil {
			v.Inspectable = gateway.SupportsInspect(conn) && gateway.RealExecSupported(conn)
		}
	}
	return v
}

// IncidentList 是列表页的一页,外加各状态的总数(筛选按钮上的数字)。
type IncidentList struct {
	Items  []*IncidentView  `json:"items"`
	Total  int64            `json:"total"`
	Counts map[string]int64 `json:"counts"`
}

// ListIncidents 按状态 / 实例分页列出。
func (s *Services) ListIncidents(status string, connID int64, envs []string, page, pageSize int) (*IncidentList, error) {
	switch status {
	case model.IncidentDiagnosing, model.IncidentPending, model.IncidentRechecking, model.IncidentClosed:
	default:
		status = ""
	}
	page = max(page, 1)
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}
	rows, total, err := s.Repo.ListIncidents(status, connID, envs, (page-1)*pageSize, pageSize)
	if err != nil {
		return nil, err
	}
	counts, err := s.Repo.CountIncidentsByStatus(envs)
	if err != nil {
		return nil, err
	}
	out := &IncidentList{Items: make([]*IncidentView, 0, len(rows)), Total: total, Counts: counts}
	for i := range rows {
		out.Items = append(out.Items, s.incidentView(&rows[i], false))
	}
	return out, nil
}

// ExplainIncidentStmt 对单子快照里的一条 Top SQL 按需取执行计划。样本语句与计划里的条件都抹字面量后返回。
func (s *Services) ExplainIncidentStmt(ctx context.Context, u *model.User, id int64, digest string) (*gateway.ExplainResult, error) {
	in, err := s.Repo.GetIncident(id)
	if err != nil {
		return nil, ErrNotFound
	}
	var snap gateway.InspectSnapshot
	_ = json.Unmarshal([]byte(in.Snapshot), &snap)
	known := false
	for _, q := range snap.TopSQL {
		known = known || (q.Digest != "" && q.Digest == digest)
	}
	if !known {
		return nil, ErrIncidentStmtUnknown
	}
	conn, err := s.Repo.GetConnection(in.ConnectionID)
	if err != nil {
		return nil, ErrNotFound
	}
	res, err := gateway.RealExplainDigest(ctx, conn, digest)
	if err != nil {
		return nil, err
	}
	res.SQL = ai.Sanitize(conn.Engine, res.SQL)
	for i, w := range res.Warnings {
		res.Warnings[i] = ai.Sanitize(conn.Engine, w)
	}
	var walk func(n *gateway.PlanNode)
	walk = func(n *gateway.PlanNode) {
		if n == nil {
			return
		}
		n.Detail = ai.Sanitize(conn.Engine, n.Detail)
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(res.Plan)
	s.incidentAudit(u, in, conn, "explain 取执行计划 · "+clipRunes(res.SQL, 200))
	return res, nil
}

// IncidentChange 是"近期变更"的一条:该实例在诊断前后真执行过的结构变更与发布。
type IncidentChange struct {
	At         time.Time `json:"at"`
	Actor      string    `json:"actor"`
	Kind       string    `json:"kind"` // ddl | release
	Command    string    `json:"command"`
	ApprovalNo string    `json:"approvalNo,omitempty"`
}

// IncidentChanges 列出单子发起前 2 小时到现在,这台实例上真执行过的 DDL 与发布单执行(新的在前)。
func (s *Services) IncidentChanges(id int64) ([]IncidentChange, error) {
	in, err := s.Repo.GetIncident(id)
	if err != nil {
		return nil, ErrNotFound
	}
	rows, err := s.Repo.RecentExecAudits(in.ConnectionID, in.CreatedAt.Add(-2*time.Hour), 300)
	if err != nil {
		return nil, err
	}
	out := []IncidentChange{}
	for _, a := range rows {
		kind := ""
		switch {
		case a.Source == model.AuditSourceRelease:
			kind = "release"
		case ddlVerbs[firstWord(ai.Sanitize("", a.Command))]: // Sanitize 顺带去掉开头的注释
			kind = "ddl"
		}
		if kind == "" {
			continue
		}
		out = append(out, IncidentChange{At: a.OccurredAt, Actor: a.ActorName, Kind: kind, ApprovalNo: a.ApprovalNo,
			Command: clipRunes(ai.Sanitize(in.Engine, a.Command), 500)})
		if len(out) >= 50 {
			break
		}
	}
	return out, nil
}
