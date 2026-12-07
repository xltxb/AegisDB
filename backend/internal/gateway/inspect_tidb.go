package gateway

// TiDB 巡检采集器(#281)。TiDB 说 MySQL 协议,但运行状态都在自己的视图里:
//
//	会话      information_schema.CLUSTER_PROCESSLIST(全部 TiDB 节点)
//	事务      information_schema.CLUSTER_TIDB_TRX(5.4+;STATE = Idle / Running / LockWaiting …)
//	行锁等待  information_schema.DATA_LOCK_WAITS(5.1+;TRX_ID 等 CURRENT_HOLDING_TRX_ID)
//	语句统计  information_schema.CLUSTER_STATEMENTS_SUMMARY(当前时间窗,按摘要聚合各节点)
//	存储节点  information_schema.TIKV_STORE_STATUS(要连得上 PD)
//
// 没有复制线程、缓冲池命中率这些概念;TiKV 节点状态记成健康结论。

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"aegisdb/internal/apimsg"
)

const tidbSysSchemas = `('mysql','information_schema','performance_schema','sys','metrics_schema')`

func (in *inspector) tidb() error {
	s := in.snap
	rows, err := in.query(`SELECT VERSION() AS v`)
	if err != nil {
		return err
	}
	if len(rows) > 0 {
		s.Version = rows[0].s("v")
	}

	// 运行时长:最近重启过的那个 TiDB 节点(UPTIME 是 Go 的时长写法,如 "26h3m4.5s")
	in.probe("cluster_info", `SELECT UPTIME AS up FROM information_schema.CLUSTER_INFO WHERE TYPE = 'tidb'`, func(rows []row) {
		var least *int64
		for _, r := range rows {
			if d, err := time.ParseDuration(r.s("up")); err == nil {
				v := int64(d.Seconds())
				if least == nil || v < *least {
					least = &v
				}
			}
		}
		s.UptimeSec = least
	})

	in.probe("connections", `SELECT COUNT(*) AS n, IFNULL(SUM(COMMAND <> 'Sleep'), 0) AS active FROM information_schema.CLUSTER_PROCESSLIST`,
		func(rows []row) {
			if len(rows) > 0 {
				s.Connections, s.ActiveSessions = rows[0].ip("n"), rows[0].ip("active")
			}
		})

	in.probe("variables", `SHOW GLOBAL VARIABLES WHERE Variable_name IN ('max_connections','tidb_super_read_only','tidb_restricted_read_only')`,
		func(rows []row) {
			ro := false
			for _, r := range rows {
				switch strings.ToLower(r.s("variable_name")) {
				case "max_connections":
					if r.i("value") > 0 { // 0 = 不限
						s.MaxConnections = r.ip("value")
					}
				default:
					ro = ro || strings.EqualFold(r.s("value"), "ON") || r.s("value") == "1"
				}
			}
			s.ReadOnly = &ro
		})

	slow := strconv.Itoa(inspectSlowSec)
	in.probe("processlist", `SELECT ID AS id, IFNULL(DB,'') AS db, COMMAND AS command, TIME AS secs, IFNULL(STATE,'') AS state,
		LEFT(IFNULL(INFO,''), `+strconv.Itoa(inspectSQLMax)+`) AS info
		FROM information_schema.CLUSTER_PROCESSLIST
		WHERE COMMAND <> 'Sleep' AND TIME >= `+slow+` AND ID <> CONNECTION_ID()
		ORDER BY TIME DESC LIMIT 20`, func(rows []row) {
		for _, r := range rows {
			s.Sessions = append(s.Sessions, InspectSession{Kind: "query", ID: r.s("id"), DB: r.s("db"),
				State: strings.TrimSpace(r.s("command") + " " + r.s("state")), Seconds: r.i("secs"), SQL: r.s("info")})
		}
	})

	in.probe("tidb_trx", `SELECT SESSION_ID AS id, IFNULL(DB,'') AS db, STATE AS state, TIMESTAMPDIFF(SECOND, START_TIME, NOW()) AS secs,
		IFNULL(TIMESTAMPDIFF(SECOND, WAITING_START_TIME, NOW()), 0) AS waits, IFNULL(MEM_BUFFER_KEYS, 0) AS n,
		LEFT(IFNULL(CURRENT_SQL_DIGEST_TEXT,''), `+strconv.Itoa(inspectSQLMax)+`) AS info
		FROM information_schema.CLUSTER_TIDB_TRX
		WHERE START_TIME < NOW() - INTERVAL `+slow+` SECOND OR STATE = 'LockWaiting'
		ORDER BY START_TIME LIMIT 40`, func(rows []row) {
		for _, r := range rows {
			if r.s("state") == "LockWaiting" {
				s.Blocked = append(s.Blocked, InspectSession{Kind: "lock-wait", ID: r.s("id"), DB: r.s("db"), State: r.s("state"),
					Seconds: r.i("waits"), SQL: r.s("info")})
			}
			if r.i("secs") >= int64(inspectSlowSec) {
				kind := "trx"
				if r.s("state") == "Idle" {
					kind = "idle-trx"
				}
				s.Sessions = append(s.Sessions, InspectSession{Kind: kind, ID: r.s("id"), DB: r.s("db"), State: r.s("state"),
					Seconds: r.i("secs"), SQL: r.s("info"), Rows: r.i("n")})
			}
		}
	})

	in.tidbLockGraph()
	in.blockedFromGraph()

	in.probe("tikv_store_status", `SELECT STORE_ID AS id, STORE_STATE_NAME AS st FROM information_schema.TIKV_STORE_STATUS`, func(rows []row) {
		for _, r := range rows {
			switch st := r.s("st"); st {
			case "Up", "Serving", "Preparing":
			case "Offline", "Removing":
				in.health("warning", "replication", "TiKV 节点正在下线", "store "+r.s("id"), "状态 "+st)
			default:
				in.health("critical", "replication", "TiKV 节点不在线", "store "+r.s("id"), "状态 "+st)
			}
		}
	})

	in.probe("tables", `SELECT TABLE_SCHEMA AS sch, TABLE_NAME AS name, IFNULL(TABLE_ROWS,0) AS n,
		IFNULL(DATA_LENGTH,0)+IFNULL(INDEX_LENGTH,0) AS bytes
		FROM information_schema.TABLES
		WHERE LOWER(TABLE_SCHEMA) NOT IN `+tidbSysSchemas+` AND TABLE_TYPE = 'BASE TABLE'
		ORDER BY bytes DESC LIMIT 10`, func(rows []row) {
		for _, r := range rows {
			s.Tables = append(s.Tables, InspectTable{Schema: r.s("sch"), Name: r.s("name"), Rows: r.i("n"), Bytes: r.i("bytes")})
		}
	})

	in.probe("no_primary_key", `SELECT t.TABLE_SCHEMA AS sch, t.TABLE_NAME AS name
		FROM information_schema.TABLES t
		LEFT JOIN information_schema.TABLE_CONSTRAINTS c
		  ON c.TABLE_SCHEMA = t.TABLE_SCHEMA AND c.TABLE_NAME = t.TABLE_NAME AND c.CONSTRAINT_TYPE = 'PRIMARY KEY'
		WHERE t.TABLE_TYPE = 'BASE TABLE' AND LOWER(t.TABLE_SCHEMA) NOT IN `+tidbSysSchemas+` AND c.CONSTRAINT_NAME IS NULL
		ORDER BY 1, 2 LIMIT `+strconv.Itoa(inspectNoPKMax+1), func(rows []row) {
		in.noPK(rows)
	})

	// 语句统计:各节点同一摘要各一行,按摘要合起来。SUM_LATENCY / AVG_LATENCY 单位是纳秒。
	in.probe("statements_summary", `SELECT DIGEST AS dg, IFNULL(MAX(SCHEMA_NAME),'') AS db, LEFT(MAX(DIGEST_TEXT), `+strconv.Itoa(inspectSQLMax)+`) AS q,
		SUM(EXEC_COUNT) AS calls, SUM(SUM_LATENCY)/1000000000 AS total_s,
		SUM(SUM_LATENCY)/GREATEST(SUM(EXEC_COUNT),1)/1000000 AS avg_ms,
		SUM(AVG_PROCESSED_KEYS*EXEC_COUNT) AS n
		FROM information_schema.CLUSTER_STATEMENTS_SUMMARY
		WHERE DIGEST IS NOT NULL AND DIGEST <> '' AND LOWER(IFNULL(SCHEMA_NAME,'')) NOT IN `+tidbSysSchemas+`
		  AND STMT_TYPE IN ('Select','Insert','Update','Delete','Replace')
		  AND LOWER(DIGEST_TEXT) NOT LIKE '%information_schema%' AND LOWER(DIGEST_TEXT) NOT LIKE 'select _sleep_ (%'
		GROUP BY DIGEST ORDER BY SUM(SUM_LATENCY) DESC LIMIT 10`, func(rows []row) {
		for _, r := range rows {
			s.TopSQL = append(s.TopSQL, InspectStmt{Digest: r.s("dg"), DB: r.s("db"), SQL: r.s("q"), Calls: r.i("calls"),
				TotalSec: r.f("total_s"), AvgMs: r.f("avg_ms"), Rows: r.i("n")})
		}
	})
	return nil
}

