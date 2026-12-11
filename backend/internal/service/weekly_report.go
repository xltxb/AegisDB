package service

// 慢查询与风险语句周报(#459):按周、按实例从审计记录与巡检报告汇总。
//
// 口径(都只看落在某台实例上的审计行):
//   - 执行:event=exec 且结果是 executed / warn;耗时达到阈值的算慢语句。
//   - 高危语句(risk=high):intercept+rejected(没有审批单号)= 被拦下;intercept+pending = 转审批;
//     exec 且带审批单号 = 审批通过后执行;approve+rejected = 审批驳回(含超时)。
//   - 越权尝试:intercept+rejected 且没有审批单号,不论风险级别 —— 判定层禁止、只读守卫拦下都记成这样。
//     实例访问被拒(用户访问不到的实例)网关不写审计,所以不在其中。
//
// 语句一律抹掉字面量(ai.Sanitize)后按文本合并;非 SQL 引擎的命令里值不带引号、抹不干净,只留命令名。
// 不读执行结果,也不碰回滚快照。

import (
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"aegisdb/internal/ai"
	"aegisdb/internal/apimsg"
	"aegisdb/internal/engines"
	"aegisdb/internal/model"
	"aegisdb/internal/repository"

	"gorm.io/gorm"
)

const (
	weeklySlowMsDefault = 1000
	weeklyTopNDefault   = 20
	weeklySQLMax        = 500 // 周报里一条语句最多留多少字
	weeklyActorsMax     = 5
)

// WeeklyOpts 是生成周报的参数;零值取默认(1 秒、Top 20)。
type WeeklyOpts struct {
	SlowMs int64
	TopN   int
}

func (o WeeklyOpts) norm() WeeklyOpts {
	if o.SlowMs <= 0 {
		o.SlowMs = weeklySlowMsDefault
	}
	if o.TopN <= 0 {
		o.TopN = weeklyTopNDefault
	}
	return o
}

// WeekStartOf 返回 t 所在那一周的周一 00:00(t 的时区)。
func WeekStartOf(t time.Time) time.Time {
	d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
	back := (int(d.Weekday()) + 6) % 7 // 周一 = 0
	return d.AddDate(0, 0, -back)
}

// GenerateWeeklyReport 生成 week 所在那一周(网关时区,周一 00:00 到下周一 00:00)的周报,存进存储库
// (同一周已有一份时覆盖),并返回内容。
func (s *Services) GenerateWeeklyReport(week time.Time, opt WeeklyOpts) (*model.WeeklyReportContent, error) {
	opt = opt.norm()
	from := WeekStartOf(week.In(time.Local))
	to := from.AddDate(0, 0, 7)

	conns, err := s.Repo.ListConnections()
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]*model.Connection, len(conns))
	for i := range conns {
		byID[conns[i].ID] = &conns[i]
	}

	cur := newWeeklyAgg(byID, opt, false)
	if err := s.Repo.EachWeeklyAuditRow(from, to, cur.add); err != nil {
		return nil, apimsg.Errorf("读取本周审计失败: %w", err)
	}
	prev := newWeeklyAgg(byID, opt, true)
	if err := s.Repo.EachWeeklyAuditRow(from.AddDate(0, 0, -7), from, prev.add); err != nil {
		return nil, apimsg.Errorf("读取上周审计失败: %w", err)
	}
	dbTop, err := s.InspectionTopSQLBetween(from.Format("2006-01-02"), to.AddDate(0, 0, -1).Format("2006-01-02"))
	if err != nil {
		return nil, apimsg.Errorf("读取本周巡检报告失败: %w", err)
	}

	out := &model.WeeklyReportContent{
		WeekStart:   from.Format("2006-01-02"),
		WeekEnd:     to.AddDate(0, 0, -1).Format("2006-01-02"),
		GeneratedAt: time.Now(),
		SlowMs:      opt.SlowMs,
		TopN:        opt.TopN,
		Instances:   []model.WeeklyInstance{},
	}
	ids := map[int64]bool{}
	for id := range cur.inst {
		ids[id] = true
	}
	for id := range dbTop {
		ids[id] = true
	}
	for id := range ids {
		wi := cur.instance(id)
		if p := prev.inst[id]; p != nil {
			wi.Prev = p.counts
		}
		wi.DBTop, wi.DBTopDays = weeklyDBTop(dbTop[id], opt.TopN)
		if wi.Name == "" {
			continue // 实例已删、本周又没有审计:没有名字可报
		}
		addCounts(&out.Overview, wi.Counts)
		out.Instances = append(out.Instances, wi)
	}
	for _, p := range prev.inst {
		addCounts(&out.Prev, p.counts)
	}
	sort.Slice(out.Instances, func(i, j int) bool {
		a, b := out.Instances[i], out.Instances[j]
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.ConnectionID < b.ConnectionID
	})

	body, err := fitWeeklyReport(out)
	if err != nil {
		return nil, err
	}
	if _, err := s.Repo.UpsertWeeklyReport(&model.WeeklyReport{WeekStart: out.WeekStart, GeneratedAt: out.GeneratedAt, Content: string(body)}); err != nil {
		return nil, apimsg.Errorf("保存周报失败: %w", err)
	}
	return out, nil
}

