package service

// 权限复核(#479):每个人此刻持有的权限一览 —— 角色、单独设的实例标签、生效中的临时角色、有效的查询授权,
// 以及最近一次登录 / 执行。标出很久没用的账号与快到期的授权,给定期复核用;可导出 CSV。
// 只给平台管理员与审计员(与全量审计同一道闸)。

import (
	"bytes"
	"encoding/csv"
	"sort"
	"strconv"
	"strings"
	"time"

	"aegisdb/internal/model"
)

// 复核的三个阈值(#489 起是设置项):多少天没登录也没执行算很久没用、临时角色 / 查询授权多少天内到期算快到期。
const (
	SettingReviewStaleDays         = "review.staleDays"
	SettingReviewTempExpiringDays  = "review.tempExpiringDays"
	SettingReviewGrantExpiringDays = "review.grantExpiringDays"
)

func (s *Services) reviewDays() (stale, temp, grant int) {
	return min(max(s.settingInt(SettingReviewStaleDays, 90), 1), 3650),
		min(max(s.settingInt(SettingReviewTempExpiringDays, 3), 1), 90),
		min(max(s.settingInt(SettingReviewGrantExpiringDays, 7), 1), 365)
}

// ReviewTempRole / ReviewGrant 是复核行里的一项授权。
type ReviewTempRole struct {
	Role   string    `json:"role"`
	EndsAt time.Time `json:"endsAt"`
}
type ReviewGrant struct {
	Source string    `json:"source"`
	DB     string    `json:"db"`
	EndsAt time.Time `json:"endsAt"`
}

// AccessReviewRow 是一个人的权限一览。
type AccessReviewRow struct {
	UserID      int64            `json:"userId"`
	Name        string           `json:"name"`
	Email       string           `json:"email"`
	Dept        string           `json:"dept"`
	Status      string           `json:"status"`
	Kind        string           `json:"kind"`
	Roles       []string         `json:"roles"`
	Tags        []string         `json:"tags"` // 单独设的实例标签;空 = 按角色
	TempRoles   []ReviewTempRole `json:"tempRoles"`
	QueryGrants []ReviewGrant    `json:"queryGrants"`
	LastLogin   *time.Time       `json:"lastLogin,omitempty"`
	LastExec    *time.Time       `json:"lastExec,omitempty"`
	Stale       bool             `json:"stale"`    // 在用的账号,很久没登录也没执行
	Expiring    bool             `json:"expiring"` // 有快到期的临时角色或查询授权
}

// AccessReviewData 是复核视图的全部内容。
type AccessReviewData struct {
	GeneratedAt       time.Time         `json:"generatedAt"`
	StaleDays         int               `json:"staleDays"`
	TempExpiringDays  int               `json:"tempExpiringDays"`
	GrantExpiringDays int               `json:"grantExpiringDays"`
	Rows              []AccessReviewRow `json:"rows"`
}

