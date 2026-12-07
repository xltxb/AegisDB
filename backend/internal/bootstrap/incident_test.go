package bootstrap

// 诊断单(.scratch/ai-incident 一期)。目标库是 testpg 起的真实 PostgreSQL,在里面造一次真实的锁等待。

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/model"
	"aegisdb/internal/service"
	"aegisdb/internal/testpg"
)

type incidentOut struct {
	ID          int64  `json:"id"`
	No          string `json:"no"`
	TraceID     string `json:"traceId"`
	Status      string `json:"status"`
	Level       string `json:"level"`
	Symptoms    string `json:"symptoms"`
	RootCause   string `json:"rootCause"`
	Confidence  *int   `json:"confidence"`
	Runs        int    `json:"runs"`
	Error       string `json:"error"`
	CloseKind   string `json:"closeKind"`
	Inspectable bool   `json:"inspectable"`
	Snapshot    *struct {
		LockEdges []struct{ Waiter, Blocker, LockMode, Object string } `json:"lockEdges"`
		LockNodes []struct {
			ID, User, Client, State string
		} `json:"lockNodes"`
	} `json:"snapshot"`
	AI *struct {
		Ran        bool     `json:"ran"`
		Category   string   `json:"category"`
		Confidence *float64 `json:"confidence"`
		KeyObjects []string `json:"keyObjects"`
		Error      string   `json:"error"`
	} `json:"ai"`
	Timeline []struct {
		Step string `json:"step"`
		OK   bool   `json:"ok"`
	} `json:"timeline"`
}

func (a *testApp) incident(token string, id int64) incidentOut {
	a.t.Helper()
	var out incidentOut
	r := a.do(http.MethodGet, "/api/v1/incidents/"+itoa(id), token, nil)
	if r.Code != 0 {
		a.t.Fatalf("取诊断单: %d %s", r.Code, r.Msg)
	}
	_ = json.Unmarshal(r.Data, &out)
	return out
}

// waitIncident 等后台那一轮跑完(状态离开"诊断中")。
func (a *testApp) waitIncident(token string, id int64) incidentOut {
	a.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if in := a.incident(token, id); in.Status != "diagnosing" {
			return in
		}
		time.Sleep(200 * time.Millisecond)
	}
	a.t.Fatal("诊断单 30 秒还没跑完")
	return incidentOut{}
}

// holdPGLock 在目标库里开事务锁住一行,另一个会话去改同一行而等锁;返回收尾函数。
func holdPGLock(t *testing.T, database string) func() {
	t.Helper()
	db, err := sql.Open("pgx", testpg.Server(t).DSN(database))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	holder, _ := db.Conn(ctx)
	waiter, _ := db.Conn(ctx)
	for _, q := range []string{"BEGIN", "UPDATE t_lock SET v = 'held' WHERE id = 1"} {
		if _, err := holder.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan struct{})
	go func() { _, _ = waiter.ExecContext(ctx, "UPDATE t_lock SET v = 'waiting' WHERE id = 1"); close(done) }()
	time.Sleep(500 * time.Millisecond)
	return func() {
		_, _ = holder.ExecContext(context.Background(), "ROLLBACK")
		<-done
		cancel()
		holder.Close()
		waiter.Close()
		db.Close()
	}
}

const incidentAIReply = `{"summary":"会话阻塞导致更新排队。","category":"LOCK_CONTENTION","confidence":0.92,
 "keyObjects":["t_lock"],"rootCause":"一个事务更新 t_lock 后未提交,阻塞了后续更新。",
 "findings":[],"recommendations":[{"priority":"high","title":"结束阻塞事务","detail":"确认后终止阻塞源","sql":"SELECT pg_terminate_backend(1);"}]}`

