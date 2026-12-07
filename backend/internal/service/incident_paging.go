package service

// 告警外发通知、认领与超时升级(#289 第二批)。
//
// 什么时候通知:
//   - 告警触发的诊断单跑完第一轮(根因、处置级别;有 L2 止血方案时标题写「止血待确认」)—— 只此一次,
//     之后收敛进来的告警不再通知;人手发起的诊断不通知(发起的人就在页面前)。
//   - 止血后自动复检未通过:从主值班重新开始通知,清掉之前的认领。
//
// 通知谁:单子所在实例的分层对应的排班(oncall.go)。第 0 级主值班、第 1 级二线、第 2 级全部 DBA 负责人。
// 每一级:给这一级的每个人在每个绑定了账号的聊天渠道私信一张带「认领」按钮的卡片,同时(配了的话)往飞书群机器人
// 发一张卡片并 @ 他们。这一级没人可通知也照常往上升级,时间轴里写明。
//
// 升级:SweepIncidentPaging 每半分钟看一次,通知后 oncall.escalateMinutes(默认 10)分钟没人认领、单子没闭环,
// 就通知下一级;最多到第 2 级。认领(控制台按钮或卡片按钮)、执行止血、闭环都让升级停下。
// 推到下一级用条件更新抢(MarkIncidentPaged),多副本时只有一个副本发。

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"aegisdb/internal/chat"
	"aegisdb/internal/model"
)

const (
	SettingPageEnabled     = "oncall.pageEnabled"
	SettingEscalateMinutes = "oncall.escalateMinutes"

	pageMaxLevel = 2
)

// PageEnabled:外发通知总开关(默认开;没有排班、没配渠道时本来就什么都不发)。
func (s *Services) PageEnabled() bool { return s.settingBool(SettingPageEnabled, true) }

func (s *Services) escalateAfter() time.Duration {
	return time.Duration(min(max(s.settingInt(SettingEscalateMinutes, 10), 1), 120)) * time.Minute
}

var pageLevelText = map[int]string{0: "主值班", 1: "二线", 2: "DBA 负责人"}

// pageTargets:第 level 级要通知的人(已去重、在职)。
func (s *Services) pageTargets(in *model.Incident, level int) ([]model.User, string) {
	var ids []int64
	note := ""
	switch level {
	case 0, 1:
		conn, _ := s.Repo.GetConnection(in.ConnectionID)
		var now *OnCallNow
		if conn != nil {
			now = s.OnCallForConnection(conn)
		}
		if now == nil {
			return nil, "这个实例的分层没有值班排班"
		}
		p := now.Primary
		if level == 1 {
			p = now.Secondary
		}
		if p != nil {
			ids = append(ids, p.UserID)
		}
		if len(now.Notes) > 0 {
			note = strings.Join(now.Notes, ";")
		}
	default:
		role, err := s.Repo.GetRoleByCode("owner")
		if err == nil && role != nil {
			members, _ := s.Repo.MembersOfRole(role.ID)
			for _, m := range members {
				ids = append(ids, m.ID)
			}
		}
	}
	var out []model.User
	seen := map[int64]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		if u, err := s.Repo.GetUserByID(id); err == nil && u != nil && u.Status == "active" {
			out = append(out, *u)
		}
	}
	return out, note
}

// maybePageAfterRun:告警触发的单子跑完第一轮后通知值班人(只通知一次)。
func (s *Services) maybePageAfterRun(id int64) {
	in, err := s.Repo.GetIncident(id)
	if err != nil || in.Trigger != "alert" || in.PagedAt != nil || in.Status == model.IncidentClosed || !s.PageEnabled() {
		return
	}
	if ok, _ := s.Repo.MarkIncidentPaged(id, -1, 0, time.Now()); !ok {
		return
	}
	s.notifyLevel(id, 0, "ready")
}

// pageAfterRecheckFailed:复检没过,从主值班重新通知。
func (s *Services) pageAfterRecheckFailed(id int64) {
	if !s.PageEnabled() {
		return
	}
	if err := s.Repo.ResetIncidentPaging(id, time.Now()); err != nil {
		return
	}
	s.notifyLevel(id, 0, "recheck_failed")
}

