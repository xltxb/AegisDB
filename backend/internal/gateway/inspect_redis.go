package gateway

// Redis 巡检采集器(#281 第四批)。只用 INFO、CLIENT LIST、SLOWLOG GET 这类只读命令;止血是 CLIENT KILL ID。
// 账号在 ACL 下需要 +info +client|list +slowlog|get(止血要 +client|kill)。
//
// Redis 没有锁,也没有事务意义上的"长事务",所以止血对象按"失控连接"定(KillScope = runaway):
// 阻塞在 BLPOP / XREAD 这类命令上很久的客户端,和输出缓冲区占了大块内存的客户端(慢消费者拖垮内存)。
// 复制连接(flags 含 S / M)是系统连接,不能作为止血对象。
//
// 语句统计取 SLOWLOG,只按命令名聚合 —— 慢日志的参数里就是键和值,一个字也不带出去。

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
)

// redisOmemWarn:客户端输出缓冲区超过这么大就算"慢消费者"
const redisOmemWarn = 32 << 20

func redisInspect(ctx context.Context, conn *model.Connection) (*InspectSnapshot, error) {
	r, err := redisRunnerFor(conn)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, inspectTotalTimeout)
	defer cancel()
	started := time.Now()
	s := newSnapshot(conn, started)
	s.KillScope = KillScopeRunaway
	c := r.client

	pctx, pcancel := context.WithTimeout(ctx, inspectProbeTimeout)
	raw, err := c.Info(pctx, "all").Result()
	pcancel()
	if err != nil {
		return nil, err // INFO 都读不到:没连上(或没权限,那就什么都做不了)
	}
	info := redisInfoMap(raw)
	s.Version = info["redis_version"]
	if v, ok := redisInt(info, "uptime_in_seconds"); ok {
		s.UptimeSec = &v
	}
	if v, ok := redisInt(info, "connected_clients"); ok {
		s.Connections = &v
	}
	if v, ok := redisInt(info, "maxclients"); ok && v > 0 {
		s.MaxConnections = &v
	}
	ro := info["role"] == "slave"
	s.ReadOnly = &ro
	hits, _ := redisInt(info, "keyspace_hits")
	misses, _ := redisInt(info, "keyspace_misses")
	if hits+misses >= 1000 {
		v := float64(hits) * 100 / float64(hits+misses)
		s.CacheHitPct = &v
	}
	redisHealth(s, info)
	redisReplicas(s, info)
	for k, v := range info {
		if strings.HasPrefix(k, "db") {
			if _, err := strconv.Atoi(k[2:]); err == nil {
				keys := redisField(v, "keys")
				n, _ := strconv.ParseInt(keys, 10, 64)
				s.Databases = append(s.Databases, InspectTable{Name: k, Rows: n})
			}
		}
	}
	sort.Slice(s.Databases, func(i, j int) bool { return s.Databases[i].Rows > s.Databases[j].Rows })

	pctx, pcancel = context.WithTimeout(ctx, inspectProbeTimeout)
	list, err := c.ClientList(pctx).Result()
	pcancel()
	if err != nil {
		s.Skipped = append(s.Skipped, InspectSkipped{Probe: "client_list", Error: clipText(err.Error(), 300)})
	} else {
		redisClients(s, list, int64(inspectSlowSec))
	}

	pctx, pcancel = context.WithTimeout(ctx, inspectProbeTimeout)
	logs, err := c.SlowLogGet(pctx, 128).Result()
	pcancel()
	if err != nil {
		s.Skipped = append(s.Skipped, InspectSkipped{Probe: "slowlog", Error: clipText(err.Error(), 300)})
	} else {
		agg := map[string]*InspectStmt{}
		for _, l := range logs {
			if len(l.Args) == 0 {
				continue
			}
			name := strings.ToUpper(l.Args[0])
			if len(l.Args) > 1 && (name == "CLIENT" || name == "CONFIG" || name == "OBJECT" || name == "MEMORY" || name == "XINFO") {
				name += " " + strings.ToUpper(l.Args[1]) // 子命令名不带数据
			}
			st := agg[name]
			if st == nil {
				st = &InspectStmt{SQL: name}
				agg[name] = st
			}
			st.Calls++
			st.TotalSec += l.Duration.Seconds()
		}
		for _, st := range agg {
			st.AvgMs = st.TotalSec * 1000 / float64(st.Calls)
			s.TopSQL = append(s.TopSQL, *st)
		}
		sort.Slice(s.TopSQL, func(i, j int) bool { return s.TopSQL[i].TotalSec > s.TopSQL[j].TotalSec })
		if len(s.TopSQL) > 10 {
			s.TopSQL = s.TopSQL[:10]
		}
	}
	s.TookMs = time.Since(started).Milliseconds()
	return s, nil
}