// 发起 → 后台只读采集(看到锁等待图)→ AI 推理(根因分类、置信度)→ 待处置 → 闭环;每一步审计都带同一个 trace。
func TestIncident_LifecycleWithRealLockWait(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	dbName := newTargetDB(t, "CREATE TABLE t_lock (id int PRIMARY KEY, v text)", "INSERT INTO t_lock VALUES (1, 'x')")
	conn := app.pgConnAt(admin, "dev", "inc-pg", dbName)
	var prompts []string
	srv, calls := fakeClaude(t, "sk-inc", func(_, user string) string { prompts = append(prompts, user); return incidentAIReply })
	app.setSettings(admin, map[string]any{"ai.enabled": true, "ai.baseUrl": srv.URL, "ai.apiKey": "sk-inc", "ai.inspectAssist": true})

	// 结构变更:进"近期变更"
	app.execOK(t, admin, conn, "CREATE INDEX idx_t_lock_v ON t_lock (v)")
	release := holdPGLock(t, dbName)
	defer release()

	r := app.do(http.MethodPost, "/api/v1/incidents", admin, map[string]any{"instanceId": conn, "question": "更新卡住了,手机号 13800138000 的订单"})
	eq(t, r.Code, 0, "发起诊断:"+r.Msg)
	var created incidentOut
	_ = json.Unmarshal(r.Data, &created)
	if created.Status != "diagnosing" || created.No != "INC-"+itoa(created.ID) || len(created.TraceID) != 32 {
		t.Fatalf("发起即返回、诊断中: %+v", created)
	}

	in := app.waitIncident(admin, created.ID)
	if in.Status != "pending" || in.Runs != 1 || in.Error != "" || !in.Inspectable {
		t.Fatalf("应进入待处置: %+v", in)
	}
	if in.Snapshot == nil || len(in.Snapshot.LockEdges) == 0 || !strings.Contains(in.Snapshot.LockEdges[0].Object, "t_lock") {
		t.Fatalf("快照里应有锁等待边: %+v", in.Snapshot)
	}
	if !strings.Contains(in.Symptoms, "locks") {
		t.Errorf("症状标签: %q", in.Symptoms)
	}
	if in.RootCause != "LOCK_CONTENTION" || in.Confidence == nil || *in.Confidence != 92 || in.AI == nil || !in.AI.Ran ||
		len(in.AI.KeyObjects) != 1 {
		t.Fatalf("AI 结论: %+v %+v", in, in.AI)
	}
	steps := []string{}
	for _, s := range in.Timeline {
		steps = append(steps, s.Step)
	}
	if strings.Join(steps, ",") != "created,collect,ai,pending" {
		t.Errorf("时间轴: %v", steps)
	}
	// 发给模型的:有锁等待图,没有客户端地址,描述里的手机号抹掉了
	if calls.Load() != 1 || !strings.Contains(prompts[0], "lockEdges") || strings.Contains(prompts[0], `"client"`) ||
		strings.Contains(prompts[0], "13800138000") || !strings.Contains(prompts[0], "更新卡住了") {
		t.Fatalf("发给模型的内容: %v", prompts)
	}

	// 列表
	var list struct {
		Items  []incidentOut    `json:"items"`
		Total  int64            `json:"total"`
		Counts map[string]int64 `json:"counts"`
	}
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/incidents?status=pending", admin, nil).Data, &list)
	if list.Total != 1 || list.Counts["pending"] != 1 || list.Items[0].Snapshot != nil {
		t.Errorf("列表(不带快照): %+v", list)
	}

	// 近期变更:刚才的 CREATE INDEX
	var changes []struct{ Kind, Command string }
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/incidents/"+itoa(in.ID)+"/changes", admin, nil).Data, &changes)
	if len(changes) != 1 || changes[0].Kind != "ddl" || !strings.Contains(changes[0].Command, "idx_t_lock_v") {
		t.Errorf("近期变更: %+v", changes)
	}

	// EXPLAIN:不在快照里的语句拒绝
	if r := app.do(http.MethodPost, "/api/v1/incidents/"+itoa(in.ID)+"/explain", admin, map[string]any{"digest": "123"}); r.Code != 40001 {
		t.Errorf("快照外的语句: %d %s", r.Code, r.Msg)
	}

	// 重新采集:再跑一轮,时间轴追加
	eq(t, app.do(http.MethodPost, "/api/v1/incidents/"+itoa(in.ID)+"/rediagnose", admin, nil).Code, 0, "重新采集")
	in = app.waitIncident(admin, in.ID)
	if in.Runs != 2 || in.Timeline[len(in.Timeline)-1].Step != "pending" {
		t.Errorf("第二轮: %+v", in)
	}

	// 闭环:必须写说明;闭环后不能再采集、再闭环
	if r := app.do(http.MethodPost, "/api/v1/incidents/"+itoa(in.ID)+"/close", admin, map[string]any{"kind": "resolved"}); r.Code != 40001 {
		t.Errorf("没写说明: %d", r.Code)
	}
	eq(t, app.do(http.MethodPost, "/api/v1/incidents/"+itoa(in.ID)+"/close", admin, map[string]any{"kind": "resolved", "note": "已提交阻塞事务"}).Code, 0, "闭环")
	if in = app.incident(admin, in.ID); in.Status != "closed" || in.CloseKind != "resolved" {
		t.Errorf("闭环后: %+v", in)
	}
	for _, p := range []string{"/rediagnose", "/close"} {
		if r := app.do(http.MethodPost, "/api/v1/incidents/"+itoa(in.ID)+p, admin, map[string]any{"note": "x"}); r.Code == 0 {
			t.Errorf("已闭环的单子 %s 应拒绝", p)
		}
	}

	// 审计:同一个 trace 串起整条链路
	var page struct {
		Items []struct {
			Command string `json:"command"`
			TraceID string `json:"traceId"`
		} `json:"items"`
	}
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/audit?trace="+created.TraceID, admin, nil).Data, &page)
	cmds := []string{}
	for _, it := range page.Items {
		if it.TraceID != created.TraceID {
			t.Errorf("按 trace 筛出了别的行: %+v", it)
		}
		cmds = append(cmds, strings.Fields(it.Command)[0])
	}
	joined := strings.Join(cmds, ",")
	for _, want := range []string{"incident.create", "incident.collect", "incident.ai", "incident.rerun", "incident.close"} {
		if !strings.Contains(joined, want) {
			t.Errorf("审计链路缺 %s: %v", want, cmds)
		}
	}
	rep, err := app.svc.VerifyAuditChain(0)
	if err != nil || !rep.OK {
		t.Fatalf("带 trace 的审计行应能验链: %v %s", err, rep.String())
	}
}

