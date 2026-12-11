package bootstrap

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"aegisdb/internal/chat"
	"aegisdb/internal/model"
	"aegisdb/internal/service"
)

// 周报推送(#463):管理员与审计员各收一张只读摘要卡片(别的角色不收),飞书群一张,webhook 一条事件;
// 卡片、群消息与事件里都没有语句原文与字面量。
func TestWeeklyReport_Push(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	lark, tg := newFakeChat(chatBot, "AegisBot"), newFakeChat(chatBot, "AegisBot")
	app.svc.SetChatTransport(chat.Lark, lark)
	app.svc.SetChatTransport(chat.Telegram, tg)
	app.bindRow("linwei@aegisdb.io", chat.Lark, chatBot)    // 管理员
	app.bindRow("hujun@aegisdb.io", chat.Lark, chatBot)     // 审计员
	app.bindRow("hujun@aegisdb.io", chat.Telegram, chatBot) // 审计员的第二个渠道
	app.bindRow("zhangwei@aegisdb.io", chat.Lark, chatBot)  // DBA 负责人:不收

	var mu sync.Mutex
	var group, events []string
	capture := func(dst *[]string, reply string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			*dst = append(*dst, string(b))
			mu.Unlock()
			_, _ = w.Write([]byte(reply))
		}))
	}
	groupHook, whHook := capture(&group, `{"code":0}`), capture(&events, `{}`)
	defer groupHook.Close()
	defer whHook.Close()
	app.setSettings(admin, map[string]any{"notify.larkWebhook": groupHook.URL, "notify.consoleURL": "https://gw.example.com"})
	events0 := "other"
	eq(t, app.do(http.MethodPut, "/api/v1/settings/webhook", admin, map[string]any{
		"endpoint": whHook.URL, "enabled": true, "events": events0, "retryMax": 1}).Code, 0, "存 webhook")

	// 本周造一条带字面量的慢语句
	conn := app.realPGConnIn(admin, "dev", "weekly-push")
	r := app.execSQL(admin, conn, "SELECT pg_sleep(0.05), 'push-secret-9876543' AS x")
	eq(t, r.Code, 0, "执行:"+r.Msg)
	app.setSettings(admin, map[string]any{"weekly.slowMs": 10})

	week := service.WeekStartOf(time.Now()).Format("2006-01-02")
	r = app.do(http.MethodPost, "/api/v1/weekly-reports/generate", admin, map[string]any{"week": week, "notify": true})
	eq(t, r.Code, 0, "生成并推送:"+r.Msg)

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := len(group) >= 1 && len(events) >= 1
		mu.Unlock()
		if done && len(lark.sends()) >= 2 && len(tg.sends()) >= 1 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	ls, ts := lark.sends(), tg.sends()
	var to []string
	for _, s := range append(ls, ts...) {
		to = append(to, s.AccountID)
		c := s.Card
		if c.Token != "" || c.Ack || c.Statement != "" || !strings.Contains(c.Title, week) ||
			c.DetailURL != "https://gw.example.com/#/weekly-reports?week="+week {
			t.Errorf("摘要卡片应只读、带周与报告链接: %+v", c)
		}
		for _, f := range c.Fields {
			if strings.Contains(f.Value, "push-secret") || strings.Contains(f.Value, "9876543") || strings.Contains(f.Value, "pg_sleep") {
				t.Errorf("卡片里出现了语句: %+v", f)
			}
		}
	}
	if strings.Join(to, ",") != "lark:linwei@aegisdb.io,lark:hujun@aegisdb.io,telegram:hujun@aegisdb.io" {
		t.Errorf("收卡片的人: %v", to)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(group) != 1 || !strings.Contains(group[0], week) || !strings.Contains(group[0], "weekly-push") {
		t.Errorf("飞书群卡片: %v", group)
	}
	// 字段用纯文本(#485):实例名是别人起的,lark_md 会把里面的 <at> 与链接标记当真
	if len(group) == 1 && strings.Contains(group[0], "lark_md") {
		t.Errorf("群卡片字段应是纯文本: %.300s", group[0])
	}
	if len(events) != 1 || !strings.Contains(events[0], service.EventWeeklyReport) || !strings.Contains(events[0], `"weekStart":"`+week+`"`) {
		t.Errorf("webhook 事件: %v", events)
	}
	for _, body := range append(group, events...) {
		if strings.Contains(body, "push-secret") || strings.Contains(body, "9876543") || strings.Contains(body, "pg_sleep") {
			t.Errorf("群卡片 / 事件里出现了语句: %.400s", body)
		}
	}
}

