package gateway

// OceanBase(MySQL 模式,4.x)巡检采集器(#281)。连的是业务租户,读 oceanbase 库下的租户级视图:
//
//	会话      oceanbase.GV$OB_PROCESSLIST(TIME 是带小数的秒;TRANS_ID 是会话当前的事务号)
//	事务      oceanbase.GV$OB_TRANSACTION_PARTICIPANTS(SESSION_ID、CTX_CREATE_TIME)
//	行锁等待  oceanbase.__all_virtual_lock_wait_stat(等待方会话号 session_id、持锁方事务号 holder_trans_id;
//	          它的 block_session_id 在 4.2 上填的是等待方自己,不能用)
//	语句统计  oceanbase.GV$OB_PLAN_CACHE_PLAN_STAT(按 SQL_ID;QUERY_SQL 是首次执行的原文,可作 EXPLAIN 样本)
//	MemStore  oceanbase.GV$OB_MEMSTORE(写入内存接近冻结 / 上限时写入会变慢甚至被拒)
//
// 等锁的语句在 OceanBase 里进了等待队列,会话在 PROCESSLIST 里显示成 Sleep,所以"等锁会话"只能从锁图来。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"aegisdb/internal/apimsg"
)

const obSysSchemas = `('oceanbase','mysql','information_schema','__recyclebin','__public','sys')`

// obUnlimited:OceanBase 的 max_connections 默认 2147483647,等于不限
const obUnlimited = 1 << 30

