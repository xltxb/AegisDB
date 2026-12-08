package bootstrap

// 值班通知的另外两条路径(#306):执行止血视为认领、停止升级;止血后复检未通过,清掉认领、从主值班重新通知,
// 之后照常超时升级。真实 PG 上造锁等待,走 L2 止血。

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/chat"
	"aegisdb/internal/model"
)

func TestOnCallPaging_ExecuteAcksAndRecheckFailedRepages(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	executor := app.storedUser("linwei@aegisdb.io")
	lark := newFakeChat(chatBot, "AegisBot")
	app.svc.SetChatTransport(chat.Lark, lark)
	primary, secondary := app.storedUser("zhangwei@aegisdb.io"), app.storedUser("lina@aegisdb.io")
	app.bindRow("zhangwei@aegisdb.io", chat.Lark, chatBot)
	app.bindRow("lina@aegisdb.io", chat.Lark, chatBot)
	if r := app.do(http.MethodPut, "/api/v1/settings", admin, map[string]any{"oncall.escalateMinutes": 1}); r.Code != 0 {
		t.Fatalf("设置: %d %s", r.Code, r.Msg)
	}
	if r := app.do(http.MethodPost, "/api/v1/oncall/schedules", admin, map[string]any{"name": "全部", "rotation": "weekly", "handoffTime": "00:00",
		"startDate": time.Now().Format("2006-01-02"), "primary": []int64{primary.ID}, "secondary": []int64{secondary.ID}}); r.Code != 0 {
		t.Fatalf("排班: %d %s", r.Code, r.Msg)
	}

	dbName := newTargetDB(t, "CREATE TABLE t_lock (id int PRIMARY KEY, v text)", "INSERT INTO t_lock VALUES (1, 'x')")
	conn := app.pgConnAt(admin, "dev", "page-recheck-pg", dbName)
	release := holdPGLock(t, dbName)
	defer release()
	id := app.newIncident(admin, conn)
	if in := app.incidentPlan(admin, id); in.RiskLevel != "L2" || in.Plan == nil || in.Plan.Kind != "kill_session" {
		t.Fatalf("应有 L2 止血方案: %+v", in)
	}

	setCols := func(cols map[string]any) {
		t.Helper()
		if err := app.repo.DB().Model(&model.Incident{}).Where("id = ?", id).UpdateColumns(cols).Error; err != nil {
			t.Fatal(err)
		}
	}
	backdate := func() { setCols(map[string]any{"paged_at": time.Now().Add(-2 * time.Minute)}) }
	// 人手发起的单子不通知;这里直接摆成"已通知、升级到二线、还没人认领",模拟告警单子没人接
	setCols(map[string]any{"paged_at": time.Now(), "page_level": 1})

	// ---- 执行止血:记成执行人认领,停止升级
	if r := app.do(http.MethodPost, "/api/v1/incidents/"+itoa(id)+"/execute", admin, map[string]any{}); r.Code != 0 {
		t.Fatalf("止血: %d %s", r.Code, r.Msg)
	}
	in, _ := app.repo.GetIncident(id)
	if in.Status != model.IncidentRechecking || in.AckedAt == nil || in.AckedBy != executor.ID || in.AckedByName == "" {
		t.Fatalf("执行止血应记成执行人认领: status=%s acked=%v by=%d", in.Status, in.AckedAt, in.AckedBy)
	}
	if !strings.Contains(in.Timeline, `"step":"ack"`) || !strings.Contains(in.Timeline, "执行止血") {
		t.Fatalf("时间轴应有经由「执行止血」的认领: %s", in.Timeline)
	}
	backdate()
	app.svc.SweepIncidentPaging()
	if in, _ = app.repo.GetIncident(id); in.PageLevel != 1 || len(lark.sends()) != 0 {
		t.Fatalf("认领后不该再升级: level=%d sends=%+v", in.PageLevel, lark.sends())
	}

	// ---- 复检未通过(实例连不上,复检采集失败):回到待处置,清掉认领,从主值班重新通知
	if err := app.repo.DB().Model(&model.Connection{}).Where("id = ?", conn).UpdateColumn("port", 1).Error; err != nil {
		t.Fatal(err)
	}
	setCols(map[string]any{"recheck_at": time.Now().Add(-time.Second)})
	app.svc.SweepIncidentRechecks()
	if in, _ = app.repo.GetIncident(id); in.Status != model.IncidentPending || !strings.Contains(in.Error, "复检未通过") {
		t.Fatalf("复检应未通过、回到待处置: status=%s err=%s", in.Status, in.Error)
	}
	var sends []fakeSent
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if sends = lark.sends(); len(sends) >= 1 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(sends) != 1 || sends[0].AccountID != "lark:zhangwei@aegisdb.io" || !sends[0].Card.Ack || sends[0].Card.Token == "" ||
		!strings.Contains(sends[0].Card.Title, "止血后复检未通过") {
		t.Fatalf("应私信主值班、标题写复检未通过: %+v", sends)
	}
	// 通知是后台发的:等时间轴记上这一笔再看单子
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if in, _ = app.repo.GetIncident(id); strings.Contains(in.Timeline, "复检未通过,重新通知") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if in.AckedAt != nil || in.AckedBy != 0 || in.PageLevel != 0 || in.PagedAt == nil || time.Since(*in.PagedAt) > time.Minute {
		t.Fatalf("应清掉认领、回到第 0 级重新计时: acked=%v by=%d level=%d paged=%v", in.AckedAt, in.AckedBy, in.PageLevel, in.PagedAt)
	}
	if !strings.Contains(in.Timeline, "复检未通过,重新通知") {
		t.Fatalf("时间轴应记重新通知: %s", in.Timeline)
	}

	// ---- 重新通知后照常超时升级到二线
	app.svc.SweepIncidentPaging()
	if in, _ = app.repo.GetIncident(id); in.PageLevel != 0 {
		t.Fatalf("还没到时间就升级了: %d", in.PageLevel)
	}
	backdate()
	app.svc.SweepIncidentPaging()
	in, _ = app.repo.GetIncident(id)
	sends = lark.sends()
	if in.PageLevel != 1 || len(sends) != 2 || sends[1].AccountID != "lark:lina@aegisdb.io" {
		t.Fatalf("应升级到二线: level=%d sends=%+v", in.PageLevel, sends)
	}
}
