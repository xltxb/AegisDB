package service

// 诊断单二期(.scratch/ai-incident/PRD-phase2.md,ADR 0046):风险分级、止血单、实时核对、执行、自动复检、转发布单。
//
// 两条原则沿用一期:AI 不触发执行 —— 模型只给"建议类别 + 目标",可执行的语句由网关按快照拼出(gateway.KillStatement);
// 置信度只管展示 —— 能不能执行只看四项确定性护栏。
//
// 已与用户确认:L2 由 DBA 自己确认即可执行,生产分层另需 MFA;TTL 5 分钟;止血后 3 分钟自动复检;终止整个会话。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"aegisdb/internal/gateway"
	"aegisdb/internal/model"
)

// 风险级别。
const (
	RiskL1 = "L1" // 观察:不需要动作
	RiskL2 = "L2" // 紧急止血:终止根阻塞会话
	RiskL3 = "L3" // 结构变更:转发布单
	RiskL4 = "L4" // 高危人工:只给建议
)

// 设置键。
const (
	SettingIncidentKillTTL = "incident.killTtlMinutes"
	SettingIncidentRecheck = "incident.recheckMinutes"
)

func (s *Services) incidentKillTTL() time.Duration {
	return time.Duration(min(max(s.settingInt(SettingIncidentKillTTL, 5), 1), 30)) * time.Minute
}

func (s *Services) incidentRecheckDelay() time.Duration {
	return time.Duration(min(max(s.settingInt(SettingIncidentRecheck, 3), 1), 30)) * time.Minute
}

var (
	ErrIncidentNoAction = errors.New("这张诊断单没有可一键执行的止血方案")
	ErrIncidentExpired  = errors.New("快照已过期,请重新采集诊断")
	ErrIncidentGuard    = errors.New("护栏核对未通过")
	ErrIncidentNoAccess = errors.New("你对这台实例没有操作权限")
	ErrIncidentNotDDL   = errors.New("这张诊断单的处置方案不是结构变更")
)

// IncidentGuard 是处置台上的一项护栏。
type IncidentGuard struct {
	Key  string `json:"key"` // consistent | whitelist | nonsystem | fingerprint
	OK   bool   `json:"ok"`
	Note string `json:"note,omitempty"`
}

// SessionPrintSnap 是快照里目标会话的指纹(动手前与现场的比)。
type SessionPrintSnap struct {
	User       string    `json:"user,omitempty"`
	Client     string    `json:"client,omitempty"`
	DB         string    `json:"db,omitempty"`
	State      string    `json:"state,omitempty"`
	TrxStarted time.Time `json:"trxStarted"`
}

// IncidentPlan 是网关给出的处置方案(Incident.Plan)。
type IncidentPlan struct {
	Level  string `json:"level"`
	Kind   string `json:"kind"`   // none | kill_session | ddl | manual
	Source string `json:"source"` // ai(按 AI 的首要建议)| rule(AI 没参与,按锁图)
	Reason string `json:"reason,omitempty"`
	Title  string `json:"title,omitempty"`
	Detail string `json:"detail,omitempty"`
	// kill_session
	Target      string            `json:"target,omitempty"`
	Statement   string            `json:"statement,omitempty"`
	Print       *SessionPrintSnap `json:"print,omitempty"`
	Blocked     int               `json:"blocked,omitempty"` // 快照时它直接 + 间接挡着的会话数
	ExpiresAt   *time.Time        `json:"expiresAt,omitempty"`
	Guards      []IncidentGuard   `json:"guards,omitempty"`
	ExecutedBy  int64             `json:"executedBy,omitempty"`
	ExecutedAt  *time.Time        `json:"executedAt,omitempty"`
	BeforeLevel string            `json:"beforeLevel,omitempty"`
	// ddl / manual:AI 的建议原文(SQL 只是草稿)
	SQL string `json:"sql,omitempty"`
}

