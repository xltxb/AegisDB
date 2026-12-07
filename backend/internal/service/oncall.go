package service

// 值班排班(#289 第一批):谁此刻在值班。
//
// 一份排班表管若干环境分层(空 = 全部;按分层精确匹配优先),主值班与二线各一组人按顺序轮换(按天 / 按周),
// 每到交班时刻换下一个人。临时换班(override)在它的时段里顶替轮值。配了 PagerDuty 排班 ID 的那一层,
// 此刻在值班的人以 PagerDuty 为准(按邮箱对到网关账号);拉不到、对不上就退回内置轮值并说明原因。
//
// 时间一律按服务器本地时区解释(交班时刻 "09:00" 就是服务器所在时区的九点)。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
	"aegisdb/pkg/crypto"
)

const (
	OnCallPrimary   = "primary"
	OnCallSecondary = "secondary"

	// SettingPagerDutyToken:PagerDuty REST API 的只读 token(加密存储,见 handler 的 encryptedSettingKeys)
	SettingPagerDutyToken = "oncall.pagerdutyToken"

	onCallMaxMembers  = 50
	onCallMaxOverride = 31 * 24 * time.Hour
	pagerDutyCacheTTL = time.Minute
)

// PagerDutyBaseURL 只为测试能指到本地桩。
var PagerDutyBaseURL = "https://api.pagerduty.com"

var (
	hhmmRe = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
	pdIDRe = regexp.MustCompile(`^[A-Z0-9]{1,20}$`)
)

// OnCallPerson 是此刻在值班的一个人。Source:rotation 轮值 / override 临时换班 / pagerduty。
type OnCallPerson struct {
	UserID int64  `json:"userId"`
	Name   string `json:"name"`
	Email  string `json:"email"`
	Source string `json:"source"`
}

// OnCallNow 是一份排班此刻的值班人。Note 说明退回内置轮值的原因(PagerDuty 拉不到等)。
type OnCallNow struct {
	ScheduleID   int64         `json:"scheduleId"`
	ScheduleName string        `json:"scheduleName"`
	Primary      *OnCallPerson `json:"primary,omitempty"`
	Secondary    *OnCallPerson `json:"secondary,omitempty"`
	Notes        []string      `json:"notes,omitempty"`
}

// OnCallMember 是排班里的一个人(页面展示用)。
type OnCallMember struct {
	UserID int64  `json:"userId"`
	Name   string `json:"name"`
	Email  string `json:"email"`
	Active bool   `json:"active"`
}

// OnCallScheduleView 是一份排班连同成员、当前值班人。
type OnCallScheduleView struct {
	model.OnCallSchedule
	Tiers     []string               `json:"tiers"`
	Primary   []OnCallMember         `json:"primary"`
	Secondary []OnCallMember         `json:"secondary"`
	Overrides []model.OnCallOverride `json:"overrides"`
	Now       *OnCallNow             `json:"now"`
}

// OnCallShift 是排班预览里的一个班次(只按内置轮值与换班算,不含 PagerDuty)。
type OnCallShift struct {
	Start     time.Time     `json:"start"`
	End       time.Time     `json:"end"`
	Primary   *OnCallPerson `json:"primary,omitempty"`
	Secondary *OnCallPerson `json:"secondary,omitempty"`
}

// OnCallInput 是新建 / 修改一份排班的请求。
type OnCallInput struct {
	Name          string   `json:"name"`
	Tiers         []string `json:"tiers"`
	Rotation      string   `json:"rotation"`
	HandoffTime   string   `json:"handoffTime"`
	StartDate     string   `json:"startDate"`
	Primary       []int64  `json:"primary"`
	Secondary     []int64  `json:"secondary"`
	PDPrimaryID   string   `json:"pdPrimaryId"`
	PDSecondaryID string   `json:"pdSecondaryId"`
	Enabled       *bool    `json:"enabled"`
}

func parseMembers(s string) []int64 {
	var out []int64
	for _, p := range strings.Split(s, ",") {
		if n, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64); err == nil && n > 0 {
			out = append(out, n)
		}
	}
	return out
}

