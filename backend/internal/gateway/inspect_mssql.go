package gateway

// SQL Server 巡检采集器(#281 第二批)。读 DMV,需要 VIEW SERVER STATE(读计划缓存的执行计划另需 SHOWPLAN):
//
//	会话 / 请求  sys.dm_exec_sessions、sys.dm_exec_requests(is_user_process = 0 的是系统会话,不能作为止血对象)
//	事务          sys.dm_tran_session_transactions + sys.dm_tran_active_transactions
//	阻塞          sys.dm_exec_requests.blocking_session_id;等的锁对象从 sys.dm_tran_locks 还原
//	缓冲池命中率  sys.dm_os_performance_counters(Buffer cache hit ratio / base)
//	语句统计      sys.dm_exec_query_stats 按 query_hash 聚合
//	执行计划      sys.dm_exec_query_plan:直接取计划缓存里已有的估算计划(XML),不编译、不执行语句
//	可用性组      sys.dm_hadr_database_replica_states(没配 AG 时为空)
//
// 会话号是 session_id(spid),止血是 KILL <spid>:回滚它未提交的事务。

import (
	"context"
	"database/sql"
	"encoding/xml"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"aegisdb/internal/apimsg"
)

// mssqlNoLimit:@@MAX_CONNECTIONS 的 32767 是 SQL Server 的最大值,等于没设上限
const mssqlNoLimit = 32767

