package gateway

// Oracle 巡检采集器(#281 第三批)。读 V$ 动态性能视图与 DBA_ 字典视图,巡检账号需要 SELECT_CATALOG_ROLE
// (或 SELECT ANY DICTIONARY);止血要 ALTER SYSTEM 权限。只看当前实例(V$,不是 GV$):RAC 上按实例分别巡检。
//
//	会话          V$SESSION(TYPE = 'USER';BACKGROUND 是后台进程,不能作为止血对象)
//	事务          V$TRANSACTION(按 SES_ADDR 对到会话)
//	阻塞          V$SESSION.BLOCKING_SESSION;被锁的对象是 ROW_WAIT_OBJ# 对应的 DBA_OBJECTS
//	缓冲区命中率  V$SYSSTAT(1 - physical reads / (db block gets + consistent gets))
//	语句统计      V$SQLAREA(按 SQL_ID;执行计划直接读 V$SQL_PLAN,不跑 EXPLAIN PLAN —— 那会往 PLAN_TABLE 里写)
//	表空间        DBA_TABLESPACE_USAGE_METRICS(按可扩展到的上限算使用率)
//	Data Guard    V$DATAGUARD_STATS(备库上的传输 / 应用延迟)
//
// 会话号是 "sid,serial#",止血是 ALTER SYSTEM KILL SESSION 'sid,serial#' IMMEDIATE。

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"aegisdb/internal/apimsg"
)

// oracleSysUsers:Oracle 自带账号(12c 起 DBA_USERS.ORACLE_MAINTAINED = 'Y')
const oracleUserFilter = `NOT IN (SELECT username FROM dba_users WHERE oracle_maintained = 'Y')`