// weeklyMaxBytes 是一份周报内容的上限:列是 MEDIUMTEXT(PG 上 octet_length ≤ 16777215),留点余量。
var weeklyMaxBytes = 15 << 20

// fitWeeklyReport 把周报序列化;超过上限时逐级减少每个列表的条数(TopN 减半),减到 1 条还放不下就只留计数,
// 并标 Truncated —— 宁可少列几条,也不能因为存不进去整周没有报告(#485)。
func fitWeeklyReport(out *model.WeeklyReportContent) ([]byte, error) {
	for {
		body, err := json.Marshal(out)
		if err != nil || len(body) <= weeklyMaxBytes {
			return body, err
		}
		out.Truncated = true
		if out.TopN > 1 {
			out.TopN /= 2
		}
		for i := range out.Instances {
			in := &out.Instances[i]
			if out.TopN <= 1 && len(in.Slow)+len(in.DBTop)+len(in.Risky)+len(in.Denials) <= 4 {
				in.Slow, in.DBTop, in.Risky, in.Denials = nil, nil, nil, nil // 只留计数
				continue
			}
			in.Slow = in.Slow[:min(len(in.Slow), out.TopN)]
			in.DBTop = in.DBTop[:min(len(in.DBTop), out.TopN)]
			in.Risky = in.Risky[:min(len(in.Risky), out.TopN)]
			in.Denials = in.Denials[:min(len(in.Denials), out.TopN)]
		}
		empty := true
		for i := range out.Instances {
			in := &out.Instances[i]
			if len(in.Slow)+len(in.DBTop)+len(in.Risky)+len(in.Denials) > 0 {
				empty = false
			}
		}
		if empty && out.TopN <= 1 {
			body, err = json.Marshal(out)
			if err == nil && len(body) > weeklyMaxBytes {
				return nil, apimsg.Errorf("周报太大,只留计数也存不下(%d 字节)", len(body))
			}
			return body, err
		}
	}
}

// WeeklyReport 取某一周(该周任意一天)的周报;还没生成时 found=false。
func (s *Services) WeeklyReport(week time.Time) (rep *model.WeeklyReportContent, found bool, err error) {
	row, err := s.Repo.WeeklyReportByWeek(WeekStartOf(week.In(time.Local)).Format("2006-01-02"))
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	var c model.WeeklyReportContent
	if err := json.Unmarshal([]byte(row.Content), &c); err != nil {
		return nil, false, apimsg.Errorf("周报内容读不出来: %w", err)
	}
	return &c, true, nil
}

// ---- 汇总 ----

type weeklyAgg struct {
	byID       map[int64]*model.Connection
	opt        WeeklyOpts
	countsOnly bool // 上一周只要计数
	inst       map[int64]*weeklyInst
}

type weeklyInst struct {
	id      int64
	name    string
	engine  string
	counts  model.WeeklyCounts
	slow    map[string]*weeklySlow
	risky   map[weeklyActorKey]*model.WeeklyRiskyStmt  // (执行人, 语句)
	denials map[weeklyActorKey]*model.WeeklyDenialItem // (执行人, 入口)
}