func redisInfoMap(raw string) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, ":"); ok {
			m[k] = v
		}
	}
	return m
}

func redisInt(m map[string]string, k string) (int64, bool) {
	v, ok := m[k]
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	return n, err == nil
}

// redisField 取 "keys=1,expires=0" 这种值里的一项。
func redisField(v, k string) string {
	for _, part := range strings.Split(v, ",") {
		if a, b, ok := strings.Cut(part, "="); ok && a == k {
			return b
		}
	}
	return ""
}

func redisHealth(s *InspectSnapshot, info map[string]string) {
	used, _ := redisInt(info, "used_memory")
	maxm, _ := redisInt(info, "maxmemory")
	if maxm > 0 {
		pct := float64(used) * 100 / float64(maxm)
		detail := fmt.Sprintf("已用 %s / 上限 %s(%.0f%%),淘汰策略 %s", obBytes(float64(used)), obBytes(float64(maxm)), pct, info["maxmemory_policy"])
		switch {
		case pct >= 90:
			mongoHealth(s, "critical", "cache", "内存接近 maxmemory", detail)
		case pct >= 80:
			mongoHealth(s, "warning", "cache", "内存使用率偏高", detail)
		}
	}
	if n, _ := redisInt(info, "evicted_keys"); n > 0 {
		mongoHealth(s, "warning", "cache", "发生过内存淘汰", fmt.Sprintf("启动以来淘汰了 %d 个键,确认业务能接受缓存丢失", n))
	}
	if n, _ := redisInt(info, "rejected_connections"); n > 0 {
		mongoHealth(s, "warning", "connections", "有连接因 maxclients 被拒", fmt.Sprintf("启动以来拒绝了 %d 个连接", n))
	}
	if f, err := strconv.ParseFloat(info["mem_fragmentation_ratio"], 64); err == nil && f >= 1.5 && used >= 100<<20 {
		mongoHealth(s, "warning", "storage", "内存碎片率偏高", fmt.Sprintf("mem_fragmentation_ratio = %.2f,可考虑 activedefrag", f))
	}
	if st := info["rdb_last_bgsave_status"]; st != "" && st != "ok" {
		mongoHealth(s, "critical", "storage", "最近一次 RDB 持久化失败", "rdb_last_bgsave_status = "+st)
	}
	if info["aof_enabled"] == "1" {
		if st := info["aof_last_write_status"]; st != "" && st != "ok" {
			mongoHealth(s, "critical", "storage", "AOF 写入失败", "aof_last_write_status = "+st)
		}
	}
}

// redisReplicas:本机是从库时记上游链路;是主库时记各从库(只记序号,不记地址)。
func redisReplicas(s *InspectSnapshot, info map[string]string) {
	if info["role"] == "slave" {
		up := info["master_link_status"] == "up"
		rep := InspectReplica{Name: "master link", Role: "replica", IORunning: up, SQLRunning: up}
		if v, ok := redisInt(info, "master_last_io_seconds_ago"); ok && v >= 0 {
			rep.LagSec = &v
		}
		if !up {
			rep.LastError = "master_link_status = " + info["master_link_status"]
		}
		s.Replicas = append(s.Replicas, rep)
		return
	}
	for i := 0; ; i++ {
		v, ok := info["slave"+strconv.Itoa(i)]
		if !ok {
			break
		}
		online := redisField(v, "state") == "online"
		rep := InspectReplica{Name: "replica " + strconv.Itoa(i), Role: "downstream", IORunning: online, SQLRunning: online}
		if lag, err := strconv.ParseInt(redisField(v, "lag"), 10, 64); err == nil {
			rep.LagSec = &lag
		}
		if !online {
			rep.LastError = "state = " + redisField(v, "state")
		}
		s.Replicas = append(s.Replicas, rep)
	}
}

