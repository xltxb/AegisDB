package service

// 临时角色的撤销、放弃、到期清理与提醒,以及管理员列表(#475)。

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/chat"
	"aegisdb/internal/model"
)

// RevokeTempRole 平台管理员撤销一条还没结束的临时角色,立即失效。
func (s *Services) RevokeTempRole(actor *model.User, grantID int64, reason string) error {
	return s.endTempRole(actor, grantID, false, reason)
}

// RelinquishTempRole 申请人自己提前放弃一条临时角色。
func (s *Services) RelinquishTempRole(u *model.User, grantID int64) error {
	return s.endTempRole(u, grantID, true, "")
}

func (s *Services) endTempRole(actor *model.User, grantID int64, self bool, reason string) error {
	if actor == nil {
		return ErrForbidden
	}
	g, err := s.Repo.GetTempRoleGrant(grantID)
	if err != nil || (self && g.UserID != actor.ID) {
		return ErrNotFound
	}
	if !self && !s.IsAdmin(actor) {
		return ErrForbidden
	}
	if g.Status != model.TempRoleActive || !time.Now().Before(g.EndsAt) {
		return apimsg.Errorf("%w: 这条临时角色已经结束", ErrBadRequest)
	}
	by := actor.Name
	if self {
		by += "(本人放弃)"
	} else if reason != "" {
		by = fitRunes(actor.Name+":"+reason, 128)
	}
	now := time.Now()
	// 同一人同一角色的生效记录一并结束:并发申请偶尔会批下两条,只结束一条等于没收回。
	if _, err := s.Repo.RevokeActiveTempRolesOf(g.UserID, g.RoleID, fitRunes(by, 128), now); err != nil {
		return err
	}
	role, _ := s.Repo.GetRole(g.RoleID)
	user, _ := s.Repo.GetUserByID(g.UserID)
	roleCode, roleName, email := strconv.FormatInt(g.RoleID, 10), "", strconv.FormatInt(g.UserID, 10)
	if role != nil {
		roleCode, roleName = role.Code, role.Name
	}
	if user != nil {
		email = user.Email
	}
	verb := "temprole.revoke"
	if self {
		verb = "temprole.relinquish"
	}
	s.auditAdminAction(actor, verb+" role="+roleCode+" user="+email+" grant="+strconv.FormatInt(g.ID, 10))
	if !self {
		s.notify(g.UserID, model.NotifTempRoleRevoked, apimsg.T("临时角色已被撤销"),
			apimsg.Sprintf("%s 撤销了你的临时角色「%s」,即刻失效。", actor.Name, roleName), "")
	}
	return nil
}

// SweepTempRoles 是每分钟跑一次的清理:到期的标成 expired 并记审计(判定本来就按时间失效,这一步只为记账);
// 一天内到期、还没提醒过的,提醒申请人(站内通知;绑定了聊天账号的再私信一张卡片)。返回(过期几条, 提醒几条)。
func (s *Services) SweepTempRoles(now time.Time) (expired, reminded int) {
	ended, err := s.Repo.TempRolesEndedBy(now)
	if err != nil {
		slog.Warn("temp role sweep: list ended", "err", err)
	}
	for i := range ended {
		g := &ended[i]
		if n, err := s.Repo.MarkTempRoleExpired(g.ID); err != nil || n == 0 {
			continue // 别的副本先标了,或者刚被撤销
		}
		expired++
		user, _ := s.Repo.GetUserByID(g.UserID)
		if user == nil {
			user = &model.User{ID: g.UserID, Name: "(已删除用户)"}
		}
		roleCode := strconv.FormatInt(g.RoleID, 10)
		if r, _ := s.Repo.GetRole(g.RoleID); r != nil {
			roleCode = r.Code
		}
		s.recordAuditFrom(model.AuditSourceSystem, user, "系统 · 临时角色到期", nil,
			"temprole.expire role="+roleCode+" grant="+strconv.FormatInt(g.ID, 10), model.RiskLow, model.ResultExecuted, "", "")
	}

	soon, err := s.Repo.TempRolesEndingBefore(now, now.Add(24*time.Hour))
	if err != nil {
		slog.Warn("temp role sweep: list ending", "err", err)
	}
	for i := range soon {
		g := &soon[i]
		if n, err := s.Repo.MarkTempRoleReminded(g.ID, now); err != nil || n == 0 {
			continue // 别的副本先提醒了
		}
		reminded++
		roleName := ""
		if r, _ := s.Repo.GetRole(g.RoleID); r != nil {
			roleName = r.Name
		}
		at := g.EndsAt.Format("2006-01-02 15:04")
		s.notify(g.UserID, model.NotifTempRoleExpiring, apimsg.T("临时角色即将到期"),
			apimsg.Sprintf("你的临时角色「%s」将于 %s 到期。还需要的话,可以在「我的临时角色」里申请续期。", roleName, at), "")
		s.remindTempRoleByChat(g, roleName, at)
	}
	return expired, reminded
}