var killStmtRe = regexp.MustCompile(`^(KILL [0-9]+|SELECT pg_terminate_backend\([0-9]+\)|ALTER SYSTEM KILL SESSION '[0-9]+,[0-9]+' IMMEDIATE|db\.killOp\([0-9]+\)|CLIENT KILL ID [0-9]+)$`)

func levelRank(l string) int {
	return map[string]int{model.InspectionOK: 0, model.InspectionWarning: 1, model.InspectionCritical: 2}[l]
}

// lockRoots:快照锁图上的根阻塞源(自己不等人、挡着别人),以及每个的下游会话数。
func lockRoots(snap *gateway.InspectSnapshot) map[string]int {
	waits := map[string]bool{}
	blocks := map[string][]string{}
	for _, e := range snap.LockEdges {
		waits[e.Waiter] = true
		blocks[e.Blocker] = append(blocks[e.Blocker], e.Waiter)
	}
	out := map[string]int{}
	for b := range blocks {
		if waits[b] {
			continue
		}
		seen := map[string]bool{}
		var walk func(string)
		walk = func(x string) {
			for _, w := range blocks[x] {
				if !seen[w] && w != b {
					seen[w] = true
					walk(w)
				}
			}
		}
		walk(b)
		out[b] = len(seen)
	}
	return out
}

// buildIncidentPlan 按快照与 AI 结论确定性地给出级别与方案。AI 的首要建议(按优先级的第一条非 none)
// 决定级别;AI 没参与时按锁图:有根阻塞源就是 L2,否则看规则级别。
func buildIncidentPlan(conn *model.Connection, snap *gateway.InspectSnapshot, aiv *InspectAIView, ttl time.Duration) *IncidentPlan {
	runaway := snap.KillScope == gateway.KillScopeRunaway
	roots := lockRoots(snap)
	topRoot := ""
	for id, n := range roots {
		if topRoot == "" || n > roots[topRoot] || (n == roots[topRoot] && id < topRoot) {
			topRoot = id
		}
	}
	if runaway {
		// 没有锁图的引擎(MongoDB、Redis):候选是快照里运行最久的业务操作 / 失控连接
		for _, n := range snap.LockNodes {
			if !n.System {
				roots[n.ID] = 0
				if topRoot == "" || n.QuerySec > nodeSec(snap, topRoot) {
					topRoot = n.ID
				}
			}
		}
	}
	var primary *InspectAdvice
	if aiv != nil && aiv.Ran {
		for _, p := range []string{"high", "medium", "low"} {
			for i := range aiv.Recommendations {
				r := &aiv.Recommendations[i]
				if primary == nil && r.Priority == p && r.Action != "none" && r.Action != "" {
					primary = r
				}
			}
		}
	}
	p := &IncidentPlan{Source: "rule"}
	switch {
	case primary != nil:
		p.Source, p.Title, p.Detail = "ai", primary.Title, primary.Detail
		switch primary.Action {
		case "kill_session":
			target := gateway.NormalizeSessionTarget(conn.Engine, primary.Target)
			if target == "" {
				target = topRoot // AI 说要止血但没点名:取挡人最多的根阻塞源
			}
			p.Target = target
		case "ddl":
			p.Level, p.Kind, p.SQL = RiskL3, "ddl", primary.SQL
			return p
		default:
			p.Level, p.Kind, p.SQL, p.Reason = RiskL4, "manual", primary.SQL, "AI 的首要建议("+primary.Action+")需要人工操作"
			return p
		}
	case aiv != nil && aiv.Ran:
		p.Level, p.Kind = RiskL1, "none"
		return p
	case runaway:
		// 规则不替人判断"运行久的操作该不该杀":AI 没参与时只给观察
		p.Level, p.Kind = RiskL1, "none"
		return p
	case topRoot != "":
		p.Target, p.Title = topRoot, "终止根阻塞会话"
		p.Detail = "AI 未参与;按锁图,会话 " + topRoot + " 是挡人最多的根阻塞源"
	default:
		p.Level, p.Kind = RiskL1, "none"
		return p
	}

	// kill_session:目标必须是快照锁图上的根阻塞源、普通业务会话,否则降为 L4(只给建议)
	p.Kind, p.Level = "kill_session", RiskL2
	var node *gateway.InspectLockNode
	for i := range snap.LockNodes {
		if snap.LockNodes[i].ID == p.Target {
			node = &snap.LockNodes[i]
		}
	}
	stmt, err := gateway.KillStatement(conn.Engine, p.Target)
	_, isRoot := roots[p.Target]
	firstKey := "consistent"
	if runaway {
		firstKey = "runaway"
	}
	p.Guards = []IncidentGuard{
		{Key: firstKey, OK: isRoot && node != nil},
		{Key: "whitelist", OK: err == nil && killStmtRe.MatchString(stmt)},
		{Key: "nonsystem", OK: node != nil && !node.System},
		{Key: "fingerprint", OK: false, Note: "pending"},
	}
	if !isRoot || node == nil {
		p.Guards[0].Note = "会话 " + p.Target + " 不是快照锁图上的根阻塞源"
		if runaway {
			p.Guards[0].Note = "会话 " + p.Target + " 不是快照里仍在运行的业务操作"
		}
	}
	if node != nil && node.System {
		p.Guards[2].Note = "目标是系统 / 复制线程"
	}
	if !p.Guards[0].OK || !p.Guards[1].OK || !p.Guards[2].OK {
		p.Level, p.Kind, p.Reason = RiskL4, "manual", "止血目标未通过护栏,只给建议"
		return p
	}
	p.Statement, p.Blocked = stmt, roots[p.Target]
	p.Print = &SessionPrintSnap{User: node.User, Client: node.Client, DB: node.DB, State: node.State,
		TrxStarted: snap.CollectedAt.Add(-time.Duration(node.TrxSec) * time.Second)}
	exp := snap.CollectedAt.Add(ttl)
	p.ExpiresAt = &exp
	return p
}

