package bootstrap

// 三期:告警接入、实例匹配、收敛与自动诊断、静默、知识库、采纳率、实时推送(.scratch/ai-incident/PRD-phase3.md)。

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

type alertOut struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	Severity     string `json:"severity"`
	Status       string `json:"status"`
	ConnectionID int64  `json:"connectionId"`
	MatchedBy    string `json:"matchedBy"`
	InstanceHint string `json:"instanceHint"`
	IncidentID   int64  `json:"incidentId"`
	Count        int    `json:"count"`
}

func (a *testApp) alerts(token, q string) (items []alertOut, counts map[string]int64) {
	a.t.Helper()
	var out struct {
		Items  []alertOut       `json:"items"`
		Counts map[string]int64 `json:"counts"`
	}
	r := a.do(http.MethodGet, "/api/v1/alerts"+q, token, nil)
	if r.Code != 0 {
		a.t.Fatalf("告警列表: %d %s", r.Code, r.Msg)
	}
	_ = json.Unmarshal(r.Data, &out)
	return out.Items, out.Counts
}

func amPayload(alerts ...map[string]any) map[string]any {
	return map[string]any{"version": "4", "status": "firing", "commonLabels": map[string]string{"team": "dba"}, "alerts": alerts}
}

func amAlert(fp, name, sev, status string, labels map[string]string) map[string]any {
	l := map[string]string{"alertname": name, "severity": sev}
	for k, v := range labels {
		l[k] = v
	}
	return map[string]any{"status": status, "fingerprint": fp, "labels": l,
		"annotations": map[string]string{"summary": name + " 触发,手机号 13800138000 相关订单卡住"}, "startsAt": time.Now().Format(time.RFC3339)}
}