func (in *inspector) oracle() error {
	s := in.snap
	rows, err := in.query(`SELECT version AS v, ROUND((SYSDATE - startup_time) * 86400) AS up FROM v$instance`)
	if err != nil {
		// 没有 V$ 权限时至少拿到版本,其余探查各自记"未采集"
		rows, err = in.query(`SELECT banner AS v FROM v$version WHERE ROWNUM = 1`)
		if err != nil {
			return err
		}
	}
	if len(rows) > 0 {
		s.Version, s.UptimeSec = rows[0].s("v"), rows[0].ip("up")
	}

	in.probe("database", `SELECT open_mode AS om, database_role AS role FROM v$database`, func(rows []row) {
		if len(rows) > 0 {
			ro := strings.Contains(rows[0].s("om"), "READ ONLY") || strings.Contains(rows[0].s("role"), "STANDBY")
			s.ReadOnly = &ro
		}
	})

	in.probe("sessions", `SELECT (SELECT COUNT(*) FROM v$session WHERE type = 'USER') AS n,
		(SELECT COUNT(*) FROM v$session WHERE type = 'USER' AND status = 'ACTIVE') AS active,
		(SELECT TO_NUMBER(value) FROM v$parameter WHERE name = 'sessions') AS mx FROM dual`, func(rows []row) {
		if len(rows) > 0 {
			s.Connections, s.ActiveSessions, s.MaxConnections = rows[0].ip("n"), rows[0].ip("active"), rows[0].ip("mx")
		}
	})

	in.probe("sysstat", `SELECT
		SUM(CASE name WHEN 'physical reads' THEN value END) AS pr,
		SUM(CASE WHEN name IN ('db block gets','consistent gets') THEN value END) AS lr
		FROM v$sysstat WHERE name IN ('physical reads','db block gets','consistent gets')`, func(rows []row) {
		if len(rows) > 0 && rows[0].f("lr") > 0 {
			v := (1 - rows[0].f("pr")/rows[0].f("lr")) * 100
			s.CacheHitPct = &v
		}
	})

	slow := strconv.Itoa(inspectSlowSec)
	sqlText := `(SELECT SUBSTR(q.sql_text, 1, 1000) FROM v$sql q WHERE q.sql_id = NVL(x.sql_id, x.prev_sql_id) AND ROWNUM = 1)`
	in.probe("long_calls", `SELECT * FROM (SELECT x.sid || ',' || x.serial# AS id, NVL(x.schemaname,' ') AS db,
		x.status || ' ' || NVL(x.event,' ') AS state, x.last_call_et AS secs, `+sqlText+` AS info
		FROM v$session x
		WHERE x.type = 'USER' AND x.status = 'ACTIVE' AND x.last_call_et >= `+slow+`
		  AND x.sid <> SYS_CONTEXT('USERENV','SID') AND x.wait_class <> 'Idle'
		ORDER BY x.last_call_et DESC) WHERE ROWNUM <= 20`, func(rows []row) {
		for _, r := range rows {
			s.Sessions = append(s.Sessions, InspectSession{Kind: "query", ID: r.s("id"), DB: strings.TrimSpace(r.s("db")),
				State: strings.TrimSpace(r.s("state")), Seconds: r.i("secs"), SQL: r.s("info")})
		}
	})

	in.probe("transactions", `SELECT * FROM (SELECT x.sid || ',' || x.serial# AS id, NVL(x.schemaname,' ') AS db, x.status AS st,
		ROUND((SYSDATE - TO_DATE(t.start_time, 'MM/DD/YY HH24:MI:SS')) * 86400) AS secs, t.used_urec AS n, `+sqlText+` AS info
		FROM v$transaction t JOIN v$session x ON x.saddr = t.ses_addr
		WHERE x.type = 'USER' AND (SYSDATE - TO_DATE(t.start_time, 'MM/DD/YY HH24:MI:SS')) * 86400 >= `+slow+`
		ORDER BY secs DESC) WHERE ROWNUM <= 40`, func(rows []row) {
		for _, r := range rows {
			kind := "trx"
			if r.s("st") == "INACTIVE" {
				kind = "idle-trx"
			}
			s.Sessions = append(s.Sessions, InspectSession{Kind: kind, ID: r.s("id"), DB: strings.TrimSpace(r.s("db")), State: r.s("st"),
				Seconds: r.i("secs"), SQL: r.s("info"), Rows: r.i("n")})
		}
	})

	in.oracleLockGraph()
	in.blockedFromGraph()

	in.probe("dataguard", `SELECT name, value FROM v$dataguard_stats WHERE name IN ('transport lag','apply lag')`, func(rows []row) {
		for _, r := range rows {
			lag := oracleInterval(r.s("value"))
			rep := InspectReplica{Name: "Data Guard " + r.s("name"), Role: "replica", IORunning: true, SQLRunning: true, LagSec: lag}
			if lag == nil {
				rep.IORunning = r.s("name") != "transport lag"
				rep.SQLRunning = r.s("name") != "apply lag"
				rep.LastError = "延迟未知(没有收到主库数据)"
			}
			s.Replicas = append(s.Replicas, rep)
		}
	})

	in.probe("tablespaces", `SELECT tablespace_name AS name, ROUND(used_percent, 1) AS pct FROM dba_tablespace_usage_metrics
		WHERE used_percent >= 80 ORDER BY used_percent DESC`, func(rows []row) {
		for _, r := range rows {
			detail := "已用 " + r.s("pct") + "%(按可自动扩展到的上限算),及时加数据文件或清理"
			if r.f("pct") >= 90 {
				in.health("critical", "storage", "表空间接近写满", r.s("name"), detail)
			} else {
				in.health("warning", "storage", "表空间使用率偏高", r.s("name"), detail)
			}
		}
	})

	in.probe("tables", `SELECT * FROM (SELECT s.owner AS sch, s.segment_name AS name, SUM(s.bytes) AS bytes,
		MAX(t.num_rows) AS n
		FROM dba_segments s LEFT JOIN dba_tables t ON t.owner = s.owner AND t.table_name = s.segment_name
		WHERE s.segment_type IN ('TABLE','TABLE PARTITION','TABLE SUBPARTITION') AND s.owner `+oracleUserFilter+`
		GROUP BY s.owner, s.segment_name ORDER BY 3 DESC) WHERE ROWNUM <= 10`, func(rows []row) {
		for _, r := range rows {
			s.Tables = append(s.Tables, InspectTable{Schema: r.s("sch"), Name: r.s("name"), Rows: r.i("n"), Bytes: r.i("bytes")})
		}
	})

	in.probe("no_primary_key", `SELECT * FROM (SELECT t.owner AS sch, t.table_name AS name FROM dba_tables t
		WHERE t.owner `+oracleUserFilter+` AND t.temporary = 'N' AND t.nested = 'NO' AND t.secondary = 'N'
		  AND NOT EXISTS (SELECT 1 FROM dba_constraints c WHERE c.owner = t.owner AND c.table_name = t.table_name AND c.constraint_type = 'P')
		  AND t.table_name NOT LIKE 'BIN$%'
		ORDER BY 1, 2) WHERE ROWNUM <= `+strconv.Itoa(inspectNoPKMax+1), func(rows []row) {
		in.noPK(rows)
	})

	// 语句统计:只看业务账号解析的语句。ELAPSED_TIME 单位微秒。
	in.probe("sqlarea", `SELECT * FROM (SELECT sql_id AS dg, parsing_schema_name AS db, SUBSTR(sql_text, 1, 1000) AS q,
		executions AS calls, elapsed_time/1000000 AS total_s, elapsed_time/1000/GREATEST(executions, 1) AS avg_ms, rows_processed AS n
		FROM v$sqlarea WHERE parsing_schema_name `+oracleUserFilter+` AND command_type IN (2, 3, 6, 7, 189)
		ORDER BY elapsed_time DESC) WHERE ROWNUM <= 10`, func(rows []row) {
		for _, r := range rows {
			s.TopSQL = append(s.TopSQL, InspectStmt{Digest: r.s("dg"), DB: r.s("db"), SQL: r.s("q"), Calls: r.i("calls"),
				TotalSec: r.f("total_s"), AvgMs: r.f("avg_ms"), Rows: r.i("n")})
		}
	})
	return nil
}

