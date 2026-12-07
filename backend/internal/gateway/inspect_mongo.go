package gateway

// MongoDB 巡检采集器(#281 第四批)。巡检账号需要 clusterMonitor 角色(serverStatus、replSetGetStatus、$currentOp 看所有用户);
// 止血(killOp)需要 killop 权限(clusterManager / hostManager 含)。
//
//	运行状态  serverStatus:运行时长、连接(current / available)、WiredTiger 缓存命中与脏页比例
//	复制      replSetGetStatus:各成员状态与相对主节点的延迟(只记成员角色与序号,不记主机名)
//	操作      $currentOp(allUsers、含空闲会话):长时间运行的操作、长事务、等锁的操作
//	语句统计  连接库的 system.profile(打开了 profiler 才有),按命名空间 + 操作聚合
//
// MongoDB 不给出"谁挡着谁"的锁图,所以止血的对象不是根阻塞源,而是"失控操作":运行最久的那个业务操作
// (KillScope = runaway),止血是 killOp。会话号是 opid(分片集群上形如 "shard:123",不支持止血)。

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
)

// KillScope:止血对象怎么确定。lock-root(默认)= 锁图上的根阻塞源;runaway = 运行最久的失控操作(没有锁图的引擎)。
const (
	KillScopeLockRoot = ""
	KillScopeRunaway  = "runaway"
)

func mongoInspect(ctx context.Context, conn *model.Connection) (*InspectSnapshot, error) {
	r, err := mongoRunnerFor(conn)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, inspectTotalTimeout)
	defer cancel()
	started := time.Now()
	s := newSnapshot(conn, started)
	s.KillScope = KillScopeRunaway
	admin := r.client.Database("admin")
	run := func(name string, cmd bson.D, use func(bson.M)) {
		pctx, pcancel := context.WithTimeout(ctx, inspectProbeTimeout)
		defer pcancel()
		var m bson.M
		if err := admin.RunCommand(pctx, cmd).Decode(&m); err != nil {
			s.Skipped = append(s.Skipped, InspectSkipped{Probe: name, Error: clipText(err.Error(), 300)})
			return
		}
		use(m)
	}

	var info bson.M
	if err := admin.RunCommand(ctx, bson.D{{Key: "buildInfo", Value: 1}}).Decode(&info); err != nil {
		return nil, err // 连 buildInfo 都不行:没连上
	}
	s.Version, _ = info["version"].(string)

	run("hello", bson.D{{Key: "hello", Value: 1}}, func(m bson.M) {
		ro := m["isWritablePrimary"] != true
		s.ReadOnly = &ro
	})

	run("serverStatus", bson.D{{Key: "serverStatus", Value: 1}}, func(m bson.M) {
		if v, ok := bnum(m["uptime"]); ok {
			up := int64(v)
			s.UptimeSec = &up
		}
		if c, ok := bmOK(m["connections"]); ok {
			cur, _ := bnum(c["current"])
			avail, _ := bnum(c["available"])
			act, _ := bnum(c["active"])
			n, a, mx := int64(cur), int64(act), int64(cur+avail)
			s.Connections, s.ActiveSessions, s.MaxConnections = &n, &a, &mx
		}
		wt, _ := bmOK(m["wiredTiger"])
		cache, _ := bmOK(wt["cache"])
		req, _ := bnum(cache["pages requested from the cache"])
		read, _ := bnum(cache["pages read into cache"])
		if req > 0 {
			hit := (1 - read/req) * 100
			s.CacheHitPct = &hit
		}
		maxB, _ := bnum(cache["maximum bytes configured"])
		dirty, _ := bnum(cache["tracked dirty bytes in the cache"])
		if maxB > 0 {
			pct := dirty * 100 / maxB
			detail := fmt.Sprintf("WiredTiger 缓存脏页占 %.0f%%(缓存 %s),写入会被迫等待刷盘", pct, obBytes(maxB))
			switch {
			case pct >= 20:
				mongoHealth(s, "critical", "cache", "缓存脏页比例过高", detail)
			case pct >= 10:
				mongoHealth(s, "warning", "cache", "缓存脏页比例偏高", detail)
			}
		}
	})

	run("replSetGetStatus", bson.D{{Key: "replSetGetStatus", Value: 1}}, func(m bson.M) {
		members, _ := m["members"].(bson.A)
		var primary time.Time
		for _, x := range members {
			if mm, ok := bmOK(x); ok && mm["stateStr"] == "PRIMARY" {
				primary = bdate(mm["optimeDate"])
			}
		}
		for _, x := range members {
			mm, ok := bmOK(x)
			if !ok || mm["stateStr"] == "PRIMARY" || mm["stateStr"] == "ARBITER" {
				continue
			}
			id, _ := bnum(mm["_id"])
			st, _ := mm["stateStr"].(string)
			okState := st == "SECONDARY"
			rep := InspectReplica{Name: fmt.Sprintf("成员 %d", int(id)), Role: "downstream", IORunning: okState, SQLRunning: okState}
			if mm["self"] == true {
				rep.Role = "replica"
			}
			if t := bdate(mm["optimeDate"]); !primary.IsZero() && !t.IsZero() {
				lag := int64(max(primary.Sub(t).Seconds(), 0))
				rep.LagSec = &lag
			}
			if !okState {
				rep.LastError = "状态 " + st
			}
			s.Replicas = append(s.Replicas, rep)
		}
	})

	// 操作:$currentOp 看所有用户的,含事务中空闲的会话
	func() {
		pctx, pcancel := context.WithTimeout(ctx, inspectProbeTimeout)
		defer pcancel()
		cur, err := admin.Aggregate(pctx, bson.A{
			bson.D{{Key: "$currentOp", Value: bson.D{{Key: "allUsers", Value: true}, {Key: "idleSessions", Value: true}, {Key: "idleConnections", Value: false}}}},
		})
		if err != nil {
			s.Skipped = append(s.Skipped, InspectSkipped{Probe: "currentOp", Error: clipText(err.Error(), 300)})
			return
		}
		var ops []bson.M
		if err := cur.All(pctx, &ops); err != nil {
			s.Skipped = append(s.Skipped, InspectSkipped{Probe: "currentOp", Error: clipText(err.Error(), 300)})
			return
		}
		mongoOps(s, ops, float64(inspectSlowSec))
	}()

	mongoProfile(ctx, r, s)
	s.TookMs = time.Since(started).Milliseconds()
	return s, nil
}