// Alertmanager:按实例名 / host:port 匹配;critical 自动诊断,同实例的第二条收敛;warning 只入列表;对不上的照样入库;
// 同指纹重复推送只计数;resolved 记结束;没有 alert:write 的凭据被拒。
func TestAlerts_AlertmanagerMatchConvergeAndDiagnose(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	conn := app.realPGConnIn(admin, "dev", "alert-pg")
	other := app.addConn(admin, "alert-mysql", "MySQL", "dev", "10.9.9.9", "shop", "u", "p")
	mon := app.issueClient(admin, "alertmanager", "zhangwei@aegisdb.io", []string{"alert:write"})
	ci := app.issueClient(admin, "ci", "zhangwei@aegisdb.io", nil)

	body := amPayload(
		amAlert("fp-1", "MySQLLockWait", "critical", "firing", map[string]string{"aegisdb_instance": "alert-pg"}),
		amAlert("fp-2", "SlowQueries", "page", "firing", map[string]string{"aegisdb_instance": "alert-pg"}),
		amAlert("fp-3", "ReplicationLag", "warning", "firing", map[string]string{"instance": "10.9.9.9:3306"}),
		amAlert("fp-4", "DiskFull", "critical", "firing", map[string]string{"instance": "10.1.1.1:9104"}),
	)
	if r := app.openDo(http.MethodPost, "/api/v1/open/alerts/alertmanager", ci, body); r.Code == 0 {
		t.Fatal("没有 alert:write 的凭据不能推告警")
	}
	r := app.openDo(http.MethodPost, "/api/v1/open/alerts/alertmanager", mon, body)
	eq(t, r.Code, 0, "推送:"+r.Msg)
	var res struct{ Received, Matched, Diagnosed, Converged int }
	_ = json.Unmarshal(r.Data, &res)
	if res.Received != 4 || res.Matched != 3 || res.Diagnosed != 1 || res.Converged != 1 {
		t.Fatalf("处理结果: %+v", res)
	}

	items, counts := app.alerts(admin, "")
	by := map[string]alertOut{}
	for _, a := range items {
		by[a.Name] = a
	}
	lock, slow, lag, disk := by["MySQLLockWait"], by["SlowQueries"], by["ReplicationLag"], by["DiskFull"]
	if lock.ConnectionID != conn || lock.MatchedBy != "name" || lock.IncidentID == 0 || lock.Severity != "critical" {
		t.Errorf("实例名匹配并自动诊断: %+v", lock)
	}
	if slow.Severity != "critical" || slow.IncidentID != lock.IncidentID {
		t.Errorf("page 归为 critical,收敛进同一张单子: %+v", slow)
	}
	if lag.ConnectionID != other || lag.MatchedBy != "hostport" || lag.IncidentID != 0 {
		t.Errorf("host:port 匹配,warning 不自动诊断: %+v", lag)
	}
	if disk.ConnectionID != 0 || disk.IncidentID != 0 || disk.InstanceHint == "" {
		t.Errorf("对不上的照样入库,不诊断: %+v", disk)
	}
	if counts["firing"] != 4 || counts["unmatched"] != 1 {
		t.Errorf("计数: %+v", counts)
	}

	// 诊断单:trigger = alert,两条告警;问题描述里的手机号发给模型前会抹掉(一期已测),这里看收敛计数
	in := app.waitIncident(admin, lock.IncidentID)
	var inc struct {
		Trigger    string `json:"trigger"`
		AlertCount int    `json:"alertCount"`
		Question   string `json:"question"`
	}
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/incidents/"+itoa(in.ID), admin, nil).Data, &inc)
	if inc.Trigger != "alert" || inc.AlertCount != 2 || !strings.Contains(inc.Question, "MySQLLockWait") {
		t.Errorf("告警触发的诊断单: %+v", inc)
	}
	var linked []alertOut
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/incidents/"+itoa(in.ID)+"/alerts", admin, nil).Data, &linked)
	if len(linked) != 2 {
		t.Errorf("诊断单上的告警: %+v", linked)
	}

	// 顶栏全局环境筛选(?envs=):按实例的环境收窄告警与诊断单;未关联实例的告警在筛选下不出现;带了空值 = 什么都没有
	if l, c := app.alerts(admin, "?envs=dev"); len(l) != 3 || c["firing"] != 3 || c["unmatched"] != 0 {
		t.Errorf("envs=dev 的告警: %d 条 %+v", len(l), c)
	}
	for _, q := range []string{"?envs=prod", "?envs="} {
		if l, _ := app.alerts(admin, q); len(l) != 0 {
			t.Errorf("%s 不该有告警: %+v", q, l)
		}
	}
	incTotal := func(q string) int64 {
		var out struct {
			Total int64 `json:"total"`
		}
		_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/incidents"+q, admin, nil).Data, &out)
		return out.Total
	}
	if incTotal("?envs=prod") != 0 || incTotal("?envs=dev,prod") != 1 || incTotal("") != 1 {
		t.Errorf("诊断单环境筛选: prod=%d dev,prod=%d all=%d", incTotal("?envs=prod"), incTotal("?envs=dev,prod"), incTotal(""))
	}

	// 同指纹重复推送:只计数,不新建诊断单;resolved 记结束
	app.openDo(http.MethodPost, "/api/v1/open/alerts/alertmanager", mon, amPayload(
		amAlert("fp-1", "MySQLLockWait", "critical", "firing", map[string]string{"aegisdb_instance": "alert-pg"})))
	app.openDo(http.MethodPost, "/api/v1/open/alerts/alertmanager", mon, amPayload(
		amAlert("fp-3", "ReplicationLag", "warning", "resolved", map[string]string{"instance": "10.9.9.9:3306"})))
	items, _ = app.alerts(admin, "")
	for _, a := range items {
		if a.Name == "MySQLLockWait" && (a.Count != 2 || a.IncidentID != lock.IncidentID) {
			t.Errorf("重复推送: %+v", a)
		}
		if a.Name == "ReplicationLag" && a.Status != "resolved" {
			t.Errorf("resolved: %+v", a)
		}
	}
	var n int64
	app.repo.DB().Table("tbl_incident").Count(&n)
	if n != 1 {
		t.Errorf("重复推送不该新建诊断单,共 %d 张", n)
	}

	// 人对 warning 点诊断:收敛规则同样适用;对不上实例的不能诊断
	r = app.do(http.MethodPost, "/api/v1/alerts/"+itoa(lag.ID)+"/diagnose", admin, nil)
	if r.Code != 42700 && r.Code != 40001 && r.Code != 0 {
		t.Errorf("诊断 MySQL 假实例(没凭据): %d %s", r.Code, r.Msg)
	}
	if r := app.do(http.MethodPost, "/api/v1/alerts/"+itoa(disk.ID)+"/diagnose", admin, nil); r.Code != 40001 {
		t.Errorf("未关联实例: %d", r.Code)
	}

	// 静默:不计入徽标
	var sum struct{ Critical, Warning int64 }
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/alerts/summary", admin, nil).Data, &sum)
	before := sum.Critical
	eq(t, app.do(http.MethodPost, "/api/v1/alerts/"+itoa(disk.ID)+"/silence", admin, map[string]any{"minutes": 60}).Code, 0, "静默")
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/alerts/summary", admin, nil).Data, &sum)
	if sum.Critical != before-1 {
		t.Errorf("静默后徽标应少一条: %d → %d", before, sum.Critical)
	}

	// 通用格式:单条,host + port
	r = app.openDo(http.MethodPost, "/api/v1/open/alerts", mon, map[string]any{"name": "ConnHigh", "severity": "warning", "host": "10.9.9.9", "port": 3306, "summary": "连接数高"})
	eq(t, r.Code, 0, "通用格式:"+r.Msg)
	if r := app.openDo(http.MethodPost, "/api/v1/open/alerts", mon, map[string]any{"alerts": []any{}}); r.Code != 40001 {
		t.Errorf("空推送: %d", r.Code)
	}
}