// checkPrint 比对快照指纹与现场指纹。事务开始时间容 3 秒误差(两次各自按秒取整)。
func checkPrint(want *SessionPrintSnap, got *gateway.SessionPrint) IncidentGuard {
	g := IncidentGuard{Key: "fingerprint"}
	switch {
	case !got.Exists:
		g.Note = "会话已不存在"
	case got.System:
		g.Note = "会话现在是系统线程"
	case got.User != want.User || got.Client != want.Client:
		g.Note = fmt.Sprintf("账号或客户端已变:%s@%s → %s@%s", want.User, want.Client, got.User, got.Client)
	case want.TrxStarted.IsZero() != (got.TrxSec == 0):
		g.Note = "事务已结束或换了一个"
	case !want.TrxStarted.IsZero() && absDur(got.TakenAt.Add(-time.Duration(got.TrxSec)*time.Second).Sub(want.TrxStarted)) > 3*time.Second:
		g.Note = "事务开始时间不一致(会话号被复用,或事务已换)"
	case got.Runaway:
		g.OK, g.Note = true, "仍在运行"
	case got.Blocked == 0:
		g.Note = "它已经不挡人了"
	default:
		g.OK, g.Note = true, fmt.Sprintf("仍在阻塞 %d 个会话", got.Blocked)
	}
	return g
}

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

func planOf(in *model.Incident) *IncidentPlan {
	if in.Plan == "" {
		return nil
	}
	var p IncidentPlan
	if json.Unmarshal([]byte(in.Plan), &p) != nil {
		return nil
	}
	return &p
}

func setPlan(in *model.Incident, p *IncidentPlan) {
	b, _ := json.Marshal(p)
	in.Plan, in.RiskLevel = string(b), p.Level
}

// PreflightIncident 现场核对止血目标(处置台打开确认框前调用),返回四项护栏。
func (s *Services) PreflightIncident(ctx context.Context, u *model.User, id int64) ([]IncidentGuard, error) {
	in, conn, p, err := s.killablePlan(u, id)
	if err != nil {
		return nil, err
	}
	_ = in
	got, err := gateway.RealSessionPrint(ctx, conn, p.Target)
	if err != nil {
		return nil, err
	}
	g := append([]IncidentGuard{}, p.Guards...)
	g[3] = checkPrint(p.Print, got)
	return g, nil
}