// weeklyActorKey 按执行人的 ID 分组(名字会改、会重名;非全量视图按 ID 只给本人看他自己的)。
type weeklyActorKey struct {
	id  int64
	key string
}

type weeklySlow struct {
	count, sum, max int64
	actors          map[int64]*model.WeeklyActorStat
}

func newWeeklyAgg(byID map[int64]*model.Connection, opt WeeklyOpts, countsOnly bool) *weeklyAgg {
	return &weeklyAgg{byID: byID, opt: opt, countsOnly: countsOnly, inst: map[int64]*weeklyInst{}}
}

func (a *weeklyAgg) get(r *repository.WeeklyAuditRow) *weeklyInst {
	wi := a.inst[r.ConnectionID]
	if wi == nil {
		wi = &weeklyInst{id: r.ConnectionID, slow: map[string]*weeklySlow{},
			risky: map[weeklyActorKey]*model.WeeklyRiskyStmt{}, denials: map[weeklyActorKey]*model.WeeklyDenialItem{}}
		if c := a.byID[r.ConnectionID]; c != nil {
			wi.name, wi.engine = c.Name, c.Engine
		} else {
			wi.name = r.Instance // 实例已删:用审计里记下的名字
		}
		a.inst[r.ConnectionID] = wi
	}
	return wi
}

func (a *weeklyAgg) add(rows []repository.WeeklyAuditRow) error {
	for i := range rows {
		a.one(&rows[i])
	}
	return nil
}

func (a *weeklyAgg) one(r *repository.WeeklyAuditRow) {
	high := r.Risk == model.RiskHigh
	var kind string // 高危语句的去向
	wi := a.get(r)
	switch r.EventType {
	case model.AuditEventExec:
		if r.Result != model.ResultExecuted && r.Result != model.ResultWarn {
			return
		}
		wi.counts.Executed++
		if r.ExecMs >= a.opt.SlowMs {
			wi.counts.Slow++
			if !a.countsOnly {
				fp := weeklyFingerprint(wi.engine, r.Command)
				sl := wi.slow[fp]
				if sl == nil {
					sl = &weeklySlow{actors: map[int64]*model.WeeklyActorStat{}}
					wi.slow[fp] = sl
				}
				sl.count++
				sl.sum += r.ExecMs
				sl.max = max(sl.max, r.ExecMs)
				st := sl.actors[r.ActorID]
				if st == nil {
					st = &model.WeeklyActorStat{ActorID: r.ActorID, Actor: r.ActorName}
					sl.actors[r.ActorID] = st
				}
				st.Count++
				st.AvgMs += r.ExecMs // 先累计,出报告时再除
				st.MaxMs = max(st.MaxMs, r.ExecMs)
			}
		}
		switch {
		case high && r.ApprovalNo != "":
			wi.counts.ApprovedExec++
			kind = "approvedExec"
		case high:
			// 高危语句没有审批单就执行了:执行窗口放行、或分层放行。单独计,不然它在任何一栏里都看不见
			wi.counts.HighDirect++
			kind = "direct"
		}
	case model.AuditEventIntercept:
		switch {
		case r.Result == model.ResultRejected && r.ApprovalNo == "":
			wi.counts.Denied++
			if !a.countsOnly {
				k := weeklyActorKey{r.ActorID, r.Source}
				d := wi.denials[k]
				if d == nil {
					d = &model.WeeklyDenialItem{ActorID: r.ActorID, Actor: r.ActorName, Source: r.Source}
					wi.denials[k] = d
				}
				d.Count++
			}
			if high {
				wi.counts.Blocked++
				kind = "blocked"
			}
		case r.Result == model.ResultPending && high:
			wi.counts.ToApproval++
			kind = "toApproval"
		}
	case model.AuditEventApprove:
		if r.Result == model.ResultRejected && high {
			wi.counts.Rejected++
			kind = "rejected"
		}
	}
	if kind == "" || a.countsOnly {
		return
	}
	k := weeklyActorKey{r.ActorID, weeklyFingerprint(wi.engine, r.Command)}
	rs := wi.risky[k]
	if rs == nil {
		rs = &model.WeeklyRiskyStmt{ActorID: r.ActorID, Actor: r.ActorName, SQL: k.key}
		wi.risky[k] = rs
	}
	switch kind {
	case "blocked":
		rs.Blocked++
	case "toApproval":
		rs.ToApproval++
	case "approvedExec":
		rs.ApprovedExec++
	case "rejected":
		rs.Rejected++
	case "direct":
		rs.Direct++
	}
}