// 连不上:照样进"待处置",记下原因;AI 没开:时间轴上 AI 那一步标为未完成。
func TestIncident_CollectFailureStillLandsPending(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	body := targetConnBody(t, "inc-down", "dev", newTargetDB(t))
	body["port"] = 1 // 没有人在听
	r := app.do(http.MethodPost, "/api/v1/connections", admin, body)
	var c struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(r.Data, &c)
	r = app.do(http.MethodPost, "/api/v1/incidents", admin, map[string]any{"instanceId": c.ID})
	eq(t, r.Code, 0, "发起:"+r.Msg)
	var created incidentOut
	_ = json.Unmarshal(r.Data, &created)
	in := app.waitIncident(admin, created.ID)
	if in.Status != "pending" || in.Error == "" || in.Snapshot != nil {
		t.Fatalf("采集失败也进待处置并记原因: %+v", in)
	}
	if len(in.Timeline) < 2 || in.Timeline[1].Step != "collect" || in.Timeline[1].OK {
		t.Errorf("时间轴: %+v", in.Timeline)
	}

	// 不支持的引擎在建单前就拒绝
	id := app.addConn(admin, "inc-ch", "ClickHouse", "dev", "10.0.0.1", "default", "u", "p")
	if r := app.do(http.MethodPost, "/api/v1/incidents", admin, map[string]any{"instanceId": id}); r.Code != 42700 {
		t.Errorf("ClickHouse 应 42700: %d", r.Code)
	}
	// 没有巡检权限的看不到
	dev := app.login("zhaolei@aegisdb.io", "aegisdb123") // 研发只读,没有巡检菜单
	if r := app.do(http.MethodGet, "/api/v1/incidents", dev, nil); r.Code == 0 {
		t.Error("研发不该看到诊断单")
	}
}

