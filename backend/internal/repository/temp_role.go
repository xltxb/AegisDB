package repository

import (
	"time"

	"aegisdb/internal/model"
)

// ActiveTempRoleIDs 是 userID 此刻生效的临时角色(#469):状态 active 且 now 在起止之间。
// 只看时间,不等清理任务把过期的标成 expired —— 到点就失效。
func (r *Repo) ActiveTempRoleIDs(userID int64, now time.Time) ([]int64, error) {
	var ids []int64
	// 只认角色此刻仍可申请的:角色被关掉可申请(或变得不合格、被删)时生效中的会被撤销,但批准与角色变化之间的
	// 时间差里批下来的、以及删除角色后残留的,靠这一条兜住。
	err := r.db.Model(&model.TempRoleGrant{}).
		Where("user_id = ? AND status = ? AND starts_at <= ? AND ends_at > ?", userID, model.TempRoleActive, now, now).
		Where("role_id IN (?)", r.db.Model(&model.Role{}).Select("id").Where("requestable = ?", true)).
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

// TempRolesEndedBy 是状态仍是 active、但已到期的临时角色(等清理任务标成 expired)。
func (r *Repo) TempRolesEndedBy(now time.Time) ([]model.TempRoleGrant, error) {
	var out []model.TempRoleGrant
	err := r.db.Where("status = ? AND ends_at <= ?", model.TempRoleActive, now).Order("id asc").Limit(1000).Find(&out).Error
	return out, err
}

// MarkTempRoleExpired 把一条到期的标成 expired;只改仍是 active 的(多副本 / 刚被撤销时不重复)。
func (r *Repo) MarkTempRoleExpired(id int64) (int64, error) {
	res := r.db.Model(&model.TempRoleGrant{}).Where("id = ? AND status = ?", id, model.TempRoleActive).Update("status", model.TempRoleExpired)
	return res.RowsAffected, res.Error
}

// TempRolesEndingBefore 是在 (now, by] 之间到期、还没提醒过的生效中临时角色。
func (r *Repo) TempRolesEndingBefore(now, by time.Time) ([]model.TempRoleGrant, error) {
	var out []model.TempRoleGrant
	err := r.db.Where("status = ? AND reminded_at IS NULL AND ends_at > ? AND ends_at <= ? AND starts_at <= ?",
		model.TempRoleActive, now, by, now).Order("id asc").Limit(1000).Find(&out).Error
	return out, err
}

// MarkTempRoleReminded 记下已提醒;只改还没提醒过的(多副本不重复提醒)。
func (r *Repo) MarkTempRoleReminded(id int64, at time.Time) (int64, error) {
	res := r.db.Model(&model.TempRoleGrant{}).Where("id = ? AND reminded_at IS NULL", id).Update("reminded_at", at)
	return res.RowsAffected, res.Error
}

// ListTempRoleGrants 列出临时角色授权(新的在前),不含申请中与并进去的续期记录;status 为空时不筛。
func (r *Repo) ListTempRoleGrants(status string, limit int) ([]model.TempRoleGrant, error) {
	q := r.db.Where("status NOT IN ?", []string{model.TempRolePending, model.TempRoleMerged})
	if status != "" {
		q = q.Where("status = ?", status)
	}
	var out []model.TempRoleGrant
	err := q.Order("id desc").Limit(limit).Find(&out).Error
	return out, err
}

// ActiveTempRoleGrants 是此刻生效中的全部临时角色(复核用)。
func (r *Repo) ActiveTempRoleGrants(now time.Time) ([]model.TempRoleGrant, error) {
	var out []model.TempRoleGrant
	err := r.db.Where("status = ? AND starts_at <= ? AND ends_at > ?", model.TempRoleActive, now, now).
		Where("role_id IN (?)", r.db.Model(&model.Role{}).Select("id").Where("requestable = ?", true)). // 与 ActiveTempRoleIDs 同一口径
		Order("ends_at asc").Find(&out).Error
	return out, err
}

// LastAuditAtByActor 是每个人最近一次某类审计事件(login / exec)的时间。
func (r *Repo) LastAuditAtByActor(eventType string) (map[int64]time.Time, error) {
	var rows []struct {
		ActorID int64
		At      time.Time
	}
	err := r.db.Model(&model.AuditLog{}).Select("actor_id, MAX(occurred_at) AS at").
		Where("event_type = ? AND actor_id > 0", eventType).Group("actor_id").Scan(&rows).Error
	out := make(map[int64]time.Time, len(rows))
	for _, x := range rows {
		out[x.ActorID] = x.At
	}
	return out, err
}

// RevokeActiveTempRolesOf 结束某人某角色所有还没结束的临时授权。
func (r *Repo) RevokeActiveTempRolesOf(userID, roleID int64, by string, now time.Time) (int64, error) {
	res := r.db.Model(&model.TempRoleGrant{}).
		Where("user_id = ? AND role_id = ? AND status = ? AND ends_at > ?", userID, roleID, model.TempRoleActive, now).
		Updates(map[string]any{"status": model.TempRoleRevoked, "revoked_at": now, "revoked_by": by})
	return res.RowsAffected, res.Error
}

// ActiveQueryGrantsAll 是全部状态为 active 的查询授权(复核用,不设条数上限)。
func (r *Repo) ActiveQueryGrantsAll() ([]model.QueryGrant, error) {
	var out []model.QueryGrant
	err := r.db.Where("status = ?", "active").Order("id asc").Find(&out).Error
	return out, err
}
