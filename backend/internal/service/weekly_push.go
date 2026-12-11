package service

// 周报推送(#463):生成后给管理员、审计员角色里绑定了聊天账号的人各私信一张摘要卡片,配了飞书群机器人的群里
// 也发一张;出站 webhook 发 weekly_report.generated。只发全局一份。
//
// 卡片与事件只带计数、与上周的增减和实例名,不带语句 —— 语句(即便抹过字面量)留在报告页,按可访问的实例看。

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"aegisdb/internal/chat"
	"aegisdb/internal/gateway"
	"aegisdb/internal/model"
)

// EventWeeklyReport 是周报生成后发出的 webhook 事件类型。
const EventWeeklyReport = "weekly_report.generated"

// weeklyPushRoles 是收周报的角色:平台管理员与审计员。
var weeklyPushRoles = []string{"admin", "audit"}

// weeklyURL 是报告页上这一周的地址;没配控制台地址时为空(卡片上就没有「查看详情」)。
func (s *Services) weeklyURL(week string) string {
	base := strings.TrimRight(strings.TrimSpace(s.settingString("notify.consoleURL", "")), "/")
	if base == "" {
		return ""
	}
	return base + "/#/weekly-reports?week=" + week
}

// weeklyTargets 是管理员、审计员角色里在用的账号(去重)。
func (s *Services) weeklyTargets() []model.User {
	var out []model.User
	seen := map[int64]bool{}
	for _, code := range weeklyPushRoles {
		role, err := s.Repo.GetRoleByCode(code)
		if err != nil || role == nil {
			continue
		}
		members, _ := s.Repo.MembersOfRole(role.ID)
		for _, m := range members {
			if seen[m.ID] || m.Status != "active" {
				continue
			}
			seen[m.ID] = true
			out = append(out, m)
		}
	}
	return out
}

// PushWeeklyReport 把一份周报推出去,返回送达了哪些(给日志与接口回显)。同步执行,调用方决定放不放后台。
func (s *Services) PushWeeklyReport(rep *model.WeeklyReportContent) []string {
	lang := s.cardLang()
	title, fields := weeklyCard(rep, lang)
	url := s.weeklyURL(rep.WeekStart)
	var sent []string
	for _, u := range s.weeklyTargets() {
		for _, ch := range chat.Channels {
			b := s.ChatBindingOf(u.ID, ch)
			t := s.chatTransport(ch)
			if b == nil || t == nil {
				continue
			}
			// 没有令牌:卡片上只有「查看详情」,没有任何会改动东西的按钮
			card := chat.Card{Title: title, Risk: "low", Lang: lang, DetailURL: url, Fields: fields}
			ctx, cancel := context.WithTimeout(context.Background(), chatCallTimeout)
			_, err := t.Send(ctx, b.AccountID, card)
			cancel()
			if err != nil {
				slog.Warn("weekly report: send failed", "week", rep.WeekStart, "user", u.ID, "channel", ch, "err", err)
				continue
			}
			sent = append(sent, u.Name+" "+ch.Name())
		}
	}
	if s.Webhook != nil {
		if ok, _ := s.Webhook.SendLarkNotice("lark-weekly", title, fields, url, weeklyText(lang, "open")); ok {
			sent = append(sent, "lark-group")
		}
		s.Webhook.Dispatch(EventWeeklyReport, gateway.ActionOther, "", weeklyEvent(rep, url))
	}
	slog.Info("weekly report: pushed", "week", rep.WeekStart, "to", len(sent))
	return sent
}

// weeklyEvent 是 webhook 事件的内容:周、合计与上周合计、各实例的计数。不带语句。
func weeklyEvent(rep *model.WeeklyReportContent, url string) map[string]any {
	type inst struct {
		Name   string             `json:"name"`
		Engine string             `json:"engine"`
		Counts model.WeeklyCounts `json:"counts"`
		Prev   model.WeeklyCounts `json:"prev"`
	}
	list := make([]inst, 0, len(rep.Instances))
	for _, i := range rep.Instances {
		list = append(list, inst{Name: i.Name, Engine: i.Engine, Counts: i.Counts, Prev: i.Prev})
	}
	return map[string]any{
		"weekStart": rep.WeekStart, "weekEnd": rep.WeekEnd, "generatedAt": rep.GeneratedAt,
		"slowMs": rep.SlowMs, "overview": rep.Overview, "prev": rep.Prev, "instances": list, "url": url,
	}
}