// 周报的读取(#465):管理员与审计员看全部实例;其他人只看自己能访问的实例,合计按这些实例重算。
func TestWeeklyReport_ViewFilteredByAccess(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	ana, ord := app.connIDByName(admin, "analytics-ro"), app.connIDByName(admin, "order-cluster")
	week := service.WeekStartOf(time.Now()).AddDate(0, 0, -7)
	for i, c := range []struct {
		conn int64
		name string
		ms   int64
	}{{ana, "analytics-ro", 1500}, {ord, "order-cluster", 2500}, {ord, "order-cluster", 3500}} {
		mustCreate(t, app.repo.DB(), &model.AuditLog{OccurredAt: week.Add(time.Duration(i+1) * time.Hour), ActorID: 1, ActorName: "x",
			ConnectionID: c.conn, Instance: c.name, Command: "SELECT 1", Risk: "low", Result: "executed", EventType: "exec",
			ExecMs: c.ms, PrevHash: strings.Repeat(itoa(int64(i+1)), 64)[:64], Hash: strings.Repeat("f", 64)})
	}
	eq(t, app.do(http.MethodPost, "/api/v1/weekly-reports/generate", admin, map[string]any{"week": week.Format("2006-01-02")}).Code, 0, "生成")

	type view struct {
		Full      bool               `json:"full"`
		Overview  model.WeeklyCounts `json:"overview"`
		Instances []struct {
			Name string `json:"name"`
		} `json:"instances"`
	}
	get := func(token string) (view, int) {
		r := app.do(http.MethodGet, "/api/v1/weekly-reports/"+week.AddDate(0, 0, 3).Format("2006-01-02"), token, nil)
		var v view
		_ = json.Unmarshal(r.Data, &v)
		return v, r.Code
	}
	names := func(v view) string {
		var out []string
		for _, i := range v.Instances {
			out = append(out, i.Name)
		}
		return strings.Join(out, ",")
	}
	if v, code := get(admin); code != 0 || !v.Full || names(v) != "analytics-ro,order-cluster" || v.Overview.Slow != 3 {
		t.Errorf("管理员看全部: %d %+v", code, v)
	}
	if v, _ := get(app.login("hujun@aegisdb.io", "aegisdb123")); !v.Full || v.Overview.Slow != 3 {
		t.Errorf("审计员看全部: %+v", v)
	}
	chen := app.userByEmail(admin, "chenhao@aegisdb.io")
	eq(t, app.setUserTags(admin, chen.ID, []string{"analytics"}).Code, 0, "收窄到 analytics")
	ch := app.login("chenhao@aegisdb.io", "aegisdb123")
	if v, _ := get(ch); v.Full || names(v) != "analytics-ro" || v.Overview.Slow != 1 || v.Overview.Executed != 1 {
		t.Errorf("只看得到 analytics-ro,合计按它重算: %+v", v)
	}
	r := app.do(http.MethodGet, "/api/v1/weekly-reports", ch, nil)
	var list struct {
		Items       []struct{ WeekStart string } `json:"items"`
		CanGenerate bool                         `json:"canGenerate"`
		Full        bool                         `json:"full"`
	}
	_ = json.Unmarshal(r.Data, &list)
	if r.Code != 0 || len(list.Items) != 1 || list.Items[0].WeekStart != week.Format("2006-01-02") || list.CanGenerate || list.Full {
		t.Errorf("列表: %d %s", r.Code, r.Data)
	}
	if r := app.do(http.MethodGet, "/api/v1/weekly-reports/2020-01-01", admin, nil); r.Code == 0 {
		t.Error("没有的那周应返回未找到")
	}
	if r := app.do(http.MethodPost, "/api/v1/weekly-reports/generate", ch, map[string]any{"week": week.Format("2006-01-02")}); r.Code == 0 {
		t.Error("非管理员不能生成")
	}
}

