package service

// 网关巡检的规则(.scratch/db-inspect):把采集到的快照按确定性阈值变成问题列表与健康分。
//
// 分数与级别只由这里决定。AI 的意见是追加的(category ai,最高到 warning),不改分数:
// 同一份快照,今天和明天给出同一个分,趋势才有意义。

import (
	"fmt"
	"sort"
	"strings"

	"aegisdb/internal/ai"
	"aegisdb/internal/gateway"
	"aegisdb/internal/model"
)

// 阈值。见 PRD「规则」一节。
const (
	inspConnWarnPct     = 80
	inspConnCritPct     = 95
	inspLongCritSec     = 600
	inspLockCritCount   = 5
	inspLockCritSec     = 300
	inspCacheWarnPct    = 95
	inspCacheCritPct    = 90
	inspCacheMinUptime  = 3600 // 刚启动的实例缓存还没热,命中率不作数
	inspLagWarnSec      = 30
	inspLagCritSec      = 300
	inspXIDWarn         = 1_000_000_000
	inspXIDCrit         = 1_500_000_000
	inspFragMinBytes    = 1 << 30
	inspNoIndexMinCalls = 100
)

// sanitizeSnapshot 把快照里所有 SQL 文本的字面量抹掉。报告落盘、发给模型之前都要过这一道:
// 会话里正在跑的语句常带着手机号、金额这类业务数据。
func sanitizeSnapshot(engine string, s *gateway.InspectSnapshot) {
	for i := range s.Sessions {
		s.Sessions[i].SQL = ai.Sanitize(engine, s.Sessions[i].SQL)
	}
	for i := range s.Blocked {
		s.Blocked[i].SQL = ai.Sanitize(engine, s.Blocked[i].SQL)
	}
	for i := range s.TopSQL {
		s.TopSQL[i].SQL = ai.Sanitize(engine, s.TopSQL[i].SQL)
	}
	for i := range s.LockNodes {
		s.LockNodes[i].SQL = ai.Sanitize(engine, s.LockNodes[i].SQL)
	}
}

// forModel 是发给模型的那份快照:去掉客户端地址(页面上看得到,模型用不着)。
func forModel(s *gateway.InspectSnapshot) *gateway.InspectSnapshot {
	c := *s
	c.LockNodes = make([]gateway.InspectLockNode, len(s.LockNodes))
	for i, n := range s.LockNodes {
		n.Client = ""
		c.LockNodes[i] = n
	}
	return &c
}