// SweepIncidentPaging:超时没人认领的往上升一级。
func (s *Services) SweepIncidentPaging() {
	if !s.PageEnabled() {
		return
	}
	list, err := s.Repo.IncidentsToEscalate(time.Now().Add(-s.escalateAfter()), pageMaxLevel)
	if err != nil {
		return
	}
	for _, in := range list {
		next := in.PageLevel + 1
		if ok, _ := s.Repo.MarkIncidentPaged(in.ID, in.PageLevel, next, time.Now()); ok {
			s.notifyLevel(in.ID, next, "escalate")
		}
	}
}

// notifyLevel 给第 level 级发通知,并在时间轴记一笔。
func (s *Services) notifyLevel(id int64, level int, reason string) {
	in, err := s.Repo.GetIncident(id)
	if err != nil {
		return
	}
	targets, note := s.pageTargets(in, level)
	sent := s.sendPages(in, level, reason, targets)
	names := make([]string, 0, len(targets))
	for _, u := range targets {
		names = append(names, u.Name)
	}
	who := pageLevelText[level]
	if len(names) > 0 {
		who += " " + strings.Join(names, "、")
	}
	text := map[string]string{"ready": "通知", "recheck_failed": "复检未通过,重新通知", "escalate": "无人认领,升级通知"}[reason] + who
	switch {
	case len(targets) == 0:
		text = map[string]string{"ready": "通知", "recheck_failed": "复检未通过,重新通知", "escalate": "升级"}[reason] + pageLevelText[level] + ":没人可通知"
	case len(sent) > 0:
		text += "(" + strings.Join(sent, "、") + ")"
	default:
		text += ":没有可用的通知渠道(没绑定聊天账号,也没配飞书群机器人)"
	}
	if note != "" {
		text += "。" + note
	}
	fresh, err := s.Repo.GetIncident(id)
	if err != nil {
		return
	}
	appendStep(fresh, IncidentStep{Step: "page", At: time.Now(), OK: len(sent) > 0, By: "值班通知", Note: clipRunes(text, 500)})
	_ = s.saveIncident(fresh)
	s.recordAuditFrom(model.AuditSourceSystem, traced(&model.User{Name: "值班通知"}, fresh.TraceID), "系统 · 值班通知", nil,
		fmt.Sprintf("incident.page %s:%s · %s", IncidentNo(fresh.ID), fresh.InstanceName, clipRunes(text, 300)),
		model.RiskLow, model.ResultExecuted, "", "")
}

// pageTitle:卡片标题。
func pageTitle(in *model.Incident, reason string) string {
	head := map[string]string{"ready": "告警诊断", "recheck_failed": "止血后复检未通过", "escalate": "告警诊断 · 无人认领已升级"}[reason]
	if reason != "recheck_failed" {
		if p := planOf(in); p != nil && p.Level == RiskL2 && p.Kind == "kill_session" {
			head = "止血待确认"
			if reason == "escalate" {
				head += " · 无人认领已升级"
			}
		}
	}
	return head + " · " + in.InstanceName
}

var rootCauseZh = map[string]string{
	"LOCK_CONTENTION": "锁争用", "LONG_TRANSACTION": "长事务", "SLOW_QUERY": "慢查询", "CONNECTION_EXHAUSTION": "连接耗尽",
	"REPLICATION_LAG": "复制延迟", "CACHE_PRESSURE": "缓存压力", "STORAGE_BLOAT": "存储膨胀", "CONFIGURATION": "配置问题",
	"NO_ISSUE": "未见异常", "UNKNOWN": "无法归类",
}