// tidbLockGraph:行锁等待。DATA_LOCK_WAITS 给的是事务号,经 CLUSTER_TIDB_TRX 换成会话号。
func (in *inspector) tidbLockGraph() {
	in.probe("data_lock_waits", `SELECT w.SESSION_ID AS w, b.SESSION_ID AS b,
		IFNULL(TIMESTAMPDIFF(SECOND, w.WAITING_START_TIME, NOW()), 0) AS s,
		IFNULL(CONCAT(JSON_UNQUOTE(JSON_EXTRACT(l.KEY_INFO, '$.db_name')), '.', JSON_UNQUOTE(JSON_EXTRACT(l.KEY_INFO, '$.table_name'))), '') AS obj
		FROM information_schema.DATA_LOCK_WAITS l
		JOIN information_schema.CLUSTER_TIDB_TRX w ON w.ID = l.TRX_ID
		JOIN information_schema.CLUSTER_TIDB_TRX b ON b.ID = l.CURRENT_HOLDING_TRX_ID
		LIMIT 500`, func(rows []row) {
		for _, r := range rows {
			in.addEdge(InspectLockEdge{Waiter: r.s("w"), Blocker: r.s("b"), WaitSec: r.i("s"), LockMode: "X", Object: r.s("obj"), Kind: "row"})
		}
	})
	ids := in.lockPIDs()
	if len(ids) == 0 {
		return
	}
	in.probe("lock_sessions", `SELECT p.ID AS id, IFNULL(p.USER,'') AS u, IFNULL(p.HOST,'') AS h, IFNULL(p.DB,'') AS db,
		TRIM(CONCAT(IFNULL(p.COMMAND,''), ' ', IFNULL(p.STATE,''))) AS st, IFNULL(p.TIME,0) AS qs,
		IFNULL(TIMESTAMPDIFF(SECOND, t.START_TIME, NOW()), 0) AS ts, IFNULL(t.STATE,'') AS tst,
		LEFT(IFNULL(NULLIF(p.INFO,''), IFNULL(t.CURRENT_SQL_DIGEST_TEXT,'')), `+strconv.Itoa(inspectSQLMax)+`) AS q
		FROM information_schema.CLUSTER_PROCESSLIST p LEFT JOIN information_schema.CLUSTER_TIDB_TRX t ON t.SESSION_ID = p.ID
		WHERE p.ID IN (`+strings.Join(ids, ",")+`)`, func(rows []row) {
		for _, r := range rows {
			st := r.s("st")
			if r.s("tst") == "Idle" {
				st = "idle in transaction" // 与 PG 同一说法:事务开着、此刻没有语句在跑
			}
			in.snap.LockNodes = append(in.snap.LockNodes, InspectLockNode{ID: r.s("id"), User: r.s("u"), Client: clientHost(r.s("h")),
				DB: r.s("db"), State: st, TrxSec: r.i("ts"), QuerySec: r.i("qs"), SQL: r.s("q")})
		}
	})
}

