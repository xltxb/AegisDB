package service

// 周报的定时生成、手动重算与保留期清理(#461)。
//
// 与定期巡检同一套规矩:默认关着(打开是一次明确的决定);启动时不补跑 —— 进程第一次看到的这一周如果已经
// 过了点,记为已跑。到点生成的是**上一周**(周一 00:00 到周日 24:00,网关时区)。

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
)

const (
	SettingWeeklyEnabled        = "weekly.enabled"
	SettingWeeklyWeekday        = "weekly.weekday" // 1 = 周一 … 7 = 周日
	SettingWeeklyAt             = "weekly.at"      // HH:MM
	SettingWeeklySlowMs         = "weekly.slowMs"
	SettingWeeklyTopN           = "weekly.topN"
	SettingWeeklyRetentionWeeks = "weekly.retentionWeeks"

	DefaultWeeklyAt = "06:00"
)

// weeklyState 挂在 Services 上:定时周报这一周生成过没有。
type weeklyState struct {
	mu       sync.Mutex
	lastWeek string // 已处理过的那一周的周一
	running  bool
}

// WeeklyEnabled 定时周报开着没有。
func (s *Services) WeeklyEnabled() bool { return s.settingBool(SettingWeeklyEnabled, false) }

// WeeklyOptsNow 是当前设置下的生成参数。
func (s *Services) WeeklyOptsNow() WeeklyOpts {
	return WeeklyOpts{
		SlowMs: int64(min(max(s.settingInt(SettingWeeklySlowMs, weeklySlowMsDefault), 1), 3600000)),
		TopN:   min(max(s.settingInt(SettingWeeklyTopN, weeklyTopNDefault), 1), 200),
	}
}

func (s *Services) weeklyRetentionWeeks() int {
	return min(max(s.settingInt(SettingWeeklyRetentionWeeks, 52), 1), 520)
}

// weeklySlot 返回 now 所在这一周的定时生成时刻。
func (s *Services) weeklySlot(now time.Time) time.Time {
	wd := min(max(s.settingInt(SettingWeeklyWeekday, 1), 1), 7)
	h, m, ok := ParseHHMM(s.settingString(SettingWeeklyAt, DefaultWeeklyAt))
	if !ok {
		h, m, _ = ParseHHMM(DefaultWeeklyAt)
	}
	d := WeekStartOf(now).AddDate(0, 0, wd-1)
	return time.Date(d.Year(), d.Month(), d.Day(), h, m, 0, 0, now.Location())
}

// RunWeeklySchedule 每分钟看一眼是否到点。main.go 起一个 goroutine 挂着它。
func (s *Services) RunWeeklySchedule(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	s.WeeklyTick(time.Now()) // 只为记下"启动时已过点",不会跑
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			s.WeeklyTick(now)
		}
	}
}

// WeeklyTick 到点且这一周还没生成过,就生成上一周的周报并清理过期的,返回这次是否生成了。
func (s *Services) WeeklyTick(now time.Time) bool {
	st := &s.weekly
	week := WeekStartOf(now).Format("2006-01-02")
	slot := s.weeklySlot(now)
	st.mu.Lock()
	first := st.lastWeek == ""
	due := !now.Before(slot) && st.lastWeek != week
	if first {
		if !now.Before(slot) {
			st.lastWeek, due = week, false // 启动时已过点:不补跑
		} else {
			st.lastWeek = WeekStartOf(now).AddDate(0, 0, -7).Format("2006-01-02")
		}
	}
	if !due || !s.WeeklyEnabled() || st.running {
		st.mu.Unlock()
		return false
	}
	st.lastWeek, st.running = week, true
	st.mu.Unlock()
	defer func() { st.mu.Lock(); st.running = false; st.mu.Unlock() }()

	rep, err := s.GenerateWeeklyReport(WeekStartOf(now).AddDate(0, 0, -7), s.WeeklyOptsNow())
	if err != nil {
		slog.Error("weekly report: generate failed", "err", err)
		return false
	}
	s.pruneWeeklyReports(now)
	s.PushWeeklyReport(rep)
	return true
}

// pruneWeeklyReports 删掉超过保留周数的周报。
func (s *Services) pruneWeeklyReports(now time.Time) {
	cut := WeekStartOf(now).AddDate(0, 0, -7*s.weeklyRetentionWeeks()).Format("2006-01-02")
	if n, err := s.Repo.DeleteWeeklyReportsBefore(cut); err != nil {
		slog.Warn("weekly report: prune failed", "err", err)
	} else if n > 0 {
		slog.Info("weekly report: pruned", "count", n, "before", cut)
	}
}

// RegenerateWeeklyReport 是管理员手动生成(或重新生成)某一周的周报:覆盖那一周已有的一份,记审计。
// 还没开始的周不收;当前这一周可以生成,内容只到此刻为止。notify 为真时生成后在后台推送(#463)。
func (s *Services) RegenerateWeeklyReport(actor *model.User, day string, notify bool) (*model.WeeklyReportContent, error) {
	d, err := time.ParseInLocation("2006-01-02", day, time.Local)
	if err != nil {
		return nil, apimsg.Errorf("日期格式应为 YYYY-MM-DD: %s", day)
	}
	start := WeekStartOf(d)
	if start.After(time.Now()) {
		return nil, apimsg.Errorf("这一周还没开始: %s", start.Format("2006-01-02"))
	}
	rep, err := s.GenerateWeeklyReport(start, s.WeeklyOptsNow())
	if err != nil {
		return nil, err
	}
	s.auditAdminAction(actor, "weekly.report.generate week="+rep.WeekStart+" instances="+strconv.Itoa(len(rep.Instances))+
		" notify="+strconv.FormatBool(notify))
	if notify {
		go s.PushWeeklyReport(rep)
	}
	return rep, nil
}

// WeeklySchedule 是报告页顶部显示的定时周报状态。
type WeeklySchedule struct {
	Enabled bool   `json:"enabled"`
	Weekday int    `json:"weekday"`
	At      string `json:"at"`
}

// WeeklyScheduleInfo 读当前的定时周报设置。
func (s *Services) WeeklyScheduleInfo() WeeklySchedule {
	slot := s.weeklySlot(time.Now())
	return WeeklySchedule{Enabled: s.WeeklyEnabled(), Weekday: min(max(s.settingInt(SettingWeeklyWeekday, 1), 1), 7),
		At: slot.Format("15:04")}
}
