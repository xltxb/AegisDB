package bootstrap

// 值班通知、认领与超时升级(#289 第二批):critical 告警自动诊断跑完 → 私信主值班(带「认领」)+ 飞书群;
// 超时没人认领 → 二线;卡片上认领 → 停止升级、卡片收掉按钮;控制台认领的权限;已发的卡片不带语句。

import (
	"context"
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
)

func TestOnCallPaging_NotifyEscalateAck(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	lark := newFakeChat(chatBot, "AegisBot")
	app.svc.SetChatTransport(chat.Lark, lark)
	primary, secondary := app.storedUser("zhangwei@aegisdb.io"), app.storedUser("lina@aegisdb.io")
	app.bindRow("zhangwei@aegisdb.io", chat.Lark, chatBot)
	app.bindRow("lina@aegisdb.io", chat.Lark, chatBot)

	// 飞书群机器人:记下收到的卡片
	var mu sync.Mutex
	var group []string
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		group = append(group, string(b))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"code":0}`))
	}))
	defer hook.Close()
	if r := app.do(http.MethodPut, "/api/v1/settings", admin, map[string]any{"notify.larkWebhook": hook.URL, "notify.consoleURL": "https://gw.example.com",
		"oncall.escalateMinutes": 1}); r.Code != 0 {
		t.Fatalf("设置: %d %s", r.Code, r.Msg)
	}
	if r := app.do(http.MethodPost, "/api/v1/oncall/schedules", admin, map[string]any{"name": "全部", "rotation": "weekly", "handoffTime": "00:00",
		"startDate": time.Now().Format("2006-01-02"), "primary": []int64{primary.ID}, "secondary": []int64{secondary.ID}}); r.Code != 0 {
		t.Fatalf("排班: %d %s", r.Code, r.Msg)
	}

	// critical 告警 → 自动诊断
	conn := app.realPGConnIn(admin, "dev", "page-pg")
	_ = conn
	mon := app.issueClient(admin, "am", "zhangwei@aegisdb.io", []string{"alert:write"})
	r := app.openDo(http.MethodPost, "/api/v1/open/alerts/alertmanager", mon, amPayload(
		amAlert("fp-p1", "MySQLLockWait", "critical", "firing", map[string]string{"aegisdb_instance": "page-pg"})))
	if r.Code != 0 {
		t.Fatalf("推告警: %d %s", r.Code, r.Msg)
	}
	items, _ := app.alerts(admin, "")
	if len(items) != 1 || items[0].IncidentID == 0 {
		t.Fatalf("应自动建单: %+v", items)
	}
	id := items[0].IncidentID
	app.waitIncident(admin, id)

	// 第 0 级:私信主值班,带认领;群里也有一张
	var sends []fakeSent
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if sends = lark.sends(); len(sends) >= 1 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(sends) != 1 || sends[0].AccountID != "lark:zhangwei@aegisdb.io" || !sends[0].Card.Ack || sends[0].Card.Token == "" ||
		sends[0].Card.Statement != "" || !strings.Contains(sends[0].Card.Title, "page-pg") || !strings.HasSuffix(sends[0].Card.DetailURL, "/#/incidents?id="+itoa(id)) {
		t.Fatalf("主值班的私信卡片: %+v", sends)
	}
	mu.Lock()
	if len(group) != 1 || !strings.Contains(group[0], "page-pg") || !strings.Contains(group[0], "INC-"+itoa(id)) {
		t.Errorf("飞书群卡片: %v", group)
	}
	mu.Unlock()
	in, _ := app.repo.GetIncident(id)
	if in.PagedAt == nil || in.PageLevel != 0 || in.AckedAt != nil || !strings.Contains(in.Timeline, `"step":"page"`) {
		t.Fatalf("单子上的通知状态: level=%d paged=%v timeline=%s", in.PageLevel, in.PagedAt, in.Timeline)
	}

	// 没到时间不升级;到了升级到二线
	app.svc.SweepIncidentPaging()
	if in, _ = app.repo.GetIncident(id); in.PageLevel != 0 {
		t.Fatalf("还没到时间就升级了: %d", in.PageLevel)
	}
	backdate := func() {
		if err := app.repo.DB().Model(&model.Incident{}).Where("id = ?", id).UpdateColumn("paged_at", time.Now().Add(-2*time.Minute)).Error; err != nil {
			t.Fatal(err)
		}
	}
	backdate()
	app.svc.SweepIncidentPaging()
	if in, _ = app.repo.GetIncident(id); in.PageLevel != 1 {
		t.Fatalf("应升级到二线: %d", in.PageLevel)
	}
	sends = lark.sends()
	if len(sends) != 2 || sends[1].AccountID != "lark:lina@aegisdb.io" || !strings.Contains(sends[1].Card.Title, "升级") {
		t.Fatalf("二线的私信: %+v", sends)
	}

	// 别人的卡片令牌、乱造的令牌认领不了
	if res := app.svc.OnClick(context.Background(), chat.Click{Channel: chat.Lark, BotID: chatBot, AccountID: "lark:nobody", Token: sends[1].Card.Token, Action: chat.ActAck}); res.OK {
		t.Error("没绑定的账号不能认领")
	}
	// 二线在卡片上认领
	res := app.svc.OnClick(context.Background(), chat.Click{Channel: chat.Lark, BotID: chatBot, AccountID: "lark:lina@aegisdb.io", Token: sends[1].Card.Token, Action: chat.ActAck})
	if !res.OK || res.Card == nil || res.Card.Outcome == "" {
		t.Fatalf("卡片认领: %+v", res)
	}
	in, _ = app.repo.GetIncident(id)
	if in.AckedAt == nil || in.AckedBy != secondary.ID || !strings.Contains(in.Timeline, `"step":"ack"`) {
		t.Fatalf("认领没记下: %+v", in)
	}
	// 后台诊断拿着认领前读到的整行写回,不能把认领与升级状态盖掉
	stale := *in
	stale.AckedAt, stale.AckedBy, stale.AckedByName, stale.PageLevel, stale.PagedAt = nil, 0, "", 0, nil
	if err := app.repo.SaveIncident(&stale); err != nil {
		t.Fatal(err)
	}
	if in, _ = app.repo.GetIncident(id); in.AckedAt == nil || in.PageLevel != 1 || in.PagedAt == nil {
		t.Fatalf("整行写回覆盖了认领 / 升级状态: %+v", in)
	}
	// 认领之后不再升级;再点一次说已被认领
	backdate()
	app.svc.SweepIncidentPaging()
	if in, _ = app.repo.GetIncident(id); in.PageLevel != 1 || len(lark.sends()) != 2 {
		t.Errorf("认领后不该再升级: level=%d sends=%d", in.PageLevel, len(lark.sends()))
	}
	again := app.svc.OnClick(context.Background(), chat.Click{Channel: chat.Lark, BotID: chatBot, AccountID: "lark:zhangwei@aegisdb.io", Token: sends[0].Card.Token, Action: chat.ActAck})
	if !again.OK || !strings.Contains(again.Toast, in.AckedByName) {
		t.Errorf("已被认领: %+v", again)
	}
	// 已发出的卡片收掉按钮(后台进行)
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(lark.updates()) < 2 {
		time.Sleep(100 * time.Millisecond)
	}
	if ups := lark.updates(); len(ups) < 2 || ups[0].Card.Outcome == "" {
		t.Errorf("已发出的卡片应改成认领结论: %+v", ups)
	}

	// 详情带上通知记录与此刻值班人;控制台认领的权限与诊断单同一道门
	var detail struct {
		AckedByName string `json:"ackedByName"`
		Pages       []struct {
			Channel string `json:"channel"`
			OK      bool   `json:"ok"`
		} `json:"pages"`
		OnCall *struct {
			Primary struct {
				UserID int64 `json:"userId"`
			} `json:"primary"`
		} `json:"onCall"`
	}
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/incidents/"+itoa(id), admin, nil).Data, &detail)
	if detail.AckedByName == "" || len(detail.Pages) != 4 || detail.OnCall == nil || detail.OnCall.Primary.UserID != primary.ID {
		t.Errorf("详情: %+v", detail)
	}
	ro := app.login("zhaolei@aegisdb.io", "aegisdb123")
	if r := app.do(http.MethodPost, "/api/v1/incidents/"+itoa(id)+"/ack", ro, nil); r.Code == 0 {
		t.Error("看不了诊断单的人不能认领")
	}
	if r := app.do(http.MethodPost, "/api/v1/incidents/"+itoa(id)+"/ack", admin, nil); r.Code != 0 {
		t.Errorf("已认领的单子再认领只是返回现状: %d %s", r.Code, r.Msg)
	}
}
