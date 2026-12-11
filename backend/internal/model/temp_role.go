package model

import "time"

// 临时角色授权的状态。
const (
	TempRolePending = "pending" // 申请中:审批单还没批(批准时改成 active;驳回 / 撤回时看审批单的状态)
	TempRoleActive  = "active"
	TempRoleExpired = "expired" // 清理任务标记;判定不依赖它,到期即失效
	TempRoleRevoked = "revoked" // 管理员撤销或本人放弃
	TempRoleMerged  = "merged"  // 续期申请批准后并进了原授权(原授权的结束时间往后延)
)

// TempRoleGrant 是一次临时角色授权(迁移 0082,#469):用户在 [StartsAt, EndsAt) 内额外持有 RoleID。
//
// 不写 tbl_role_member:永久成员与临时授权分开。它只并进这个人自己的有效角色(菜单、能力矩阵、标签范围),
// 不进「这个角色有哪些成员」—— 临时拿到的权限不让人成为审批人或收件人。
type TempRoleGrant struct {
	ID         int64      `gorm:"primaryKey;autoIncrement" json:"id"`
	UserID     int64      `gorm:"index:idx_temp_role_user,priority:1;not null" json:"userId"`
	RoleID     int64      `gorm:"index:idx_temp_role_role;not null" json:"roleId"`
	StartsAt   time.Time  `gorm:"not null" json:"startsAt"`
	EndsAt     time.Time  `gorm:"index:idx_temp_role_ends,priority:2;not null" json:"endsAt"`
	Status     string     `gorm:"size:16;index:idx_temp_role_user,priority:2;index:idx_temp_role_ends,priority:1;not null;default:active" json:"status"`
	ApprovalID int64      `gorm:"not null;default:0" json:"approvalId"`
	Approver   string     `gorm:"size:128;not null;default:''" json:"approver"`
	Reason     string     `gorm:"size:512;not null;default:''" json:"reason"`
	Days       int        `gorm:"not null;default:0" json:"days"`    // 申请的天数(迁移 0084)
	RenewOf    int64      `gorm:"not null;default:0" json:"renewOf"` // 续期时指回被续的那一条
	RevokedAt  *time.Time `json:"revokedAt,omitempty"`
	RevokedBy  string     `gorm:"size:128;not null;default:''" json:"revokedBy,omitempty"`
	RemindedAt *time.Time `json:"remindedAt,omitempty"` // 到期前提醒过(迁移 0085)
	CreatedAt  time.Time  `json:"createdAt"`
	UpdatedAt  time.Time  `json:"updatedAt"`
}

func (TempRoleGrant) TableName() string { return "tbl_temp_role_grant" }

// InEffect 说明这条授权此刻是否生效:状态是 active 且 now 在起止之间。
func (g *TempRoleGrant) InEffect(now time.Time) bool {
	return g.Status == TempRoleActive && !now.Before(g.StartsAt) && now.Before(g.EndsAt)
}