func (s *Services) killablePlan(u *model.User, id int64) (*model.Incident, *model.Connection, *IncidentPlan, error) {
	in, err := s.Repo.GetIncident(id)
	if err != nil {
		return nil, nil, nil, ErrNotFound
	}
	p := planOf(in)
	if p == nil || p.Kind != "kill_session" || p.Level != RiskL2 {
		return nil, nil, nil, ErrIncidentNoAction
	}
	if in.Status != model.IncidentPending {
		return nil, nil, nil, ErrIncidentBusy
	}
	if p.ExpiresAt == nil || time.Now().After(*p.ExpiresAt) {
		return nil, nil, nil, ErrIncidentExpired
	}
	conn, err := s.Repo.GetConnection(in.ConnectionID)
	if err != nil {
		return nil, nil, nil, ErrNotFound
	}
	if !s.canAccessConn(u, conn) {
		return nil, nil, nil, ErrIncidentNoAccess
	}
	return in, conn, p, nil
}

// ExecuteIncident 执行止血:护栏全过(含现场指纹)才终止会话;生产分层先过 MFA。成功后进入"复检中"。
func (s *Services) ExecuteIncident(ctx context.Context, u *model.User, id int64, mfaCode string) (*IncidentView, error) {
	in, conn, p, err := s.killablePlan(u, id)
	if err != nil {
		return nil, err
	}
	if err := s.checkMFA(u, conn, mfaCode); err != nil {
		return nil, err
	}
	got, err := gateway.RealSessionPrint(ctx, conn, p.Target)
	if err != nil {
		return nil, err
	}
	fp := checkPrint(p.Print, got)
	if !fp.OK {
		appendStep(in, IncidentStep{Step: "exec", At: time.Now(), OK: false, By: u.Name, Note: "护栏拒绝:" + fp.Note})
		_ = s.saveIncident(in)
		s.incidentAudit(u, in, conn, fmt.Sprintf("exec 止血被护栏拒绝 · 会话 %s · %s", p.Target, fp.Note))
		return nil, fmt.Errorf("%w:%s", ErrIncidentGuard, fp.Note)
	}
	// 先占住单子(待处置 → 复检中),同一张单子不会被两个人同时执行
	ok, err := s.Repo.MoveIncident(id, model.IncidentPending, model.IncidentRechecking, nil)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrIncidentBusy
	}
	started := time.Now()
	if err := gateway.RealKillSession(ctx, conn, p.Target); err != nil {
		_, _ = s.Repo.MoveIncident(id, model.IncidentRechecking, model.IncidentPending, nil)
		in, _ = s.Repo.GetIncident(id)
		appendStep(in, IncidentStep{Step: "exec", At: time.Now(), OK: false, By: u.Name, Note: clipRunes(err.Error(), 300)})
		_ = s.saveIncident(in)
		s.incidentAudit(u, in, conn, fmt.Sprintf("exec 止血失败 · %s · %s", p.Statement, clipRunes(err.Error(), 200)))
		return nil, err
	}
	now := time.Now()
	in, _ = s.Repo.GetIncident(id)
	p.ExecutedBy, p.ExecutedAt, p.BeforeLevel = u.ID, &now, in.Level
	p.Guards[3] = fp
	setPlan(in, p)
	at := now.Add(s.incidentRecheckDelay())
	in.RecheckAt = &at
	appendStep(in, IncidentStep{Step: "exec", At: now, TookMs: time.Since(started).Milliseconds(), OK: true, By: u.Name,
		Note: fmt.Sprintf("%s(%s@%s,阻塞 %d 个会话)", p.Statement, got.User, got.Client, got.Blocked)})
	if err := s.saveIncident(in); err != nil {
		return nil, err
	}
	// 真动了生产:exec 事件,高风险,进 webhook
	s.recordAudit(traced(u, in.TraceID), conn, fmt.Sprintf("incident.exec %s:%s · 止血 %s · 目标 %s@%s · 阻塞 %d 个会话",
		IncidentNo(in.ID), in.InstanceName, p.Statement, got.User, got.Client, got.Blocked),
		model.RiskHigh, model.ResultExecuted, "", model.AuditEventExec)
	// 动手止血就是接手了:还没人认领的,记成执行人认领,停止升级(#289)
	if in.PagedAt != nil && in.AckedAt == nil {
		s.ackIncident(u, in, "执行止血")
		if fresh, err := s.Repo.GetIncident(id); err == nil {
			in = fresh
		}
	}
	return s.incidentView(in, true), nil
}