func (in *inspector) mssql() error {
	s := in.snap
	rows, err := in.query(`SELECT CAST(SERVERPROPERTY('ProductVersion') AS nvarchar(64)) + ' ' +
		CAST(SERVERPROPERTY('Edition') AS nvarchar(128)) AS v`)
	if err != nil {
		return err
	}
	if len(rows) > 0 {
		s.Version = rows[0].s("v")
	}

	in.probe("os_sys_info", `SELECT DATEDIFF(SECOND, sqlserver_start_time, SYSDATETIME()) AS up FROM sys.dm_os_sys_info`, func(rows []row) {
		if len(rows) > 0 {
			s.UptimeSec = rows[0].ip("up")
		}
	})

	in.probe("connections", `SELECT COUNT(*) AS n,
		(SELECT COUNT(*) FROM sys.dm_exec_requests r JOIN sys.dm_exec_sessions x ON x.session_id = r.session_id
		 WHERE x.is_user_process = 1 AND r.session_id <> @@SPID) AS active,
		@@MAX_CONNECTIONS AS mx,
		CAST(DATABASEPROPERTYEX(DB_NAME(), 'Updateability') AS nvarchar(32)) AS upd
		FROM sys.dm_exec_sessions WHERE is_user_process = 1`, func(rows []row) {
		if len(rows) == 0 {
			return
		}
		s.Connections, s.ActiveSessions = rows[0].ip("n"), rows[0].ip("active")
		if mx := rows[0].i("mx"); mx > 0 && mx < mssqlNoLimit {
			s.MaxConnections = rows[0].ip("mx")
		}
		ro := strings.EqualFold(rows[0].s("upd"), "READ_ONLY")
		s.ReadOnly = &ro
	})

	in.probe("buffer_cache", `SELECT
		MAX(CASE WHEN counter_name = 'Buffer cache hit ratio' THEN cntr_value END) AS hit,
		MAX(CASE WHEN counter_name = 'Buffer cache hit ratio base' THEN cntr_value END) AS base
		FROM sys.dm_os_performance_counters
		WHERE object_name LIKE '%Buffer Manager%' AND counter_name IN ('Buffer cache hit ratio','Buffer cache hit ratio base')`, func(rows []row) {
		if len(rows) > 0 && rows[0].f("base") > 0 {
			v := rows[0].f("hit") * 100 / rows[0].f("base")
			s.CacheHitPct = &v
		}
	})

	slow := strconv.Itoa(inspectSlowSec)
	in.probe("requests", `SELECT TOP 20 r.session_id AS id, ISNULL(DB_NAME(r.database_id),'') AS db,
		r.status + ' ' + r.command AS state, DATEDIFF(SECOND, r.start_time, GETDATE()) AS secs,
		LEFT(ISNULL(t.text,''), `+strconv.Itoa(inspectSQLMax)+`) AS info
		FROM sys.dm_exec_requests r JOIN sys.dm_exec_sessions x ON x.session_id = r.session_id
		OUTER APPLY sys.dm_exec_sql_text(r.sql_handle) t
		WHERE x.is_user_process = 1 AND r.session_id <> @@SPID AND DATEDIFF(SECOND, r.start_time, GETDATE()) >= `+slow+`
		ORDER BY r.start_time`, func(rows []row) {
		for _, r := range rows {
			s.Sessions = append(s.Sessions, InspectSession{Kind: "query", ID: r.s("id"), DB: r.s("db"), State: r.s("state"),
				Seconds: r.i("secs"), SQL: r.s("info")})
		}
	})

	in.probe("transactions", `SELECT TOP 40 st.session_id AS id, ISNULL(DB_NAME(x.database_id),'') AS db, x.status AS state,
		DATEDIFF(SECOND, MIN(at.transaction_begin_time), GETDATE()) AS secs,
		LEFT(ISNULL(MAX(t.text),''), `+strconv.Itoa(inspectSQLMax)+`) AS info
		FROM sys.dm_tran_session_transactions st
		JOIN sys.dm_tran_active_transactions at ON at.transaction_id = st.transaction_id
		JOIN sys.dm_exec_sessions x ON x.session_id = st.session_id
		LEFT JOIN sys.dm_exec_connections c ON c.session_id = st.session_id
		OUTER APPLY sys.dm_exec_sql_text(c.most_recent_sql_handle) t
		WHERE x.is_user_process = 1 AND st.session_id <> @@SPID
		GROUP BY st.session_id, x.database_id, x.status
		HAVING DATEDIFF(SECOND, MIN(at.transaction_begin_time), GETDATE()) >= `+slow+`
		ORDER BY secs DESC`, func(rows []row) {
		for _, r := range rows {
			kind := "trx"
			if r.s("state") == "sleeping" {
				kind = "idle-trx"
			}
			s.Sessions = append(s.Sessions, InspectSession{Kind: kind, ID: r.s("id"), DB: r.s("db"), State: r.s("state"),
				Seconds: r.i("secs"), SQL: r.s("info")})
		}
	})

	in.mssqlLockGraph()
	in.blockedFromGraph()

	// 可用性组:本库在各副本上的同步状态。只记可用性组名与副本角色,不记副本服务器名(快照会发给模型)。
	in.probe("hadr", `SELECT ag.name + ' / ' + ISNULL(ars.role_desc,'') AS name, rs.is_local AS is_local,
		rs.synchronization_health_desc AS health, rs.synchronization_state_desc AS st, rs.secondary_lag_seconds AS lag
		FROM sys.dm_hadr_database_replica_states rs
		JOIN sys.availability_groups ag ON ag.group_id = rs.group_id
		LEFT JOIN sys.dm_hadr_availability_replica_states ars ON ars.replica_id = rs.replica_id
		WHERE rs.database_id = DB_ID()`, func(rows []row) {
		for _, r := range rows {
			ok := r.s("health") == "HEALTHY"
			rep := InspectReplica{Name: r.s("name"), Role: "downstream", IORunning: ok, SQLRunning: ok, LagSec: r.ip("lag")}
			if r.s("is_local") == "1" || strings.EqualFold(r.s("is_local"), "true") {
				rep.Role = "replica"
			}
			if !ok {
				rep.LastError = r.s("health") + " / " + r.s("st")
			}
			s.Replicas = append(s.Replicas, rep)
		}
	})

	// 事务日志:用满了写入全部停住
	in.probe("log_space", `SELECT used_log_space_in_percent AS pct, total_log_size_in_bytes AS total FROM sys.dm_db_log_space_usage`, func(rows []row) {
		if len(rows) == 0 {
			return
		}
		pct := rows[0].f("pct")
		detail := fmt.Sprintf("当前库事务日志已用 %.0f%%(日志大小 %s),检查日志备份与长事务", pct, obBytes(rows[0].f("total")))
		switch {
		case pct >= 90:
			in.health("critical", "storage", "事务日志接近写满", "", detail)
		case pct >= 75:
			in.health("warning", "storage", "事务日志使用率偏高", "", detail)
		}
	})

	in.probe("databases", `SELECT name, state_desc AS st FROM sys.databases WHERE state_desc <> 'ONLINE'`, func(rows []row) {
		for _, r := range rows {
			in.health("critical", "storage", "数据库不在线", r.s("name"), "状态 "+r.s("st"))
		}
	})

	in.probe("tables", `SELECT TOP 10 SCHEMA_NAME(o.schema_id) AS sch, o.name AS name,
		SUM(CASE WHEN p.index_id IN (0,1) THEN p.row_count ELSE 0 END) AS n, SUM(p.reserved_page_count) * 8192 AS bytes
		FROM sys.dm_db_partition_stats p JOIN sys.objects o ON o.object_id = p.object_id
		WHERE o.type = 'U' AND o.is_ms_shipped = 0
		GROUP BY o.schema_id, o.name ORDER BY bytes DESC`, func(rows []row) {
		for _, r := range rows {
			s.Tables = append(s.Tables, InspectTable{Schema: r.s("sch"), Name: r.s("name"), Rows: r.i("n"), Bytes: r.i("bytes")})
		}
	})

	in.probe("no_primary_key", `SELECT TOP `+strconv.Itoa(inspectNoPKMax+1)+` SCHEMA_NAME(t.schema_id) AS sch, t.name AS name
		FROM sys.tables t WHERE t.is_ms_shipped = 0 AND OBJECTPROPERTY(t.object_id, 'TableHasPrimaryKey') = 0
		ORDER BY 1, 2`, func(rows []row) {
		in.noPK(rows)
	})

	// 语句统计:同一 query_hash 的计划合在一起;去掉系统库与 DMV 查询。total_elapsed_time 单位微秒。
	in.probe("query_stats", `SELECT TOP 10 CONVERT(varchar(34), qs.query_hash, 1) AS dg, ISNULL(DB_NAME(MAX(t.dbid)),'') AS db,
		LEFT(MAX(SUBSTRING(t.text, qs.statement_start_offset/2 + 1,
			(CASE WHEN qs.statement_end_offset = -1 THEN DATALENGTH(t.text) ELSE qs.statement_end_offset END - qs.statement_start_offset)/2 + 1)), `+strconv.Itoa(inspectSQLMax)+`) AS q,
		SUM(qs.execution_count) AS calls, SUM(qs.total_elapsed_time)/1000000.0 AS total_s,
		SUM(qs.total_elapsed_time)/1000.0/NULLIF(SUM(qs.execution_count),0) AS avg_ms, SUM(qs.total_rows) AS n
		FROM sys.dm_exec_query_stats qs CROSS APPLY sys.dm_exec_sql_text(qs.sql_handle) t
		WHERE ISNULL(t.dbid, 0) NOT IN (1, 2, 3, 4) AND t.text NOT LIKE '%sys.dm[_]%'
		GROUP BY qs.query_hash ORDER BY SUM(qs.total_elapsed_time) DESC`, func(rows []row) {
		for _, r := range rows {
			s.TopSQL = append(s.TopSQL, InspectStmt{Digest: r.s("dg"), DB: r.s("db"), SQL: r.s("q"), Calls: r.i("calls"),
				TotalSec: r.f("total_s"), AvgMs: r.f("avg_ms"), Rows: r.i("n")})
		}
	})
	return nil
}