func joinMembers(ids []int64) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.FormatInt(id, 10)
	}
	return strings.Join(parts, ",")
}

func splitTiers(s string) []string {
	out := []string{}
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// onCallShiftAt:t 落在第几个班次、这个班次的起止。第 0 个班次从 StartDate 的交班时刻开始(之前的为负数)。
func onCallShiftAt(s *model.OnCallSchedule, t time.Time) (n int64, start, end time.Time, err error) {
	day, err := time.ParseInLocation("2006-01-02", s.StartDate, time.Local)
	if err != nil {
		return 0, start, end, err
	}
	hh, _ := strconv.Atoi(s.HandoffTime[:2])
	mm, _ := strconv.Atoi(s.HandoffTime[3:])
	first := time.Date(day.Year(), day.Month(), day.Day(), hh, mm, 0, 0, time.Local)
	days := 7
	if s.Rotation == "daily" {
		days = 1
	}
	// 按日历天数推,不按固定 24 小时:跨夏令时的那天交班时刻仍是墙上的 09:00
	elapsed := t.Sub(first)
	n = int64(elapsed / (time.Duration(days) * 24 * time.Hour))
	if elapsed < 0 && elapsed%(time.Duration(days)*24*time.Hour) != 0 {
		n--
	}
	for {
		start = first.AddDate(0, 0, int(n)*days)
		end = first.AddDate(0, 0, int(n+1)*days)
		switch {
		case t.Before(start):
			n--
		case !t.Before(end):
			n++
		default:
			return n, start, end, nil
		}
	}
}

// rotationUser:轮值表里第 n 个班次轮到谁(负数也按环绕算)。
func rotationUser(members []int64, n int64) int64 {
	if len(members) == 0 {
		return 0
	}
	k := int64(len(members))
	return members[((n%k)+k)%k]
}

// builtinOnCall:内置轮值 + 临时换班在 t 时刻给出的那个人(用户 ID 与来源)。
func builtinOnCall(s *model.OnCallSchedule, layer string, t time.Time, overrides []model.OnCallOverride) (int64, string) {
	for _, o := range overrides {
		if o.Layer == layer && !t.Before(o.StartsAt) && t.Before(o.EndsAt) {
			return o.UserID, "override"
		}
	}
	members := parseMembers(s.PrimaryMembers)
	if layer == OnCallSecondary {
		members = parseMembers(s.SecondaryMembers)
	}
	n, _, _, err := onCallShiftAt(s, t)
	if err != nil {
		return 0, ""
	}
	if id := rotationUser(members, n); id != 0 {
		return id, "rotation"
	}
	return 0, ""
}

func (s *Services) onCallPerson(id int64, source string) *OnCallPerson {
	if id == 0 {
		return nil
	}
	u, err := s.Repo.GetUserByID(id)
	if err != nil || u == nil {
		return nil
	}
	return &OnCallPerson{UserID: u.ID, Name: u.Name, Email: u.Email, Source: source}
}

// OnCallAt 算一份排班在 t 时刻的主值班与二线。now 为真时才问 PagerDuty(它只告诉"此刻")。
func (s *Services) OnCallAt(sch *model.OnCallSchedule, t time.Time, now bool) *OnCallNow {
	out := &OnCallNow{ScheduleID: sch.ID, ScheduleName: sch.Name}
	overrides, _ := s.Repo.OnCallOverrides(sch.ID, t.Add(-onCallMaxOverride))
	for _, layer := range []string{OnCallPrimary, OnCallSecondary} {
		pd := sch.PDPrimaryID
		if layer == OnCallSecondary {
			pd = sch.PDSecondaryID
		}
		var p *OnCallPerson
		if now && pd != "" {
			u, err := s.pagerDutyOnCall(pd)
			if err == nil {
				p = &OnCallPerson{UserID: u.ID, Name: u.Name, Email: u.Email, Source: "pagerduty"}
			} else {
				out.Notes = append(out.Notes, fmt.Sprintf("%s:PagerDuty 不可用,按内置轮值(%s)", layerName(layer), err.Error()))
			}
		}
		if p == nil {
			id, src := builtinOnCall(sch, layer, t, overrides)
			if u, err := s.Repo.GetUserByID(id); err == nil && u != nil && u.Status != "active" {
				// 轮到的人账号已停用:当作没人值班并说明,别把通知发给一个停用的账号
				out.Notes = append(out.Notes, fmt.Sprintf("%s:轮到的 %s 账号已停用,请调整轮值", layerName(layer), u.Name))
			} else {
				p = s.onCallPerson(id, src)
			}
		}
		if layer == OnCallPrimary {
			out.Primary = p
		} else {
			out.Secondary = p
		}
	}
	return out
}

func layerName(layer string) string {
	if layer == OnCallSecondary {
		return "二线"
	}
	return "主值班"
}

// OnCallForTier:管这个分层的排班此刻是谁值班。精确列出该分层的排班优先,其次是不限分层的;没有就 nil。
func (s *Services) OnCallForTier(tier string) *OnCallNow {
	list, err := s.Repo.ListOnCallSchedules()
	if err != nil {
		return nil
	}
	var any *model.OnCallSchedule
	for i := range list {
		sc := &list[i]
		if !sc.Enabled {
			continue
		}
		tiers := splitTiers(sc.TierCodes)
		if tier != "" && slices.Contains(tiers, tier) {
			return s.OnCallAt(sc, time.Now(), true)
		}
		if len(tiers) == 0 && any == nil {
			any = sc
		}
	}
	if any == nil {
		return nil
	}
	return s.OnCallAt(any, time.Now(), true)
}

// OnCallForConnection:实例所在分层的值班人。
func (s *Services) OnCallForConnection(conn *model.Connection) *OnCallNow {
	tier, _ := s.tierCodeOf(conn)
	return s.OnCallForTier(tier)
}

// ---------------------------------------------------------------- PagerDuty

type pdUser struct {
	ID          int64
	Name, Email string
}

type pdCacheEntry struct {
	at   time.Time
	user *pdUser
	err  error
}

var pdCache sync.Map // schedule id → pdCacheEntry

func (s *Services) pagerDutyToken() string {
	raw := strings.TrimSpace(s.settingString(SettingPagerDutyToken, ""))
	if raw == "" {
		return ""
	}
	if plain, err := crypto.DecryptSecret(raw); err == nil {
		return plain
	}
	return raw
}

// pagerDutyOnCall 问 PagerDuty 这个排班此刻是谁(escalation level 最低的那位),按邮箱对到网关账号。缓存一分钟。
func (s *Services) pagerDutyOnCall(scheduleID string) (*pdUser, error) {
	if v, ok := pdCache.Load(scheduleID); ok {
		if e := v.(pdCacheEntry); time.Since(e.at) < pagerDutyCacheTTL {
			return e.user, e.err
		}
	}
	u, err := s.fetchPagerDuty(scheduleID)
	pdCache.Store(scheduleID, pdCacheEntry{at: time.Now(), user: u, err: err})
	return u, err
}

func (s *Services) fetchPagerDuty(scheduleID string) (*pdUser, error) {
	token := s.pagerDutyToken()
	if token == "" {
		return nil, apimsg.Errorf("未配置 PagerDuty token")
	}
	q := url.Values{"schedule_ids[]": {scheduleID}, "earliest": {"true"}, "include[]": {"users"}}
	req, _ := http.NewRequest(http.MethodGet, PagerDutyBaseURL+"/oncalls?"+q.Encode(), nil)
	req.Header.Set("Authorization", "Token token="+token)
	req.Header.Set("Accept", "application/vnd.pagerduty+json;version=2")
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	res, err := http.DefaultClient.Do(req.WithContext(ctx))
	if err != nil {
		return nil, apimsg.Errorf("连不上 PagerDuty")
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		return nil, apimsg.Errorf("PagerDuty 返回 %d", res.StatusCode)
	}
	var doc struct {
		Oncalls []struct {
			EscalationLevel int `json:"escalation_level"`
			User            struct {
				Email   string `json:"email"`
				Summary string `json:"summary"`
			} `json:"user"`
		} `json:"oncalls"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, apimsg.Errorf("PagerDuty 返回无法解析")
	}
	if len(doc.Oncalls) == 0 {
		return nil, apimsg.Errorf("PagerDuty 上此刻没人值班")
	}
	best := doc.Oncalls[0]
	for _, o := range doc.Oncalls[1:] {
		if o.EscalationLevel < best.EscalationLevel {
			best = o
		}
	}
	email := strings.TrimSpace(best.User.Email)
	u, err := s.Repo.GetUserByEmailFold(email)
	if err != nil || u == nil || email == "" {
		return nil, apimsg.Errorf("PagerDuty 值班人 %s 在网关里没有对应账号", best.User.Summary)
	}
	if u.Status != "active" {
		return nil, apimsg.Errorf("PagerDuty 值班人 %s 的网关账号已停用", u.Name)
	}
	return &pdUser{ID: u.ID, Name: u.Name, Email: u.Email}, nil
}

// ---------------------------------------------------------------- 管理

func (s *Services) members(ids []int64) []OnCallMember {
	out := []OnCallMember{}
	for _, id := range ids {
		m := OnCallMember{UserID: id}
		if u, err := s.Repo.GetUserByID(id); err == nil && u != nil {
			m.Name, m.Email, m.Active = u.Name, u.Email, u.Status == "active"
		}
		out = append(out, m)
	}
	return out
}

func (s *Services) onCallView(sc *model.OnCallSchedule) *OnCallScheduleView {
	v := &OnCallScheduleView{OnCallSchedule: *sc, Tiers: splitTiers(sc.TierCodes),
		Primary: s.members(parseMembers(sc.PrimaryMembers)), Secondary: s.members(parseMembers(sc.SecondaryMembers))}
	v.Overrides, _ = s.Repo.OnCallOverrides(sc.ID, time.Now())
	if v.Overrides == nil {
		v.Overrides = []model.OnCallOverride{}
	}
	v.Now = s.OnCallAt(sc, time.Now(), true)
	return v
}

// ListOnCallSchedules 全部排班(含此刻值班人)。
func (s *Services) ListOnCallSchedules() ([]*OnCallScheduleView, error) {
	list, err := s.Repo.ListOnCallSchedules()
	if err != nil {
		return nil, err
	}
	out := make([]*OnCallScheduleView, 0, len(list))
	for i := range list {
		out = append(out, s.onCallView(&list[i]))
	}
	return out, nil
}

func (s *Services) validateOnCall(in *OnCallInput, selfID int64) (*model.OnCallSchedule, error) {
	sc := &model.OnCallSchedule{Name: strings.TrimSpace(in.Name), Rotation: in.Rotation, HandoffTime: strings.TrimSpace(in.HandoffTime),
		StartDate: strings.TrimSpace(in.StartDate), PDPrimaryID: strings.TrimSpace(in.PDPrimaryID), PDSecondaryID: strings.TrimSpace(in.PDSecondaryID), Enabled: true}
	if in.Enabled != nil {
		sc.Enabled = *in.Enabled
	}
	switch {
	case sc.Name == "" || len([]rune(sc.Name)) > 64:
		return nil, apimsg.Errorf("排班名称必填,不超过 64 个字")
	case sc.Rotation != "daily" && sc.Rotation != "weekly":
		return nil, apimsg.Errorf("轮换方式只能是按天或按周")
	case !hhmmRe.MatchString(sc.HandoffTime):
		return nil, apimsg.Errorf("交班时刻的格式是 HH:MM")
	case len(in.Primary) > onCallMaxMembers || len(in.Secondary) > onCallMaxMembers:
		return nil, apimsg.Errorf("每层最多 %d 人", onCallMaxMembers)
	case len(in.Primary) == 0 && sc.PDPrimaryID == "":
		return nil, apimsg.Errorf("主值班至少要有一个人,或填 PagerDuty 排班 ID")
	}
	if _, err := time.ParseInLocation("2006-01-02", sc.StartDate, time.Local); err != nil {
		return nil, apimsg.Errorf("起始日期的格式是 YYYY-MM-DD")
	}
	for _, id := range []string{sc.PDPrimaryID, sc.PDSecondaryID} {
		if id != "" && !pdIDRe.MatchString(id) {
			return nil, apimsg.Errorf("PagerDuty 排班 ID 只能是大写字母与数字")
		}
	}
	for _, ids := range [][]int64{in.Primary, in.Secondary} {
		seen := map[int64]bool{}
		for _, id := range ids {
			if seen[id] {
				return nil, apimsg.Errorf("同一层里有重复的人")
			}
			seen[id] = true
			u, err := s.Repo.GetUserByID(id)
			if err != nil || u == nil || u.Status != "active" {
				return nil, apimsg.Errorf("用户 %d 不存在或已停用", id)
			}
		}
	}
	tiers, _ := s.Repo.ListEnvTiers()
	known := map[string]bool{}
	for _, t := range tiers {
		known[t.Code] = true
	}
	var codes []string
	for _, c := range in.Tiers {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if !known[c] {
			return nil, apimsg.Errorf("环境分层 %s 不存在", c)
		}
		if !slices.Contains(codes, c) {
			codes = append(codes, c)
		}
	}
	sc.TierCodes = strings.Join(codes, ",")
	sc.PrimaryMembers, sc.SecondaryMembers = joinMembers(in.Primary), joinMembers(in.Secondary)
	list, _ := s.Repo.ListOnCallSchedules()
	for _, o := range list {
		if o.ID != selfID && strings.EqualFold(o.Name, sc.Name) {
			return nil, apimsg.Errorf("已有同名排班")
		}
	}
	// 同一分层(或"不限分层")只能有一份启用的排班:否则告警该找谁说不清
	if sc.Enabled {
		for _, o := range list {
			if o.ID == selfID || !o.Enabled {
				continue
			}
			ot := splitTiers(o.TierCodes)
			if len(codes) == 0 && len(ot) == 0 {
				return nil, apimsg.Errorf("已有一份不限分层的排班「%s」", o.Name)
			}
			for _, c := range codes {
				if slices.Contains(ot, c) {
					return nil, apimsg.Errorf("分层 %s 已由排班「%s」负责", c, o.Name)
				}
			}
		}
	}
	return sc, nil
}

// SaveOnCallSchedule 新建(id = 0)或修改一份排班。
func (s *Services) SaveOnCallSchedule(actor *model.User, id int64, in *OnCallInput) (*OnCallScheduleView, error) {
	sc, err := s.validateOnCall(in, id)
	if err != nil {
		return nil, err
	}
	if id > 0 {
		old, err := s.Repo.GetOnCallSchedule(id)
		if err != nil {
			return nil, ErrNotFound
		}
		sc.ID, sc.CreatedAt = old.ID, old.CreatedAt
	}
	if err := s.Repo.SaveOnCallSchedule(sc); err != nil {
		return nil, err
	}
	pdCache.Delete(sc.PDPrimaryID)
	pdCache.Delete(sc.PDSecondaryID)
	s.auditAdminAction(actor, fmt.Sprintf("admin.oncall.save schedule=%s tiers=%s rotation=%s primary=%s secondary=%s",
		sc.Name, sc.TierCodes, sc.Rotation, sc.PrimaryMembers, sc.SecondaryMembers))
	return s.onCallView(sc), nil
}

func (s *Services) DeleteOnCallSchedule(actor *model.User, id int64) error {
	sc, err := s.Repo.GetOnCallSchedule(id)
	if err != nil {
		return ErrNotFound
	}
	if err := s.Repo.DeleteOnCallSchedule(id); err != nil {
		return err
	}
	s.auditAdminAction(actor, "admin.oncall.delete schedule="+sc.Name)
	return nil
}

// AddOnCallOverride 临时换班。
func (s *Services) AddOnCallOverride(actor *model.User, scheduleID int64, o *model.OnCallOverride) (*model.OnCallOverride, error) {
	sc, err := s.Repo.GetOnCallSchedule(scheduleID)
	if err != nil {
		return nil, ErrNotFound
	}
	o.ID, o.ScheduleID, o.Note = 0, scheduleID, strings.TrimSpace(o.Note)
	switch {
	case o.Layer != OnCallPrimary && o.Layer != OnCallSecondary:
		return nil, apimsg.Errorf("换班的层只能是主值班或二线")
	case !o.EndsAt.After(o.StartsAt):
		return nil, apimsg.Errorf("结束时间要晚于开始时间")
	case !o.EndsAt.After(time.Now()):
		return nil, apimsg.Errorf("换班已经结束")
	case o.EndsAt.Sub(o.StartsAt) > onCallMaxOverride:
		return nil, apimsg.Errorf("一次换班最长 31 天")
	case len([]rune(o.Note)) > 200:
		return nil, apimsg.Errorf("备注不超过 200 个字")
	}
	u, err := s.Repo.GetUserByID(o.UserID)
	if err != nil || u == nil || u.Status != "active" {
		return nil, apimsg.Errorf("用户 %d 不存在或已停用", o.UserID)
	}
	o.CreatedBy = actor.Name
	if err := s.Repo.AddOnCallOverride(o); err != nil {
		return nil, err
	}
	s.auditAdminAction(actor, fmt.Sprintf("admin.oncall.override schedule=%s layer=%s user=%s from=%s to=%s",
		sc.Name, o.Layer, u.Email, o.StartsAt.Format(time.RFC3339), o.EndsAt.Format(time.RFC3339)))
	return o, nil
}

func (s *Services) DeleteOnCallOverride(actor *model.User, id int64) error {
	o, err := s.Repo.GetOnCallOverride(id)
	if err != nil {
		return ErrNotFound
	}
	if err := s.Repo.DeleteOnCallOverride(id); err != nil {
		return err
	}
	s.auditAdminAction(actor, fmt.Sprintf("admin.oncall.override.delete id=%d schedule=%d", o.ID, o.ScheduleID))
	return nil
}

// PreviewOnCall:接下来 days 天的班次(内置轮值 + 换班;换班把班次切开)。
func (s *Services) PreviewOnCall(id int64, days int) ([]OnCallShift, error) {
	sc, err := s.Repo.GetOnCallSchedule(id)
	if err != nil {
		return nil, ErrNotFound
	}
	days = min(max(days, 1), 60)
	now := time.Now()
	until := now.AddDate(0, 0, days)
	overrides, _ := s.Repo.OnCallOverrides(sc.ID, now)
	// 切点:各班次交班时刻、各换班的起止
	cuts := []time.Time{now}
	for t := now; t.Before(until); {
		_, _, end, err := onCallShiftAt(sc, t)
		if err != nil {
			return nil, err
		}
		cuts = append(cuts, end)
		t = end
	}
	for _, o := range overrides {
		for _, t := range []time.Time{o.StartsAt, o.EndsAt} {
			if t.After(now) && t.Before(until) {
				cuts = append(cuts, t)
			}
		}
	}
	slices.SortFunc(cuts, func(a, b time.Time) int { return a.Compare(b) })
	var out []OnCallShift
	for i := 0; i+1 < len(cuts); i++ {
		a, b := cuts[i], cuts[i+1]
		if !b.After(a) {
			continue
		}
		if b.After(until) {
			b = until
		}
		p, psrc := builtinOnCall(sc, OnCallPrimary, a, overrides)
		q, qsrc := builtinOnCall(sc, OnCallSecondary, a, overrides)
		sh := OnCallShift{Start: a, End: b, Primary: s.onCallPerson(p, psrc), Secondary: s.onCallPerson(q, qsrc)}
		// 相邻且同一班人的合并
		if n := len(out); n > 0 && samePerson(out[n-1].Primary, sh.Primary) && samePerson(out[n-1].Secondary, sh.Secondary) {
			out[n-1].End = b
			continue
		}
		out = append(out, sh)
		if !b.Before(until) {
			break
		}
	}
	return out, nil
}

func samePerson(a, b *OnCallPerson) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.UserID == b.UserID && a.Source == b.Source
}