// inspectFindings 按规则给出问题列表。
func inspectFindings(s *gateway.InspectSnapshot) []model.InspectionFinding {
	var out []model.InspectionFinding
	add := func(sev, cat, title, obj, detail string) {
		out = append(out, model.InspectionFinding{Severity: sev, Category: cat, Title: title, Object: obj, Detail: detail})
	}

	// 连接数
	if s.Connections != nil && s.MaxConnections != nil && *s.MaxConnections > 0 {
		pct := float64(*s.Connections) * 100 / float64(*s.MaxConnections)
		switch {
		case pct >= inspConnCritPct:
			add("critical", "connections", "连接数接近上限", "", fmt.Sprintf("当前 %d / 上限 %d(%.0f%%),新连接随时可能被拒绝", *s.Connections, *s.MaxConnections, pct))
		case pct >= inspConnWarnPct:
			add("warning", "connections", "连接数偏高", "", fmt.Sprintf("当前 %d / 上限 %d(%.0f%%)", *s.Connections, *s.MaxConnections, pct))
		}
	}

	// 长查询、长事务、事务中空闲
	kinds := []struct{ kind, cat, title string }{
		{"query", "sessions", "存在长时间运行的查询"},
		{"trx", "sessions", "存在长事务"},
		{"idle-trx", "sessions", "存在事务中空闲的会话"},
	}
	for _, k := range kinds {
		var hit []gateway.InspectSession
		for _, x := range s.Sessions {
			if x.Kind == k.kind {
				hit = append(hit, x)
			}
		}
		if len(hit) == 0 {
			continue
		}
		sort.Slice(hit, func(i, j int) bool { return hit[i].Seconds > hit[j].Seconds })
		sev := "warning"
		if hit[0].Seconds >= inspLongCritSec {
			sev = "critical"
		}
		add(sev, k.cat, k.title, "会话 "+hit[0].ID,
			fmt.Sprintf("%d 个,最长 %s。%s", len(hit), humanSec(hit[0].Seconds), sessionExcerpt(hit)))
	}

	// 锁等待
	if n := len(s.Blocked); n > 0 {
		longest := int64(0)
		for _, b := range s.Blocked {
			longest = max(longest, b.Seconds)
		}
		sev := "warning"
		if n >= inspLockCritCount || longest >= inspLockCritSec {
			sev = "critical"
		}
		detail := fmt.Sprintf("%d 个会话在等锁,最长 %s。", n, humanSec(longest))
		if b := s.Blocked[0].Blockers; b != "" {
			detail += "阻塞者:会话 " + b + "。"
		}
		add(sev, "locks", "存在锁等待", "会话 "+s.Blocked[0].ID, detail+sessionExcerpt(s.Blocked))
	}

	// 缓存命中率
	if s.CacheHitPct != nil && (s.UptimeSec == nil || *s.UptimeSec >= inspCacheMinUptime) {
		name := "InnoDB 缓冲池"
		if s.Family == "postgres" {
			name = "共享缓冲区"
		}
		switch {
		case *s.CacheHitPct < inspCacheCritPct:
			add("critical", "cache", name+"命中率过低", "", fmt.Sprintf("%.2f%%,大量读请求落到磁盘,考虑加大缓存或排查全表扫描", *s.CacheHitPct))
		case *s.CacheHitPct < inspCacheWarnPct:
			add("warning", "cache", name+"命中率偏低", "", fmt.Sprintf("%.2f%%", *s.CacheHitPct))
		}
	}

	// 复制
	for _, r := range s.Replicas {
		obj := r.Name
		switch {
		case !r.IORunning || !r.SQLRunning:
			detail := fmt.Sprintf("IO 线程 %s,SQL 线程 %s", runText(r.IORunning), runText(r.SQLRunning))
			if r.LastError != "" {
				detail += ";" + r.LastError
			}
			add("critical", "replication", "复制中断", obj, detail)
		case r.LagSec != nil && *r.LagSec >= inspLagCritSec:
			add("critical", "replication", "复制延迟严重", obj, "延迟 "+humanSec(*r.LagSec))
		case r.LagSec != nil && *r.LagSec >= inspLagWarnSec:
			add("warning", "replication", "复制有延迟", obj, "延迟 "+humanSec(*r.LagSec))
		}
	}

	// 事务号回卷(PG)
	if s.XIDAge != nil {
		switch {
		case *s.XIDAge >= inspXIDCrit:
			add("critical", "storage", "事务号年龄接近回卷", s.XIDAgeDB, fmt.Sprintf("age(datfrozenxid) = %d,尽快对该库做 VACUUM FREEZE", *s.XIDAge))
		case *s.XIDAge >= inspXIDWarn:
			add("warning", "storage", "事务号年龄偏高", s.XIDAgeDB, fmt.Sprintf("age(datfrozenxid) = %d,检查 autovacuum 是否跟得上", *s.XIDAge))
		}
	}

	// 死元组(PG)
	if len(s.DeadTuples) > 0 {
		var names []string
		for _, t := range s.DeadTuples {
			names = append(names, fmt.Sprintf("%s.%s(死元组 %d / 活 %d)", t.Schema, t.Name, t.FreeOrDead, t.Rows))
		}
		add("warning", "storage", "表膨胀:死元组比例高", s.DeadTuples[0].Schema+"."+s.DeadTuples[0].Name,
			strings.Join(names, ";")+"。检查长事务与 autovacuum 配置")
	}

	// 碎片(MySQL DATA_FREE)
	for _, t := range s.Tables {
		if s.Family == "mysql" && t.FreeOrDead >= inspFragMinBytes && t.FreeOrDead*10 >= t.Bytes*3 {
			add("info", "storage", "表空间碎片较多", t.Schema+"."+t.Name,
				fmt.Sprintf("可回收约 %s(表大小 %s),可在低峰期 OPTIMIZE TABLE", humanBytes(int(t.FreeOrDead)), humanBytes(int(t.Bytes))))
		}
	}

	// 引擎特有的健康结论(TiKV 节点状态、MemStore 水位 …):采集器按读到的事实给出,原样列入
	for _, h := range s.Health {
		add(h.Severity, h.Category, h.Title, h.Object, h.Detail)
	}

	// 无主键表
	if n := len(s.NoPKTables); n > 0 {
		more := ""
		if s.NoPKMore {
			more = " 等(超过 50 张)"
		}
		add("info", "schema", fmt.Sprintf("%d 张表没有主键%s", n, strings.TrimSpace(more)), s.NoPKTables[0],
			strings.Join(s.NoPKTables[:min(n, 10)], "、")+"。无主键的表复制慢、无法做在线变更")
	}

	// 未走索引的高频语句(MySQL 语句摘要)
	for _, q := range s.TopSQL {
		if q.NoIndexUse > 0 && q.Calls >= inspNoIndexMinCalls {
			add("info", "sql", "高频语句未使用索引", q.DB, fmt.Sprintf("执行 %d 次,其中 %d 次未用索引,平均 %.1f ms:%s",
				q.Calls, q.NoIndexUse, q.AvgMs, clipRunes(q.SQL, 200)))
		}
	}

	// 采集不全
	if len(s.Skipped) > 0 {
		var parts []string
		for _, k := range s.Skipped {
			parts = append(parts, k.Probe+":"+k.Error)
		}
		add("info", "collect", fmt.Sprintf("%d 项未采集(多为巡检账号权限不足)", len(s.Skipped)), "", strings.Join(parts, ";"))
	}
	return out
}