// mssqlLockGraph:被阻塞的请求 → 阻塞它的会话;等的锁对象从 dm_tran_locks 还原(KEY / PAGE / RID 锁记的是 hobt_id,
// 经本库的 sys.partitions 换表名;别的库上的锁只记库名)。
func (in *inspector) mssqlLockGraph() {
	in.probe("blocking", `SELECT TOP 500 r.session_id AS w, r.blocking_session_id AS b, r.wait_time/1000 AS s,
		ISNULL(r.wait_type,'') AS mode, ISNULL(l.resource_type,'') AS rt,
		ISNULL(DB_NAME(l.resource_database_id),'') + ISNULL('.' + CASE
			WHEN l.resource_type = 'OBJECT' THEN OBJECT_SCHEMA_NAME(l.resource_associated_entity_id, l.resource_database_id) + '.' + OBJECT_NAME(l.resource_associated_entity_id, l.resource_database_id)
			WHEN l.resource_database_id = DB_ID() THEN (SELECT TOP 1 OBJECT_SCHEMA_NAME(p.object_id) + '.' + OBJECT_NAME(p.object_id) FROM sys.partitions p WHERE p.hobt_id = l.resource_associated_entity_id)
		END, '') AS obj
		FROM sys.dm_exec_requests r
		OUTER APPLY (SELECT TOP 1 * FROM sys.dm_tran_locks x WHERE x.request_session_id = r.session_id AND x.request_status = 'WAIT') l
		WHERE r.blocking_session_id > 0 AND r.blocking_session_id <> r.session_id`, func(rows []row) {
		for _, r := range rows {
			kind := ""
			switch r.s("rt") {
			case "KEY", "RID", "PAGE":
				kind = "row"
			}
			in.addEdge(InspectLockEdge{Waiter: r.s("w"), Blocker: r.s("b"), WaitSec: r.i("s"), LockMode: r.s("mode"), Object: r.s("obj"), Kind: kind})
		}
	})
	ids := in.lockPIDs()
	if len(ids) == 0 {
		return
	}
	in.probe("lock_sessions", `SELECT x.session_id AS id, ISNULL(x.login_name,'') AS u, ISNULL(c.client_net_address, ISNULL(x.host_name,'')) AS h,
		ISNULL(DB_NAME(x.database_id),'') AS db, x.status AS st, x.open_transaction_count AS otc, x.is_user_process AS usr,
		ISNULL(DATEDIFF(SECOND, ISNULL(r.start_time, x.last_request_start_time), GETDATE()), 0) AS qs,
		ISNULL((SELECT DATEDIFF(SECOND, MIN(at.transaction_begin_time), GETDATE()) FROM sys.dm_tran_session_transactions st
			JOIN sys.dm_tran_active_transactions at ON at.transaction_id = st.transaction_id WHERE st.session_id = x.session_id), 0) AS ts,
		LEFT(ISNULL(ISNULL(rt.text, ct.text),''), `+strconv.Itoa(inspectSQLMax)+`) AS q
		FROM sys.dm_exec_sessions x
		LEFT JOIN sys.dm_exec_requests r ON r.session_id = x.session_id
		LEFT JOIN sys.dm_exec_connections c ON c.session_id = x.session_id
		OUTER APPLY sys.dm_exec_sql_text(r.sql_handle) rt
		OUTER APPLY sys.dm_exec_sql_text(c.most_recent_sql_handle) ct
		WHERE x.session_id IN (`+strings.Join(ids, ",")+`)`, func(rows []row) {
		for _, r := range rows {
			st := r.s("st")
			if st == "sleeping" && r.i("otc") > 0 {
				st = "idle in transaction"
			}
			sys := r.s("usr") == "0" || strings.EqualFold(r.s("usr"), "false")
			in.snap.LockNodes = append(in.snap.LockNodes, InspectLockNode{ID: r.s("id"), User: r.s("u"), Client: clientHost(r.s("h")),
				DB: r.s("db"), State: st, TrxSec: r.i("ts"), QuerySec: r.i("qs"), SQL: r.s("q"), System: sys})
		}
	})
}