// AccessReview 汇总每个人此刻持有的权限。
func (s *Services) AccessReview(now time.Time) (*AccessReviewData, error) {
	users, err := s.Repo.ListUsers()
	if err != nil {
		return nil, err
	}
	roles, err := s.Repo.ListRoles()
	if err != nil {
		return nil, err
	}
	roleName := make(map[int64]string, len(roles))
	for _, r := range roles {
		roleName[r.ID] = r.Name
	}
	members, err := s.Repo.RoleMemberships()
	if err != nil {
		return nil, err
	}
	temps, err := s.Repo.ActiveTempRoleGrants(now)
	if err != nil {
		return nil, err
	}
	tempBy := map[int64][]ReviewTempRole{}
	for _, g := range temps {
		tempBy[g.UserID] = append(tempBy[g.UserID], ReviewTempRole{Role: roleName[g.RoleID], EndsAt: g.EndsAt})
	}
	grants, err := s.Repo.ActiveQueryGrantsAll()
	if err != nil {
		return nil, err
	}
	connName := map[int64]string{}
	grantBy := map[int64][]ReviewGrant{}
	for _, g := range grants {
		if !now.Before(g.EndsAt) {
			continue // 到点就失效,不等过期任务
		}
		name, ok := connName[g.ConnectionID]
		if !ok {
			if c, cerr := s.Repo.GetConnection(g.ConnectionID); cerr == nil && c != nil {
				name = c.Name
			}
			connName[g.ConnectionID] = name
		}
		grantBy[g.UserID] = append(grantBy[g.UserID], ReviewGrant{Source: name, DB: g.DBName, EndsAt: g.EndsAt})
	}
	logins, err := s.Repo.LastAuditAtByActor(model.AuditEventLogin)
	if err != nil {
		return nil, err
	}
	execs, err := s.Repo.LastAuditAtByActor(model.AuditEventExec)
	if err != nil {
		return nil, err
	}

	staleDays, tempDays, grantDays := s.reviewDays()
	staleBefore := now.AddDate(0, 0, -staleDays)
	out := &AccessReviewData{GeneratedAt: now, StaleDays: staleDays, TempExpiringDays: tempDays, GrantExpiringDays: grantDays,
		Rows: []AccessReviewRow{}}
	for i := range users {
		u := &users[i]
		row := AccessReviewRow{UserID: u.ID, Name: u.Name, Email: u.Email, Dept: u.Dept, Status: u.Status, Kind: u.Kind,
			Roles: []string{}, TempRoles: tempBy[u.ID], QueryGrants: grantBy[u.ID]}
		seen := map[int64]bool{}
		for _, id := range append([]int64{u.RoleID}, members[u.ID]...) {
			if id != 0 && !seen[id] && roleName[id] != "" {
				seen[id] = true
				row.Roles = append(row.Roles, roleName[id])
			}
		}
		row.Tags, _ = s.Repo.TagsForUser(u.ID)
		if row.Tags == nil {
			row.Tags = []string{}
		}
		if row.TempRoles == nil {
			row.TempRoles = []ReviewTempRole{}
		}
		if row.QueryGrants == nil {
			row.QueryGrants = []ReviewGrant{}
		}
		var last time.Time
		if t, ok := logins[u.ID]; ok {
			row.LastLogin, last = &t, t
		}
		if t, ok := execs[u.ID]; ok {
			row.LastExec = &t
			if t.After(last) {
				last = t
			}
		}
		row.Stale = u.Status == "active" && last.Before(staleBefore)
		for _, t := range row.TempRoles {
			row.Expiring = row.Expiring || t.EndsAt.Before(now.AddDate(0, 0, tempDays))
		}
		for _, g := range row.QueryGrants {
			row.Expiring = row.Expiring || g.EndsAt.Before(now.AddDate(0, 0, grantDays))
		}
		out.Rows = append(out.Rows, row)
	}
	sort.SliceStable(out.Rows, func(i, j int) bool { return out.Rows[i].UserID < out.Rows[j].UserID })
	return out, nil
}

// AccessReviewCSV 把复核导出成 CSV(带 UTF-8 BOM,Excel 打开不乱码),并记审计。en 为真时表头用英文。
func (s *Services) AccessReviewCSV(actor *model.User, en bool) ([]byte, error) {
	d, err := s.AccessReview(time.Now())
	if err != nil {
		return nil, err
	}
	head := []string{"用户", "邮箱", "部门", "状态", "角色", "单独设的实例标签", "临时角色(到期)", "查询授权(到期)", "最近登录", "最近执行", "很久没用", "快到期"}
	if en {
		head = []string{"User", "Email", "Department", "Status", "Roles", "Own instance tags", "Temporary roles (expires)", "Query grants (expires)",
			"Last login", "Last execution", "Unused for long", "Expiring soon"}
	}
	stamp := func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return t.Format("2006-01-02 15:04")
	}
	yes := func(b bool) string {
		if !b {
			return ""
		}
		if en {
			return "yes"
		}
		return "是"
	}
	var buf bytes.Buffer
	buf.WriteString("\xef\xbb\xbf") // UTF-8 BOM
	w := csv.NewWriter(&buf)
	_ = w.Write(head)
	for _, r := range d.Rows {
		var temps, grants []string
		for _, t := range r.TempRoles {
			temps = append(temps, r2(t.Role, t.EndsAt))
		}
		for _, g := range r.QueryGrants {
			grants = append(grants, r2(g.Source+"/"+g.DB, g.EndsAt))
		}
		_ = w.Write([]string{csvSanitize(r.Name), csvSanitize(r.Email), csvSanitize(r.Dept), r.Status, csvSanitize(strings.Join(r.Roles, "; ")),
			csvSanitize(strings.Join(r.Tags, "; ")), csvSanitize(strings.Join(temps, "; ")), csvSanitize(strings.Join(grants, "; ")),
			stamp(r.LastLogin), stamp(r.LastExec), yes(r.Stale), yes(r.Expiring)})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, err
	}
	s.auditAdminAction(actor, "access.review.export rows="+strconv.Itoa(len(d.Rows)))
	return buf.Bytes(), nil
}

func r2(what string, ends time.Time) string { return what + "(" + ends.Format("2006-01-02") + ")" }
