package repository

import (
	"time"

	"aegisdb/internal/model"
)

// ActiveTempRoleIDs 是 userID 此刻生效的临时角色(#469):状态 active 且 now 在起止之间。
// 只看时间,不等清理任务把过期的标成 expired —— 到点就失效。
func (r *Repo) ActiveTempRoleIDs(userID int64, now time.Time) ([]int64, error) {
	var ids []int64
	err := r.db.Model(&model.TempRoleGrant{}).
		Where("user_id = ? AND status = ? AND starts_at <= ? AND ends_at > ?", userID, model.TempRoleActive, now, now).
		Order("role_id asc").Distinct().Pluck("role_id", &ids).Error
	return ids, err
}

// CreateTempRoleGrant 写一条临时角色授权。
func (r *Repo) CreateTempRoleGrant(g *model.TempRoleGrant) error { return r.db.Create(g).Error }

// TempRoleGrantsOf 列出一个人的临时角色授权(新的在前)。
func (r *Repo) TempRoleGrantsOf(userID int64) ([]model.TempRoleGrant, error) {
	var out []model.TempRoleGrant
	err := r.db.Where("user_id = ?", userID).Order("id desc").Find(&out).Error
	return out, err
}