var weeklyTexts = map[string]map[string]string{
	"zh": {
		"title": "数据库周报 · %s ~ %s", "slow": "慢语句", "blocked": "高危被拦下", "toApproval": "高危转审批",
		"approvedExec": "审批后执行", "rejected": "审批驳回", "highDirect": "高危直接执行", "denied": "越权尝试", "executed": "经网关执行",
		"topSlow": "慢语句最多", "topDenied": "越权最多", "none": "无", "open": "打开周报", "vs": "较上周",
	},
	"en": {
		"title": "Database weekly report · %s ~ %s", "slow": "Slow statements", "blocked": "High-risk blocked",
		"toApproval": "High-risk sent for approval", "approvedExec": "Executed after approval", "rejected": "Approvals rejected", "highDirect": "High-risk run without approval",
		"denied": "Denied attempts", "executed": "Executed via gateway", "topSlow": "Most slow statements",
		"topDenied": "Most denied attempts", "none": "none", "open": "Open the report", "vs": "vs last week",
	},
}

func weeklyText(lang, key string) string {
	if m, ok := weeklyTexts[lang]; ok {
		return m[key]
	}
	return weeklyTexts["zh"][key]
}

// weeklyCard 是摘要卡片的标题与字段:各项合计与较上周的增减,以及慢语句、越权最多的几台实例。
func weeklyCard(rep *model.WeeklyReportContent, lang string) (string, []chat.Field) {
	tr := func(k string) string { return weeklyText(lang, k) }
	delta := func(cur, prev int64) string {
		d := cur - prev
		switch {
		case d > 0:
			return fmt.Sprintf("%d(%s +%d)", cur, tr("vs"), d)
		case d < 0:
			return fmt.Sprintf("%d(%s %d)", cur, tr("vs"), d)
		}
		return fmt.Sprintf("%d", cur)
	}
	o, p := rep.Overview, rep.Prev
	fields := []chat.Field{
		{Label: tr("executed"), Value: delta(o.Executed, p.Executed)},
		{Label: tr("slow"), Value: delta(o.Slow, p.Slow)},
		{Label: tr("blocked"), Value: delta(o.Blocked, p.Blocked)},
		{Label: tr("toApproval"), Value: delta(o.ToApproval, p.ToApproval)},
		{Label: tr("approvedExec"), Value: delta(o.ApprovedExec, p.ApprovedExec)},
		{Label: tr("rejected"), Value: delta(o.Rejected, p.Rejected)},
		{Label: tr("highDirect"), Value: delta(o.HighDirect, p.HighDirect)},
		{Label: tr("denied"), Value: delta(o.Denied, p.Denied)},
		{Label: tr("topSlow"), Value: weeklyTopInstances(rep, func(c model.WeeklyCounts) int64 { return c.Slow }, tr("none"))},
		{Label: tr("topDenied"), Value: weeklyTopInstances(rep, func(c model.WeeklyCounts) int64 { return c.Denied }, tr("none"))},
	}
	return fmt.Sprintf(tr("title"), rep.WeekStart, rep.WeekEnd), fields
}

// weeklyTopInstances 是按某项计数排前三的实例,形如 "pg-a 12、mysql-b 3";都为零时是 none。
func weeklyTopInstances(rep *model.WeeklyReportContent, of func(model.WeeklyCounts) int64, none string) string {
	list := append([]model.WeeklyInstance(nil), rep.Instances...)
	sort.SliceStable(list, func(i, j int) bool { return of(list[i].Counts) > of(list[j].Counts) })
	var parts []string
	for _, i := range list {
		if len(parts) == 3 || of(i.Counts) == 0 {
			break
		}
		parts = append(parts, fmt.Sprintf("%s %d", i.Name, of(i.Counts)))
	}
	if len(parts) == 0 {
		return none
	}
	return strings.Join(parts, ", ")
}
