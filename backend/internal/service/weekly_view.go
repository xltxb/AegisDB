package service

// 周报的读取(#465,#485 收紧):
//   - 管理员与审计员(且在管理后台 IP 白名单内)看全部实例、全部人;
//   - 其他人只看自己能访问的实例:计数照常,慢语句、高危语句、越权尝试只留本人的那一份(与审计「只看自己」一致);
//   - 库侧 Top SQL 来自巡检,只给有巡检权限的人(平台管理员、DBA 负责人、DBA L2),与巡检报告本身同一口径。

import (
	"time"

	"aegisdb/internal/model"
	"aegisdb/internal/repository"
)

// WeeklyView 是给一个人看的周报。Full=false 时只含他能访问的实例,Overview / Prev 是这些实例的合计。
type WeeklyView struct {
	*model.WeeklyReportContent
	Full bool `json:"full"`
	// DBTopHidden:库侧 Top SQL 因为没有巡检权限而没给(界面据此说明,而不是显示成"没有")
	DBTopHidden bool `json:"dbTopHidden,omitempty"`
}

// WeeklyFullView 说明这个人能不能看全部实例、全部人(管理员、审计员 —— 与推送对象同一批角色)。
// adminIPOK 是这次请求是否在管理后台 IP 白名单内:白名单外按普通用户处理(与 /audit 白名单外降级为只看本人一致)。
func (s *Services) WeeklyFullView(u *model.User, adminIPOK bool) bool {
	if u == nil || !adminIPOK {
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

// canViewInspection 与 middleware.InspectionViewer 同一口径:平台管理员、DBA 负责人、DBA L2。
func (s *Services) canViewInspection(u *model.User) bool {
	if u == nil {
		return false
	}
	for _, code := range s.Repo.RoleCodesForIDs(s.Repo.EffectiveRoleIDs(u)) {
		switch code {
		case "admin", "owner", "l2":
			return true
		}
	}
	return false
}

// WeeklyReportWeeks 列出已有的周报(新的在前,最多 520 周)。
func (s *Services) WeeklyReportWeeks() ([]repository.WeeklyReportWeek, error) {
	return s.Repo.ListWeeklyReportWeeks(520)
}

// WeeklyReportFor 取某一周的周报,按 u 能看到的范围过滤;还没生成时 found=false。
func (s *Services) WeeklyReportFor(u *model.User, week time.Time, adminIPOK bool) (*WeeklyView, bool, error) {
	rep, found, err := s.WeeklyReport(week)
	if err != nil || !found {
		return nil, found, err
	}
	if s.WeeklyFullView(u, adminIPOK) {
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
	inspect := s.canViewInspection(u)
	visible := []model.WeeklyInstance{}
	var cur, prev model.WeeklyCounts
	for _, in := range rep.Instances {
		c := byID[in.ConnectionID]
		if c == nil || !s.canAccessConn(u, c) { // 实例已删的那一节只给能看全部的人
			continue
		}
		in.Slow, in.Risky, in.Denials = onlyOwnSlow(in.Slow, u), onlyOwnRisky(in.Risky, u), onlyOwnDenials(in.Denials, u)
		if !inspect {
			in.DBTop, in.DBTopDays = []model.WeeklyDBStmt{}, []string{}
		}
		visible = append(visible, in)
		addCounts(&cur, in.Counts)
		addCounts(&prev, in.Prev)
	}
	rep.Instances, rep.Overview, rep.Prev = visible, cur, prev
	return &WeeklyView{WeeklyReportContent: rep, DBTopHidden: !inspect}, true, nil
}

// onlyOwnSlow 只留本人跑过的慢语句,次数 / 耗时换成他自己的那一份。按 ID 认人(旧报告没有按人拆分的,一条也不给)。
func onlyOwnSlow(in []model.WeeklySlowStmt, u *model.User) []model.WeeklySlowStmt {
	out := []model.WeeklySlowStmt{}
	for _, st := range in {
		for _, a := range st.PerActor {
			if a.ActorID == u.ID {
				out = append(out, model.WeeklySlowStmt{SQL: st.SQL, Count: a.Count, MaxMs: a.MaxMs, AvgMs: a.AvgMs, Actors: []string{a.Actor}})
				break
			}
		}
	}
	return out
}

func onlyOwnRisky(in []model.WeeklyRiskyStmt, u *model.User) []model.WeeklyRiskyStmt {
	out := []model.WeeklyRiskyStmt{}
	for _, r := range in {
		if r.ActorID == u.ID {
			out = append(out, r)
		}
	}
	return out
}

func onlyOwnDenials(in []model.WeeklyDenialItem, u *model.User) []model.WeeklyDenialItem {
	out := []model.WeeklyDenialItem{}
	for _, d := range in {
		if d.ActorID == u.ID {
			out = append(out, d)
		}
	}
	return out
}
