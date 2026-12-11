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

// SetRoleRequestable 改角色的「可申请」与最长天数。
func (r *Repo) SetRoleRequestable(roleID int64, requestable bool, maxDays int) error {
	return r.db.Model(&model.Role{}).Where("id = ?", roleID).
		Updates(map[string]any{"requestable": requestable, "temp_max_days": maxDays}).Error
}

// RevokeActiveTempRolesOfRole 撤销一个角色上所有还没结束的临时授权(角色不再可申请时),返回撤销了几条。
func (r *Repo) RevokeActiveTempRolesOfRole(roleID int64, by string, now time.Time) (int64, error) {
	res := r.db.Model(&model.TempRoleGrant{}).
		Where("role_id = ? AND status = ? AND ends_at > ?", roleID, model.TempRoleActive, now).
		Updates(map[string]any{"status": model.TempRoleRevoked, "revoked_at": now, "revoked_by": by})
	return res.RowsAffected, res.Error
}

// GetTempRoleGrant 取一条临时角色授权(含申请中的)。
func (r *Repo) GetTempRoleGrant(id int64) (*model.TempRoleGrant, error) {
	var g model.TempRoleGrant
	if err := r.db.First(&g, id).Error; err != nil {
		return nil, err
	}
	return &g, nil
}

// UpdateTempRoleGrant 改一条临时角色授权的若干列。
func (r *Repo) UpdateTempRoleGrant(id int64, cols map[string]any) error {
	return r.db.Model(&model.TempRoleGrant{}).Where("id = ?", id).Updates(cols).Error
}

// DeleteTempRoleGrant 删掉一条(只用于建审批单失败时回退申请)。
func (r *Repo) DeleteTempRoleGrant(id int64) error {
	return r.db.Delete(&model.TempRoleGrant{}, id).Error
}

// PendingTempRoleRequest 是 userID 对 roleID 还在待审批的那张申请单;没有时返回 (nil, nil)。
// 看的是审批单的状态,不是授权行的:驳回 / 撤回不回写授权行。
func (r *Repo) PendingTempRoleRequest(userID, roleID int64) (*model.Approval, error) {
	var ap model.Approval
	err := r.db.Where("status = ? AND temp_role_grant_id IN (?)", model.StatusPending,
		r.db.Model(&model.TempRoleGrant{}).Select("id").Where("user_id = ? AND role_id = ? AND status = ?", userID, roleID, model.TempRolePending)).
		Order("id desc").First(&ap).Error
	if IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ap, nil
}
