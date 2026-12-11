package service

// 周报的读取(#465):管理员与审计员看全部实例;其他人只看得到自己能访问的实例,合计按这些实例重算。

import (
	"time"

	"aegisdb/internal/model"
	"aegisdb/internal/repository"
)

// WeeklyView 是给一个人看的周报。Full=false 时只含他能访问的实例,Overview / Prev 是这些实例的合计。
type WeeklyView struct {
	*model.WeeklyReportContent
	Full bool `json:"full"`
}

// WeeklyFullView 说明这个人能不能看全部实例(管理员、审计员 —— 与推送对象同一批角色)。
func (s *Services) WeeklyFullView(u *model.User) bool {
	if u == nil {
		return false
	}
	for _, code := range s.Repo.RoleCodesForIDs(s.Repo.EffectiveRoleIDs(u)) {
		for _, r := range weeklyPushRoles {
			if code == r {
				return true
			}
		}
	}
	return false
}

// WeeklyReportWeeks 列出已有的周报(新的在前,最多 520 周)。
func (s *Services) WeeklyReportWeeks() ([]repository.WeeklyReportWeek, error) {
	return s.Repo.ListWeeklyReportWeeks(520)
}

// WeeklyReportFor 取某一周的周报,按 u 能看到的范围过滤;还没生成时 found=false。
func (s *Services) WeeklyReportFor(u *model.User, week time.Time) (*WeeklyView, bool, error) {
	rep, found, err := s.WeeklyReport(week)
	if err != nil || !found {
		return nil, found, err
	}
	if s.WeeklyFullView(u) {
		return &WeeklyView{WeeklyReportContent: rep, Full: true}, true, nil
	}
	conns, err := s.Repo.ListConnections()
	if err != nil {
		return nil, false, err
	}
	byID := make(map[int64]*model.Connection, len(conns))
	for i := range conns {
		byID[conns[i].ID] = &conns[i]
	}
	visible := []model.WeeklyInstance{}
	var cur, prev model.WeeklyCounts
	for _, in := range rep.Instances {
		c := byID[in.ConnectionID]
		if c == nil || !s.canAccessConn(u, c) { // 实例已删的那一节只给能看全部的人
			continue
		}
		visible = append(visible, in)
		addCounts(&cur, in.Counts)
		addCounts(&prev, in.Prev)
	}
	rep.Instances, rep.Overview, rep.Prev = visible, cur, prev
	return &WeeklyView{WeeklyReportContent: rep}, true, nil
}