func mongoHealth(s *InspectSnapshot, sev, cat, title, detail string) {
	s.Health = append(s.Health, InspectHealth{Severity: sev, Category: cat, Title: title, Detail: detail})
}

// mongoOps:长时间运行的业务操作进 Sessions 与(作为止血候选)LockNodes;事务开得久的进长事务;等锁的进 Blocked。
func mongoOps(s *InspectSnapshot, ops []bson.M, slow float64) {
	for _, op := range ops {
		id := mongoOpID(op["opid"])
		ns, _ := op["ns"].(string)
		db, _, _ := strings.Cut(ns, ".")
		secs, _ := bnum(op["secs_running"])
		desc, _ := op["desc"].(string)
		client, _ := op["client"].(string)
		system := client == "" || strings.HasPrefix(desc, "repl") || strings.HasPrefix(desc, "TTLMonitor") || strings.HasPrefix(desc, "Checkpointer") ||
			strings.HasPrefix(desc, "WT") || db == "local" || db == "config" || op["active"] == false && id == ""
		cmd := mongoOpText(op)
		system = system || mongoInternalCmds[mongoCmdName(op)]
		if strings.Contains(cmd, "$currentOp") {
			continue // 自己
		}
		if txn, ok := bmOK(op["transaction"]); ok {
			if us, ok := bnum(txn["timeOpenMicros"]); ok && us/1e6 >= slow {
				kind := "trx"
				if op["active"] == false {
					kind = "idle-trx"
				}
				s.Sessions = append(s.Sessions, InspectSession{Kind: kind, ID: id, DB: db, State: mongoOpState(op), Seconds: int64(us / 1e6), SQL: cmd})
			}
		}
		if op["active"] != true {
			continue
		}
		if op["waitingForLock"] == true {
			s.Blocked = append(s.Blocked, InspectSession{Kind: "lock-wait", ID: id, DB: db, State: mongoOpState(op), Seconds: int64(secs), SQL: cmd})
		}
		if secs < slow || system {
			continue
		}
		s.Sessions = append(s.Sessions, InspectSession{Kind: "query", ID: id, DB: db, State: mongoOpState(op), Seconds: int64(secs), SQL: cmd})
		user := ""
		if us, ok := op["effectiveUsers"].(bson.A); ok && len(us) > 0 {
			if u, ok := bmOK(us[0]); ok {
				user, _ = u["user"].(string)
			}
		}
		if len(s.LockNodes) < inspectLockNodeMax && id != "" {
			s.LockNodes = append(s.LockNodes, InspectLockNode{ID: id, User: user, Client: clientHost(client), DB: db,
				State: mongoOpState(op), TrxSec: int64(secs), QuerySec: int64(secs), SQL: cmd})
		}
	}
}