// instance 把一台实例的汇总整理成周报里的一节(各列表排序、截到 Top N)。实例本周没有审计时只带名字。
func (a *weeklyAgg) instance(id int64) model.WeeklyInstance {
	wi := a.inst[id]
	if wi == nil {
		out := model.WeeklyInstance{ConnectionID: id, Slow: []model.WeeklySlowStmt{},
			Risky: []model.WeeklyRiskyStmt{}, Denials: []model.WeeklyDenialItem{}}
		if c := a.byID[id]; c != nil {
			out.Name, out.Engine = c.Name, c.Engine
		}
		return out
	}
	out := model.WeeklyInstance{ConnectionID: id, Name: wi.name, Engine: wi.engine, Counts: wi.counts,
		Slow: []model.WeeklySlowStmt{}, Risky: []model.WeeklyRiskyStmt{}, Denials: []model.WeeklyDenialItem{}}
	for fp, sl := range wi.slow {
		per := make([]model.WeeklyActorStat, 0, len(sl.actors))
		for _, st := range sl.actors {
			x := *st
			x.AvgMs /= x.Count
			per = append(per, x)
		}
		sort.Slice(per, func(i, j int) bool {
			if per[i].Count != per[j].Count {
				return per[i].Count > per[j].Count
			}
			return per[i].ActorID < per[j].ActorID
		})
		names := make([]string, 0, min(len(per), weeklyActorsMax))
		for _, x := range per[:min(len(per), weeklyActorsMax)] {
			names = append(names, x.Actor)
		}
		out.Slow = append(out.Slow, model.WeeklySlowStmt{SQL: fp, Count: sl.count, MaxMs: sl.max,
			AvgMs: sl.sum / sl.count, Actors: names, PerActor: per})
	}
	sort.Slice(out.Slow, func(i, j int) bool {
		x, y := out.Slow[i], out.Slow[j]
		if x.MaxMs != y.MaxMs {
			return x.MaxMs > y.MaxMs
		}
		if x.Count != y.Count {
			return x.Count > y.Count
		}
		return x.SQL < y.SQL
	})
	out.Slow = out.Slow[:min(len(out.Slow), a.opt.TopN)]

	for _, rs := range wi.risky {
		out.Risky = append(out.Risky, *rs)
	}
	total := func(r model.WeeklyRiskyStmt) int64 {
		return r.Blocked + r.ToApproval + r.ApprovedExec + r.Rejected + r.Direct
	}
	sort.Slice(out.Risky, func(i, j int) bool {
		x, y := out.Risky[i], out.Risky[j]
		if total(x) != total(y) {
			return total(x) > total(y)
		}
		if x.Actor != y.Actor {
			return x.Actor < y.Actor
		}
		return x.SQL < y.SQL
	})
	out.Risky = out.Risky[:min(len(out.Risky), a.opt.TopN)]

	for _, d := range wi.denials {
		out.Denials = append(out.Denials, *d)
	}
	sort.Slice(out.Denials, func(i, j int) bool {
		x, y := out.Denials[i], out.Denials[j]
		if x.Count != y.Count {
			return x.Count > y.Count
		}
		if x.Actor != y.Actor {
			return x.Actor < y.Actor
		}
		return x.Source < y.Source
	})
	out.Denials = out.Denials[:min(len(out.Denials), a.opt.TopN)]
	return out
}

func addCounts(dst *model.WeeklyCounts, c model.WeeklyCounts) {
	dst.Executed += c.Executed
	dst.Slow += c.Slow
	dst.Blocked += c.Blocked
	dst.ToApproval += c.ToApproval
	dst.ApprovedExec += c.ApprovedExec
	dst.Rejected += c.Rejected
	dst.HighDirect += c.HighDirect
	dst.Denied += c.Denied
}