// 周报端到端验收(#467):真实 PG 上执行带字面量的慢语句 → 立即巡检(库侧 Top SQL)→ 生成并推送 → 按报告页接口读取。
// 网关侧慢语句与库侧 Top SQL 都在,字面量哪里都没有;管理员收到卡片,webhook 收到事件。
func TestWeeklyReport_AcceptanceEndToEnd(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	lark := newFakeChat(chatBot, "AegisBot")
	app.svc.SetChatTransport(chat.Lark, lark)
	app.bindRow("linwei@aegisdb.io", chat.Lark, chatBot)
	var mu sync.Mutex
	var events []string
	wh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		events = append(events, string(b))
		mu.Unlock()
	}))
	defer wh.Close()
	eq(t, app.do(http.MethodPut, "/api/v1/settings/webhook", admin, map[string]any{"endpoint": wh.URL, "enabled": true, "events": "other", "retryMax": 1}).Code, 0, "存 webhook")
	app.setSettings(admin, map[string]any{"inspection.savePath": t.TempDir(), "weekly.slowMs": 10, "notify.consoleURL": "https://gw.example.com"})

	conn := app.realPGConnIn(admin, "dev", "weekly-acc")
	if r := app.execSQL(admin, conn, "CREATE EXTENSION IF NOT EXISTS pg_stat_statements"); r.Code != 0 {
		t.Skipf("装不上 pg_stat_statements:%s", r.Msg)
	}
	for i := 0; i < 3; i++ {
		eq(t, app.execSQL(admin, conn, "SELECT pg_sleep(0.03), 'acc-secret-7654321' AS x").Code, 0, "慢语句")
	}
	eq(t, app.do(http.MethodPost, "/api/v1/inspection-reports/run", admin, map[string]any{"instanceId": conn}).Code, 0, "立即巡检")

	week := service.WeekStartOf(time.Now()).Format("2006-01-02")
	eq(t, app.do(http.MethodPost, "/api/v1/weekly-reports/generate", admin, map[string]any{"week": week, "notify": true}).Code, 0, "生成并推送")

	r := app.do(http.MethodGet, "/api/v1/weekly-reports/"+week, admin, nil)
	eq(t, r.Code, 0, "读周报:"+r.Msg)
	if strings.Contains(string(r.Data), "acc-secret") || strings.Contains(string(r.Data), "7654321") {
		t.Fatalf("周报里出现了字面量: %.500s", r.Data)
	}
	var rep model.WeeklyReportContent
	_ = json.Unmarshal(r.Data, &rep)
	var inst *model.WeeklyInstance
	for i := range rep.Instances {
		if rep.Instances[i].Name == "weekly-acc" {
			inst = &rep.Instances[i]
		}
	}
	if inst == nil {
		t.Fatalf("周报里没有这台实例: %.500s", r.Data)
	}
	if len(inst.Slow) == 0 || inst.Slow[0].Count != 3 || !strings.Contains(inst.Slow[0].SQL, "pg_sleep") {
		t.Errorf("网关侧慢语句: %+v", inst.Slow)
	}
	if len(inst.DBTop) == 0 || len(inst.DBTopDays) != 1 || inst.DBTopDays[0] != time.Now().Format("2006-01-02") {
		t.Errorf("库侧 Top SQL: %+v %v", inst.DBTop, inst.DBTopDays)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(events)
		mu.Unlock()
		if n >= 1 && len(lark.sends()) >= 1 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if s := lark.sends(); len(s) != 1 || s[0].Card.DetailURL != "https://gw.example.com/#/weekly-reports?week="+week {
		t.Errorf("管理员的卡片: %+v", s)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 1 || strings.Contains(events[0], "acc-secret") {
		t.Errorf("webhook 事件: %v", events)
	}
}

// 安全复查(#485):普通用户只看计数与本人的行;库侧 Top SQL 只给有巡检权限的人;白名单外的管理员按普通用户处理。
func TestWeeklyReport_ViewOnlyOwnRows(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	db := app.repo.DB()
	ana := app.connIDByName(admin, "analytics-ro")
	week := service.WeekStartOf(time.Now()).AddDate(0, 0, -7)
	// 张伟是 DBA 负责人:有巡检权限,但不是看全部的角色(平台管理员 / 审计员)
	zl, ch := app.storedUser("zhaolei@aegisdb.io"), app.storedUser("zhangwei@aegisdb.io")
	for i, a := range []*model.User{zl, ch, ch} {
		mustCreate(t, db, &model.AuditLog{OccurredAt: week.Add(time.Duration(i+1) * time.Hour), ActorID: a.ID, ActorName: a.Name,
			ConnectionID: ana, Instance: "analytics-ro", Command: "SELECT 1", Risk: "low", Result: "executed", EventType: "exec",
			ExecMs: 2000 + int64(i), PrevHash: strings.Repeat(itoa(int64(i+5)), 64)[:64], Hash: strings.Repeat("e", 64)})
	}
	mustCreate(t, db, &model.AuditLog{OccurredAt: week.Add(5 * time.Hour), ActorID: ch.ID, ActorName: ch.Name, ConnectionID: ana,
		Instance: "analytics-ro", Command: "DROP TABLE x", Risk: "high", Result: "rejected", EventType: "intercept",
		ExecMs: -1, PrevHash: strings.Repeat("9", 64), Hash: strings.Repeat("e", 64)})
	mustCreate(t, db, &model.InspectionReport{ConnectionID: ana, InstanceName: "analytics-ro", ReportDate: week.Add(24 * time.Hour).Format("2006-01-02"),
		Level: "ok", FilePath: "x", SHA256: strings.Repeat("a", 64), TopSQL: `[{"sql":"SELECT app_secret_stmt","calls":3,"totalSec":1}]`})
	eq(t, app.do(http.MethodPost, "/api/v1/weekly-reports/generate", admin, map[string]any{"week": week.Format("2006-01-02")}).Code, 0, "生成")

	get := func(tok string) (string, map[string]any) {
		r := app.do(http.MethodGet, "/api/v1/weekly-reports/"+week.Format("2006-01-02"), tok, nil)
		var m map[string]any
		_ = json.Unmarshal(r.Data, &m)
		return string(r.Data), m
	}
	// 赵磊(只读):计数照常(3 次执行、1 次越权),慢语句只有自己那 1 次,高危 / 越权表里没有陈浩;没有巡检权限,库侧 Top SQL 不给
	raw, m := get(app.login("zhaolei@aegisdb.io", "aegisdb123"))
	if !strings.Contains(raw, `"executed":3`) || !strings.Contains(raw, `"denied":1`) {
		t.Errorf("计数应照常: %.400s", raw)
	}
	if strings.Contains(raw, ch.Name) || strings.Contains(raw, "DROP TABLE") || strings.Contains(raw, "app_secret_stmt") || m["dbTopHidden"] != true {
		t.Errorf("普通用户不应看到别人的行与库侧 Top SQL: %.600s", raw)
	}
	if !strings.Contains(raw, `"count":1`) {
		t.Errorf("慢语句应只剩本人的 1 次: %.600s", raw)
	}
	// 张伟(DBA 负责人,有巡检权限):看到库侧 Top SQL,以及自己的越权记录
	raw, _ = get(app.login("zhangwei@aegisdb.io", "aegisdb123"))
	if !strings.Contains(raw, "app_secret_stmt") || !strings.Contains(raw, "DROP TABLE") || strings.Contains(raw, zl.Name) {
		t.Errorf("有巡检权限的应看到库侧 Top SQL 与本人记录、看不到别人的: %.600s", raw)
	}
	// 管理员在白名单外:按普通用户处理
	v, _, err := app.svc.WeeklyReportFor(app.storedUser("linwei@aegisdb.io"), week, false)
	if err != nil || v.Full {
		t.Errorf("白名单外的管理员不应拿全量视图: %v %+v", err, v)
	}
	if v, _, _ := app.svc.WeeklyReportFor(app.storedUser("linwei@aegisdb.io"), week, true); !v.Full {
		t.Error("白名单内的管理员看全量")
	}
}