func mongoOpID(v any) string {
	switch x := v.(type) {
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatInt(int64(x), 10)
	case string:
		return x // 分片集群:"shard:123",不是整数,止血不认
	}
	return ""
}

func mongoOpState(op bson.M) string {
	o, _ := op["op"].(string)
	if op["waitingForLock"] == true {
		return o + " waitingForLock"
	}
	return o
}

// mongoOpText:操作的命令,压成一行 JSON。值由 service 层统一抹掉(ai.Sanitize)。
func mongoOpText(op bson.M) string {
	c, ok := bmOK(op["command"])
	if !ok {
		return ""
	}
	delete(c, "lsid")
	delete(c, "$clusterTime")
	delete(c, "$db")
	b, err := bson.MarshalExtJSON(c, false, false)
	if err != nil {
		return ""
	}
	return clipText(string(b), inspectSQLMax)
}

// mongoProfile:连接库打开了 profiler(system.profile)时,按"命名空间 + 操作"聚合出累计耗时最多的。
func mongoProfile(ctx context.Context, r *mongoRunner, s *InspectSnapshot) {
	if r.db == "" {
		s.Skipped = append(s.Skipped, InspectSkipped{Probe: "profile", Error: "连接没有指定库,读不到 system.profile"})
		return
	}
	pctx, cancel := context.WithTimeout(ctx, inspectProbeTimeout)
	defer cancel()
	cur, err := r.client.Database(r.db).Collection("system.profile").Aggregate(pctx, bson.A{
		bson.D{{Key: "$match", Value: bson.D{{Key: "ns", Value: bson.D{{Key: "$not", Value: bson.D{{Key: "$regex", Value: `\.system\.`}}}}}}}},
		bson.D{{Key: "$group", Value: bson.D{{Key: "_id", Value: bson.D{{Key: "ns", Value: "$ns"}, {Key: "op", Value: "$op"}}},
			{Key: "calls", Value: bson.D{{Key: "$sum", Value: 1}}}, {Key: "ms", Value: bson.D{{Key: "$sum", Value: "$millis"}}},
			{Key: "docs", Value: bson.D{{Key: "$sum", Value: "$docsExamined"}}}}}},
		bson.D{{Key: "$sort", Value: bson.D{{Key: "ms", Value: -1}}}},
		bson.D{{Key: "$limit", Value: 10}},
	})
	if err != nil {
		s.Skipped = append(s.Skipped, InspectSkipped{Probe: "profile", Error: clipText(err.Error(), 300)})
		return
	}
	var rows []bson.M
	if err := cur.All(pctx, &rows); err != nil {
		return
	}
	if len(rows) == 0 {
		s.Skipped = append(s.Skipped, InspectSkipped{Probe: "profile", Error: "连接库没有打开 profiler(db.setProfilingLevel),没有语句统计"})
	}
	for _, x := range rows {
		key, _ := bmOK(x["_id"])
		ns, _ := key["ns"].(string)
		op, _ := key["op"].(string)
		calls, _ := bnum(x["calls"])
		ms, _ := bnum(x["ms"])
		docs, _ := bnum(x["docs"])
		db, coll, _ := strings.Cut(ns, ".")
		s.TopSQL = append(s.TopSQL, InspectStmt{DB: db, SQL: op + " " + coll, Calls: int64(calls), TotalSec: ms / 1000,
			AvgMs: ms / max(calls, 1), Rows: int64(docs)})
	}
}