// 知识库:已处置闭环自动归档(根因取 AI 分类);人修正根因与结论;采纳率;相似案例进下一次的提示词。
func TestAlerts_KnowledgeBaseFeedsTheModel(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	var prompts []string
	srv, _ := fakeClaude(t, "sk-kb", func(_, user string) string {
		prompts = append(prompts, user)
		return `{"summary":"x","category":"SLOW_QUERY","confidence":0.7,"keyObjects":[],"rootCause":"y","findings":[],"recommendations":[]}`
	})
	app.setSettings(admin, map[string]any{"ai.enabled": true, "ai.baseUrl": srv.URL, "ai.apiKey": "sk-kb", "ai.inspectAssist": true})
	conn := app.realPGConnIn(admin, "dev", "kb-pg")

	id := app.newIncident(admin, conn)
	eq(t, app.do(http.MethodPost, "/api/v1/incidents/"+itoa(id)+"/close", admin, map[string]any{"kind": "resolved", "note": "加了索引"}).Code, 0, "闭环")
	var kb struct {
		Items []struct {
			ID          int64  `json:"id"`
			KBRootCause string `json:"kbRootCause"`
			KBArchived  bool   `json:"kbArchived"`
		} `json:"items"`
		Total int64 `json:"total"`
	}
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/knowledge", admin, nil).Data, &kb)
	if kb.Total != 1 || kb.Items[0].KBRootCause != "SLOW_QUERY" || !kb.Items[0].KBArchived {
		t.Fatalf("自动归档: %+v", kb)
	}
	var sum struct {
		Adoption *int  `json:"adoption"`
		Cases    int64 `json:"cases"`
	}
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/alerts/summary", admin, nil).Data, &sum)
	if sum.Adoption == nil || *sum.Adoption != 100 || sum.Cases != 1 {
		t.Errorf("没修正前采纳率 100%%: %+v", sum)
	}

	// 人修正根因:锁争用,结论写手机号 —— 进提示词前要抹掉
	if r := app.do(http.MethodPut, "/api/v1/incidents/"+itoa(id)+"/case", admin, map[string]any{"archived": true, "rootCause": "BAD"}); r.Code != 40001 {
		t.Errorf("根因分类必须在枚举里: %d", r.Code)
	}
	eq(t, app.do(http.MethodPut, "/api/v1/incidents/"+itoa(id)+"/case", admin, map[string]any{
		"archived": true, "rootCause": "LOCK_CONTENTION", "note": "批处理任务持锁,用户 13800138000 的订单卡住;已改为分批提交"}).Code, 0, "修正")
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/alerts/summary", admin, nil).Data, &sum)
	if sum.Adoption == nil || *sum.Adoption != 0 {
		t.Errorf("人工改了根因,采纳率 0: %+v", sum)
	}
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/knowledge?rootCause=LOCK_CONTENTION&q=分批", admin, nil).Data, &kb)
	if kb.Total != 1 {
		t.Errorf("按根因与关键词检索: %+v", kb)
	}

	// 下一次诊断:同实例的案例进提示词,结论抹过
	app.newIncident(admin, conn)
	last := prompts[len(prompts)-1]
	if !strings.Contains(last, "历史相似案例") || !strings.Contains(last, "INC-"+itoa(id)) || !strings.Contains(last, "LOCK_CONTENTION") ||
		strings.Contains(last, "13800138000") || !strings.Contains(last, "分批提交") {
		t.Fatalf("相似案例应进提示词且抹掉字面量:\n%s", last)
	}

	// 取消归档
	eq(t, app.do(http.MethodPut, "/api/v1/incidents/"+itoa(id)+"/case", admin, map[string]any{"archived": false, "rootCause": "LOCK_CONTENTION"}).Code, 0, "取消归档")
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/knowledge", admin, nil).Data, &kb)
	if kb.Total != 0 {
		t.Errorf("取消归档后不在知识库: %+v", kb)
	}
}

// 实时推送:发起诊断后,SSE 流上收到这张单子的事件。
func TestAlerts_LiveEventsStream(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	conn := app.realPGConnIn(admin, "dev", "sse-pg")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, app.srv.URL+"/api/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+admin)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type: %s", ct)
	}
	rd := bufio.NewReader(res.Body)
	if line, _ := rd.ReadString('\n'); !strings.HasPrefix(line, ": connected") {
		t.Fatalf("首行: %q", line)
	}
	id := app.newIncident(admin, conn)
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			t.Fatalf("没收到诊断单事件: %v", err)
		}
		if strings.HasPrefix(line, "data: ") && strings.Contains(line, `"kind":"incident"`) && strings.Contains(line, `"id":`+itoa(id)) {
			return
		}
	}
}