// oracleInterval 把 V$DATAGUARD_STATS 的 "+00 00:00:05"(天 时:分:秒)换成秒;空值(还没收到数据)返回 nil。
func oracleInterval(v string) *int64 {
	m := oracleIntervalRe.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return nil
	}
	d, _ := strconv.ParseInt(m[1], 10, 64)
	h, _ := strconv.ParseInt(m[2], 10, 64)
	mi, _ := strconv.ParseInt(m[3], 10, 64)
	se, _ := strconv.ParseInt(m[4], 10, 64)
	sec := ((d*24+h)*60+mi)*60 + se
	return &sec
}

var oracleIntervalRe = regexp.MustCompile(`^\+?(\d+) (\d+):(\d+):(\d+)`)

// oracleLockGraph:BLOCKING_SESSION 给出阻塞者的 sid,再关联出它的 serial#;被锁对象取 ROW_WAIT_OBJ#。
func (in *inspector) oracleLockGraph() {
	in.probe("blocking", `SELECT w.sid || ',' || w.serial# AS w, b.sid || ',' || b.serial# AS b, w.seconds_in_wait AS s,
		NVL(w.event,' ') AS lmode, NVL((SELECT o.owner || '.' || o.object_name FROM dba_objects o WHERE o.object_id = w.row_wait_obj#), ' ') AS obj
		FROM v$session w JOIN v$session b ON b.sid = w.blocking_session
		WHERE w.blocking_session IS NOT NULL AND ROWNUM <= 500`, func(rows []row) {
		for _, r := range rows {
			mode := strings.TrimSpace(r.s("lmode")) // MODE 是 Oracle 保留字,不能作别名
			kind := ""
			if strings.HasPrefix(mode, "enq: TX") {
				kind = "row"
			}
			in.addEdge(InspectLockEdge{Waiter: r.s("w"), Blocker: r.s("b"), WaitSec: r.i("s"), LockMode: mode,
				Object: strings.TrimSpace(r.s("obj")), Kind: kind})
		}
	})
	sids := in.lockPIDs()
	if len(sids) == 0 {
		return
	}
	in.probe("lock_sessions", `SELECT x.sid || ',' || x.serial# AS id, NVL(x.username,' ') AS u, NVL(x.machine,' ') AS h,
		NVL(x.schemaname,' ') AS db, x.status AS st, x.type AS typ, x.last_call_et AS qs,
		NVL((SELECT ROUND((SYSDATE - MIN(TO_DATE(t.start_time, 'MM/DD/YY HH24:MI:SS'))) * 86400) FROM v$transaction t WHERE t.ses_addr = x.saddr), 0) AS ts,
		(SELECT SUBSTR(q.sql_text, 1, 1000) FROM v$sql q WHERE q.sql_id = NVL(x.sql_id, x.prev_sql_id) AND ROWNUM = 1) AS q
		FROM v$session x WHERE x.sid IN (`+strings.Join(sids, ",")+`)`, func(rows []row) {
		for _, r := range rows {
			st := r.s("st")
			if st == "INACTIVE" && r.i("ts") > 0 {
				st = "idle in transaction"
			}
			in.snap.LockNodes = append(in.snap.LockNodes, InspectLockNode{ID: r.s("id"), User: strings.TrimSpace(r.s("u")),
				Client: strings.TrimSpace(r.s("h")), DB: strings.TrimSpace(r.s("db")), State: st, TrxSec: r.i("ts"),
				QuerySec: r.i("qs"), SQL: r.s("q"), System: r.s("typ") != "USER"})
		}
	})
}