// bmOK:v2 驱动把嵌套文档解成 bson.D,顶层才是 bson.M;两种都认,统一成 bson.M(浅拷贝)。
func bmOK(v any) (bson.M, bool) {
	switch x := v.(type) {
	case bson.M:
		return x, true
	case bson.D:
		m := make(bson.M, len(x))
		for _, e := range x {
			m[e.Key] = e.Value
		}
		return m, true
	}
	return nil, false
}

// mongoCmdName:操作命令的名字(第一个键)。
func mongoCmdName(op bson.M) string {
	if d, ok := op["command"].(bson.D); ok && len(d) > 0 {
		return d[0].Key
	}
	if m, ok := bmOK(op["command"]); ok {
		for k := range m {
			if !strings.HasPrefix(k, "$") && k != "lsid" && k != "comment" {
				return k
			}
		}
	}
	return ""
}

// mongoInternalCmds:驱动 / 复制的长轮询,不是业务操作
var mongoInternalCmds = map[string]bool{"hello": true, "isMaster": true, "ismaster": true, "replSetHeartbeat": true,
	"waitForFailPoint": true, "getMore": false}

func bnum(v any) (float64, bool) {
	switch x := v.(type) {
	case int32:
		return float64(x), true
	case int64:
		return float64(x), true
	case float64:
		return x, true
	}
	return 0, false
}

func bdate(v any) time.Time {
	switch x := v.(type) {
	case bson.DateTime:
		return x.Time()
	case time.Time:
		return x
	}
	return time.Time{}
}

// mongoSessionPrint:这个操作此刻还在不在跑。Blocked 恒为 0(没有锁图),Runaway 标明按"失控操作"核对。
func mongoSessionPrint(ctx context.Context, conn *model.Connection, id string) (*SessionPrint, error) {
	r, err := mongoRunnerFor(conn)
	if err != nil {
		return nil, err
	}
	n, _ := strconv.ParseInt(id, 10, 64)
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cur, err := r.client.Database("admin").Aggregate(cctx, bson.A{
		bson.D{{Key: "$currentOp", Value: bson.D{{Key: "allUsers", Value: true}, {Key: "idleSessions", Value: true}}}},
		bson.D{{Key: "$match", Value: bson.D{{Key: "opid", Value: n}}}},
	})
	if err != nil {
		return nil, err
	}
	var ops []bson.M
	if err := cur.All(cctx, &ops); err != nil {
		return nil, err
	}
	p := &SessionPrint{TakenAt: time.Now(), Runaway: true}
	if len(ops) == 0 {
		return p, nil
	}
	snap := &InspectSnapshot{}
	mongoOps(snap, ops, 0) // 指纹要的是"它还在不在",不按运行时长门槛筛
	if len(snap.LockNodes) == 0 {
		// 还在,但已经不是业务操作 / 不在跑了
		p.Exists = true
		p.System = true
		return p, nil
	}
	nd := snap.LockNodes[0]
	p.Exists, p.User, p.Client, p.DB, p.State, p.TrxSec = true, nd.User, nd.Client, nd.DB, nd.State, nd.TrxSec
	return p, nil
}

func mongoKill(ctx context.Context, conn *model.Connection, id string) error {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 {
		return ErrBadSessionID
	}
	r, err := mongoRunnerFor(conn)
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var res bson.M
	if err := r.client.Database("admin").RunCommand(cctx, bson.D{{Key: "killOp", Value: 1}, {Key: "op", Value: n}}).Decode(&res); err != nil {
		var ce interface{ HasErrorCode(int) bool }
		if errors.As(err, &ce) && ce.HasErrorCode(13) {
			return apimsg.Errorf("巡检账号没有 killop 权限")
		}
		return err
	}
	return nil
}