// mssqlSessionLookup:会话指纹的兜底查询。id 已校验是整数。
func mssqlSessionLookup(id string) string {
	return `SELECT x.session_id AS id, ISNULL(x.login_name,'') AS u, ISNULL(c.client_net_address, ISNULL(x.host_name,'')) AS h,
		ISNULL(DB_NAME(x.database_id),'') AS db, x.status AS st,
		ISNULL((SELECT DATEDIFF(SECOND, MIN(at.transaction_begin_time), GETDATE()) FROM sys.dm_tran_session_transactions st
			JOIN sys.dm_tran_active_transactions at ON at.transaction_id = st.transaction_id WHERE st.session_id = x.session_id), 0) AS ts
		FROM sys.dm_exec_sessions x LEFT JOIN sys.dm_exec_connections c ON c.session_id = x.session_id
		WHERE x.session_id = ` + id
}

// explainMSSQL:按 query_hash 取计划缓存里那条语句已有的估算计划(XML),不编译、不执行。
func explainMSSQL(ctx context.Context, c *sql.Conn, digest string) (*ExplainResult, error) {
	if !strings.HasPrefix(digest, "0x") || len(digest) > 34 {
		return nil, ErrExplainNoSample
	}
	if _, err := strconv.ParseUint(digest[2:], 16, 64); err != nil {
		return nil, ErrExplainNoSample
	}
	var stmt, db, plan sql.NullString
	err := c.QueryRowContext(ctx, `SELECT TOP 1 SUBSTRING(t.text, qs.statement_start_offset/2 + 1,
			(CASE WHEN qs.statement_end_offset = -1 THEN DATALENGTH(t.text) ELSE qs.statement_end_offset END - qs.statement_start_offset)/2 + 1),
		ISNULL(DB_NAME(t.dbid),''), CAST(p.query_plan AS nvarchar(max))
		FROM sys.dm_exec_query_stats qs
		CROSS APPLY sys.dm_exec_sql_text(qs.sql_handle) t
		CROSS APPLY sys.dm_exec_text_query_plan(qs.plan_handle, qs.statement_start_offset, qs.statement_end_offset) p
		WHERE qs.query_hash = CONVERT(binary(8), '`+digest+`', 1) AND p.query_plan IS NOT NULL
		ORDER BY qs.last_execution_time DESC`).Scan(&stmt, &db, &plan)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && plan.String == "") {
		return nil, ErrExplainNoSample
	}
	if err != nil {
		return nil, apimsg.Errorf("取执行计划失败(需要 VIEW SERVER STATE 与 SHOWPLAN 权限):%w", err)
	}
	q := stripMSSQLParamDecl(strings.TrimSpace(stmt.String))
	if !isPlainSelect(q) {
		return nil, ErrExplainNotSelect
	}
	res := &ExplainResult{SQL: q, DB: db.String}
	root, conv, err := mssqlPlan(plan.String)
	if err != nil {
		return nil, err
	}
	res.Plan = root
	if conv {
		res.Plan.Warn = append(res.Plan.Warn, "implicit-conversion")
	}
	markAmplification(res.Plan)
	return res, nil
}

