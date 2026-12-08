package model

import "time"

// Incident 是一张诊断单(.scratch/ai-incident 一期):一次"只读采集 → AI 推理 → 人工处置 → 闭环"。
//
// 一期只由人手动发起;告警接入在三期。快照、问题、AI 结论、时间轴都以 JSON 存在单子上 ——
// 它们是"那一刻"的证据,不随实例以后的状态变化。快照里的 SQL 已抹字面量(service.sanitizeSnapshot)。
type Incident struct {
	ID int64 `gorm:"primaryKey;autoIncrement" json:"id"`
	// TraceID 串起这张单子的全部审计行(AuditLog.TraceID)。
	TraceID      string `gorm:"size:32;not null;uniqueIndex:uk_incident_trace" json:"traceId"`
	ConnectionID int64  `gorm:"not null;index:idx_incident_conn,priority:1" json:"connectionId"`
	// 实例名、引擎、环境是发起时的快照:实例以后改名、被删,单子仍认得出是谁的。
	InstanceName string `gorm:"size:64;not null" json:"instanceName"`
	Engine       string `gorm:"size:64;not null;default:''" json:"engine"`
	Env          string `gorm:"size:32;not null;default:''" json:"env"`
	// Status:IncidentDiagnosing / IncidentPending / IncidentRechecking / IncidentClosed。
	Status string `gorm:"size:16;not null;index:idx_incident_status,priority:1" json:"status"`
	// Trigger:manual(一期只有人手动发起)。
	Trigger  string `gorm:"size:16;not null;default:'manual'" json:"trigger"`
	Question string `gorm:"type:text" json:"question"`
	// 规则结论(service.inspectScore):级别 ok / warning / critical 与健康分。
	Level string `gorm:"size:16;not null;default:''" json:"level"`
	Score *int   `json:"score,omitempty"`
	// Symptoms:规则问题的分类,逗号分隔(locks,sessions …),列表页的症状标签。
	Symptoms string `gorm:"size:255;not null;default:''" json:"symptoms"`
	// AI 结论:根因分类、置信度(百分数 0–100,只决定展示)。AI 没跑时为空 / nil。
	RootCause  string `gorm:"size:32;not null;default:''" json:"rootCause"`
	Confidence *int   `json:"confidence,omitempty"`
	Snapshot   string `gorm:"type:mediumtext" json:"-"`
	Findings   string `gorm:"type:mediumtext" json:"-"`
	AI         string `gorm:"column:ai_result;type:mediumtext" json:"-"`
	Timeline   string `gorm:"type:text" json:"-"`
	// Error:最近一次采集失败的原因(连不上、没权限)。采集失败的单子照样进"待处置"。
	Error string `gorm:"type:text" json:"error,omitempty"`
	// Runs:采集诊断跑了几次("重新采集诊断"会再跑)。
	Runs          int    `gorm:"not null;default:0" json:"runs"`
	CreatedBy     int64  `gorm:"not null" json:"createdBy"`
	CreatedByName string `gorm:"size:64;not null;default:''" json:"createdByName"`
	ClosedByName  string `gorm:"size:64;not null;default:''" json:"closedByName,omitempty"`
	// CloseKind:resolved 已处置 / ignored 忽略。
	CloseKind string     `gorm:"size:16;not null;default:''" json:"closeKind,omitempty"`
	CloseNote string     `gorm:"type:text" json:"closeNote,omitempty"`
	ClosedAt  *time.Time `json:"closedAt,omitempty"`
	// 二期(.scratch/ai-incident/PRD-phase2.md):网关判定的风险级别 L1–L4 与处置方案(JSON,见 service.IncidentPlan)。
	RiskLevel string `gorm:"size:8;not null;default:''" json:"riskLevel"`
	Plan      string `gorm:"type:mediumtext" json:"-"`
	// RecheckAt:止血后自动复检的时刻(状态为复检中时有值)。
	RecheckAt *time.Time `json:"recheckAt,omitempty"`
	// 三期知识库:闭环(已处置)时自动归档,根因默认取 AI 分类;DBA 可修正根因、写结论、取消归档。
	KBArchived  bool       `gorm:"column:kb_archived;not null;default:false;index:idx_incident_kb" json:"kbArchived"`
	KBRootCause string     `gorm:"column:kb_root_cause;size:32;not null;default:''" json:"kbRootCause"`
	KBNote      string     `gorm:"column:kb_note;type:text" json:"kbNote,omitempty"`
	KBBy        string     `gorm:"column:kb_by;size:64;not null;default:''" json:"kbBy,omitempty"`
	KBAt        *time.Time `gorm:"column:kb_at" json:"kbAt,omitempty"`
	// AlertCount:收敛进这张单子的告警条数(trigger = alert 时 ≥ 1)。
	AlertCount int `gorm:"not null;default:0" json:"alertCount"`
	// ReleaseID:L3 转入的发布单。
	ReleaseID int64 `gorm:"not null;default:0" json:"releaseId,omitempty"`
	// 外发通知与升级(#289):PagedAt 非空 = 已通知值班人;PageLevel 0 主值班 / 1 二线 / 2 DBA 负责人;认领后停止升级。
	PageLevel   int        `gorm:"not null;default:0" json:"pageLevel"`
	PagedAt     *time.Time `gorm:"index:idx_incident_paging,priority:1" json:"pagedAt,omitempty"`
	AckedBy     int64      `gorm:"not null;default:0" json:"ackedBy,omitempty"`
	AckedByName string     `gorm:"size:64;not null;default:''" json:"ackedByName,omitempty"`
	AckedAt     *time.Time `gorm:"index:idx_incident_paging,priority:2" json:"ackedAt,omitempty"`
	CreatedAt   time.Time  `gorm:"index:idx_incident_conn,priority:2;index:idx_incident_status,priority:2" json:"createdAt"`
	UpdatedAt   time.Time  `json:"updatedAt"`
}

func (Incident) TableName() string { return "tbl_incident" }

// Incident.Status
const (
	IncidentDiagnosing = "diagnosing" // 诊断中:采集或 AI 推理还在跑
	IncidentPending    = "pending"    // 待处置:证据齐了,等人看
	IncidentRechecking = "rechecking" // 复检中:已止血,等自动复检(二期)
	IncidentClosed     = "closed"     // 已闭环
)

// IncidentPage 是一次外发通知(#289):发给谁、哪个渠道、成没成。私信卡片上「认领」按钮的令牌只存摘要。
// Channel:lark / telegram(私信)、lark-group(飞书群机器人)。
type IncidentPage struct {
	ID         int64     `gorm:"primaryKey;autoIncrement" json:"id"`
	IncidentID int64     `gorm:"not null;index:idx_incident_page_incident" json:"incidentId"`
	Level      int       `gorm:"not null;default:0" json:"level"`
	Reason     string    `gorm:"size:32;not null;default:''" json:"reason"`
	UserID     int64     `gorm:"not null;default:0" json:"userId"`
	UserName   string    `gorm:"size:64;not null;default:''" json:"userName"`
	Channel    string    `gorm:"size:16;not null" json:"channel"`
	TokenHash  string    `gorm:"size:64;not null;default:'';index:idx_incident_page_token" json:"-"`
	ChatID     string    `gorm:"size:128;not null;default:''" json:"-"`
	MessageID  string    `gorm:"size:128;not null;default:''" json:"-"`
	OK         bool      `gorm:"not null;default:false" json:"ok"`
	Error      string    `gorm:"size:300;not null;default:''" json:"error,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
}

func (IncidentPage) TableName() string { return "tbl_incident_page" }
