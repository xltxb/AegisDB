package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/model"
)

// 周报生成(#459):造一周(2026-11-30 周一 ~ 12-06 周日)的审计与巡检数据,核对汇总结果;字面量不进报告。
func TestWeeklyReport_Generate(t *testing.T) {
	g, s := pgAuditStore(t)
	at := func(day, hour int) time.Time { return time.Date(2026, 11, 30+day, hour, 0, 0, 0, time.Local) }

	pgA := model.Connection{Name: "pg-a", Engine: "PostgreSQL", Host: "h", Port: 5432}
	rds := model.Connection{Name: "redis-b", Engine: "Redis", Host: "h", Port: 6379}
	onlyInsp := model.Connection{Name: "mysql-c", Engine: "MySQL", Host: "h", Port: 3306}
	for _, c := range []*model.Connection{&pgA, &rds, &onlyInsp} {
		if err := g.Create(c).Error; err != nil {
			t.Fatal(err)
		}
	}

	seq := 0
	audit := func(when time.Time, conn *model.Connection, actor, cmd, risk, result, ev, apNo, src string, ms int64) {
		t.Helper()
		seq++
		row := model.AuditLog{OccurredAt: when, ActorID: 1, ActorName: actor, Command: cmd, Risk: risk, Result: result,
			EventType: ev, ApprovalNo: apNo, Source: src, ExecMs: ms,
			PrevHash: fmt.Sprintf("%064d", seq), Hash: fmt.Sprintf("%064x", seq)}
		if conn != nil {
			row.ConnectionID, row.Instance = conn.ID, conn.Name
		}
		if err := g.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	// 本周:同一条慢语句(字面量不同)三次,两人执行
	audit(at(0, 9), &pgA, "张三", "SELECT * FROM t WHERE phone = '13800001111'", "low", "executed", "exec", "", "terminal", 1500)
	audit(at(1, 9), &pgA, "张三", "SELECT *  FROM t WHERE phone = '13900002222'", "low", "executed", "exec", "", "terminal", 2500)
	audit(at(2, 9), &pgA, "李四", "SELECT * FROM t WHERE phone = '13700003333'", "low", "executed", "exec", "", "query", 1200)
	audit(at(2, 10), &pgA, "李四", "SELECT 1", "low", "executed", "exec", "", "query", 10) // 不慢
	// 高危:拦下、转审批、审批后执行、驳回
	audit(at(3, 9), &pgA, "王五", "DROP TABLE t", "high", "rejected", "intercept", "", "terminal", -1)
	audit(at(3, 10), &pgA, "张三", "DELETE FROM t WHERE id = 1234567", "high", "pending", "intercept", "AP-1", "terminal", -1)
	audit(at(4, 9), &pgA, "张三", "DELETE FROM t WHERE id = 1234567", "high", "executed", "exec", "AP-1", "approval", 50)
	audit(at(4, 10), &pgA, "赵六", "TRUNCATE t", "high", "rejected", "approve", "AP-2", "approval", -1)
	// 越权:只读守卫拦下的(中风险)只算越权,不算高危
	audit(at(5, 9), &pgA, "王五", "UPDATE t SET a = 1", "mid", "rejected", "intercept", "", "query", -1)
	// 非 SQL:值不带引号,只留命令名
	audit(at(5, 10), &rds, "张三", "SET user:1 13800001111", "low", "executed", "exec", "", "terminal", 3000)
	// 不算的:带审批单号的拦截驳回(审批流里的,已在审批里计)、登录(不在实例上)、执行失败、下周、上周
	audit(at(5, 11), &pgA, "王五", "DROP DATABASE d", "high", "rejected", "intercept", "AP-3", "terminal", -1)
	audit(at(1, 11), nil, "张三", "LOGIN", "low", "executed", "login", "", "auth", -1)
	audit(at(1, 12), &pgA, "张三", "SELECT pg_sleep(9)", "low", "warn", "approve", "", "terminal", 9000)
	audit(at(7, 0), &pgA, "张三", "SELECT 2", "low", "executed", "exec", "", "terminal", 5000)
	audit(at(-5, 9), &pgA, "张三", "SELECT 3", "low", "executed", "exec", "", "terminal", 5000)
	audit(at(-5, 10), &pgA, "王五", "DROP TABLE x", "high", "rejected", "intercept", "", "terminal", -1)

	insp := func(conn *model.Connection, day string, stmts ...model.InspectionTopSQL) {
		t.Helper()
		b, _ := json.Marshal(stmts)
		r := model.InspectionReport{ConnectionID: conn.ID, InstanceName: conn.Name, ReportDate: day, Level: "ok",
			FilePath: "x", SHA256: strings.Repeat("a", 64), TopSQL: string(b)}
		if err := g.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
	}
	insp(&pgA, "2026-12-01", model.InspectionTopSQL{SQL: "SELECT $1", Calls: 10, TotalSec: 5})
	insp(&pgA, "2026-12-03", model.InspectionTopSQL{SQL: "SELECT $1", Calls: 30, TotalSec: 9},
		model.InspectionTopSQL{SQL: "UPDATE t SET a = $1", Calls: 2, TotalSec: 20})
	insp(&pgA, "2026-12-08", model.InspectionTopSQL{SQL: "SELECT next_week", Calls: 1, TotalSec: 99})
	insp(&onlyInsp, "2026-12-02", model.InspectionTopSQL{SQL: "SELECT ?", Calls: 4, TotalSec: 1})

	rep, err := s.GenerateWeeklyReport(at(3, 15), WeeklyOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.WeekStart != "2026-11-30" || rep.WeekEnd != "2026-12-06" || rep.SlowMs != 1000 || rep.TopN != 20 {
		t.Fatalf("周与参数: %+v", rep)
	}
	wantOverview := model.WeeklyCounts{Executed: 6, Slow: 4, Blocked: 1, ToApproval: 1, ApprovedExec: 1, Rejected: 1, Denied: 2}
	if rep.Overview != wantOverview {
		t.Errorf("本周合计\n got %+v\nwant %+v", rep.Overview, wantOverview)
	}
	if want := (model.WeeklyCounts{Executed: 1, Slow: 1, Blocked: 1, Denied: 1}); rep.Prev != want {
		t.Errorf("上周合计 %+v,应为 %+v", rep.Prev, want)
	}
	if len(rep.Instances) != 3 || rep.Instances[0].Name != "mysql-c" || rep.Instances[1].Name != "pg-a" || rep.Instances[2].Name != "redis-b" {
		t.Fatalf("实例: %+v", rep.Instances)
	}
	a := rep.Instances[1]
	if len(a.Slow) != 1 {
		t.Fatalf("pg-a 慢语句应合并成 1 条: %+v", a.Slow)
	}
	if sl := a.Slow[0]; sl.SQL != "SELECT * FROM t WHERE phone = '?'" || sl.Count != 3 || sl.MaxMs != 2500 || sl.AvgMs != 1733 ||
		strings.Join(sl.Actors, ",") != "张三,李四" {
		t.Errorf("pg-a 慢语句: %+v", sl)
	}
	if len(a.DBTop) != 2 || a.DBTop[0].SQL != "UPDATE t SET a = $1" || a.DBTop[1].Calls != 30 || a.DBTop[1].Days != 2 ||
		a.DBTop[1].AsOf != "2026-12-03" || strings.Join(a.DBTopDays, ",") != "2026-12-01,2026-12-03" {
		t.Errorf("pg-a 库侧 Top SQL: %+v %v", a.DBTop, a.DBTopDays)
	}
	if len(a.Risky) != 3 || a.Risky[0].Actor != "张三" || a.Risky[0].ToApproval != 1 || a.Risky[0].ApprovedExec != 1 {
		t.Errorf("pg-a 高危语句: %+v", a.Risky)
	}
	if len(a.Denials) != 2 || a.Denials[0].Actor != "王五" || a.Denials[0].Count != 1 {
		t.Errorf("pg-a 越权: %+v", a.Denials)
	}
	if a.Prev.Executed != 1 || a.Prev.Blocked != 1 {
		t.Errorf("pg-a 上周: %+v", a.Prev)
	}
	if r := rep.Instances[2]; len(r.Slow) != 1 || r.Slow[0].SQL != "SET …" {
		t.Errorf("redis 只留命令名: %+v", r.Slow)
	}
	if c := rep.Instances[0]; len(c.DBTop) != 1 || c.Counts != (model.WeeklyCounts{}) {
		t.Errorf("只有巡检的实例: %+v", c)
	}

	// 存进去的内容里不带任何字面量
	var row model.WeeklyReport
	if err := g.Where("week_start = ?", "2026-11-30").First(&row).Error; err != nil {
		t.Fatal(err)
	}
	for _, lit := range []string{"13800001111", "13900002222", "13700003333", "1234567", "user:1"} {
		if strings.Contains(row.Content, lit) {
			t.Errorf("周报里出现了字面量 %q", lit)
		}
	}
	got, found, err := s.WeeklyReport(at(6, 23))
	if err != nil || !found || got.Overview != wantOverview {
		t.Errorf("取回周报: %v %v %+v", found, err, got)
	}
	if _, found, err := s.WeeklyReport(at(14, 0)); found || err != nil {
		t.Errorf("没生成的那周应 found=false: %v %v", found, err)
	}

	// 重新生成同一周:覆盖那一行,Top N 生效
	rep2, err := s.GenerateWeeklyReport(at(0, 0), WeeklyOpts{TopN: 1, SlowMs: 2000})
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	g.Model(&model.WeeklyReport{}).Count(&n)
	if n != 1 {
		t.Errorf("同一周应只有一行,有 %d 行", n)
	}
	if p := rep2.Instances[1]; len(p.Risky) != 1 || len(p.DBTop) != 1 || p.Counts.Slow != 1 {
		t.Errorf("Top 1、阈值 2 秒: %+v", p)
	}
}

func TestWeekStartOf(t *testing.T) {
	for in, want := range map[string]string{
		"2026-11-30T00:00:00": "2026-11-30", // 周一
		"2026-12-06T23:59:59": "2026-11-30", // 周日
		"2026-12-07T00:00:00": "2026-12-07",
		"2027-01-01T12:00:00": "2026-12-28", // 跨年
	} {
		ti, _ := time.ParseInLocation("2006-01-02T15:04:05", in, time.Local)
		if got := WeekStartOf(ti).Format("2006-01-02"); got != want {
			t.Errorf("%s → %s,应为 %s", in, got, want)
		}
	}
}

func TestWeeklyFingerprint(t *testing.T) {
	for _, c := range []struct{ engine, cmd, want string }{
		{"MySQL", "select * from t where a = \"x\"  and b=1234567", "select * from t where a = '?' and b=?"},
		{"MongoDB", "db.users.find({phone: '13800001111'})", "db.users.find(…)"},
		{"Elasticsearch", "GET /orders/_doc/123?pretty", "GET /orders …"},
		{"DynamoDB", "PutItem {\"Item\": {\"pk\": {\"S\": \"secret\"}}}", "PUTITEM …"},
		{"Redis", "hset user:1 phone 13800001111", "HSET …"},
	} {
		if got := weeklyFingerprint(c.engine, c.cmd); got != c.want {
			t.Errorf("%s %q → %q,应为 %q", c.engine, c.cmd, got, c.want)
		}
	}
}