// remindTempRoleByChat 给绑定了聊天账号的申请人私信一张只读卡片(没有令牌,只有「查看详情」)。
func (s *Services) remindTempRoleByChat(g *model.TempRoleGrant, roleName, at string) {
	lang := s.cardLang()
	title, label := "临时角色即将到期", "到期时间"
	if lang == "en" {
		title, label = "Temporary role expiring soon", "Expires at"
	}
	url := ""
	if base := s.consoleBase(); base != "" {
		url = base + "/#/temp-roles"
	}
	for _, ch := range chat.Channels {
		b := s.ChatBindingOf(g.UserID, ch)
		t := s.chatTransport(ch)
		if b == nil || t == nil {
			continue
		}
		card := chat.Card{Title: title + " · " + roleName, Risk: "mid", Lang: lang, DetailURL: url,
			Fields: []chat.Field{{Label: label, Value: at}}}
		ctx, cancel := context.WithTimeout(context.Background(), chatCallTimeout)
		if _, err := t.Send(ctx, b.AccountID, card); err != nil {
			slog.Warn("temp role reminder: send failed", "grant", g.ID, "channel", ch, "err", err)
		}
		cancel()
	}
}

// consoleBase 是控制台地址(notify.consoleURL,去掉末尾的 /);没配时为空。
func (s *Services) consoleBase() string {
	return strings.TrimRight(strings.TrimSpace(s.settingString("notify.consoleURL", "")), "/")
}

// RunTempRoleSweep 每分钟清理一次。main.go 起一个 goroutine 挂着它。
func (s *Services) RunTempRoleSweep(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			s.SweepTempRoles(now)
		}
	}
}

// TempRoleRow 是管理员列表里的一行。
type TempRoleRow struct {
	model.TempRoleGrant
	UserName string `json:"userName"`
	Email    string `json:"email"`
	RoleName string `json:"roleName"`
	ApNo     string `json:"apNo"`
}

// ListTempRoles 列出临时角色授权(管理员看),status 为空时不筛;不含还在申请中的与并进去的续期记录。
func (s *Services) ListTempRoles(status string) ([]TempRoleRow, error) {
	gs, err := s.Repo.ListTempRoleGrants(status, 500)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	out := make([]TempRoleRow, 0, len(gs))
	for i := range gs {
		row := TempRoleRow{TempRoleGrant: gs[i]}
		if row.Status == model.TempRoleActive && !now.Before(row.EndsAt) {
			row.Status = model.TempRoleExpired
		}
		if u, _ := s.Repo.GetUserByID(row.UserID); u != nil {
			row.UserName, row.Email = u.Name, u.Email
		}
		if r, _ := s.Repo.GetRole(row.RoleID); r != nil {
			row.RoleName = r.Name
		}
		if row.ApprovalID > 0 {
			if ap, _ := s.Repo.GetApproval(row.ApprovalID); ap != nil {
				row.ApNo = ap.ApNo
			}
		}
		out = append(out, row)
	}
	return out, nil
}