func (in *inspector) oceanbase() error {
	s := in.snap
	rows, err := in.query(`SELECT VERSION() AS v`)
	if err != nil {
		return err
	}
	if len(rows) > 0 {
		s.Version = rows[0].s("v")
	}

	in.probe("connections", `SELECT COUNT(*) AS n, IFNULL(SUM(COMMAND <> 'Sleep'), 0) AS active FROM oceanbase.GV$OB_PROCESSLIST`,
		func(rows []row) {
			if len(rows) > 0 {
				s.Connections, s.ActiveSessions = rows[0].ip("n"), rows[0].ip("active")
			}
		})

	in.probe("variables", `SHOW VARIABLES WHERE Variable_name IN ('max_connections','read_only')`, func(rows []row) {
		for _, r := range rows {
			switch strings.ToLower(r.s("variable_name")) {
			case "max_connections":
				if v := r.i("value"); v > 0 && v < obUnlimited {
					s.MaxConnections = r.ip("value")
				}
			case "read_only":
				ro := strings.EqualFold(r.s("value"), "ON") || r.s("value") == "1"
				s.ReadOnly = &ro
			}
		}
	})

	slow := strconv.Itoa(inspectSlowSec)
	in.probe("processlist", `SELECT ID AS id, IFNULL(DB,'') AS db, COMMAND AS command, TIME AS secs, IFNULL(STATE,'') AS state,
		LEFT(IFNULL(INFO,''), `+strconv.Itoa(inspectSQLMax)+`) AS info
		FROM oceanbase.GV$OB_PROCESSLIST
		WHERE COMMAND <> 'Sleep' AND TIME >= `+slow+` AND ID <> CONNECTION_ID()
		ORDER BY TIME DESC LIMIT 20`, func(rows []row) {
		for _, r := range rows {
			s.Sessions = append(s.Sessions, InspectSession{Kind: "query", ID: r.s("id"), DB: r.s("db"),
				State: strings.TrimSpace(r.s("command") + " " + r.s("state")), Seconds: r.i("secs"), SQL: r.s("info")})
		}
	})

	// 长事务:参与者上下文建了多久;会话此刻没在跑语句就是"事务中空闲"
	in.probe("transactions", `SELECT t.SESSION_ID AS id, IFNULL(p.DB,'') AS db, IFNULL(p.COMMAND,'') AS command,
		TIMESTAMPDIFF(SECOND, MIN(t.CTX_CREATE_TIME), NOW()) AS secs,
		LEFT(IFNULL(MAX(p.INFO),''), `+strconv.Itoa(inspectSQLMax)+`) AS info
		FROM oceanbase.GV$OB_TRANSACTION_PARTICIPANTS t
		JOIN oceanbase.GV$OB_PROCESSLIST p ON p.ID = t.SESSION_ID
		GROUP BY t.SESSION_ID, p.DB, p.COMMAND
		HAVING secs >= `+slow+`
		ORDER BY secs DESC LIMIT 40`, func(rows []row) {
		for _, r := range rows {
			kind := "trx"
			if r.s("command") == "Sleep" {
				kind = "idle-trx"
			}
			s.Sessions = append(s.Sessions, InspectSession{Kind: kind, ID: r.s("id"), DB: r.s("db"), State: r.s("command"),
				Seconds: r.i("secs"), SQL: r.s("info")})
		}
	})

	in.obLockGraph()
	in.blockedFromGraph()

	in.probe("memstore", `SELECT SUM(MEMSTORE_USED) AS used, SUM(FREEZE_TRIGGER) AS trig, SUM(MEMSTORE_LIMIT) AS lim FROM oceanbase.GV$OB_MEMSTORE`,
		func(rows []row) {
			if len(rows) == 0 || rows[0].f("lim") <= 0 {
				return
			}
			used, lim := rows[0].f("used"), rows[0].f("lim")
			pct := used * 100 / lim
			detail := fmt.Sprintf("MemStore 已用 %.0f%%(上限 %s)", pct, obBytes(lim))
			switch {
			case pct >= 90:
				in.health("critical", "storage", "MemStore 接近上限,写入将被限流或拒绝", "", detail+",检查转储 / 合并是否跟得上")
			case pct >= 75:
				in.health("warning", "storage", "MemStore 使用率偏高", "", detail)
			}
		})

	in.probe("tables", `SELECT TABLE_SCHEMA AS sch, TABLE_NAME AS name, IFNULL(TABLE_ROWS,0) AS n,
		IFNULL(DATA_LENGTH,0)+IFNULL(INDEX_LENGTH,0) AS bytes
		FROM information_schema.TABLES
		WHERE LOWER(TABLE_SCHEMA) NOT IN `+obSysSchemas+` AND TABLE_TYPE = 'BASE TABLE'
		ORDER BY bytes DESC LIMIT 10`, func(rows []row) {
		for _, r := range rows {
			s.Tables = append(s.Tables, InspectTable{Schema: r.s("sch"), Name: r.s("name"), Rows: r.i("n"), Bytes: r.i("bytes")})
		}
	})

	in.probe("no_primary_key", `SELECT t.TABLE_SCHEMA AS sch, t.TABLE_NAME AS name
		FROM information_schema.TABLES t
		LEFT JOIN information_schema.TABLE_CONSTRAINTS c
		  ON c.TABLE_SCHEMA = t.TABLE_SCHEMA AND c.TABLE_NAME = t.TABLE_NAME AND c.CONSTRAINT_TYPE = 'PRIMARY KEY'
		WHERE t.TABLE_TYPE = 'BASE TABLE' AND LOWER(t.TABLE_SCHEMA) NOT IN `+obSysSchemas+` AND c.CONSTRAINT_NAME IS NULL
		ORDER BY 1, 2 LIMIT `+strconv.Itoa(inspectNoPKMax+1), func(rows []row) {
		in.noPK(rows)
	})

	// 计划缓存里的语句统计:按 SQL_ID 合并各节点;只看 DML,去掉内部表上的语句。ELAPSED_TIME 单位微秒。
	in.probe("plan_cache", `SELECT SQL_ID AS dg, LEFT(MAX(STATEMENT), `+strconv.Itoa(inspectSQLMax)+`) AS q,
		SUM(EXECUTIONS) AS calls, SUM(ELAPSED_TIME)/1000000 AS total_s,
		SUM(ELAPSED_TIME)/GREATEST(SUM(EXECUTIONS),1)/1000 AS avg_ms, SUM(ROWS_PROCESSED) AS n
		FROM oceanbase.GV$OB_PLAN_CACHE_PLAN_STAT
		WHERE LOWER(LEFT(LTRIM(STATEMENT), 6)) IN ('select','insert','update','delete','replac')
		  AND LOWER(STATEMENT) NOT LIKE '%oceanbase.%' AND LOWER(STATEMENT) NOT LIKE '%information_schema%'
		GROUP BY SQL_ID ORDER BY SUM(ELAPSED_TIME) DESC LIMIT 10`, func(rows []row) {
		for _, r := range rows {
			s.TopSQL = append(s.TopSQL, InspectStmt{Digest: r.s("dg"), SQL: r.s("q"), Calls: r.i("calls"),
				TotalSec: r.f("total_s"), AvgMs: r.f("avg_ms"), Rows: r.i("n")})
		}
	})
	return nil
}