// explainTiDB:样本语句取自语句统计的 QUERY_SAMPLE_TEXT;EXPLAIN 的结果是一张缩进的表,按缩进还原成树。
func explainTiDB(ctx context.Context, c *sql.Conn, digest string) (*ExplainResult, error) {
	var sample, schema sql.NullString
	err := c.QueryRowContext(ctx, `SELECT QUERY_SAMPLE_TEXT, SCHEMA_NAME FROM information_schema.CLUSTER_STATEMENTS_SUMMARY
		WHERE DIGEST = ? AND IFNULL(QUERY_SAMPLE_TEXT,'') <> '' LIMIT 1`, digest).Scan(&sample, &schema)
	if errors.Is(err, sql.ErrNoRows) {
		err = c.QueryRowContext(ctx, `SELECT QUERY_SAMPLE_TEXT, SCHEMA_NAME FROM information_schema.CLUSTER_STATEMENTS_SUMMARY_HISTORY
			WHERE DIGEST = ? AND IFNULL(QUERY_SAMPLE_TEXT,'') <> '' LIMIT 1`, digest).Scan(&sample, &schema)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrExplainNoSample
	}
	if err != nil {
		return nil, err
	}
	res := &ExplainResult{SQL: sample.String, DB: schema.String}
	if !isPlainSelect(sample.String) {
		return nil, ErrExplainNotSelect
	}
	if schema.String != "" {
		if _, err := c.ExecContext(ctx, "USE `"+strings.ReplaceAll(schema.String, "`", "``")+"`"); err != nil {
			return nil, err
		}
	}
	// TiDB 的 READ ONLY 事务是空实现(默认直接报错),所以不包只读事务:EXPLAIN 不带 ANALYZE 本来就不执行语句,
	// 样本也已确认是单条 SELECT(isPlainSelect)。
	rows, err := c.QueryContext(ctx, "EXPLAIN FORMAT = 'brief' "+sample.String)
	if err != nil {
		return nil, apimsg.Errorf("取执行计划失败(样本语句可能被截断):%w", err)
	}
	defer rows.Close()
	var lines []tidbPlanLine
	for rows.Next() {
		var id, est, task, obj, info sql.NullString
		if err := rows.Scan(&id, &est, &task, &obj, &info); err != nil {
			return nil, err
		}
		lines = append(lines, tidbPlanLine{id.String, est.String, obj.String, info.String})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	res.Plan = tidbPlan(lines)
	markAmplification(res.Plan)
	return res, nil
}

type tidbPlanLine struct{ id, est, obj, info string }

// tidbPlan 把 EXPLAIN 的缩进表还原成树:id 前面的 "└─ ├─ │ " 每两个字符一层。
func tidbPlan(lines []tidbPlanLine) *PlanNode {
	type frame struct {
		depth int
		n     *PlanNode
	}
	var root *PlanNode
	var stack []frame
	for _, l := range lines {
		rs := []rune(l.id)
		depth := 0
		for depth < len(rs) && strings.ContainsRune("└├│─ ", rs[depth]) {
			depth++
		}
		name := string(rs[depth:])
		depth /= 2
		op := name
		if i := strings.LastIndex(op, "_"); i > 0 {
			if _, err := strconv.Atoi(op[i+1:]); err == nil {
				op = op[:i]
			}
		}
		n := &PlanNode{Op: op, Detail: l.info}
		n.Rows, _ = strconv.ParseFloat(l.est, 64)
		for _, part := range strings.Split(l.obj, ",") {
			k, v, ok := strings.Cut(strings.TrimSpace(part), ":")
			switch {
			case ok && k == "table":
				n.Table = v
			case ok && k == "index":
				n.Index = v
			}
		}
		switch {
		case strings.Contains(op, "TableFullScan"):
			n.Warn = append(n.Warn, "full-scan")
		case strings.Contains(op, "IndexFullScan"):
			n.Warn = append(n.Warn, "full-index-scan")
		}
		if strings.HasPrefix(op, "Sort") {
			n.Warn = append(n.Warn, "filesort")
		}
		for len(stack) > 0 && stack[len(stack)-1].depth >= depth {
			stack = stack[:len(stack)-1]
		}
		if len(stack) == 0 {
			if root == nil {
				root = n
			}
		} else {
			p := stack[len(stack)-1].n
			p.Children = append(p.Children, n)
		}
		stack = append(stack, frame{depth, n})
	}
	if root == nil {
		root = &PlanNode{Op: "plan"}
	}
	return root
}