func pageFields(in *model.Incident) []chat.Field {
	fs := []chat.Field{{Label: "单号", Value: IncidentNo(in.ID)}, {Label: "实例", Value: in.InstanceName},
		{Label: "环境", Value: strings.ToUpper(in.Env)}}
	if in.RootCause != "" {
		rc := rootCauseZh[in.RootCause]
		if rc == "" {
			rc = in.RootCause
		}
		if in.Confidence != nil {
			rc += fmt.Sprintf("(置信度 %d%%)", *in.Confidence)
		}
		fs = append(fs, chat.Field{Label: "根因", Value: rc})
	}
	if in.RiskLevel != "" {
		fs = append(fs, chat.Field{Label: "处置级别", Value: in.RiskLevel})
	}
	if in.AlertCount > 0 {
		fs = append(fs, chat.Field{Label: "告警", Value: strconv.Itoa(in.AlertCount) + " 条"})
	}
	if in.Error != "" {
		fs = append(fs, chat.Field{Label: "说明", Value: clipRunes(in.Error, 120)})
	}
	return fs
}

func (s *Services) incidentURL(id int64) string {
	base := strings.TrimRight(strings.TrimSpace(s.settingString("notify.consoleURL", "")), "/")
	if base == "" {
		return ""
	}
	return base + "/#/incidents?id=" + strconv.FormatInt(id, 10)
}

// sendPages 私信每个目标(每个绑定了账号的渠道一张带「认领」的卡片),并往飞书群发一张 @ 他们的卡片。
// 返回成功送达的渠道说明。卡片上不带语句与快照内容,只有单号、实例、根因分类与级别。
func (s *Services) sendPages(in *model.Incident, level int, reason string, targets []model.User) []string {
	title := pageTitle(in, reason)
	fields := pageFields(in)
	url := s.incidentURL(in.ID)
	var sent []string
	var atLark []string
	for _, u := range targets {
		for _, ch := range chat.Channels {
			b := s.ChatBindingOf(u.ID, ch)
			t := s.chatTransport(ch)
			if b == nil || t == nil {
				continue
			}
			if ch == chat.Lark {
				atLark = append(atLark, b.AccountID)
			}
			token, err := newChatToken()
			if err != nil {
				continue
			}
			card := chat.Card{Title: title, Risk: "high", Lang: s.cardLang(), DetailURL: url, Token: token, Fields: fields, Ack: true}
			row := &model.IncidentPage{IncidentID: in.ID, Level: level, Reason: reason, UserID: u.ID, UserName: u.Name,
				Channel: string(ch), TokenHash: chatCodeHash(token)}
			ctx, cancel := context.WithTimeout(context.Background(), chatCallTimeout)
			ref, err := t.Send(ctx, b.AccountID, card)
			cancel()
			if err != nil {
				row.Error = clipRunes(err.Error(), 300)
				slog.Warn("incident page: send failed", "incident", in.ID, "channel", ch, "err", err)
			} else {
				row.OK, row.ChatID, row.MessageID = true, ref.ChatID, ref.MessageID
				sent = append(sent, u.Name+" "+ch.Name()+"私信")
			}
			_ = s.Repo.AddIncidentPage(row)
		}
	}
	if s.Webhook != nil {
		if ok, msg := s.Webhook.SendLarkIncident(title, fields, url, atLark); msg != "" {
			_ = s.Repo.AddIncidentPage(&model.IncidentPage{IncidentID: in.ID, Level: level, Reason: reason, Channel: "lark-group", OK: ok,
				Error: map[bool]string{true: "", false: clipRunes(msg, 300)}[ok]})
			if ok {
				sent = append(sent, "飞书群")
			}
		}
	}
	return sent
}

// AckIncident 认领(控制台):停止升级,并把已发出的卡片改成"已由 X 认领"。
func (s *Services) AckIncident(u *model.User, id int64) (*IncidentView, error) {
	in, err := s.Repo.GetIncident(id)
	if err != nil {
		return nil, ErrNotFound
	}
	if in.AckedAt == nil {
		s.ackIncident(u, in, "控制台")
	}
	in, err = s.Repo.GetIncident(id)
	if err != nil {
		return nil, err
	}
	return s.incidentView(in, true), nil
}

