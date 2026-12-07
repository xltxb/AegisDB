package gateway

// 锁等待图(.scratch/ai-incident 一期):谁在等谁、等的是什么锁、各会话是谁。诊断详情页据此画锁阻塞树。
//
// 只读,与巡检的其余探查一样单项失败只记"未采集"。图有上限(边 500、节点 300):锁风暴时
// 页面按根阻塞源分组折叠,用不着把几千条边全搬回来。

import (
	"net"
	"sort"
	"strconv"
	"strings"
)

const (
	inspectLockEdgeMax = 500
	inspectLockNodeMax = 300
)

// addEdge 去重后加一条边。
func (in *inspector) addEdge(e InspectLockEdge) {
	if e.Waiter == "" || e.Blocker == "" || e.Waiter == e.Blocker || len(in.snap.LockEdges) >= inspectLockEdgeMax {
		return
	}
	for _, x := range in.snap.LockEdges {
		if x.Waiter == e.Waiter && x.Blocker == e.Blocker && x.Kind == e.Kind {
			return
		}
	}
	in.snap.LockEdges = append(in.snap.LockEdges, e)
}

// lockPIDs:图上出现的全部会话号(只取数字,拼进 IN 列表是安全的),最多 inspectLockNodeMax 个。
// Oracle 的会话号是 "sid,serial#",这里取 sid 部分。
func (in *inspector) lockPIDs() []string {
	seen := map[string]bool{}
	var out []string
	for _, e := range in.snap.LockEdges {
		for _, id := range []string{e.Waiter, e.Blocker} {
			id, _, _ = strings.Cut(id, ",")
			if _, err := strconv.ParseUint(id, 10, 64); err != nil || seen[id] || len(out) >= inspectLockNodeMax {
				continue
			}
			seen[id] = true
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// clientHost 去掉端口:同一台机器的多条连接端口各不相同,对排查没有意义。
func clientHost(h string) string {
	if host, _, err := net.SplitHostPort(h); err == nil {
		return host
	}
	return h
}

// lockGraph 按方言采锁等待图(会话指纹与止血前的现场核对也用它)。
func (in *inspector) lockGraph() {
	switch in.snap.Dialect {
	case dialectMySQL:
		in.mysqlLockGraph()
	case dialectPostgres:
		in.pgLockGraph()
	case dialectTiDB:
		in.tidbLockGraph()
	case dialectOceanBase:
		in.obLockGraph()
	case dialectMSSQL:
		in.mssqlLockGraph()
	case dialectOracle:
		in.oracleLockGraph()
	}
}

// ---- MySQL 系 ----

func (in *inspector) mysqlLockGraph() {
	// 行锁:sys.innodb_lock_waits(5.7 / 8.0 都有);没有 sys 库或没权限时,8.0 直接读
	// performance_schema.data_lock_waits,5.7 读 information_schema.INNODB_LOCK_WAITS。
	queries := []string{
		`SELECT waiting_pid AS w, blocking_pid AS b, IFNULL(wait_age_secs,0) AS s,
			IFNULL(waiting_lock_mode,'') AS mode, IFNULL(locked_table,'') AS obj
		 FROM sys.innodb_lock_waits LIMIT 500`,
		`SELECT r.trx_mysql_thread_id AS w, b.trx_mysql_thread_id AS b,
			IFNULL(TIMESTAMPDIFF(SECOND, r.trx_wait_started, NOW()),0) AS s,
			IFNULL(rl.LOCK_MODE,'') AS mode, CONCAT(IFNULL(rl.OBJECT_SCHEMA,''),'.',IFNULL(rl.OBJECT_NAME,'')) AS obj
		 FROM performance_schema.data_lock_waits w
		 JOIN information_schema.INNODB_TRX b ON b.trx_id = w.BLOCKING_ENGINE_TRANSACTION_ID
		 JOIN information_schema.INNODB_TRX r ON r.trx_id = w.REQUESTING_ENGINE_TRANSACTION_ID
		 LEFT JOIN performance_schema.data_locks rl ON rl.ENGINE_LOCK_ID = w.REQUESTING_ENGINE_LOCK_ID
		 LIMIT 500`,
		`SELECT r.trx_mysql_thread_id AS w, b.trx_mysql_thread_id AS b,
			IFNULL(TIMESTAMPDIFF(SECOND, r.trx_wait_started, NOW()),0) AS s,
			IFNULL(l.lock_mode,'') AS mode, IFNULL(l.lock_table,'') AS obj
		 FROM information_schema.INNODB_LOCK_WAITS w
		 JOIN information_schema.INNODB_TRX b ON b.trx_id = w.blocking_trx_id
		 JOIN information_schema.INNODB_TRX r ON r.trx_id = w.requesting_trx_id
		 LEFT JOIN information_schema.INNODB_LOCKS l ON l.lock_id = w.requested_lock_id
		 LIMIT 500`,
	}
	var lastErr error
	ok := false
	for _, q := range queries {
		rows, err := in.query(q)
		if err != nil {
			lastErr = err
			continue
		}
		ok = true
		for _, r := range rows {
			in.addEdge(InspectLockEdge{Waiter: r.s("w"), Blocker: r.s("b"), WaitSec: r.i("s"),
				LockMode: r.s("mode"), Object: strings.ReplaceAll(r.s("obj"), "`", ""), Kind: "row"})
		}
		break
	}
	if !ok && lastErr != nil {
		in.snap.Skipped = append(in.snap.Skipped, InspectSkipped{Probe: "lock_waits", Error: clipText(lastErr.Error(), 300)})
	}
	// 元数据锁(ALTER 卡住、后面排起长队的经典场景)。sys.schema_table_lock_waits 依赖
	// performance_schema 的 MDL 观测(8.0 默认开);读不到不算失败,只是少一类边。
	if rows, err := in.query(`SELECT waiting_pid AS w, blocking_pid AS b, IFNULL(waiting_query_secs,0) AS s,
			IFNULL(waiting_lock_type,'') AS mode, CONCAT(IFNULL(object_schema,''),'.',IFNULL(object_name,'')) AS obj
		FROM sys.schema_table_lock_waits LIMIT 500`); err == nil {
		for _, r := range rows {
			in.addEdge(InspectLockEdge{Waiter: r.s("w"), Blocker: r.s("b"), WaitSec: r.i("s"),
				LockMode: "MDL " + r.s("mode"), Object: r.s("obj"), Kind: "mdl"})
		}
	}

	ids := in.lockPIDs()
	if len(ids) == 0 {
		return
	}
	in.probe("lock_sessions", `SELECT p.ID AS id, IFNULL(p.USER,'') AS u, IFNULL(p.HOST,'') AS h, IFNULL(p.DB,'') AS db,
			IFNULL(p.COMMAND,'') AS cmd, IFNULL(p.STATE,'') AS st, IFNULL(p.TIME,0) AS qs,
			IFNULL(TIMESTAMPDIFF(SECOND, t.trx_started, NOW()),0) AS ts,
			LEFT(IFNULL(p.INFO, IFNULL(t.trx_query,'')), `+strconv.Itoa(inspectSQLMax)+`) AS q
		FROM information_schema.PROCESSLIST p
		LEFT JOIN information_schema.INNODB_TRX t ON t.trx_mysql_thread_id = p.ID
		WHERE p.ID IN (`+strings.Join(ids, ",")+`)`, func(rows []row) {
		for _, r := range rows {
			u, cmd := r.s("u"), r.s("cmd")
			in.snap.LockNodes = append(in.snap.LockNodes, InspectLockNode{
				ID: r.s("id"), User: u, Client: clientHost(r.s("h")), DB: r.s("db"),
				State: strings.TrimSpace(cmd + " " + r.s("st")), TrxSec: r.i("ts"), QuerySec: r.i("qs"), SQL: r.s("q"),
				System: u == "system user" || u == "event_scheduler" || strings.HasPrefix(cmd, "Binlog Dump") || cmd == "Daemon",
			})
		}
	})
}

// ---- PostgreSQL 系 ----

func (in *inspector) pgLockGraph() {
	in.probe("lock_waits", `SELECT a.pid::text AS w, b.blocker::text AS b,
			COALESCE(EXTRACT(EPOCH FROM now() - a.state_change)::bigint, 0) AS s,
			COALESCE(l.mode, '') AS mode,
			COALESCE(CASE WHEN l.relation IS NOT NULL THEN l.relation::regclass::text END,
				CASE WHEN h.relation IS NOT NULL THEN h.relation::regclass::text END, l.locktype, '') AS obj
		FROM pg_stat_activity a
		CROSS JOIN LATERAL unnest(pg_blocking_pids(a.pid)) AS b(blocker)
		LEFT JOIN LATERAL (SELECT mode, relation, locktype FROM pg_locks WHERE pid = a.pid AND NOT granted LIMIT 1) l ON true
		-- 行锁冲突在 PG 里表现为等对方的事务号(locktype = transactionid),看不出是哪张表;
		-- 等待者手里那把元组锁 / 行排他表锁说的才是它要改哪张表。
		LEFT JOIN LATERAL (SELECT relation FROM pg_locks WHERE pid = a.pid AND granted AND relation IS NOT NULL
			AND (locktype = 'tuple' OR mode = 'RowExclusiveLock') ORDER BY (locktype = 'tuple') DESC LIMIT 1) h ON true
		WHERE cardinality(pg_blocking_pids(a.pid)) > 0
		LIMIT 500`, func(rows []row) {
		for _, r := range rows {
			in.addEdge(InspectLockEdge{Waiter: r.s("w"), Blocker: r.s("b"), WaitSec: r.i("s"), LockMode: r.s("mode"), Object: r.s("obj")})
		}
	})
	ids := in.lockPIDs()
	if len(ids) == 0 {
		return
	}
	in.probe("lock_sessions", `SELECT pid::text AS id, COALESCE(usename,'') AS u, COALESCE(host(client_addr),'') AS h,
			COALESCE(datname,'') AS db, COALESCE(state,'') AS st, COALESCE(backend_type,'') AS bt,
			COALESCE(EXTRACT(EPOCH FROM now() - xact_start)::bigint, 0) AS ts,
			COALESCE(EXTRACT(EPOCH FROM now() - COALESCE(query_start, backend_start))::bigint, 0) AS qs,
			COALESCE(wait_event_type || ':' || wait_event, '') AS we,
			LEFT(COALESCE(query,''), `+strconv.Itoa(inspectSQLMax)+`) AS q
		FROM pg_stat_activity WHERE pid IN (`+strings.Join(ids, ",")+`)`, func(rows []row) {
		for _, r := range rows {
			in.snap.LockNodes = append(in.snap.LockNodes, InspectLockNode{
				ID: r.s("id"), User: r.s("u"), Client: r.s("h"), DB: r.s("db"), State: r.s("st"),
				TrxSec: r.i("ts"), QuerySec: r.i("qs"), WaitEvent: r.s("we"), SQL: r.s("q"),
				System: r.s("bt") != "" && r.s("bt") != "client backend",
			})
		}
	})
}

// blockedFromGraph:锁图上在等锁、但没被"等锁会话"探查列出来的会话补进 Blocked(TiDB 自动提交的语句走乐观提交,
// 在 prewrite 阶段等锁,事务状态是 Committing 而不是 LockWaiting)。顺手填上阻塞者。
func (in *inspector) blockedFromGraph() {
	s := in.snap
	have := map[string]int{}
	for i, b := range s.Blocked {
		have[b.ID] = i
	}
	nodes := map[string]InspectLockNode{}
	for _, n := range s.LockNodes {
		nodes[n.ID] = n
	}
	for _, e := range s.LockEdges {
		if i, ok := have[e.Waiter]; ok {
			if s.Blocked[i].Blockers == "" {
				s.Blocked[i].Blockers = e.Blocker
			}
			continue
		}
		n := nodes[e.Waiter]
		secs := e.WaitSec
		if secs == 0 {
			secs = n.QuerySec
		}
		have[e.Waiter] = len(s.Blocked)
		s.Blocked = append(s.Blocked, InspectSession{Kind: "lock-wait", ID: e.Waiter, DB: n.DB, State: n.State,
			Seconds: secs, SQL: n.SQL, Blockers: e.Blocker})
	}
}