// 进程重启丢了的那一轮:停在"诊断中"太久的单子改回待处置。
func TestIncident_StuckRunIsReset(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	conn := app.realPGConnIn(admin, "dev", "inc-stuck")
	r := app.do(http.MethodPost, "/api/v1/incidents", admin, map[string]any{"instanceId": conn})
	var created incidentOut
	_ = json.Unmarshal(r.Data, &created)
	app.waitIncident(admin, created.ID)
	app.repo.DB().Exec("UPDATE tbl_incident SET status = 'diagnosing', updated_at = ? WHERE id = ?", time.Now().Add(-time.Hour), created.ID)
	app.svc.SweepStuckIncidents()
	if in := app.incident(admin, created.ID); in.Status != "pending" || !strings.Contains(in.Error, "诊断中断") {
		t.Errorf("应被重置: %+v", in)
	}
}

// ---- 二期:分级处置与自动复检(.scratch/ai-incident/PRD-phase2.md) ----

type incidentPlanOut struct {
	RiskLevel string     `json:"riskLevel"`
	RecheckAt *time.Time `json:"recheckAt"`
	ReleaseID int64      `json:"releaseId"`
	CloseKind string     `json:"closeKind"`
	ClosedBy  string     `json:"closedByName"`
	Status    string     `json:"status"`
	Error     string     `json:"error"`
	Plan      *struct {
		Level     string `json:"level"`
		Kind      string `json:"kind"`
		Source    string `json:"source"`
		Target    string `json:"target"`
		Statement string `json:"statement"`
		Blocked   int    `json:"blocked"`
		SQL       string `json:"sql"`
		Guards    []struct {
			Key  string `json:"key"`
			OK   bool   `json:"ok"`
			Note string `json:"note"`
		} `json:"guards"`
	} `json:"plan"`
	Timeline []struct {
		Step string `json:"step"`
		OK   bool   `json:"ok"`
		Note string `json:"note"`
	} `json:"timeline"`
}

func (a *testApp) incidentPlan(token string, id int64) incidentPlanOut {
	a.t.Helper()
	var out incidentPlanOut
	_ = json.Unmarshal(a.do(http.MethodGet, "/api/v1/incidents/"+itoa(id), token, nil).Data, &out)
	return out
}

func (a *testApp) newIncident(token string, conn int64) int64 {
	a.t.Helper()
	r := a.do(http.MethodPost, "/api/v1/incidents", token, map[string]any{"instanceId": conn})
	if r.Code != 0 {
		a.t.Fatalf("发起诊断: %d %s", r.Code, r.Msg)
	}
	var c incidentOut
	_ = json.Unmarshal(r.Data, &c)
	a.waitIncident(token, c.ID)
	return c.ID
}

