package bootstrap

// 网关定期巡检与智能诊断(.scratch/db-inspect)。目标库是 testpg 起的真实 PostgreSQL。

import (
	"aegisdb/internal/model"
	"aegisdb/internal/service"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

type inspectRunReport struct {
	ID            int64  `json:"id"`
	ConnectionID  int64  `json:"connectionId"`
	ReportDate    string `json:"reportDate"`
	Score         *int   `json:"score"`
	Level         string `json:"level"`
	Source        string `json:"source"`
	CriticalCount int    `json:"criticalCount"`
	WarningCount  int    `json:"warningCount"`
	InfoCount     int    `json:"infoCount"`
	Findings      []struct {
		Severity string `json:"severity"`
		Category string `json:"category"`
		Title    string `json:"title"`
	} `json:"findings"`
}

type diagnoseOut struct {
	Score    int    `json:"score"`
	Level    string `json:"level"`
	Findings []struct {
		Severity string `json:"severity"`
		Category string `json:"category"`
		Title    string `json:"title"`
	} `json:"findings"`
	Snapshot *struct {
		Family  string `json:"family"`
		Version string `json:"version"`
	} `json:"snapshot"`
	AI struct {
		Ran             bool                                    `json:"ran"`
		Model           string                                  `json:"model"`
		Summary         string                                  `json:"summary"`
		RootCause       string                                  `json:"rootCause"`
		Error           string                                  `json:"error"`
		Findings        []struct{ Severity, Title string }      `json:"findings"`
		Recommendations []struct{ Priority, Title, SQL string } `json:"recommendations"`
	} `json:"ai"`
}

// 立即巡检:网关采集真实 PG,出今天的报告(source = gateway),列表、详情、页面都能看到。
func TestInspectRun_GatewayWritesTodaysReport(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	conn := app.realPGConnIn(admin, "dev", "insp-pg")

	// 保存路径没配:拒绝,码与外部推送一致
	if r := app.do(http.MethodPost, "/api/v1/inspection-reports/run", admin, map[string]any{"instanceId": conn}); r.Code != 42602 {
		t.Fatalf("没配保存路径应返回 42602,实际 %d %s", r.Code, r.Msg)
	}
	app.setSettings(admin, map[string]any{"inspection.savePath": t.TempDir()})

	r := app.do(http.MethodPost, "/api/v1/inspection-reports/run", admin, map[string]any{"instanceId": conn})
	eq(t, r.Code, 0, "立即巡检:"+r.Msg)
	var rep inspectRunReport
	_ = json.Unmarshal(r.Data, &rep)
	if rep.Source != "gateway" || rep.Score == nil || rep.ReportDate != time.Now().Format("2006-01-02") || rep.Level == "" {
		t.Fatalf("网关报告: %+v", rep)
	}
	if rep.CriticalCount+rep.WarningCount+rep.InfoCount != len(rep.Findings) {
		t.Errorf("条数与问题列表不符: %+v", rep)
	}

	// 同一天再巡:覆盖,不新增
	r2 := app.do(http.MethodPost, "/api/v1/inspection-reports/run", admin, map[string]any{"instanceId": conn})
	var rep2 inspectRunReport
	_ = json.Unmarshal(r2.Data, &rep2)
	if rep2.ID != rep.ID {
		t.Errorf("同实例同日应覆盖同一份报告: %d vs %d", rep2.ID, rep.ID)
	}

	// 最新列表:标出可巡检、来源是网关
	var latest struct {
		Items []struct {
			ConnectionID int64             `json:"connectionId"`
			Inspectable  bool              `json:"inspectable"`
			Report       *inspectRunReport `json:"report"`
		} `json:"items"`
		Schedule struct {
			Enabled bool   `json:"enabled"`
			DailyAt string `json:"dailyAt"`
		} `json:"schedule"`
	}
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/inspection-reports/latest", admin, nil).Data, &latest)
	found := false
	for _, it := range latest.Items {
		if it.ConnectionID == conn {
			found = true
			if !it.Inspectable || it.Report == nil || it.Report.Source != "gateway" {
				t.Errorf("最新列表这一行: %+v", it)
			}
		}
	}
	if !found || latest.Schedule.Enabled || latest.Schedule.DailyAt != "03:00" {
		t.Errorf("列表或定时设置不对: found=%v %+v", found, latest.Schedule)
	}

	// 报告页面
	_, _, page := app.rawWithHeaders("/api/v1/inspection-reports/"+itoa(rep.ID)+"/html", admin)
	if !strings.Contains(page, "insp-pg") || !strings.Contains(page, "运行概况") || !strings.Contains(page, "由 AegisDB 网关采集") {
		t.Errorf("报告页面内容不对: %.300s", page)
	}

	// 审计
	if len(app.auditCommandsLike("inspection.run 立即巡检")) == 0 {
		t.Error("立即巡检应记审计")
	}
}

// 能力矩阵里没有 inspect 的引擎:按统一的 42700 拒绝,不去连。
func TestInspectRun_UnsupportedEngineIsRefused(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	app.setSettings(admin, map[string]any{"inspection.savePath": t.TempDir()})
	id := app.addConn(admin, "insp-ch", "ClickHouse", "dev", "10.0.0.1", "default", "u", "p")
	for _, path := range []string{"/run", "/diagnose"} {
		if r := app.do(http.MethodPost, "/api/v1/inspection-reports"+path, admin, map[string]any{"instanceId": id}); r.Code != 42700 {
			t.Errorf("%s: ClickHouse 应返回 42700,实际 %d %s", path, r.Code, r.Msg)
		}
	}
	// 研发只读没有巡检菜单
	dev := app.login("zhaolei@aegisdb.io", "aegisdb123") // 研发只读,没有巡检菜单
	if r := app.do(http.MethodPost, "/api/v1/inspection-reports/diagnose", dev, map[string]any{"instanceId": id}); r.Code == 0 {
		t.Error("没有巡检权限的人不能做诊断")
	}
}

const aiInspectReply = `{"summary":"实例整体健康,连接与缓存正常。",
 "rootCause":"慢的原因可能是某张表缺少索引导致的全表扫描。",
 "findings":[{"severity":"critical","title":"统计信息过期","object":"public.orders","detail":"建议 ANALYZE"},
             {"severity":"info","title":"","object":"","detail":"空标题丢弃"}],
 "recommendations":[{"priority":"high","title":"补充索引","detail":"低峰期建索引","sql":"CREATE INDEX CONCURRENTLY idx_o ON orders(status)"},
                    {"priority":"urgent","title":"更新统计信息","detail":"执行 ANALYZE","sql":""}]}`

// 智能诊断:AI 打开时发出去的只有快照与抹过的描述;AI 的问题最高到 warning,结果不入报告表。
func TestInspectDiagnose_AIAnalysesSanitizedSnapshot(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	conn := app.realPGConnIn(admin, "dev", "diag-pg")
	var seen []string
	srv, calls := fakeClaude(t, "sk-i", func(_, user string) string {
		seen = append(seen, user)
		return aiInspectReply
	})

	// AI 没开:照样给规则结论,说明 AI 为什么没参与
	r := app.do(http.MethodPost, "/api/v1/inspection-reports/diagnose", admin, map[string]any{"instanceId": conn})
	eq(t, r.Code, 0, "诊断:"+r.Msg)
	var off diagnoseOut
	_ = json.Unmarshal(r.Data, &off)
	if off.AI.Ran || off.AI.Error == "" || off.Snapshot == nil || off.Snapshot.Family != "postgres" || calls.Load() != 0 {
		t.Fatalf("AI 关着: %+v", off)
	}

	app.setSettings(admin, map[string]any{"ai.enabled": true, "ai.baseUrl": srv.URL, "ai.apiKey": "sk-i", "ai.inspectAssist": true})
	r = app.do(http.MethodPost, "/api/v1/inspection-reports/diagnose", admin, map[string]any{
		"instanceId": conn, "question": "从 10 点开始查询变慢,报错 WHERE phone = '13800138000'"})
	eq(t, r.Code, 0, "诊断:"+r.Msg)
	var out diagnoseOut
	_ = json.Unmarshal(r.Data, &out)
	if !out.AI.Ran || out.AI.Model != "claude-opus-5-5" || out.AI.RootCause == "" || out.AI.Summary == "" {
		t.Fatalf("AI 应跑过: %+v", out.AI)
	}
	if len(out.AI.Findings) != 1 || out.AI.Findings[0].Severity != "warning" {
		t.Errorf("空标题丢弃、critical 压到 warning: %+v", out.AI.Findings)
	}
	if len(out.AI.Recommendations) != 2 || out.AI.Recommendations[0].SQL == "" {
		t.Errorf("建议: %+v", out.AI.Recommendations)
	}
	if calls.Load() != 1 || strings.Contains(seen[0], "13800138000") || !strings.Contains(seen[0], "phone = '?'") ||
		!strings.Contains(seen[0], "运行快照") || !strings.Contains(seen[0], "从 10 点开始查询变慢") {
		t.Fatalf("发给模型的内容不对: %v", seen)
	}
	// 诊断不入报告表
	var n int64
	app.repo.DB().Table("tbl_inspection_report").Where("connection_id = ?", conn).Count(&n)
	if n != 0 {
		t.Errorf("诊断不该写报告,实际 %d 份", n)
	}
	if len(app.auditCommandsLike("inspection.diagnose 智能诊断")) == 0 {
		t.Error("诊断应记审计")
	}

	// 定期巡检打开 AI:AI 的问题并进报告,分类 ai,不扣分
	app.setSettings(admin, map[string]any{"inspection.savePath": t.TempDir()})
	r = app.do(http.MethodPost, "/api/v1/inspection-reports/run", admin, map[string]any{"instanceId": conn})
	eq(t, r.Code, 0, "巡检:"+r.Msg)
	var rep inspectRunReport
	_ = json.Unmarshal(r.Data, &rep)
	ai := 0
	for _, f := range rep.Findings {
		if f.Category == "ai" {
			ai++
			if f.Severity == "critical" || !strings.HasPrefix(f.Title, "AI · ") {
				t.Errorf("AI 问题: %+v", f)
			}
		}
	}
	if ai != 1 || rep.Score == nil || *rep.Score != out.Score {
		t.Errorf("AI 问题应并入且不扣分: ai=%d score=%v rule=%d", ai, rep.Score, out.Score)
	}
}

// 设置校验:时刻必须是 HH:MM,并发 1–8。
func TestInspectSettings_Validated(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	for _, bad := range []map[string]any{{"inspect.dailyAt": "25:00"}, {"inspect.dailyAt": 3}, {"inspect.concurrency": 9}} {
		if r := app.do(http.MethodPut, "/api/v1/settings", admin, bad); r.Code == 0 {
			t.Errorf("应拒绝 %v", bad)
		}
	}
	app.setSettings(admin, map[string]any{"inspect.enabled": true, "inspect.dailyAt": "4:05", "inspect.concurrency": 3})
	if s := app.svc.InspectScheduleInfo(); !s.Enabled || s.DailyAt != "04:05" {
		t.Errorf("设置: %+v", s)
	}
}

// 定时:启动时已过点不补跑;到点跑一次,同一天不再跑;关着不跑。
func TestInspectTick_OncePerDayAndNotAtStartup(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	app.setSettings(admin, map[string]any{"inspect.enabled": true, "inspect.dailyAt": "03:00"})
	day := func(d, h, m int) time.Time { return time.Date(2026, 12, d, h, m, 0, 0, time.Local) }
	if app.svc.InspectTick(day(7, 9, 0)) {
		t.Fatal("进程启动时已过点:不补跑")
	}
	if app.svc.InspectTick(day(7, 23, 59)) {
		t.Fatal("今天已算跑过")
	}
	if app.svc.InspectTick(day(8, 2, 59)) {
		t.Fatal("没到点")
	}
	if !app.svc.InspectTick(day(8, 3, 0)) {
		t.Fatal("到点该跑")
	}
	if app.svc.InspectTick(day(8, 3, 1)) {
		t.Fatal("同一天只跑一次")
	}
	app.setSettings(admin, map[string]any{"inspect.enabled": false})
	if app.svc.InspectTick(day(9, 3, 0)) {
		t.Fatal("关着不跑")
	}
}

// 巡检报告结构化存下 Top SQL(#456):抹过字面量,按日期范围取得出来(慢查询周报用)。
func TestInspectRun_StoresTopSQL(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	conn := app.realPGConnIn(admin, "dev", "insp-topsql")
	app.setSettings(admin, map[string]any{"inspection.savePath": t.TempDir()})
	// 每个用例一个新库:pg_stat_statements 视图要在这个库里装上扩展才查得到(服务器已预加载)
	if r := app.execSQL(admin, conn, "CREATE EXTENSION IF NOT EXISTS pg_stat_statements"); r.Code != 0 {
		t.Skipf("装不上 pg_stat_statements:%s", r.Msg)
	}
	for i := 0; i < 5; i++ {
		_ = app.execSQL(admin, conn, "SELECT 'topsql-secret-42' AS x, pg_sleep(0.01)")
	}
	r := app.do(http.MethodPost, "/api/v1/inspection-reports/run", admin, map[string]any{"instanceId": conn})
	eq(t, r.Code, 0, "立即巡检:"+r.Msg)
	var row model.InspectionReport
	app.repo.DB().Where("connection_id = ?", conn).Order("id desc").First(&row)
	if row.TopSQL == "" {
		t.Fatalf("报告应存下 Top SQL(测试 PG 要预加载 pg_stat_statements): %s", row.Findings)
	}
	if strings.Contains(row.TopSQL, "topsql-secret-42") {
		t.Errorf("存下的 Top SQL 应已抹掉字面量: %.300s", row.TopSQL)
	}
	today := time.Now().Format("2006-01-02")
	got, err := app.svc.InspectionTopSQLBetween(today, today)
	if err != nil || len(got[conn][today]) == 0 {
		t.Fatalf("按日期取 Top SQL: %v %v", len(got[conn][today]), err)
	}
	if st := got[conn][today][0]; st.SQL == "" || st.Calls <= 0 {
		t.Errorf("Top SQL 的内容: %+v", st)
	}
}

// 定时周报(#461):到点生成上一周的;启动时已过点不补跑;一周只跑一次;关着不跑;生成后按保留周数清理。
func TestWeeklyTick_ScheduleAndPrune(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	app.setSettings(admin, map[string]any{"weekly.enabled": true, "weekly.weekday": 1, "weekly.at": "06:00", "weekly.retentionWeeks": 4})
	day := func(d, h, m int) time.Time { return time.Date(2026, 12, d, h, m, 0, 0, time.Local) }
	for _, w := range []string{"2026-11-09", "2026-11-16"} {
		if _, err := app.repo.UpsertWeeklyReport(&model.WeeklyReport{WeekStart: w, GeneratedAt: time.Now(), Content: "{}"}); err != nil {
			t.Fatal(err)
		}
	}
	if app.svc.WeeklyTick(day(7, 9, 0)) { // 周一 09:00,进程第一次看到这一周就已过点
		t.Fatal("启动时已过点不应补跑")
	}
	if app.svc.WeeklyTick(day(9, 9, 0)) {
		t.Fatal("同一周不应再跑")
	}
	if app.svc.WeeklyTick(day(14, 5, 59)) {
		t.Fatal("没到点不应跑")
	}
	if !app.svc.WeeklyTick(day(14, 6, 0)) {
		t.Fatal("到点应生成")
	}
	if app.svc.WeeklyTick(day(14, 7, 0)) {
		t.Fatal("一周只跑一次")
	}
	var weeks []string
	app.repo.DB().Model(&model.WeeklyReport{}).Order("week_start").Pluck("week_start", &weeks)
	if strings.Join(weeks, ",") != "2026-11-16,2026-12-07" {
		t.Errorf("应生成上一周(12-07)并清掉 4 周以前的(11-09),实际 %v", weeks)
	}
	app.setSettings(admin, map[string]any{"weekly.enabled": false})
	if app.svc.WeeklyTick(day(21, 6, 0)) {
		t.Error("关着不应跑")
	}
	if r := app.do(http.MethodPut, "/api/v1/settings", admin, map[string]any{"weekly.weekday": 8}); r.Code == 0 {
		t.Error("周几只收 1–7")
	}
}

// 启动时还没到点:这一周照常到点生成。
func TestWeeklyTick_StartBeforeSlotRunsThisWeek(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	app.setSettings(admin, map[string]any{"weekly.enabled": true, "weekly.weekday": 3, "weekly.at": "08:30"})
	if app.svc.WeeklyTick(time.Date(2026, 12, 8, 23, 0, 0, 0, time.Local)) { // 周二,还没到周三 08:30
		t.Fatal("没到点")
	}
	if !app.svc.WeeklyTick(time.Date(2026, 12, 9, 8, 30, 0, 0, time.Local)) {
		t.Fatal("到点应生成")
	}
	if _, err := app.repo.WeeklyReportByWeek("2026-11-30"); err != nil {
		t.Errorf("应生成上一周 2026-11-30: %v", err)
	}
}

// 手动生成 / 重新生成(#461):只给管理员;覆盖同一周;没开始的周与错的日期不收;记审计。
func TestWeeklyReport_RegenerateAPI(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	week := service.WeekStartOf(time.Now()).AddDate(0, 0, -7)
	day := week.AddDate(0, 0, 2).Format("2006-01-02")
	for i := 0; i < 2; i++ {
		r := app.do(http.MethodPost, "/api/v1/weekly-reports/generate", admin, map[string]any{"week": day})
		eq(t, r.Code, 0, "生成:"+r.Msg)
	}
	var n int64
	app.repo.DB().Model(&model.WeeklyReport{}).Where("week_start = ?", week.Format("2006-01-02")).Count(&n)
	eq(t, n, int64(1), "同一周只有一份")
	var audits int64
	app.repo.DB().Model(&model.AuditLog{}).Where("command LIKE ?", "weekly.report.generate week="+week.Format("2006-01-02")+"%").Count(&audits)
	eq(t, audits, int64(2), "每次生成记一条审计")
	for _, bad := range []string{time.Now().AddDate(0, 0, 14).Format("2006-01-02"), "2026/12/01", ""} {
		if r := app.do(http.MethodPost, "/api/v1/weekly-reports/generate", admin, map[string]any{"week": bad}); r.Code == 0 {
			t.Errorf("%q 不应收", bad)
		}
	}
	user := app.login("zhangwei@aegisdb.io", "aegisdb123")
	if r := app.do(http.MethodPost, "/api/v1/weekly-reports/generate", user, map[string]any{"week": day}); r.Code == 0 {
		t.Error("非管理员不应能生成")
	}
}
