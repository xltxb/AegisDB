package model

import "time"

// Alert 是监控系统推来的一条告警(.scratch/ai-incident/PRD-phase3.md)。
//
// (来源, 指纹) 唯一:同一条告警重复 firing 只累计次数、刷新时间;resolved 记下结束时间。
// 匹配到网关实例的 critical 告警会自动发起诊断(或收敛进同一实例 10 分钟内未闭环的诊断单)。
type Alert struct {
	ID          int64  `gorm:"primaryKey;autoIncrement" json:"id"`
	Source      string `gorm:"size:16;not null;uniqueIndex:uk_alert_fp,priority:1" json:"source"` // alertmanager | webhook
	Fingerprint string `gorm:"size:64;not null;uniqueIndex:uk_alert_fp,priority:2" json:"fingerprint"`
	Name        string `gorm:"size:128;not null" json:"name"`
	// Severity:critical / warning / info(由来源的标签归一)。
	Severity string `gorm:"size:16;not null;index:idx_alert_status,priority:2" json:"severity"`
	// Status:firing / resolved。
	Status string `gorm:"size:16;not null;index:idx_alert_status,priority:1" json:"status"`
	// ConnectionID:匹配到的网关实例;0 = 未关联(照样入库,不发起诊断)。InstanceHint 是告警里原样的实例线索。
	ConnectionID int64  `gorm:"not null;default:0;index:idx_alert_conn" json:"connectionId"`
	InstanceName string `gorm:"size:64;not null;default:''" json:"instanceName"`
	InstanceHint string `gorm:"size:255;not null;default:''" json:"instanceHint"`
	// MatchedBy:name / hostport / host / ""(未关联)。
	MatchedBy   string `gorm:"size:16;not null;default:''" json:"matchedBy"`
	Summary     string `gorm:"type:text" json:"summary"`
	Description string `gorm:"type:text" json:"description"`
	Labels      string `gorm:"type:text" json:"-"`
	// IncidentID:收敛进的诊断单;0 = 还没有。
	IncidentID int64 `gorm:"not null;default:0;index:idx_alert_incident" json:"incidentId"`
	// Count:收到几次(同一指纹重复推送)。
	Count         int        `gorm:"not null;default:1" json:"count"`
	StartsAt      *time.Time `json:"startsAt,omitempty"`
	EndsAt        *time.Time `json:"endsAt,omitempty"`
	SilencedUntil *time.Time `json:"silencedUntil,omitempty"`
	APIClientID   int64      `gorm:"not null;default:0" json:"apiClientId"`
	CreatedAt     time.Time  `gorm:"index:idx_alert_created" json:"createdAt"`
	UpdatedAt     time.Time  `json:"updatedAt"`
}

func (Alert) TableName() string { return "tbl_alert" }

// Alert.Status / Severity
const (
	AlertFiring   = "firing"
	AlertResolved = "resolved"
)
