package service

import (
	"strings"
	"testing"

	"aegisdb/internal/gateway"
	"aegisdb/internal/model"
)

func p64(v int64) *int64    { return &v }
func pf(v float64) *float64 { return &v }

// 规则阈值:每条规则在门槛两侧各给一个例子。
func TestInspectFindings_Thresholds(t *testing.T) {
	s := &gateway.InspectSnapshot{
		Family: "postgres", Connections: p64(96), MaxConnections: p64(100), UptimeSec: p64(7200), CacheHitPct: pf(93),
		XIDAge: p64(1_200_000_000), XIDAgeDB: "app",
		Sessions: []gateway.InspectSession{
			{Kind: "query", ID: "1", Seconds: 700, SQL: "SELECT ?"},
			{Kind: "idle-trx", ID: "2", Seconds: 90},
		},
		Blocked:    []gateway.InspectSession{{Kind: "lock-wait", ID: "3", Seconds: 10, Blockers: "2"}},
		Replicas:   []gateway.InspectReplica{{Name: "r1", IORunning: true, SQLRunning: true, LagSec: p64(40)}, {Name: "r2", IORunning: false, SQLRunning: true, LastError: "boom"}},
		DeadTuples: []gateway.InspectTable{{Schema: "public", Name: "t", Rows: 100, FreeOrDead: 900}},
		NoPKTables: []string{"public.a"},
		Skipped:    []gateway.InspectSkipped{{Probe: "x", Error: "denied"}},
	}
	got := map[string]string{}
	for _, f := range inspectFindings(s) {
		got[f.Title] = f.Severity
	}
	want := map[string]string{
		"连接数接近上限":            "critical",
		"存在长时间运行的查询":         "critical",
		"存在事务中空闲的会话":         "warning",
		"存在锁等待":              "warning",
		"共享缓冲区命中率偏低":         "warning",
		"复制有延迟":              "warning",
		"复制中断":               "critical",
		"事务号年龄偏高":            "warning",
		"表膨胀:死元组比例高":         "warning",
		"1 张表没有主键":           "info",
		"1 项未采集(多为巡检账号权限不足)": "info",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: want %s, got %q", k, v, got[k])
		}
	}
	if len(got) != len(want) {
		t.Errorf("多出来的问题: %v", got)
	}

	// 健康的实例:没有问题,满分
	ok := &gateway.InspectSnapshot{Family: "mysql", Connections: p64(10), MaxConnections: p64(100), UptimeSec: p64(100), CacheHitPct: pf(50)}
	fs := inspectFindings(ok)
	if len(fs) != 0 {
		t.Errorf("刚启动的实例不看命中率,没有问题: %+v", fs)
	}
	if score, level, _, _, _ := inspectScore(fs); score != 100 || level != model.InspectionOK {
		t.Errorf("满分: %d %s", score, level)
	}
}

func TestInspectScore(t *testing.T) {
	fs := []model.InspectionFinding{{Severity: "critical"}, {Severity: "warning"}, {Severity: "warning"}, {Severity: "info"}}
	score, level, c, w, i := inspectScore(fs)
	if score != 100-25-16-1 || level != model.InspectionCritical || c != 1 || w != 2 || i != 1 {
		t.Errorf("got %d %s %d %d %d", score, level, c, w, i)
	}
	many := make([]model.InspectionFinding, 10)
	for i := range many {
		many[i].Severity = "critical"
	}
	if s, _, _, _, _ := inspectScore(many); s != 0 {
		t.Errorf("下限 0,实际 %d", s)
	}
}

// 快照落报告、发模型之前,会话与语句里的字面量都要抹掉。
func TestSanitizeSnapshot(t *testing.T) {
	s := &gateway.InspectSnapshot{
		Sessions: []gateway.InspectSession{{SQL: "UPDATE u SET phone = '13800138000' WHERE id = 1"}},
		Blocked:  []gateway.InspectSession{{SQL: "SELECT * FROM t WHERE card = 6222020200112233"}},
		TopSQL:   []gateway.InspectStmt{{SQL: "SELECT * FROM t WHERE name = 'Alice'"}},
	}
	sanitizeSnapshot("MySQL", s)
	all := s.Sessions[0].SQL + s.Blocked[0].SQL + s.TopSQL[0].SQL
	for _, leak := range []string{"13800138000", "6222020200112233", "Alice"} {
		if strings.Contains(all, leak) {
			t.Errorf("%s 不该留在快照里: %s", leak, all)
		}
	}
}

// #281:采集器给出的引擎特有健康结论原样列进问题清单,并参与打分。
func TestInspectFindings_EngineHealth(t *testing.T) {
	s := &gateway.InspectSnapshot{Dialect: "tidb", Health: []gateway.InspectHealth{
		{Severity: "critical", Category: "replication", Title: "TiKV 节点不在线", Object: "store 4", Detail: "状态 Down"},
	}}
	fs := inspectFindings(s)
	if len(fs) != 1 || fs[0].Severity != "critical" || fs[0].Object != "store 4" || fs[0].Category != "replication" {
		t.Fatalf("健康结论: %+v", fs)
	}
}