// ackIncident 记认领(只在还没人认领时生效),写时间轴与审计,收敛已发出的卡片。返回是否是这一次认领的。
func (s *Services) ackIncident(u *model.User, in *model.Incident, via string) bool {
	now := time.Now()
	ok, err := s.Repo.AckIncident(in.ID, u.ID, u.Name, now)
	if err != nil || !ok {
		return false
	}
	fresh, err := s.Repo.GetIncident(in.ID)
	if err != nil {
		return true
	}
	appendStep(fresh, IncidentStep{Step: "ack", At: now, OK: true, By: u.Name, Note: "认领(" + via + "),停止升级"})
	_ = s.saveIncident(fresh)
	s.incidentAudit(u, fresh, nil, "ack 认领("+via+")")
	go s.settlePageCards(fresh, fmt.Sprintf("✅ %s · %s", u.Name, chat.Tr(s.cardLang(), "click.acked")))
	return true
}

// settlePageCards 把这张单子已发出的私信卡片改成结论(去掉按钮)。尽力而为。
func (s *Services) settlePageCards(in *model.Incident, outcome string) {
	if in.PagedAt == nil {
		return
	}
	pages, err := s.Repo.IncidentPages(in.ID)
	if err != nil {
		return
	}
	for _, p := range pages {
		if !p.OK || p.MessageID == "" {
			continue
		}
		t := s.chatTransport(chat.Channel(p.Channel))
		if t == nil {
			continue
		}
		card := chat.Card{Title: pageTitle(in, p.Reason), Risk: "high", Lang: s.cardLang(), DetailURL: s.incidentURL(in.ID),
			Fields: pageFields(in), Outcome: outcome, Ack: true}
		ctx, cancel := context.WithTimeout(context.Background(), chatCallTimeout)
		_ = t.Update(ctx, chat.Ref{ChatID: p.ChatID, MessageID: p.MessageID}, card)
		cancel()
	}
}

// onAckClick:卡片上的「认领」。只有绑定了账号、能看诊断单的人认领得了。
func (s *Services) onAckClick(c chat.Click, lang string) chat.ClickResult {
	say := func(key string, args ...any) chat.ClickResult {
		return chat.ClickResult{Toast: chat.Tr(lang, key, args...)}
	}
	if !chatTokenShaped(c.Token) {
		return say("click.invalid")
	}
	p, err := s.Repo.IncidentPageByToken(chatCodeHash(c.Token))
	if err != nil || p.Channel != string(c.Channel) {
		return say("click.invalid")
	}
	u, err := s.ChatUserOf(c.Channel, c.BotID, c.AccountID)
	if err != nil || u == nil || u.Status != "active" || !s.canViewIncidents(u) {
		return say("click.invalid")
	}
	in, err := s.Repo.GetIncident(p.IncidentID)
	if err != nil {
		return say("click.invalid")
	}
	if in.AckedAt != nil {
		return chat.ClickResult{OK: true, Toast: chat.Tr(lang, "click.ackedBy", in.AckedByName)}
	}
	s.ackIncident(u, in, c.Channel.Name())
	in, _ = s.Repo.GetIncident(p.IncidentID)
	card := chat.Card{Title: pageTitle(in, p.Reason), Risk: "high", Lang: lang, DetailURL: s.incidentURL(in.ID), Fields: pageFields(in),
		Outcome: fmt.Sprintf("✅ %s · %s", in.AckedByName, chat.Tr(lang, "click.acked")), Ack: true}
	return chat.ClickResult{OK: true, Toast: chat.Tr(lang, "click.acked"), Card: &card}
}

// canViewIncidents:与诊断单路由同一道门 —— 菜单 inspection,且是平台管理员 / DBA 负责人 / DBA L2。
func (s *Services) canViewIncidents(u *model.User) bool {
	ids := s.Repo.EffectiveRoleIDs(u)
	menus, err := s.Repo.MenusForRoles(ids)
	if err != nil || !menus["inspection"] {
		return false
	}
	for _, c := range s.Repo.RoleCodesForIDs(ids) {
		if c == "admin" || c == "owner" || c == "l2" {
			return true
		}
	}
	return false
}