// weeklyDBTop 把一台实例本周各天巡检里的 Top SQL 按(库, 语句)合并。数据库的统计是累计值,不能按天相加,
// 取本周最后一次出现时的值;按累计耗时排,截到 Top N。days 是有巡检报告的日期。
func weeklyDBTop(byDay map[string][]model.InspectionTopSQL, topN int) ([]model.WeeklyDBStmt, []string) {
	days := make([]string, 0, len(byDay))
	for d := range byDay {
		days = append(days, d)
	}
	sort.Strings(days)
	merged := map[[2]string]*model.WeeklyDBStmt{}
	for _, d := range days { // 按日期从早到晚,后面的覆盖前面的
		for _, st := range byDay[d] {
			k := [2]string{st.DB, st.SQL}
			m := merged[k]
			if m == nil {
				m = &model.WeeklyDBStmt{SQL: clipRunes(st.SQL, weeklySQLMax), DB: st.DB}
				merged[k] = m
			}
			m.Calls, m.TotalSec, m.AvgMs, m.AsOf = st.Calls, st.TotalSec, st.AvgMs, d
			m.Days++
		}
	}
	out := make([]model.WeeklyDBStmt, 0, len(merged))
	for _, m := range merged {
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TotalSec != out[j].TotalSec {
			return out[i].TotalSec > out[j].TotalSec
		}
		return out[i].SQL < out[j].SQL
	})
	return out[:min(len(out), topN)], days
}

// weeklyFingerprint 把一条命令变成周报里的样子:抹字面量、压空白、截断。非 SQL 引擎的命令里值不带引号
// (Redis 的 SET k v、Mongo / ES / DynamoDB 的 JSON),抹不干净,只留命令名;引擎认不出(实例已删)时同样只留
// 命令名 —— 不知道怎么抹,就不留(#485)。
func weeklyFingerprint(engine, cmd string) string {
	cmd = strings.TrimSpace(cmd)
	switch engines.FamilyOf(engine) {
	case engines.FamilyNone:
		return weeklyFirstWord(cmd)
	case engines.FamilyRedis:
		return weeklyFirstWord(cmd)
	case engines.FamilyDynamoDB:
		// API 名后面可以不加空格直接接 JSON(PutItem{...}):只取开头那串字母
		return strings.ToUpper(clipRunes(leadingLetters(cmd), 64)) + " …"
	case engines.FamilyMongo:
		if i := strings.IndexByte(cmd, '('); i > 0 {
			head := strings.Join(strings.Fields(cmd[:i]), "")
			if !strings.ContainsAny(head, "{[\"'") {
				return clipRunes(head, 128) + "(…)"
			}
		}
		return weeklyFirstWord(cmd)
	case engines.FamilyElasticsearch:
		f := strings.Fields(cmd)
		if len(f) == 0 {
			return ""
		}
		out := strings.ToUpper(leadingLetters(f[0]))
		if len(f) > 1 {
			path := strings.SplitN(strings.TrimPrefix(f[1], "/"), "?", 2)[0]
			out += " /" + strings.SplitN(path, "/", 2)[0]
		}
		return clipRunes(out, 128) + " …"
	}
	return clipRunes(strings.Join(strings.Fields(ai.Sanitize(engine, cmd)), " "), weeklySQLMax)
}

// weeklyFirstWord 只留命令开头那个词(字母、数字、下划线、点),其余一概不留。
func weeklyFirstWord(cmd string) string {
	end := 0
	for end < len(cmd) {
		c := cmd[end]
		if c == '_' || c == '.' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			end++
			continue
		}
		break
	}
	if end == 0 {
		return "…"
	}
	return strings.ToUpper(clipRunes(cmd[:end], 64)) + " …"
}

// leadingLetters 是开头那串字母。
func leadingLetters(s string) string {
	end := 0
	for end < len(s) && ((s[end] >= 'a' && s[end] <= 'z') || (s[end] >= 'A' && s[end] <= 'Z')) {
		end++
	}
	return s[:end]
}