func obBytes(v float64) string {
	switch {
	case v >= 1<<30:
		return fmt.Sprintf("%.1f GB", v/(1<<30))
	case v >= 1<<20:
		return fmt.Sprintf("%.0f MB", v/(1<<20))
	}
	return fmt.Sprintf("%.0f B", v)
}

// obLockGraph:行锁等待。等待方会话号直接给出;持锁方按它的事务号在 PROCESSLIST 里找会话。
func (in *inspector) obLockGraph() {
	in.probe("lock_wait_stat", `SELECT w.session_id AS w, p.ID AS b, w.time_after_recv/1000000 AS s, IFNULL(w.lock_mode,'') AS mode,
		IFNULL(CONCAT(l.DATABASE_NAME, '.', l.TABLE_NAME), '') AS obj
		FROM oceanbase.__all_virtual_lock_wait_stat w
		JOIN oceanbase.GV$OB_PROCESSLIST p ON p.TRANS_ID = w.holder_trans_id AND p.TRANS_ID <> 0
		LEFT JOIN oceanbase.DBA_OB_TABLE_LOCATIONS l ON l.TABLET_ID = w.tablet_id
		LIMIT 500`, func(rows []row) {
		for _, r := range rows {
			in.addEdge(InspectLockEdge{Waiter: r.s("w"), Blocker: r.s("b"), WaitSec: r.i("s"), LockMode: r.s("mode"), Object: r.s("obj"), Kind: "row"})
		}
	})
	ids := in.lockPIDs()
	if len(ids) == 0 {
		return
	}
	in.probe("lock_sessions", `SELECT p.ID AS id, IFNULL(p.USER,'') AS u, IFNULL(p.HOST,'') AS h, IFNULL(p.DB,'') AS db,
		IFNULL(p.COMMAND,'') AS st, IFNULL(p.TIME,0) AS qs,
		IFNULL((SELECT TIMESTAMPDIFF(SECOND, MIN(t.CTX_CREATE_TIME), NOW()) FROM oceanbase.GV$OB_TRANSACTION_PARTICIPANTS t WHERE t.SESSION_ID = p.ID), 0) AS ts,
		LEFT(IFNULL(p.INFO,''), `+strconv.Itoa(inspectSQLMax)+`) AS q
		FROM oceanbase.GV$OB_PROCESSLIST p WHERE p.ID IN (`+strings.Join(ids, ",")+`)`, func(rows []row) {
		for _, r := range rows {
			st := r.s("st")
			if st == "Sleep" && r.i("ts") > 0 {
				st = "idle in transaction"
			}
			in.snap.LockNodes = append(in.snap.LockNodes, InspectLockNode{ID: r.s("id"), User: r.s("u"), Client: clientHost(r.s("h")),
				DB: r.s("db"), State: st, TrxSec: r.i("ts"), QuerySec: r.i("qs"), SQL: r.s("q")})
		}
	})
}