// SweepIncidentRechecks 跑到点的自动复检。挂在每分钟的清扫上。
func (s *Services) SweepIncidentRechecks() {
	ids, err := s.Repo.DueIncidentRechecks(time.Now())
	if err != nil {
		return
	}
	for _, id := range ids {
		s.recheckIncident(id)
	}
}

// recheckIncident 止血后复检:只读采集 + 规则(不调模型)。原阻塞源不再挡人、级别不比处置前差 → 自动闭环;
// 否则回到待处置并说明。
func (s *Services) recheckIncident(id int64) {
	in, err := s.Repo.GetIncident(id)
	if err != nil || in.Status != model.IncidentRechecking {
		return
	}
	p := planOf(in)
	conn, err := s.Repo.GetConnection(in.ConnectionID)
	if err != nil || p == nil {
		_, _ = s.Repo.MoveIncident(id, model.IncidentRechecking, model.IncidentPending, map[string]any{"error": "复检无法进行:实例或处置方案已不存在"})
		return
	}
	actor, _ := s.Repo.GetUserByID(p.ExecutedBy)
	if actor == nil {
		actor = &model.User{ID: p.ExecutedBy, Name: "(已删除用户)"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	snap, err := gateway.RealInspect(ctx, conn)
	now := time.Now()
	pass, note := false, ""
	// 采集要几十秒,期间可能有告警收敛进来:在最新的一行上改,别拿开头那份旧的整行覆盖
	if fresh, ferr := s.Repo.GetIncident(id); ferr == nil {
		in = fresh
	}
	if err != nil {
		note = "复检采集失败:" + clipRunes(err.Error(), 300)
	} else {
		sanitizeSnapshot(conn.Engine, snap)
		findings := inspectFindings(snap)
		score, level, _, _, _ := inspectScore(findings)
		still := 0
		for _, e := range snap.LockEdges {
			if e.Blocker == p.Target {
				still++
			}
		}
		pass = still == 0 && levelRank(level) <= levelRank(p.BeforeLevel)
		note = fmt.Sprintf("会话 %s 阻塞 %d 个;锁等待边 %d;结论 %s(处置前 %s)", p.Target, still, len(snap.LockEdges), level, p.BeforeLevel)
		if snap.KillScope == gateway.KillScopeRunaway {
			// 没有锁图的引擎:被终止的操作 / 连接不在了,且结论不变差
			gone := nodeSec(snap, p.Target) < 0
			pass = gone && levelRank(level) <= levelRank(p.BeforeLevel)
			note = fmt.Sprintf("操作 %s %s;结论 %s(处置前 %s)", p.Target, map[bool]string{true: "已不在", false: "仍在运行"}[gone], level, p.BeforeLevel)
		}
		sj, _ := json.Marshal(snap)
		fj, _ := json.Marshal(findings)
		in.Snapshot, in.Findings, in.Level, in.Score, in.Symptoms = string(sj), string(fj), level, &score, incidentSymptoms(findings)
	}
	appendStep(in, IncidentStep{Step: "recheck", At: now, OK: pass, Note: note})
	in.RecheckAt = nil
	if pass {
		in.Status, in.CloseKind, in.CloseNote, in.ClosedByName, in.ClosedAt = model.IncidentClosed, "resolved", "止血后自动复检通过:"+note, "自动复检", &now
		appendStep(in, IncidentStep{Step: "closed", At: now, OK: true, By: "自动复检", Note: "resolved"})
		autoArchive(in, now)
	} else {
		in.Status, in.Error = model.IncidentPending, "复检未通过:"+note
		// 方案已执行过,不能再按旧快照执行一次:清掉止血方案,要再处置就重新采集诊断
		p.Kind, p.Level, p.Reason, p.ExpiresAt = "manual", RiskL4, "止血后复检未通过,请重新采集诊断", nil
		setPlan(in, p)
	}
	if err := s.saveIncident(in); err != nil {
		slog.Warn("incident: recheck save failed", "id", id, "err", err)
	}
	if !pass {
		go s.pageAfterRecheckFailed(id) // 复检没过:从主值班重新通知(#289)
	}
	verdict := map[bool]string{true: "通过,自动闭环", false: "未通过,回到待处置"}[pass]
	a := traced(actor, in.TraceID)
	s.recordAuditFrom(model.AuditSourceSystem, a, "系统 · 自动复检", conn,
		fmt.Sprintf("incident.recheck %s:%s · 复检%s · %s", IncidentNo(in.ID), in.InstanceName, verdict, note),
		model.RiskLow, model.ResultExecuted, "", "")
}

// IncidentReleaseDraft 是 L3 转发布单时预填的内容。
type IncidentReleaseDraft struct {
	ConnectionID int64  `json:"connectionId"`
	Title        string `json:"title"`
	SQL          string `json:"sql"`
	Reason       string `json:"reason"`
}

// TransferIncident 取 L3 的发布单草稿,并在时间轴记一笔。真正提交由人在发布单页面完成(走规范审查与审批)。
func (s *Services) TransferIncident(u *model.User, id int64) (*IncidentReleaseDraft, error) {
	in, err := s.Repo.GetIncident(id)
	if err != nil {
		return nil, ErrNotFound
	}
	p := planOf(in)
	if p == nil || p.Kind != "ddl" {
		return nil, ErrIncidentNotDDL
	}
	if in.Status != model.IncidentPending {
		return nil, ErrIncidentBusy
	}
	appendStep(in, IncidentStep{Step: "transfer", At: time.Now(), OK: true, By: u.Name, Note: p.Title})
	_ = s.saveIncident(in)
	s.incidentAudit(u, in, nil, "transfer 转入标准变更工单 · "+clipRunes(p.Title, 100))
	return &IncidentReleaseDraft{ConnectionID: in.ConnectionID, Title: clipRunes(IncidentNo(in.ID)+" "+p.Title, 120),
		SQL: p.SQL, Reason: clipRunes(fmt.Sprintf("诊断单 %s:%s", IncidentNo(in.ID), strings.TrimSpace(p.Detail)), 500)}, nil
}

// LinkIncidentRelease 发布单提交后回填关联。
func (s *Services) LinkIncidentRelease(u *model.User, id, releaseID int64) error {
	in, err := s.Repo.GetIncident(id)
	if err != nil {
		return ErrNotFound
	}
	if err := s.Repo.LinkIncidentRelease(id, releaseID); err != nil {
		return err
	}
	appendStep(in, IncidentStep{Step: "transfer", At: time.Now(), OK: true, By: u.Name, Note: fmt.Sprintf("已提交发布单 #%d", releaseID)})
	in.ReleaseID = releaseID
	_ = s.saveIncident(in)
	s.incidentAudit(u, in, nil, fmt.Sprintf("transfer 关联发布单 #%d", releaseID))
	return nil
}

// nodeSec:快照里某个会话当前语句 / 操作已运行的秒数。
func nodeSec(snap *gateway.InspectSnapshot, id string) int64 {
	for _, n := range snap.LockNodes {
		if n.ID == id {
			return n.QuerySec
		}
	}
	return -1
}