// mssqlPlan 用流式解析把 RelOp 树还原出来:RelOp 里出现的第一个 Object 是它访问的表 / 索引。
func mssqlPlan(doc string) (*PlanNode, bool, error) {
	d := xml.NewDecoder(strings.NewReader(doc))
	var stack []*PlanNode
	var root *PlanNode
	conv := false
	depth := map[int]bool{} // 第几层元素是 RelOp
	level := 0
	for {
		tok, err := d.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			level++
			attr := func(k string) string {
				for _, a := range t.Attr {
					if a.Name.Local == k {
						return a.Value
					}
				}
				return ""
			}
			switch t.Name.Local {
			case "RelOp":
				n := &PlanNode{Op: attr("PhysicalOp")}
				n.Rows, _ = strconv.ParseFloat(attr("EstimateRows"), 64)
				n.Cost, _ = strconv.ParseFloat(attr("EstimatedTotalSubtreeCost"), 64)
				switch n.Op {
				case "Table Scan", "Clustered Index Scan":
					n.Warn = append(n.Warn, "full-scan")
				case "Index Scan":
					n.Warn = append(n.Warn, "full-index-scan")
				case "Sort":
					n.Warn = append(n.Warn, "filesort")
				}
				if len(stack) == 0 {
					if root == nil {
						root = n
					}
				} else {
					p := stack[len(stack)-1]
					p.Children = append(p.Children, n)
				}
				stack = append(stack, n)
				depth[level] = true
			case "Object":
				if len(stack) > 0 && stack[len(stack)-1].Table == "" {
					n := stack[len(stack)-1]
					n.Table = strings.Trim(attr("Schema"), "[]") + "." + strings.Trim(attr("Table"), "[]")
					n.Index = strings.Trim(attr("Index"), "[]")
				}
			case "PlanAffectingConvert":
				conv = true
			case "Predicate", "SeekPredicates":
				// 条件文本在子元素的 ScalarString 上;取第一个
			case "ScalarOperator":
				if len(stack) > 0 && stack[len(stack)-1].Detail == "" {
					stack[len(stack)-1].Detail = attr("ScalarString")
				}
			}
		case xml.EndElement:
			if depth[level] {
				delete(depth, level)
				stack = stack[:len(stack)-1]
			}
			level--
		}
	}
	if root == nil {
		return nil, false, fmt.Errorf("unexpected showplan")
	}
	return root, conv, nil
}

// stripMSSQLParamDecl:参数化语句(自动参数化或 sp_executesql)的文本以参数声明开头,
// "(@1 varchar(8000))SELECT …",去掉它才是语句本身。
func stripMSSQLParamDecl(q string) string {
	if !strings.HasPrefix(q, "(@") {
		return q
	}
	depth := 0
	for i, r := range q {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return strings.TrimSpace(q[i+1:])
			}
		}
	}
	return q
}