// obSessionLookup:会话指纹的兜底查询(会话不在锁图上时)。id 已校验是整数。
func obSessionLookup(id string) string {
	return `SELECT p.ID AS id, IFNULL(p.USER,'') AS u, IFNULL(p.HOST,'') AS h, IFNULL(p.DB,'') AS db, IFNULL(p.COMMAND,'') AS st,
		IFNULL((SELECT TIMESTAMPDIFF(SECOND, MIN(t.CTX_CREATE_TIME), NOW()) FROM oceanbase.GV$OB_TRANSACTION_PARTICIPANTS t WHERE t.SESSION_ID = p.ID), 0) AS ts
		FROM oceanbase.GV$OB_PROCESSLIST p WHERE p.ID = ` + id
}

// explainOceanBase:样本是计划缓存里该 SQL_ID 首次执行的原文;EXPLAIN FORMAT=JSON 是一棵 CHILD_n 嵌套的树。
func explainOceanBase(ctx context.Context, c *sql.Conn, digest string) (*ExplainResult, error) {
	var sample sql.NullString
	err := c.QueryRowContext(ctx, `SELECT QUERY_SQL FROM oceanbase.GV$OB_PLAN_CACHE_PLAN_STAT
		WHERE SQL_ID = ? AND IFNULL(QUERY_SQL,'') <> '' LIMIT 1`, digest).Scan(&sample)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrExplainNoSample
	}
	if err != nil {
		return nil, err
	}
	res := &ExplainResult{SQL: sample.String}
	if !isPlainSelect(sample.String) {
		return nil, ErrExplainNotSelect
	}
	if _, err := c.ExecContext(ctx, "START TRANSACTION READ ONLY"); err != nil {
		return nil, err
	}
	defer c.ExecContext(context.Background(), "ROLLBACK") //nolint:errcheck
	rows, err := c.QueryContext(ctx, "EXPLAIN FORMAT=JSON "+sample.String)
	if err != nil {
		return nil, apimsg.Errorf("取执行计划失败(样本语句可能被截断):%w", err)
	}
	var b strings.Builder
	for rows.Next() {
		var line sql.NullString
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			return nil, err
		}
		b.WriteString(line.String)
		b.WriteByte('\n')
	}
	rows.Close()
	var doc map[string]any
	if err := json.Unmarshal([]byte(b.String()), &doc); err != nil {
		return nil, fmt.Errorf("unexpected EXPLAIN output: %w", err)
	}
	res.Plan = obPlan(doc)
	markAmplification(res.Plan)
	return res, nil
}

func obPlan(m map[string]any) *PlanNode {
	if m == nil {
		return nil
	}
	op := strings.TrimSpace(fmt.Sprint(m["OPERATOR"]))
	n := &PlanNode{Op: op, Rows: num(m["EST.ROWS"]), Cost: num(m["EST.TIME(us)"])}
	if name, _ := m["NAME"].(string); name != "" {
		n.Table = name
	}
	var conds []string
	for _, k := range []string{"filter", "access", "range_key", "range", "equal_conds", "other_conds"} {
		if v, ok := m[k].(string); ok && v != "" {
			conds = append(conds, v)
		}
	}
	n.Detail = strings.Join(conds, "; ")
	switch {
	case strings.Contains(op, "TABLE FULL SCAN"):
		n.Warn = append(n.Warn, "full-scan")
	case strings.Contains(op, "INDEX FULL SCAN"):
		n.Warn = append(n.Warn, "full-index-scan")
	}
	if strings.HasPrefix(op, "SORT") {
		n.Warn = append(n.Warn, "filesort")
	}
	for i := 1; ; i++ {
		c, ok := m["CHILD_"+strconv.Itoa(i)].(map[string]any)
		if !ok {
			break
		}
		n.Children = append(n.Children, obPlan(c))
	}
	return n
}
