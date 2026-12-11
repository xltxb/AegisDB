package service

// 权限申请自助化 · 角色的「可申请」与最长天数(#471)。
//
// 能被临时申请的角色要满足:不是平台管理员、不是审计员、不能审批、至少带一个标签。
//   - 管理员 / 审计员:自助拿到管理权或全量审计,不该有这条路;
//   - 能审批的角色:临时成员虽然不进审批链(MembersOfRole 不含他们),但「可审批」在别处也按角色判,一律不开;
//   - 没有标签:没有标签的角色实例范围不受限,申请到它就等于能访问全部实例。
// 已标可申请的角色之后变得不合格(清空标签、加上审批能力),自动取消可申请,并撤销它上面还没结束的临时授权。

import (
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
)

const (
	// SettingTempRoleMaxDays 是临时角色每次最长天数的全局上限(1–365,默认 30)。角色自己的上限不能超过它。
	SettingTempRoleMaxDays = "tempRole.maxDays"
	defaultTempRoleMaxDays = 30
)

// TempRoleMaxDaysCap 是当前的全局上限。
func (s *Services) TempRoleMaxDaysCap() int {
	return min(max(s.settingInt(SettingTempRoleMaxDays, defaultTempRoleMaxDays), 1), 365)
}

// tempRoleIneligible 说明这个角色为什么不能被临时申请;能申请时返回 nil。
func (s *Services) tempRoleIneligible(r *model.Role) error {
	switch {
	case r.Code == "admin" || r.Code == "audit" || r.Code == "owner":
		// owner 按角色代号拿到全员审计、审计导出与链校验(canSeeAllActivity、AuditSupervisor),与审计员同一类
		return apimsg.Errorf("%w: 平台管理员、审计员与 DBA 负责人角色不能被申请", ErrBadRequest)
	case r.CanApprove:
		return apimsg.Errorf("%w: 能审批的角色不能被申请", ErrBadRequest)
	}
	_, unrestricted, err := s.Repo.TagsForRoles([]int64{r.ID})
	if err != nil {
		return err
	}
	if unrestricted {
		return apimsg.Errorf("%w: 没有标签的角色实例范围不受限,不能被申请;先给它设标签", ErrBadRequest)
	}
	return nil
}

// SetRoleRequestable 设置角色能不能被临时申请、每次最长几天。打开时校验角色合格、天数在 1 到全局上限之间。
func (s *Services) SetRoleRequestable(actor *model.User, roleID int64, requestable bool, maxDays int) (*model.Role, error) {
	r, err := s.Repo.GetRole(roleID)
	if err != nil || r == nil {
		return nil, ErrNotFound
	}
	if requestable {
		if err := s.tempRoleIneligible(r); err != nil {
			return nil, err
		}
		if cap := s.TempRoleMaxDaysCap(); maxDays < 1 || maxDays > cap {
			return nil, apimsg.Errorf("%w: 最长天数应在 1 到 %d 之间", ErrBadRequest, cap)
		}
	} else {
		maxDays = 0
	}
	if err := s.Repo.SetRoleRequestable(roleID, requestable, maxDays); err != nil {
		return nil, err
	}
	s.AuditRoleChange(actor, roleID, "requestable", map[string]any{"requestable": requestable, "maxDays": maxDays})
	if !requestable {
		s.revokeTempRolesOf(actor, r, "角色已不可申请")
	}
	r.Requestable, r.TempMaxDays = requestable, maxDays
	return r, nil
}

// EnforceTempRoleEligibility 在角色的标签或审批能力改过之后调用:它若标着可申请却已不合格,就取消可申请,
// 并撤销上面还没结束的临时授权。返回是否做了取消。
func (s *Services) EnforceTempRoleEligibility(actor *model.User, roleID int64) bool {
	r, err := s.Repo.GetRole(roleID)
	if err != nil || r == nil || !r.Requestable || s.tempRoleIneligible(r) == nil {
		return false
	}
	if err := s.Repo.SetRoleRequestable(roleID, false, 0); err != nil {
		return false
	}
	s.AuditRoleChange(actor, roleID, "requestable", map[string]any{"requestable": false, "reason": "角色已不合格"})
	s.revokeTempRolesOf(actor, r, "角色已不合格")
	return true
}

// revokeTempRolesOf 撤销角色上还没结束的临时授权并记审计。
func (s *Services) revokeTempRolesOf(actor *model.User, r *model.Role, why string) {
	by := "系统:" + why
	if actor != nil {
		by = actor.Name + "(" + why + ")"
	}
	n, err := s.Repo.RevokeActiveTempRolesOfRole(r.ID, by, time.Now())
	if err == nil && n > 0 {
		s.AuditRoleChange(actor, r.ID, "temp.revokeAll", map[string]any{"count": n, "reason": why})
	}
}
