package bootstrap

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"aegisdb/internal/chat"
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
	if len(events) != 1 || !strings.Contains(events[0], service.EventWeeklyReport) || !strings.Contains(events[0], `"weekStart":"`+week+`"`) {
		t.Errorf("webhook 事件: %v", events)
	}
	for _, body := range append(group, events...) {
		if strings.Contains(body, "push-secret") || strings.Contains(body, "9876543") || strings.Contains(body, "pg_sleep") {
			t.Errorf("群卡片 / 事件里出现了语句: %.400s", body)
		}
	}
}