// redisClient 是 CLIENT LIST 的一行。
type redisClient map[string]string

func parseRedisClients(list string) []redisClient {
	var out []redisClient
	for _, line := range strings.Split(list, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		c := redisClient{}
		for _, kv := range strings.Fields(line) {
			if k, v, ok := strings.Cut(kv, "="); ok {
				c[k] = v
			}
		}
		out = append(out, c)
	}
	return out
}

func (c redisClient) n(k string) int64 { v, _ := strconv.ParseInt(c[k], 10, 64); return v }

// system:复制连接(S 从库、M 主库)
func (c redisClient) system() bool { return strings.ContainsAny(c["flags"], "SM") }

// redisClients:阻塞很久的客户端、输出缓冲区占内存大的客户端是止血候选。
func redisClients(s *InspectSnapshot, list string, slow int64) {
	blocked := 0
	for _, c := range parseRedisClients(list) {
		if strings.HasPrefix(c["cmd"], "client|list") || c["cmd"] == "client" {
			continue // 自己
		}
		flags := c["flags"]
		isBlocked := strings.Contains(flags, "b")
		if isBlocked {
			blocked++
		}
		omem := c.n("omem")
		hog := omem >= redisOmemWarn
		if hog {
			mongoHealth(s, "warning", "connections", "客户端输出缓冲区占用大", fmt.Sprintf("客户端 %s 的输出缓冲区 %s(命令 %s),慢消费者会拖高内存",
				c["id"], obBytes(float64(omem)), c["cmd"]))
		}
		longBlocked := isBlocked && c.n("idle") >= slow
		if !hog && !longBlocked {
			continue
		}
		state := "blocked " + c["cmd"]
		if hog {
			state = "output buffer " + obBytes(float64(omem))
		}
		s.Sessions = append(s.Sessions, InspectSession{Kind: "query", ID: c["id"], DB: "db" + c["db"], State: state, Seconds: c.n("idle"), SQL: strings.ToUpper(c["cmd"])})
		if len(s.LockNodes) < inspectLockNodeMax {
			s.LockNodes = append(s.LockNodes, redisNode(c, state))
		}
	}
	if blocked > 0 {
		v := int64(blocked)
		s.ActiveSessions = &v // Redis 没有"活动会话",这里记阻塞中的客户端数,页面上一样读
	}
}

func redisNode(c redisClient, state string) InspectLockNode {
	return InspectLockNode{ID: c["id"], User: c["user"], Client: clientHost(c["addr"]), DB: "db" + c["db"], State: state,
		TrxSec: c.n("age"), QuerySec: c.n("idle"), SQL: strings.ToUpper(c["cmd"]), System: c.system()}
}

// redisSessionPrint:这个客户端此刻还在不在。TrxSec 取连接年龄(age):同一个连接两次读到的"建连时刻"一致,
// id 被复用(重连)就对不上。
func redisSessionPrint(ctx context.Context, conn *model.Connection, id string) (*SessionPrint, error) {
	r, err := redisRunnerFor(conn)
	if err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	list, err := r.client.Do(cctx, "CLIENT", "LIST", "ID", id).Text()
	if err != nil {
		return nil, err
	}
	p := &SessionPrint{TakenAt: time.Now(), Runaway: true}
	cs := parseRedisClients(list)
	if len(cs) == 0 || cs[0]["id"] != id {
		return p, nil
	}
	n := redisNode(cs[0], cs[0]["cmd"])
	p.Exists, p.User, p.Client, p.DB, p.State, p.TrxSec, p.System = true, n.User, n.Client, n.DB, n.State, n.TrxSec, n.System
	return p, nil
}

func redisKill(ctx context.Context, conn *model.Connection, id string) error {
	if _, err := sessionID(id); err != nil {
		return err
	}
	r, err := redisRunnerFor(conn)
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	n, err := r.client.Do(cctx, "CLIENT", "KILL", "ID", id).Int64()
	if err != nil {
		return err
	}
	if n == 0 {
		return apimsg.Errorf("会话 %s 已不存在或无权终止", id)
	}
	return nil
}
