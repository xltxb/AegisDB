package service

import (
	"strings"
	"testing"
	"time"

	"aegisdb/internal/gateway"
	"aegisdb/internal/model"
)

var planAt = time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC)

func lockSnap() *gateway.InspectSnapshot {
	return &gateway.InspectSnapshot{
		CollectedAt: planAt,
		LockEdges: []gateway.InspectLockEdge{
			{Waiter: "101", Blocker: "100"}, {Waiter: "102", Blocker: "101"}, {Waiter: "201", Blocker: "200"},
		},
		LockNodes: []gateway.InspectLockNode{
			{ID: "100", User: "app", Client: "10.0.0.1", TrxSec: 120, State: "idle in transaction"},
			{ID: "101", User: "app", TrxSec: 30}, {ID: "102", User: "app"},
			{ID: "200", User: "system user", System: true}, {ID: "201", User: "app"},
		},
	}
}

func aiWith(recs ...InspectAdvice) *InspectAIView {
	return &InspectAIView{Ran: true, Recommendations: recs}
}

var myConn = &model.Connection{Engine: "MySQL 8.0"}

// 级别由 AI 的首要建议(按优先级第一条非 none)决定;可执行语句由网关拼,不用 AI 的 SQL。
func TestBuildIncidentPlan_Levels(t *testing.T) {
	ttl := 5 * time.Minute
	cases := []struct {
		name   string
		ai     *InspectAIView
		level  string
		kind   string
		target string
	}{
		{"AI 点名根阻塞源", aiWith(InspectAdvice{Priority: "high", Action: "kill_session", Target: "会话 100", SQL: "KILL 100; DROP TABLE t"}), RiskL2, "kill_session", "100"},
		{"AI 没点名:取挡人最多的根", aiWith(InspectAdvice{Priority: "high", Action: "kill_session"}), RiskL2, "kill_session", "100"},
		{"AI 点名的不是根 → L4", aiWith(InspectAdvice{Priority: "high", Action: "kill_session", Target: "101"}), RiskL4, "manual", "101"},
		{"根是系统线程 → L4", aiWith(InspectAdvice{Priority: "high", Action: "kill_session", Target: "200"}), RiskL4, "manual", "200"},
		{"首要建议是建索引 → L3", aiWith(InspectAdvice{Priority: "low", Action: "kill_session", Target: "100"}, InspectAdvice{Priority: "high", Action: "ddl", SQL: "CREATE INDEX i ON t(a)"}), RiskL3, "ddl", ""},
		{"改参数 → L4", aiWith(InspectAdvice{Priority: "medium", Action: "config"}), RiskL4, "manual", ""},
		{"只是观察 → L1", aiWith(InspectAdvice{Priority: "high", Action: "none"}), RiskL1, "none", ""},
		{"AI 没参与:按锁图", &InspectAIView{Ran: false}, RiskL2, "kill_session", "100"},
	}
	for _, c := range cases {
		p := buildIncidentPlan(myConn, lockSnap(), c.ai, ttl)
		if p.Level != c.level || p.Kind != c.kind || p.Target != c.target {
			t.Errorf("%s: %+v", c.name, p)
			continue
		}
		if p.Kind == "kill_session" {
			if p.Statement != "KILL 100" || p.Blocked != 2 || p.ExpiresAt == nil || !p.ExpiresAt.Equal(planAt.Add(ttl)) ||
				p.Print == nil || p.Print.User != "app" || !p.Print.TrxStarted.Equal(planAt.Add(-120*time.Second)) {
				t.Errorf("%s: 止血方案 %+v %+v", c.name, p, p.Print)
			}
			for _, g := range p.Guards[:3] {
				if !g.OK {
					t.Errorf("%s: 护栏 %+v", c.name, g)
				}
			}
		}
	}
	// 没有锁等待、AI 也没参与:L1
	if p := buildIncidentPlan(myConn, &gateway.InspectSnapshot{CollectedAt: planAt}, &InspectAIView{}, ttl); p.Level != RiskL1 {
		t.Errorf("无事可做: %+v", p)
	}
	// PG 的语句
	if p := buildIncidentPlan(&model.Connection{Engine: "PostgreSQL 16"}, lockSnap(), nil, ttl); p.Statement != "SELECT pg_terminate_backend(100)" {
		t.Errorf("PG: %+v", p)
	}
}