// L2:锁图上有根阻塞源 → 止血方案(AI 没参与时按锁图)→ 现场核对 → 终止会话 → 复检中 → 到点复检通过自动闭环。
func TestIncidentPhase2_KillRecheckCloses(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	dbName := newTargetDB(t, "CREATE TABLE t_lock (id int PRIMARY KEY, v text)", "INSERT INTO t_lock VALUES (1, 'x')")
	conn := app.pgConnAt(admin, "dev", "inc2-pg", dbName)
	release := holdPGLock(t, dbName)
	defer release()

	id := app.newIncident(admin, conn)
	in := app.incidentPlan(admin, id)
	if in.RiskLevel != "L2" || in.Plan == nil || in.Plan.Kind != "kill_session" || in.Plan.Source != "rule" ||
		in.Plan.Statement != "SELECT pg_terminate_backend("+in.Plan.Target+")" || in.Plan.Blocked != 1 {
		t.Fatalf("止血方案: %+v %+v", in, in.Plan)
	}

	var pre struct {
		Guards []struct {
			Key string
			OK  bool
		} `json:"guards"`
	}
	r := app.do(http.MethodPost, "/api/v1/incidents/"+itoa(id)+"/preflight", admin, nil)
	eq(t, r.Code, 0, "现场核对:"+r.Msg)
	_ = json.Unmarshal(r.Data, &pre)
	if len(pre.Guards) != 4 {
		t.Fatalf("护栏: %+v", pre)
	}
	for _, g := range pre.Guards {
		if !g.OK {
			t.Fatalf("护栏应全过: %+v", pre.Guards)
		}
	}

	r = app.do(http.MethodPost, "/api/v1/incidents/"+itoa(id)+"/execute", admin, map[string]any{})
	eq(t, r.Code, 0, "止血:"+r.Msg)
	in = app.incidentPlan(admin, id)
	if in.Status != "rechecking" || in.RecheckAt == nil || in.Timeline[len(in.Timeline)-1].Step != "exec" {
		t.Fatalf("应进入复检中: %+v", in)
	}
	// 同一张单子不能再执行一次
	if r := app.do(http.MethodPost, "/api/v1/incidents/"+itoa(id)+"/execute", admin, map[string]any{}); r.Code == 0 {
		t.Fatal("复检中的单子不能再执行")
	}
	// 审计:exec 事件,带 trace,高风险
	var rows []model.AuditLog
	app.repo.DB().Where("command LIKE ?", "incident.exec %").Find(&rows)
	if len(rows) != 1 || rows[0].EventType != model.AuditEventExec || rows[0].TraceID == "" || rows[0].Risk != model.RiskHigh {
		t.Fatalf("止血审计: %+v", rows)
	}

	// 到点复检:阻塞源已不在 → 自动闭环
	app.repo.DB().Exec("UPDATE tbl_incident SET recheck_at = ? WHERE id = ?", time.Now().Add(-time.Second), id)
	app.svc.SweepIncidentRechecks()
	in = app.incidentPlan(admin, id)
	if in.Status != "closed" || in.CloseKind != "resolved" || in.ClosedBy != "自动复检" {
		t.Fatalf("复检通过应自动闭环: %+v", in)
	}
	var steps []string
	for _, s := range in.Timeline {
		steps = append(steps, s.Step)
	}
	if !strings.HasSuffix(strings.Join(steps, ","), "exec,recheck,closed") {
		t.Errorf("时间轴: %v", steps)
	}
	rep, err := app.svc.VerifyAuditChain(0)
	if err != nil || !rep.OK {
		t.Fatalf("验链: %v %s", err, rep.String())
	}
}

