package service

// 权限申请自助化 · 申请与审批(#473)。
//
// 申请先作为一行 status = pending 的临时授权写下(Days = 申请的天数),再建一张 temprole 类型的审批单指回它。
//   - 审批人:平台管理员(申请人自己除外),不走默认审批链;批的时候再核一次此人仍是平台管理员。
//   - 申请人不能批自己的申请,不受全局「允许自审批」开关影响 —— 自己给自己加权限,正是这条流程要挡的。
//   - 批准之前(precheck)再核对一遍:角色仍可申请且合格、天数仍在上限内、申请人还没持有这个角色。
//     核不过就不让批,审批人看到原因 —— 不能出现「批准了、却没生效」的单子。
//   - 批准即生效(after):从批准那一刻起算 Days 天。驳回 / 撤回不动这一行:它停在 pending,不生效,
//     界面按审批单的状态说它的去向。

import (
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
)

const tempRoleReasonMax = 512

// RequestableRole 是申请页上的一个可申请角色。
type RequestableRole struct {
	ID          int64    `json:"id"`
	Code        string   `json:"code"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	MaxDays     int      `json:"maxDays"` // 角色上限与全局上限取小
	Tags        []string `json:"tags"`
	Held        bool     `json:"held"`    // 调用者已经持有(永久或临时生效中)
	Pending     bool     `json:"pending"` // 调用者已有一张待审批的申请
}

// RequestableRolesFor 列出可申请的角色,并标出调用者已持有的、已在申请中的。
// ownTagsOverride 为真表示调用者自己设了标签:以他的为准,角色带的实例范围对他不起作用(申请页要写明)。
func (s *Services) RequestableRolesFor(u *model.User) (roles []RequestableRole, ownTagsOverride bool, err error) {
	all, err := s.Repo.ListRoles()
	if err != nil {
		return nil, false, err
	}
	held := s.Repo.EffectiveRoleIDs(u)
	capDays := s.TempRoleMaxDaysCap()
	roles = []RequestableRole{}
	for i := range all {
		r := &all[i]
		if !r.Requestable || s.tempRoleIneligible(r) != nil {
			continue
		}
		tags := s.Repo.TagsForRole(r.ID)
		pending, _ := s.Repo.PendingTempRoleRequest(u.ID, r.ID)
		roles = append(roles, RequestableRole{ID: r.ID, Code: r.Code, Name: r.Name, Description: r.Description,
			MaxDays: min(r.TempMaxDays, capDays), Tags: tags, Held: slices.Contains(held, r.ID), Pending: pending != nil})
	}
	own, _ := s.Repo.TagsForUser(u.ID)
	return roles, len(own) > 0, nil
}

// checkTempRoleTarget 核对「userID 申请 roleID 共 days 天」此刻是否成立。提交申请与批准之前各核一次。
// renewOf 不为空表示这是续期:不查「已持有」(续的就是它),改查被续的那条仍在生效、确是此人此角色的。
func (s *Services) checkTempRoleTarget(userID int64, role *model.Role, days int, renewOf *model.TempRoleGrant) error {
	if !role.Requestable {
		return apimsg.Errorf("%w: 角色「%s」不能申请", ErrBadRequest, role.Name)
	}
	if err := s.tempRoleIneligible(role); err != nil {
		return err
	}
	if maxDays := min(role.TempMaxDays, s.TempRoleMaxDaysCap()); days < 1 || days > maxDays {
		return apimsg.Errorf("%w: 天数应在 1 到 %d 之间", ErrBadRequest, maxDays)
	}
	if renewOf != nil {
		if renewOf.UserID != userID || renewOf.RoleID != role.ID || !renewOf.InEffect(time.Now()) {
			return apimsg.Errorf("%w: 要续期的临时角色已经结束,请重新申请", ErrBadRequest)
		}
		return nil
	}
	u, err := s.Repo.GetUserByID(userID)
	if err != nil {
		return ErrNotFound
	}
	if slices.Contains(s.Repo.EffectiveRoleIDs(u), role.ID) {
		return apimsg.Errorf("%w: 已经持有角色「%s」", ErrBadRequest, role.Name)
	}
	return nil
}

// ApplyTempRole 提交一次临时角色申请,建审批单。
func (s *Services) ApplyTempRole(u *model.User, roleID int64, days int, reason string) (*model.Approval, error) {
	return s.applyTempRole(u, roleID, days, reason, nil)
}

// RenewTempRole 申请续期一条生效中的临时角色(#475):同样建审批单,批准后从原到期时间往后延 days 天。
func (s *Services) RenewTempRole(u *model.User, grantID int64, days int, reason string) (*model.Approval, error) {
	if u == nil {
		return nil, ErrForbidden
	}
	g, err := s.Repo.GetTempRoleGrant(grantID)
	if err != nil || g.UserID != u.ID {
		return nil, ErrNotFound
	}
	return s.applyTempRole(u, g.RoleID, days, reason, g)
}

func (s *Services) applyTempRole(u *model.User, roleID int64, days int, reason string, renewOf *model.TempRoleGrant) (*model.Approval, error) {
	if u == nil || u.Kind == model.UserKindService {
		return nil, ErrForbidden
	}
	role, err := s.Repo.GetRole(roleID)
	if err != nil || role == nil {
		return nil, ErrNotFound
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, apimsg.Errorf("%w: 请填写申请理由", ErrBadRequest)
	}
	if len([]rune(reason)) > tempRoleReasonMax {
		return nil, apimsg.Errorf("%w: 申请理由不能超过 %d 个字", ErrBadRequest, tempRoleReasonMax)
	}
	if err := s.checkTempRoleTarget(u.ID, role, days, renewOf); err != nil {
		return nil, err
	}
	if ap, err := s.Repo.PendingTempRoleRequest(u.ID, role.ID); err != nil {
		return nil, err
	} else if ap != nil {
		return nil, apimsg.Errorf("%w: 你对角色「%s」已有一张待审批的申请 %s,请等它处理完或先撤回", ErrBadRequest, role.Name, ap.ApNo)
	}
	steps := s.tempRoleApprovers(u.ID)
	if len(steps) == 0 {
		return nil, apimsg.Errorf("%w: 没有其他平台管理员可以审批这张申请", ErrBadRequest)
	}

	g := &model.TempRoleGrant{UserID: u.ID, RoleID: role.ID, Status: model.TempRolePending, Days: days, Reason: reason,
		StartsAt: time.Now(), EndsAt: time.Now()} // 起止在批准时才定;pending 不生效
	code := model.ApTempRoleApply
	if renewOf != nil {
		g.RenewOf, code = renewOf.ID, model.ApTempRoleRenew
	}
	if err := s.Repo.CreateTempRoleGrant(g); err != nil {
		return nil, err
	}
	ref := model.NewRuleRef(code, "role", role.Name, "days", strconv.Itoa(days), "reason", reason)
	ap := &model.Approval{
		ApNo: s.nextApNo(), Command: model.RenderApText(ref), CommandRef: ref, Keyword: "TEMP-ROLE",
		InitiatorID: u.ID, Initiator: u.Name, Reason: reason,
		// 高风险:批下来的是一段时间里这个角色的全部权限(菜单、能力、实例范围)
		RiskLevel: model.RiskHigh, Status: model.StatusPending, AuditID: s.nextAuditID(),
		TempRoleGrantID: g.ID,
	}
	steps[0].Status = "active"
	if err := s.Repo.CreateApproval(ap, steps); err != nil {
		_ = s.Repo.DeleteTempRoleGrant(g.ID)
		slog.Error("临时角色申请建单失败", "grant", g.ID, "err", err)
		return nil, err
	}
	_ = s.Repo.UpdateTempRoleGrant(g.ID, map[string]any{"approval_id": ap.ID})
	s.recordAudit(u, nil, ap.Command, model.RiskHigh, model.ResultPending, ap.ApNo, "intercept")
	s.Webhook.SendLarkApproval(ap)
	s.queueChatCards(ap, false)
	return ap, nil
}

// tempRoleApprovers 是临时角色申请的审批链:平台管理员,申请人自己除外。
func (s *Services) tempRoleApprovers(initiatorID int64) []model.ApprovalStep {
	role, err := s.Repo.GetRoleByCode("admin")
	if err != nil || role == nil {
		return nil
	}
	members, _ := s.Repo.MembersOfRole(role.ID)
	var steps []model.ApprovalStep
	for _, m := range decidableApprovers(members) {
		if m.ID == initiatorID || m.Status != "active" {
			continue
		}
		steps = append(steps, model.ApprovalStep{StepOrder: len(steps) + 1, ApproverID: m.ID, Approver: m.Name, Status: "waiting"})
	}
	return steps
}

// tempRoleRequestOf 取一张临时角色审批单指向的申请与角色。
func (s *Services) tempRoleRequestOf(ap *model.Approval) (*model.TempRoleGrant, *model.Role, error) {
	g, err := s.Repo.GetTempRoleGrant(ap.TempRoleGrantID)
	if err != nil {
		return nil, nil, apimsg.Errorf("%w: 申请记录读不出来", ErrBadRequest)
	}
	role, err := s.Repo.GetRole(g.RoleID)
	if err != nil || role == nil {
		return nil, nil, apimsg.Errorf("%w: 申请的角色已不存在,请驳回", ErrBadRequest)
	}
	return g, role, nil
}

// precheckTempRoleApproval 在批准落库之前核对申请此刻仍成立。
func (s *Services) precheckTempRoleApproval(ap *model.Approval) error {
	g, role, err := s.tempRoleRequestOf(ap)
	if err != nil {
		return err
	}
	if g.Status != model.TempRolePending {
		return apimsg.Errorf("%w: 这张申请已经处理过", ErrBadRequest)
	}
	var renewOf *model.TempRoleGrant
	if g.RenewOf > 0 {
		if renewOf, err = s.Repo.GetTempRoleGrant(g.RenewOf); err != nil {
			return apimsg.Errorf("%w: 要续期的临时角色读不出来,请驳回", ErrBadRequest)
		}
	}
	if err := s.checkTempRoleTarget(g.UserID, role, g.Days, renewOf); err != nil {
		return apimsg.Errorf("%w(请驳回)", err)
	}
	return nil
}

// activateTempRole 在批准之后让临时角色生效:从此刻起算申请的天数。
func (s *Services) activateTempRole(ap *model.Approval, d decision) {
	approverName := d.ActorName
	g, role, err := s.tempRoleRequestOf(ap)
	if err != nil {
		slog.Error("临时角色申请已批准,生效失败", "apNo", ap.ApNo, "err", err)
		return
	}
	now := time.Now()
	ends := now.Add(time.Duration(g.Days) * 24 * time.Hour)
	var err2 error
	verb := "temprole.grant"
	if g.RenewOf > 0 {
		// 续期:原授权的结束时间往后延,清掉提醒;这条申请记成并进去了(留下延了哪一段)
		verb = "temprole.renew"
		orig, oerr := s.Repo.GetTempRoleGrant(g.RenewOf)
		if oerr != nil {
			err2 = oerr
		} else {
			from := orig.EndsAt
			ends = from.Add(time.Duration(g.Days) * 24 * time.Hour)
			if err2 = s.Repo.UpdateTempRoleGrant(orig.ID, map[string]any{"ends_at": ends, "reminded_at": nil}); err2 == nil {
				err2 = s.Repo.UpdateTempRoleGrant(g.ID, map[string]any{"status": model.TempRoleMerged, "starts_at": from,
					"ends_at": ends, "approver": fitRunes(approverName, 128)})
			}
		}
	} else {
		err2 = s.Repo.UpdateTempRoleGrant(g.ID, map[string]any{"status": model.TempRoleActive, "starts_at": now,
			"ends_at": ends, "approver": fitRunes(approverName, 128)})
	}
	if err := err2; err != nil {
		slog.Error("临时角色申请已批准,生效失败", "apNo", ap.ApNo, "err", err)
		s.notify(ap.InitiatorID, model.NotifExecFailed, apimsg.T("临时角色未能生效"),
			apimsg.Sprintf("申请 %s 已批准,但生效时失败:%s", ap.ApNo, err.Error()), ap.ApNo)
		return
	}
	u, uerr := s.Repo.GetUserByID(g.UserID)
	actor, aerr := s.Repo.GetUserByID(d.ActorID)
	if uerr == nil && aerr == nil {
		s.auditAdminAction(actor, verb+" role="+role.Code+" user="+u.Email+" ap="+ap.ApNo+
			" until="+ends.Format("2006-01-02 15:04"))
	}
}

// MyTempRole 是「我的临时角色」里的一行。Status 是给人看的去向:pending / active / expired / revoked /
// rejected / cancelled(后两种来自审批单)。
type MyTempRole struct {
	ID       int64     `json:"id"`
	RoleID   int64     `json:"roleId"`
	RoleName string    `json:"roleName"`
	Days     int       `json:"days"`
	Status   string    `json:"status"`
	StartsAt time.Time `json:"startsAt"`
	EndsAt   time.Time `json:"endsAt"`
	ApNo     string    `json:"apNo"`
	Reason   string    `json:"reason"`
	Approver string    `json:"approver"`
}

// MyTempRoles 列出调用者的临时角色申请与授权(新的在前)。
func (s *Services) MyTempRoles(u *model.User) ([]MyTempRole, error) {
	gs, err := s.Repo.TempRoleGrantsOf(u.ID)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	out := make([]MyTempRole, 0, len(gs))
	for i := range gs {
		g := &gs[i]
		v := MyTempRole{ID: g.ID, RoleID: g.RoleID, Days: g.Days, Status: g.Status, StartsAt: g.StartsAt, EndsAt: g.EndsAt,
			Reason: g.Reason, Approver: g.Approver}
		if r, err := s.Repo.GetRole(g.RoleID); err == nil && r != nil {
			v.RoleName = r.Name
		}
		if g.ApprovalID > 0 {
			if ap, err := s.Repo.GetApproval(g.ApprovalID); err == nil && ap != nil {
				v.ApNo = ap.ApNo
				if g.Status == model.TempRolePending {
					switch ap.Status {
					case model.StatusRejected, model.StatusExpired:
						v.Status = "rejected"
					case model.StatusCancelled:
						v.Status = "cancelled"
					}
				}
			}
		}
		if v.Status == model.TempRoleActive && !now.Before(g.EndsAt) {
			v.Status = model.TempRoleExpired // 清理任务还没跑:到点就算过期
		}
		out = append(out, v)
	}
	return out, nil
}

// CancelTempRoleRequest 申请人撤回自己还在等审批的申请(走审批单的撤回)。
func (s *Services) CancelTempRoleRequest(u *model.User, grantID int64) error {
	g, err := s.Repo.GetTempRoleGrant(grantID)
	if err != nil || g.UserID != u.ID || g.ApprovalID == 0 || g.Status != model.TempRolePending {
		return ErrNotFound
	}
	return s.CancelApproval(u, g.ApprovalID)
}