// 指纹核对:换了人、换了事务、已经不挡人,都拒绝。
func TestCheckPrint(t *testing.T) {
	want := &SessionPrintSnap{User: "app", Client: "10.0.0.1", TrxStarted: planAt.Add(-120 * time.Second)}
	now := planAt.Add(time.Minute)
	ok := gateway.SessionPrint{Exists: true, User: "app", Client: "10.0.0.1", TrxSec: 180, Blocked: 2, TakenAt: now}
	if g := checkPrint(want, &ok); !g.OK {
		t.Fatalf("同一个会话应通过: %+v", g)
	}
	for name, mut := range map[string]func(p *gateway.SessionPrint){
		"不存在":    func(p *gateway.SessionPrint) { p.Exists = false },
		"换了账号":   func(p *gateway.SessionPrint) { p.User = "other" },
		"换了客户端":  func(p *gateway.SessionPrint) { p.Client = "10.0.0.9" },
		"事务换了":   func(p *gateway.SessionPrint) { p.TrxSec = 20 },
		"事务结束":   func(p *gateway.SessionPrint) { p.TrxSec = 0 },
		"不挡人了":   func(p *gateway.SessionPrint) { p.Blocked = 0 },
		"成了系统线程": func(p *gateway.SessionPrint) { p.System = true },
	} {
		p := ok
		mut(&p)
		if g := checkPrint(want, &p); g.OK || g.Note == "" {
			t.Errorf("%s 应拒绝: %+v", name, g)
		}
	}
	if !strings.Contains(checkPrint(want, &gateway.SessionPrint{Exists: true, User: "app", Client: "10.0.0.1", TrxSec: 181, Blocked: 1, TakenAt: now}).Note, "仍在阻塞") {
		t.Error("容 3 秒误差")
	}
}

// #281:Oracle 的会话号是 sid,serial#;AI 给的目标文本里取出完整会话号,止血语句是 ALTER SYSTEM KILL SESSION,并通过白名单护栏。
func TestBuildIncidentPlan_Oracle(t *testing.T) {
	snap := &gateway.InspectSnapshot{
		CollectedAt: planAt,
		LockEdges:   []gateway.InspectLockEdge{{Waiter: "179,17544", Blocker: "61,23352"}},
		LockNodes: []gateway.InspectLockNode{
			{ID: "61,23352", User: "APP", TrxSec: 90, State: "idle in transaction"}, {ID: "179,17544", User: "APP"},
		},
	}
	conn := &model.Connection{Engine: "Oracle"}
	for _, ai := range []*InspectAIView{
		aiWith(InspectAdvice{Priority: "high", Action: "kill_session", Target: "会话 61, 23352"}),
		{Ran: false},
	} {
		p := buildIncidentPlan(conn, snap, ai, 5*time.Minute)
		if p.Level != RiskL2 || p.Target != "61,23352" || p.Statement != "ALTER SYSTEM KILL SESSION '61,23352' IMMEDIATE" || p.Blocked != 1 {
			t.Fatalf("Oracle 止血方案: %+v", p)
		}
		for _, g := range p.Guards[:3] {
			if !g.OK {
				t.Errorf("护栏 %s 应通过: %+v", g.Key, g)
			}
		}
	}
}

// #281:没有锁图的引擎(MongoDB / Redis)按"失控操作"止血:AI 点名的是快照里的业务操作才给 L2;系统操作、点名不在快照里的 → L4;
// AI 没参与只给观察;指纹核对不要求"还挡着人"。
func TestBuildIncidentPlan_Runaway(t *testing.T) {
	snap := &gateway.InspectSnapshot{
		CollectedAt: planAt, KillScope: gateway.KillScopeRunaway,
		LockNodes: []gateway.InspectLockNode{
			{ID: "4711", User: "app", Client: "10.0.0.5", QuerySec: 300, TrxSec: 300, State: "query"},
			{ID: "12", User: "", QuerySec: 900, System: true},
		},
	}
	conn := &model.Connection{Engine: "MongoDB"}
	p := buildIncidentPlan(conn, snap, aiWith(InspectAdvice{Priority: "high", Action: "kill_session", Target: "opid 4711"}), 5*time.Minute)
	if p.Level != RiskL2 || p.Statement != "db.killOp(4711)" || p.Guards[0].Key != "runaway" || !p.Guards[0].OK || p.Blocked != 0 {
		t.Fatalf("失控操作止血: %+v", p)
	}
	for _, tgt := range []string{"12", "999"} {
		if p := buildIncidentPlan(conn, snap, aiWith(InspectAdvice{Priority: "high", Action: "kill_session", Target: tgt}), time.Minute); p.Level != RiskL4 {
			t.Errorf("目标 %s 应降为 L4: %+v", tgt, p)
		}
	}
	if p := buildIncidentPlan(conn, snap, &InspectAIView{Ran: false}, time.Minute); p.Level != RiskL1 {
		t.Errorf("AI 没参与只给观察: %+v", p)
	}
	redis := buildIncidentPlan(&model.Connection{Engine: "Redis"}, snap, aiWith(InspectAdvice{Priority: "high", Action: "kill_session", Target: "4711"}), time.Minute)
	if redis.Statement != "CLIENT KILL ID 4711" || redis.Level != RiskL2 {
		t.Errorf("Redis 止血语句: %+v", redis)
	}
	g := checkPrint(p.Print, &gateway.SessionPrint{Exists: true, User: "app", Client: "10.0.0.5", TrxSec: 300, TakenAt: planAt, Runaway: true})
	if !g.OK {
		t.Errorf("失控操作还在跑就该通过指纹核对: %+v", g)
	}
}