// 拒绝的几条路:锁已解开(指纹核对不过)、快照过期、没有止血方案、生产分层要 MFA。
func TestIncidentPhase2_Refusals(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	dbName := newTargetDB(t, "CREATE TABLE t_lock (id int PRIMARY KEY, v text)", "INSERT INTO t_lock VALUES (1, 'x')")
	conn := app.pgConnAt(admin, "dev", "inc2-ref", dbName)

	// 锁解开了再点执行:护栏拒绝,时间轴记一笔
	release := holdPGLock(t, dbName)
	id := app.newIncident(admin, conn)
	release()
	r := app.do(http.MethodPost, "/api/v1/incidents/"+itoa(id)+"/execute", admin, map[string]any{})
	if r.Code != 40001 || !strings.Contains(r.Msg, "护栏") {
		t.Fatalf("指纹核对应拒绝: %d %s", r.Code, r.Msg)
	}
	if in := app.incidentPlan(admin, id); in.Status != "pending" || in.Timeline[len(in.Timeline)-1].Step != "exec" || in.Timeline[len(in.Timeline)-1].OK {
		t.Errorf("拒绝应留在待处置并记时间轴: %+v", in)
	}

	// 过期
	release = holdPGLock(t, dbName)
	id = app.newIncident(admin, conn)
	inc, _ := app.repo.GetIncident(id)
	var plan service.IncidentPlan
	_ = json.Unmarshal([]byte(inc.Plan), &plan)
	past := time.Now().Add(-time.Minute)
	plan.ExpiresAt = &past
	b, _ := json.Marshal(plan)
	app.repo.DB().Exec("UPDATE tbl_incident SET plan = ? WHERE id = ?", string(b), id)
	if r := app.do(http.MethodPost, "/api/v1/incidents/"+itoa(id)+"/execute", admin, map[string]any{}); r.Code != 40001 || !strings.Contains(r.Msg, "过期") {
		t.Errorf("过期应拒绝: %d %s", r.Code, r.Msg)
	}

	// 生产分层:强制 MFA 时没带码 → 42800
	prod := app.pgConnAt(admin, "prod", "inc2-prod", dbName)
	app.setSettings(admin, map[string]any{"security.mfaMandatory": true})
	pid := app.newIncident(admin, prod)
	if r := app.do(http.MethodPost, "/api/v1/incidents/"+itoa(pid)+"/execute", admin, map[string]any{}); r.Code != 42800 {
		t.Errorf("生产止血要 MFA: %d %s", r.Code, r.Msg)
	}
	app.setSettings(admin, map[string]any{"security.mfaMandatory": false})
	release() // 锁图按整个 PG 实例看:先解开,下面这台才是真的"没事"

	// 没有锁等待:L1,没有止血方案
	quiet := app.realPGConnIn(admin, "dev", "inc2-quiet")
	qid := app.newIncident(admin, quiet)
	if in := app.incidentPlan(admin, qid); in.RiskLevel != "L1" {
		t.Errorf("没事可做应是 L1: %+v", in)
	}
	if r := app.do(http.MethodPost, "/api/v1/incidents/"+itoa(qid)+"/execute", admin, map[string]any{}); r.Code != 40001 {
		t.Errorf("没有止血方案: %d", r.Code)
	}
}

// L3:AI 的首要建议是建索引 → 转入标准变更工单(草稿 + 关联)。
func TestIncidentPhase2_DDLTransfersToRelease(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	srv, _ := fakeClaude(t, "sk-l3", func(_, _ string) string {
		return `{"summary":"缺索引","category":"SLOW_QUERY","confidence":0.8,"keyObjects":["orders"],"rootCause":"全表扫描",
		 "findings":[],"recommendations":[{"priority":"high","title":"给 status 建索引","detail":"低峰期在线建索引","sql":"CREATE INDEX idx_status ON orders(status)","action":"ddl","target":""}]}`
	})
	app.setSettings(admin, map[string]any{"ai.enabled": true, "ai.baseUrl": srv.URL, "ai.apiKey": "sk-l3", "ai.inspectAssist": true})
	conn := app.realPGConnIn(admin, "dev", "inc2-ddl")
	id := app.newIncident(admin, conn)
	in := app.incidentPlan(admin, id)
	if in.RiskLevel != "L3" || in.Plan.Kind != "ddl" || in.Plan.Source != "ai" {
		t.Fatalf("应是 L3: %+v %+v", in, in.Plan)
	}
	if r := app.do(http.MethodPost, "/api/v1/incidents/"+itoa(id)+"/execute", admin, map[string]any{}); r.Code == 0 {
		t.Fatal("L3 不能在诊断单里执行")
	}
	var d struct {
		ConnectionID int64  `json:"connectionId"`
		Title        string `json:"title"`
		SQL          string `json:"sql"`
	}
	r := app.do(http.MethodPost, "/api/v1/incidents/"+itoa(id)+"/transfer", admin, nil)
	eq(t, r.Code, 0, "转发布单:"+r.Msg)
	_ = json.Unmarshal(r.Data, &d)
	if d.ConnectionID != conn || d.SQL != "CREATE INDEX idx_status ON orders(status)" || !strings.HasPrefix(d.Title, "INC-") {
		t.Fatalf("草稿: %+v", d)
	}
	eq(t, app.do(http.MethodPost, "/api/v1/incidents/"+itoa(id)+"/release", admin, map[string]any{"releaseId": 42}).Code, 0, "关联发布单")
	if in = app.incidentPlan(admin, id); in.ReleaseID != 42 {
		t.Errorf("关联: %+v", in)
	}
}