// oracleSessionLookup:会话指纹的兜底查询。id 已校验是 "sid,serial#"。serial# 一并比对:sid 被复用就查不到。
func oracleSessionLookup(id string) string {
	sid, serial, _ := strings.Cut(id, ",")
	return `SELECT x.sid || ',' || x.serial# AS id, NVL(x.username,' ') AS u, NVL(x.machine,' ') AS h, NVL(x.schemaname,' ') AS db,
		x.status AS st,
		NVL((SELECT ROUND((SYSDATE - MIN(TO_DATE(t.start_time, 'MM/DD/YY HH24:MI:SS'))) * 86400) FROM v$transaction t WHERE t.ses_addr = x.saddr), 0) AS ts
		FROM v$session x WHERE x.sid = ` + sid + ` AND x.serial# = ` + serial
}

var oracleSQLIDRe = regexp.MustCompile(`^[0-9a-z]{13}$`)

// explainOracle:读 V$SQL_PLAN 里这条语句已缓存的计划(第一个子游标),不跑 EXPLAIN PLAN(它会写 PLAN_TABLE)。
func explainOracle(ctx context.Context, c *sql.Conn, digest string) (*ExplainResult, error) {
	if !oracleSQLIDRe.MatchString(digest) {
		return nil, ErrExplainNoSample
	}
	var text, schema sql.NullString
	err := c.QueryRowContext(ctx, `SELECT SUBSTR(sql_text, 1, 1000), parsing_schema_name FROM v$sqlarea WHERE sql_id = '`+digest+`'`).Scan(&text, &schema)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrExplainNoSample
	}
	if err != nil {
		return nil, apimsg.Errorf("取执行计划失败(需要 V$ 视图的查询权限):%w", err)
	}
	if !isPlainSelect(text.String) {
		return nil, ErrExplainNotSelect
	}
	res := &ExplainResult{SQL: text.String, DB: schema.String}
	rows, err := c.QueryContext(ctx, `SELECT id, NVL(parent_id, -1), operation, NVL(options,' '), NVL(object_owner,' '), NVL(object_name,' '),
		NVL(cardinality, 0), NVL(cost, 0), NVL(access_predicates,' '), NVL(filter_predicates,' ')
		FROM v$sql_plan WHERE sql_id = '`+digest+`'
		  AND child_number = (SELECT MIN(child_number) FROM v$sql_plan WHERE sql_id = '`+digest+`')
		ORDER BY id`)
	if err != nil {
		return nil, apimsg.Errorf("取执行计划失败:%w", err)
	}
	defer rows.Close()
	nodes := map[int64]*PlanNode{}
	for rows.Next() {
		var id, parent int64
		var op, opt, owner, obj, acc, filt string
		var card, cost float64
		if err := rows.Scan(&id, &parent, &op, &opt, &owner, &obj, &card, &cost, &acc, &filt); err != nil {
			return nil, err
		}
		opt, owner, obj, acc, filt = strings.TrimSpace(opt), strings.TrimSpace(owner), strings.TrimSpace(obj), strings.TrimSpace(acc), strings.TrimSpace(filt)
		n := &PlanNode{Op: strings.TrimSpace(op + " " + opt), Rows: card, Cost: cost}
		if obj != "" {
			if strings.HasPrefix(op, "INDEX") {
				n.Index = obj
			} else {
				n.Table = owner + "." + obj
			}
		}
		var conds []string
		if acc != "" {
			conds = append(conds, "access: "+acc)
		}
		if filt != "" {
			conds = append(conds, "filter: "+filt)
		}
		n.Detail = strings.Join(conds, "; ")
		switch {
		case op == "TABLE ACCESS" && opt == "FULL":
			n.Warn = append(n.Warn, "full-scan")
		case op == "INDEX" && (opt == "FULL SCAN" || opt == "FAST FULL SCAN"):
			n.Warn = append(n.Warn, "full-index-scan")
		case op == "SORT" && opt == "ORDER BY":
			n.Warn = append(n.Warn, "filesort")
		}
		if strings.Contains(filt, "INTERNAL_FUNCTION(") || strings.Contains(filt, "TO_NUMBER(") {
			n.Warn = append(n.Warn, "implicit-conversion")
		}
		nodes[id] = n
		if p, ok := nodes[parent]; ok {
			p.Children = append(p.Children, n)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	res.Plan = nodes[0]
	if res.Plan == nil {
		return nil, ErrExplainNoSample
	}
	markAmplification(res.Plan)
	return res, nil
}
