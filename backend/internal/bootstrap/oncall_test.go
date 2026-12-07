package bootstrap

// 值班排班(#289 第一批):管理员配排班 / 换班,看此刻值班人与预览;非管理员被拒;PagerDuty 优先、拉不到退回内置。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"aegisdb/internal/service"
)

type onCallNowOut struct {
	Primary *struct {
		UserID int64  `json:"userId"`
		Email  string `json:"email"`
		Source string `json:"source"`
	} `json:"primary"`
	Secondary *struct {
		UserID int64  `json:"userId"`
		Source string `json:"source"`
	} `json:"secondary"`
	Notes []string `json:"notes"`
}

type onCallSchedOut struct {
	ID  int64        `json:"id"`
	Now onCallNowOut `json:"now"`
}

func TestOnCall_ScheduleOverrideAndPagerDuty(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	owner := app.login("zhangwei@aegisdb.io", "aegisdb123")
	ids := map[string]int64{}
	for _, e := range []string{"linwei@aegisdb.io", "zhangwei@aegisdb.io", "zhaolei@aegisdb.io"} {
		u, err := app.repo.GetUserByEmail(e)
		if err != nil {
			t.Fatal(err)
		}
		ids[e] = u.ID
	}
	today := time.Now().Format("2006-01-02")
	body := map[string]any{"name": "生产值班", "tiers": []string{"prod"}, "rotation": "weekly", "handoffTime": "00:00",
		"startDate": today, "primary": []int64{ids["zhangwei@aegisdb.io"], ids["linwei@aegisdb.io"]}, "secondary": []int64{ids["linwei@aegisdb.io"]}}

	if r := app.do(http.MethodPost, "/api/v1/oncall/schedules", owner, body); r.Code != 40300 {
		t.Fatalf("非管理员不能配排班: %d %s", r.Code, r.Msg)
	}
	r := app.do(http.MethodPost, "/api/v1/oncall/schedules", admin, body)
	if r.Code != 0 {
		t.Fatalf("新建: %d %s", r.Code, r.Msg)
	}
	var sc onCallSchedOut
	_ = json.Unmarshal(r.Data, &sc)
	if sc.Now.Primary == nil || sc.Now.Primary.UserID != ids["zhangwei@aegisdb.io"] || sc.Now.Primary.Source != "rotation" ||
		sc.Now.Secondary == nil || sc.Now.Secondary.UserID != ids["linwei@aegisdb.io"] {
		t.Fatalf("此刻值班人: %+v", sc.Now)
	}
	// 同一分层不能有两份启用的排班;参数校验
	dup := map[string]any{"name": "另一份", "tiers": []string{"prod"}, "rotation": "daily", "handoffTime": "09:00", "startDate": today,
		"primary": []int64{ids["linwei@aegisdb.io"]}}
	if r := app.do(http.MethodPost, "/api/v1/oncall/schedules", admin, dup); r.Code == 0 {
		t.Error("分层 prod 已有排班,应拒绝")
	}
	for _, bad := range []map[string]any{
		{"name": "x", "rotation": "monthly", "handoffTime": "09:00", "startDate": today, "primary": []int64{1}},
		{"name": "x", "rotation": "daily", "handoffTime": "9:00", "startDate": today, "primary": []int64{1}},
		{"name": "x", "rotation": "daily", "handoffTime": "09:00", "startDate": today},
		{"name": "x", "rotation": "daily", "handoffTime": "09:00", "startDate": today, "primary": []int64{999999}},
		{"name": "x", "tiers": []string{"nope"}, "rotation": "daily", "handoffTime": "09:00", "startDate": today, "primary": []int64{1}},
	} {
		if r := app.do(http.MethodPost, "/api/v1/oncall/schedules", admin, bad); r.Code == 0 {
			t.Errorf("应拒绝: %+v", bad)
		}
	}

	// 临时换班:现在起两小时由赵磊顶替主值班
	ov := map[string]any{"layer": "primary", "userId": ids["zhaolei@aegisdb.io"], "startsAt": time.Now().Add(-time.Minute), "endsAt": time.Now().Add(2 * time.Hour), "note": "替班"}
	if r := app.do(http.MethodPost, "/api/v1/oncall/schedules/"+itoa(sc.ID)+"/overrides", admin, ov); r.Code != 0 {
		t.Fatalf("换班: %d %s", r.Code, r.Msg)
	}
	now := app.svc.OnCallForTier("prod")
	if now == nil || now.Primary == nil || now.Primary.UserID != ids["zhaolei@aegisdb.io"] || now.Primary.Source != "override" {
		t.Fatalf("换班时段内: %+v", now)
	}
	if app.svc.OnCallForTier("dev") != nil {
		t.Error("没有排班管 dev")
	}
	var shifts []struct {
		Primary struct {
			UserID int64 `json:"userId"`
		} `json:"primary"`
	}
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/oncall/schedules/"+itoa(sc.ID)+"/preview?days=14", admin, nil).Data, &shifts)
	if len(shifts) < 3 || shifts[0].Primary.UserID != ids["zhaolei@aegisdb.io"] || shifts[1].Primary.UserID != ids["zhangwei@aegisdb.io"] {
		t.Errorf("预览:先是替班,再回到轮值,一周后换人: %+v", shifts)
	}

	// PagerDuty:配了排班 ID 与 token,以 PagerDuty 为准;它挂了就退回内置并说明
	pdUp := true
	pd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !pdUp || r.Header.Get("Authorization") != "Token token=pd-test-token" {
			http.Error(w, "nope", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"oncalls":[{"escalation_level":2,"user":{"email":"zhaolei@aegisdb.io","summary":"Zhao"}},
			{"escalation_level":1,"user":{"email":"LINWEI@aegisdb.io","summary":"Lin"}}]}`))
	}))
	defer pd.Close()
	old := service.PagerDutyBaseURL
	service.PagerDutyBaseURL = pd.URL
	t.Cleanup(func() { service.PagerDutyBaseURL = old })
	if r := app.do(http.MethodPut, "/api/v1/settings", admin, map[string]any{"oncall.pagerdutyToken": "pd-test-token"}); r.Code != 0 {
		t.Fatalf("存 token: %d %s", r.Code, r.Msg)
	}
	body["pdPrimaryId"] = "PABC123"
	if r := app.do(http.MethodPut, "/api/v1/oncall/schedules/"+itoa(sc.ID), admin, body); r.Code != 0 {
		t.Fatalf("改排班: %d %s", r.Code, r.Msg)
	}
	now = app.svc.OnCallForTier("prod")
	if now.Primary == nil || now.Primary.UserID != ids["linwei@aegisdb.io"] || now.Primary.Source != "pagerduty" {
		t.Fatalf("PagerDuty 的最低一级值班人(邮箱不分大小写对到账号): %+v", now)
	}
	pdUp = false
	body["pdPrimaryId"] = "PXYZ999" // 换个 ID,绕过一分钟缓存
	_ = app.do(http.MethodPut, "/api/v1/oncall/schedules/"+itoa(sc.ID), admin, body)
	now = app.svc.OnCallForTier("prod")
	if now.Primary == nil || now.Primary.Source == "pagerduty" || len(now.Notes) == 0 {
		t.Fatalf("PagerDuty 不可用时退回内置并说明: %+v", now)
	}

	if r := app.do(http.MethodDelete, "/api/v1/oncall/schedules/"+itoa(sc.ID), admin, nil); r.Code != 0 {
		t.Fatalf("删除: %d", r.Code)
	}
	if app.svc.OnCallForTier("prod") != nil {
		t.Error("删掉之后没人值班")
	}
}