// inspectScore 按问题数打分:100 − 25×严重 − 8×警告 − 1×提示,不低于 0。
func inspectScore(fs []model.InspectionFinding) (score int, level string, crit, warn, info int) {
	for _, f := range fs {
		switch f.Severity {
		case "critical":
			crit++
		case "warning":
			warn++
		default:
			info++
		}
	}
	score = max(0, 100-25*crit-8*warn-info)
	switch {
	case crit > 0:
		level = model.InspectionCritical
	case warn > 0:
		level = model.InspectionWarning
	default:
		level = model.InspectionOK
	}
	return
}

// sessionExcerpt 列出前三个会话的语句(已抹字面量)。
func sessionExcerpt(ss []gateway.InspectSession) string {
	var parts []string
	for i, x := range ss {
		if i >= 3 {
			break
		}
		if q := strings.TrimSpace(x.SQL); q != "" {
			parts = append(parts, fmt.Sprintf("[%s · %s] %s", x.ID, humanSec(x.Seconds), clipRunes(q, 200)))
		}
	}
	return strings.Join(parts, ";")
}

func runText(ok bool) string {
	if ok {
		return "运行"
	}
	return "停止"
}

func humanSec(s int64) string {
	switch {
	case s >= 86400:
		return fmt.Sprintf("%d 天 %d 小时", s/86400, s%86400/3600)
	case s >= 3600:
		return fmt.Sprintf("%d 小时 %d 分", s/3600, s%3600/60)
	case s >= 60:
		return fmt.Sprintf("%d 分 %d 秒", s/60, s%60)
	}
	return fmt.Sprintf("%d 秒", s)
}
