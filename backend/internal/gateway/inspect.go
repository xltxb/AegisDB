package gateway

// 巡检采集器(.scratch/db-inspect):读系统视图,拿一份实例运行状态的快照。
//
// 只读:只查 information_schema / performance_schema / pg_stat_* 这类系统视图,不碰业务表。
//
// 每一项探查独立超时、独立失败:巡检账号常常只有部分权限(没有 PROCESS、读不到 performance_schema、
// 没装 pg_stat_statements),一项读不到只记在 Skipped 里,其余照常采 —— 一份缺两项的报告比没有报告有用。
// 只有第一项(版本)失败才算整次失败:那说明根本没连上。
//
// 快照里的 SQL 文本是原样的(会话里正在跑的语句可能带着业务数据),由 service 层在落报告、发给模型
// 之前统一抹掉字面量(ai.Sanitize)。

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/engines"
	"aegisdb/internal/model"
)

// InspectSnapshot 是一次采集的结果。数值拿不到时为 nil / 空。
type InspectSnapshot struct {
	Family    string `json:"family"`  // 协议家族:mysql | postgres | …
	Dialect   string `json:"dialect"` // 采集方言(inspect_dialect.go):mysql | postgres | tidb | oceanbase | …
	Version   string `json:"version"`
	UptimeSec *int64 `json:"uptimeSec,omitempty"`
	ReadOnly  *bool  `json:"readOnly,omitempty"` // MySQL read_only / PG 处于恢复(备库)

	Connections    *int64   `json:"connections,omitempty"`
	MaxConnections *int64   `json:"maxConnections,omitempty"`
	ActiveSessions *int64   `json:"activeSessions,omitempty"`
	CacheHitPct    *float64 `json:"cacheHitPct,omitempty"` // InnoDB 缓冲池 / PG shared buffers 命中率
	SlowQueries    *int64   `json:"slowQueries,omitempty"` // MySQL Slow_queries(启动以来累计)

	// PG:事务号年龄最大的库
	XIDAge   *int64 `json:"xidAge,omitempty"`
	XIDAgeDB string `json:"xidAgeDb,omitempty"`

	Sessions   []InspectSession `json:"sessions"`   // 长查询、长事务、事务中空闲
	Blocked    []InspectSession `json:"blocked"`    // 在等锁的会话
	Replicas   []InspectReplica `json:"replicas"`   // 复制链路
	Tables     []InspectTable   `json:"tables"`     // 最大的表
	DeadTuples []InspectTable   `json:"deadTuples"` // PG:死元组比例高的表
	NoPKTables []string         `json:"noPkTables"` // 无主键的表(最多 50 张)
	NoPKMore   bool             `json:"noPkMore"`   // 还有更多
	TopSQL     []InspectStmt    `json:"topSql"`     // 累计耗时最多的语句
	Databases  []InspectTable   `json:"databases"`  // PG:各库大小(Name = 库名)
	Skipped    []InspectSkipped `json:"skipped"`    // 没采到的项
	// 锁等待图(.scratch/ai-incident):边是"等待者 → 阻塞者",节点是图上每个会话的详情。
	// 诊断详情页据此画锁阻塞树。行锁与元数据锁(MySQL MDL)都在里面,Object 说锁的是什么。
	LockEdges []InspectLockEdge `json:"lockEdges"`
	LockNodes []InspectLockNode `json:"lockNodes"`
	// Health:引擎特有的健康结论(见 InspectHealth),规则层原样列进问题清单
	// KillScope:止血对象怎么定(见 KillScopeRunaway):没有锁图的引擎按"失控操作"
	KillScope   string          `json:"killScope,omitempty"`
	Health      []InspectHealth `json:"health,omitempty"`
	CollectedAt time.Time       `json:"collectedAt"` //
	TookMs      int64           `json:"tookMs"`
}

// InspectSession 是一个值得注意的会话。Kind:query 长查询 / trx 长事务 / idle-trx 事务中空闲 / lock-wait 等锁。
type InspectSession struct {
	Kind     string `json:"kind"`
	ID       string `json:"id"`
	DB       string `json:"db,omitempty"`
	State    string `json:"state,omitempty"`
	Seconds  int64  `json:"seconds"`
	SQL      string `json:"sql,omitempty"`
	Blockers string `json:"blockers,omitempty"` // PG:阻塞它的会话
	Rows     int64  `json:"rows,omitempty"`     // MySQL 长事务改过的行数
}

// InspectLockEdge:Waiter 在等 Blocker 手里的锁。
type InspectLockEdge struct {
	Waiter   string `json:"waiter"`
	Blocker  string `json:"blocker"`
	WaitSec  int64  `json:"waitSec"`
	LockMode string `json:"lockMode,omitempty"` // X,REC_NOT_GAP / ExclusiveLock / SHARED_UPGRADABLE …
	Object   string `json:"object,omitempty"`   // 库.表(MySQL)/ 关系名或锁类型(PG)
	Kind     string `json:"kind,omitempty"`     // row 行锁 / mdl 元数据锁 / ""(PG 不区分)
}

// InspectLockNode 是锁等待图上一个会话的详情。Client 只进快照与页面,**不发给模型**。
type InspectLockNode struct {
	ID        string `json:"id"`
	User      string `json:"user,omitempty"`
	Client    string `json:"client,omitempty"`
	DB        string `json:"db,omitempty"`
	State     string `json:"state,omitempty"`
	TrxSec    int64  `json:"trxSec"`              // 事务已开了多久(没有事务为 0)
	QuerySec  int64  `json:"querySec"`            // 当前语句 / 状态持续多久
	WaitEvent string `json:"waitEvent,omitempty"` // PG wait_event_type:wait_event
	SQL       string `json:"sql,omitempty"`
	// System:系统线程、复制线程、后台进程 —— 不能被当作止血对象(二期按它挡 Kill)。
	System bool `json:"system,omitempty"`
}

// InspectReplica 是一条复制链路。本机是从库时是它的上游(MySQL 通道 / PG wal receiver);
// PG 主库上是它的下游(pg_stat_replication)。
type InspectReplica struct {
	Name       string `json:"name"`
	Role       string `json:"role"` // replica(本机是从库) | downstream(本机是主库)
	IORunning  bool   `json:"ioRunning"`
	SQLRunning bool   `json:"sqlRunning"`
	LagSec     *int64 `json:"lagSec,omitempty"`
	LastError  string `json:"lastError,omitempty"`
}

// InspectTable 是一张表(或一个库)。
type InspectTable struct {
	Schema     string `json:"schema,omitempty"`
	Name       string `json:"name"`
	Rows       int64  `json:"rows"`
	Bytes      int64  `json:"bytes"`
	FreeOrDead int64  `json:"freeOrDead,omitempty"` // MySQL DATA_FREE(字节) / PG 死元组数
}

// InspectStmt 是一条语句的累计统计(MySQL 语句摘要 / pg_stat_statements)。
type InspectStmt struct {
	// Digest:MySQL 语句摘要的 DIGEST / PG 的 queryid —— 按需 EXPLAIN 时据此回库取样本语句,
	// 快照本身只存抹过字面量的文本。
	Digest     string  `json:"digest,omitempty"`
	DB         string  `json:"db,omitempty"`
	SQL        string  `json:"sql"`
	Calls      int64   `json:"calls"`
	TotalSec   float64 `json:"totalSec"`
	AvgMs      float64 `json:"avgMs"`
	Rows       int64   `json:"rows"`                 // MySQL 扫描行 / PG 返回行
	NoIndexUse int64   `json:"noIndexUse,omitempty"` // MySQL:没用索引的次数
}

// InspectSkipped 是一项没采到的探查。
type InspectSkipped struct {
	Probe string `json:"probe"`
	Error string `json:"error"`
}

// 采集的时限:每项探查 10 秒,整次 90 秒。超过的只算那一项没采到。
const (
	inspectProbeTimeout = 10 * time.Second
	inspectTotalTimeout = 90 * time.Second
	inspectSQLMax       = 2000
	inspectNoPKMax      = 50
)

// inspectSlowSec 是长查询 / 长事务的门槛(秒)。变量只为测试能调小。
var inspectSlowSec = 60

// SupportsInspect:连接的引擎有没有巡检采集器。
func SupportsInspect(conn *model.Connection) bool {
	return conn != nil && engines.Resolve(conn.Engine).Supports(engines.FeatInspect) && inspectDialect(conn.Engine) != ""
}

// RealInspect 采一份快照。连接中途被断开时换新连接重试一次(与元数据读取同一规则)。
func RealInspect(ctx context.Context, conn *model.Connection) (*InspectSnapshot, error) {
	if err := RequireFeature(conn, engines.FeatInspect); err != nil {
		return nil, err
	}
	if !SupportsInspect(conn) {
		return nil, FeatureErr(conn.Engine, engines.FeatInspect)
	}
	if !RealExecSupported(conn) {
		return nil, apimsg.Errorf("实例未配置真实执行凭据,无法巡检")
	}
	switch inspectDialect(conn.Engine) {
	case dialectMongo:
		return mongoInspect(ctx, conn)
	case dialectRedis:
		return redisInspect(ctx, conn)
	}
	return retryBrokenConn(conn, func() (*InspectSnapshot, error) { return realInspectOnce(ctx, conn) })
}

func realInspectOnce(parent context.Context, conn *model.Connection) (*InspectSnapshot, error) {
	db, release, err := openConn(conn)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(parent, inspectTotalTimeout)
	defer cancel()
	started := time.Now()
	in := &inspector{ctx: ctx, db: db, snap: newSnapshot(conn, started)}
	switch in.snap.Dialect {
	case dialectMySQL:
		err = in.mysql()
	case dialectPostgres:
		err = in.postgres()
	case dialectTiDB:
		err = in.tidb()
	case dialectOceanBase:
		err = in.oceanbase()
	case dialectMSSQL:
		err = in.mssql()
	case dialectOracle:
		err = in.oracle()
	default:
		err = FeatureErr(conn.Engine, engines.FeatInspect)
	}
	if err != nil {
		return nil, err
	}
	in.snap.TookMs = time.Since(started).Milliseconds()
	return in.snap, nil
}

// newSnapshot 是一份空快照(列表都是空数组而不是 null,页面与模型都按数组读)。
func newSnapshot(conn *model.Connection, at time.Time) *InspectSnapshot {
	return &InspectSnapshot{
		Family: engineFamily(conn.Engine), Dialect: inspectDialect(conn.Engine), CollectedAt: at,
		Sessions: []InspectSession{}, Blocked: []InspectSession{}, Replicas: []InspectReplica{},
		Tables: []InspectTable{}, DeadTuples: []InspectTable{}, NoPKTables: []string{}, TopSQL: []InspectStmt{},
		Databases: []InspectTable{}, Skipped: []InspectSkipped{}, LockEdges: []InspectLockEdge{}, LockNodes: []InspectLockNode{},
	}
}

// inspector 跑一项项探查;rows 是一项探查拿回的结果,列名一律小写。
type inspector struct {
	ctx  context.Context
	db   *sql.DB
	snap *InspectSnapshot
}

type row map[string]sql.NullString

func (r row) s(k string) string { return r[k].String }
func (r row) i(k string) int64 {
	v, _ := strconv.ParseFloat(strings.TrimSpace(r[k].String), 64)
	return int64(v)
}
func (r row) f(k string) float64 {
	v, _ := strconv.ParseFloat(strings.TrimSpace(r[k].String), 64)
	return v
}
func (r row) ip(k string) *int64 {
	if !r[k].Valid || strings.TrimSpace(r[k].String) == "" {
		return nil
	}
	v := r.i(k)
	return &v
}

func (in *inspector) query(q string, args ...any) ([]row, error) {
	ctx, cancel := context.WithTimeout(in.ctx, inspectProbeTimeout)
	defer cancel()
	rs, err := in.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	cols, err := rs.Columns()
	if err != nil {
		return nil, err
	}
	var out []row
	for rs.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rs.Scan(ptrs...); err != nil {
			return nil, err
		}
		r := make(row, len(cols))
		for i, c := range cols {
			r[strings.ToLower(c)] = vals[i]
		}
		out = append(out, r)
	}
	return out, rs.Err()
}

// probe 跑一项可以失败的探查:失败记进 Skipped,不中断。
func (in *inspector) probe(name, q string, use func([]row)) {
	rows, err := in.query(q)
	if err != nil {
		in.snap.Skipped = append(in.snap.Skipped, InspectSkipped{Probe: name, Error: clipText(err.Error(), 300)})
		return
	}
	use(rows)
}

func clipText(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// ---- MySQL 系 ----

const mysqlSysSchemas = `('mysql','information_schema','performance_schema','sys')`

func (in *inspector) mysql() error {
	s := in.snap
	rows, err := in.query(`SELECT VERSION() AS v`)
	if err != nil {
		return err // 连版本都读不到:没连上
	}
	if len(rows) > 0 {
		s.Version = rows[0].s("v")
	}

	in.probe("status", `SHOW GLOBAL STATUS WHERE Variable_name IN
		('Uptime','Threads_connected','Threads_running','Slow_queries','Innodb_buffer_pool_read_requests','Innodb_buffer_pool_reads')`,
		func(rows []row) {
			kv := map[string]row{}
			for _, r := range rows {
				kv[strings.ToLower(r.s("variable_name"))] = r
			}
			if r, ok := kv["uptime"]; ok {
				s.UptimeSec = r.ip("value")
			}
			if r, ok := kv["threads_connected"]; ok {
				s.Connections = r.ip("value")
			}
			if r, ok := kv["threads_running"]; ok {
				s.ActiveSessions = r.ip("value")
			}
			if r, ok := kv["slow_queries"]; ok {
				s.SlowQueries = r.ip("value")
			}
			req, rd := kv["innodb_buffer_pool_read_requests"], kv["innodb_buffer_pool_reads"]
			if req != nil && rd != nil && req.f("value") > 0 {
				hit := (1 - rd.f("value")/req.f("value")) * 100
				s.CacheHitPct = &hit
			}
		})

	in.probe("variables", `SHOW GLOBAL VARIABLES WHERE Variable_name IN ('max_connections','read_only')`, func(rows []row) {
		for _, r := range rows {
			switch strings.ToLower(r.s("variable_name")) {
			case "max_connections":
				s.MaxConnections = r.ip("value")
			case "read_only":
				ro := strings.EqualFold(r.s("value"), "ON") || r.s("value") == "1"
				s.ReadOnly = &ro
			}
		}
	})

	in.probe("processlist", `SELECT ID AS id, IFNULL(DB,'') AS db, COMMAND AS command, TIME AS secs, IFNULL(STATE,'') AS state,
		LEFT(IFNULL(INFO,''), `+strconv.Itoa(inspectSQLMax)+`) AS info
		FROM information_schema.PROCESSLIST
		WHERE COMMAND NOT IN ('Sleep','Daemon','Binlog Dump','Binlog Dump GTID','Connect') AND TIME >= `+strconv.Itoa(inspectSlowSec)+`
		  AND ID <> CONNECTION_ID() AND IFNULL(USER,'') NOT IN ('system user','event_scheduler')
		ORDER BY TIME DESC LIMIT 20`, func(rows []row) {
		for _, r := range rows {
			s.Sessions = append(s.Sessions, InspectSession{Kind: "query", ID: r.s("id"), DB: r.s("db"),
				State: strings.TrimSpace(r.s("command") + " " + r.s("state")), Seconds: r.i("secs"), SQL: r.s("info")})
		}
	})

	in.probe("innodb_trx", `SELECT trx_mysql_thread_id AS id, TIMESTAMPDIFF(SECOND, trx_started, NOW()) AS secs,
		trx_state AS state, LEFT(IFNULL(trx_query,''), `+strconv.Itoa(inspectSQLMax)+`) AS info, trx_rows_modified AS n,
		IFNULL(TIMESTAMPDIFF(SECOND, trx_wait_started, NOW()), 0) AS waits
		FROM information_schema.INNODB_TRX
		WHERE trx_started < NOW() - INTERVAL `+strconv.Itoa(inspectSlowSec)+` SECOND OR trx_state = 'LOCK WAIT'
		ORDER BY trx_started LIMIT 40`, func(rows []row) {
		for _, r := range rows {
			if r.s("state") == "LOCK WAIT" {
				s.Blocked = append(s.Blocked, InspectSession{Kind: "lock-wait", ID: r.s("id"), State: r.s("state"),
					Seconds: r.i("waits"), SQL: r.s("info")})
			}
			if r.i("secs") >= int64(inspectSlowSec) {
				s.Sessions = append(s.Sessions, InspectSession{Kind: "trx", ID: r.s("id"), State: r.s("state"),
					Seconds: r.i("secs"), SQL: r.s("info"), Rows: r.i("n")})
			}
		}
	})

	in.mysqlLockGraph()
	in.mysqlReplicas()

	in.probe("tables", `SELECT TABLE_SCHEMA AS sch, TABLE_NAME AS name, IFNULL(TABLE_ROWS,0) AS n,
		IFNULL(DATA_LENGTH,0)+IFNULL(INDEX_LENGTH,0) AS bytes, IFNULL(DATA_FREE,0) AS free
		FROM information_schema.TABLES
		WHERE TABLE_SCHEMA NOT IN `+mysqlSysSchemas+` AND TABLE_TYPE = 'BASE TABLE'
		ORDER BY bytes DESC LIMIT 10`, func(rows []row) {
		for _, r := range rows {
			s.Tables = append(s.Tables, InspectTable{Schema: r.s("sch"), Name: r.s("name"), Rows: r.i("n"), Bytes: r.i("bytes"), FreeOrDead: r.i("free")})
		}
	})

	in.probe("no_primary_key", `SELECT t.TABLE_SCHEMA AS sch, t.TABLE_NAME AS name
		FROM information_schema.TABLES t
		LEFT JOIN information_schema.TABLE_CONSTRAINTS c
		  ON c.TABLE_SCHEMA = t.TABLE_SCHEMA AND c.TABLE_NAME = t.TABLE_NAME AND c.CONSTRAINT_TYPE = 'PRIMARY KEY'
		WHERE t.TABLE_TYPE = 'BASE TABLE' AND t.TABLE_SCHEMA NOT IN `+mysqlSysSchemas+` AND c.CONSTRAINT_NAME IS NULL
		ORDER BY 1, 2 LIMIT `+strconv.Itoa(inspectNoPKMax+1), func(rows []row) {
		in.noPK(rows)
	})

	in.probe("statement_digest", `SELECT IFNULL(DIGEST,'') AS dg, IFNULL(SCHEMA_NAME,'') AS db, LEFT(DIGEST_TEXT, `+strconv.Itoa(inspectSQLMax)+`) AS q,
		COUNT_STAR AS calls, SUM_TIMER_WAIT/1000000000000 AS total_s, AVG_TIMER_WAIT/1000000000 AS avg_ms,
		SUM_ROWS_EXAMINED AS n, SUM_NO_INDEX_USED AS noidx
		FROM performance_schema.events_statements_summary_by_digest
		WHERE DIGEST_TEXT IS NOT NULL AND IFNULL(SCHEMA_NAME,'') NOT IN `+mysqlSysSchemas+`
		ORDER BY SUM_TIMER_WAIT DESC LIMIT 10`, func(rows []row) {
		for _, r := range rows {
			s.TopSQL = append(s.TopSQL, InspectStmt{Digest: r.s("dg"), DB: r.s("db"), SQL: r.s("q"), Calls: r.i("calls"),
				TotalSec: r.f("total_s"), AvgMs: r.f("avg_ms"), Rows: r.i("n"), NoIndexUse: r.i("noidx")})
		}
	})
	return nil
}

// mysqlReplicas:SHOW REPLICA STATUS(8.0.22+),老版本与 MariaDB 用 SHOW SLAVE STATUS。列名两套都认。
func (in *inspector) mysqlReplicas() {
	rows, err := in.query(`SHOW REPLICA STATUS`)
	if err != nil {
		var err2 error
		rows, err2 = in.query(`SHOW SLAVE STATUS`)
		if err2 != nil {
			in.snap.Skipped = append(in.snap.Skipped, InspectSkipped{Probe: "replica_status", Error: clipText(err2.Error(), 300)})
			return
		}
	}
	pick := func(r row, keys ...string) sql.NullString {
		for _, k := range keys {
			if v, ok := r[k]; ok {
				return v
			}
		}
		return sql.NullString{}
	}
	for _, r := range rows {
		rep := InspectReplica{Role: "replica"}
		// 只记通道名,不记上游地址:快照会进报告、发给模型,地址不该跟着出去
		rep.Name = pick(r, "channel_name", "connection_name").String
		if rep.Name == "" {
			rep.Name = "default"
		}
		rep.IORunning = strings.EqualFold(pick(r, "replica_io_running", "slave_io_running").String, "Yes")
		rep.SQLRunning = strings.EqualFold(pick(r, "replica_sql_running", "slave_sql_running").String, "Yes")
		if lag := pick(r, "seconds_behind_source", "seconds_behind_master"); lag.Valid && lag.String != "" {
			v, _ := strconv.ParseInt(lag.String, 10, 64)
			rep.LagSec = &v
		}
		for _, k := range []string{"last_sql_error", "last_io_error", "last_error"} {
			if e := r.s(k); e != "" {
				rep.LastError = clipText(e, 300)
				break
			}
		}
		in.snap.Replicas = append(in.snap.Replicas, rep)
	}
}

func (in *inspector) noPK(rows []row) {
	for i, r := range rows {
		if i >= inspectNoPKMax {
			in.snap.NoPKMore = true
			break
		}
		name := r.s("name")
		if sch := r.s("sch"); sch != "" {
			name = sch + "." + name
		}
		in.snap.NoPKTables = append(in.snap.NoPKTables, name)
	}
}

// ---- PostgreSQL 系 ----

func (in *inspector) postgres() error {
	s := in.snap
	rows, err := in.query(`SELECT current_setting('server_version') AS v`)
	if err != nil {
		return err
	}
	if len(rows) > 0 {
		s.Version = rows[0].s("v")
	}

	in.probe("uptime", `SELECT EXTRACT(EPOCH FROM now() - pg_postmaster_start_time())::bigint AS up, pg_is_in_recovery() AS rec`,
		func(rows []row) {
			if len(rows) > 0 {
				s.UptimeSec = rows[0].ip("up")
				rec := rows[0].s("rec") == "true" || rows[0].s("rec") == "t"
				s.ReadOnly = &rec
			}
		})

	in.probe("connections", `SELECT count(*) AS n, count(*) FILTER (WHERE state = 'active') AS active,
		(SELECT setting::bigint FROM pg_settings WHERE name = 'max_connections') AS max
		FROM pg_stat_activity WHERE backend_type = 'client backend'`, func(rows []row) {
		if len(rows) > 0 {
			s.Connections, s.ActiveSessions, s.MaxConnections = rows[0].ip("n"), rows[0].ip("active"), rows[0].ip("max")
		}
	})

	slow := strconv.Itoa(inspectSlowSec)
	in.probe("activity", `SELECT pid AS id, COALESCE(datname,'') AS db, COALESCE(state,'') AS state,
		COALESCE(EXTRACT(EPOCH FROM now() - query_start)::bigint, 0) AS q_s,
		COALESCE(EXTRACT(EPOCH FROM now() - xact_start)::bigint, 0) AS x_s,
		COALESCE(EXTRACT(EPOCH FROM now() - state_change)::bigint, 0) AS st_s,
		LEFT(COALESCE(query,''), `+strconv.Itoa(inspectSQLMax)+`) AS q
		FROM pg_stat_activity
		WHERE pid <> pg_backend_pid() AND backend_type = 'client backend' AND (
		  (state = 'active' AND query_start < now() - interval '`+slow+` seconds') OR
		  (state LIKE 'idle in transaction%' AND state_change < now() - interval '`+slow+` seconds') OR
		  (state <> 'idle' AND xact_start < now() - interval '`+slow+` seconds'))
		ORDER BY xact_start NULLS LAST LIMIT 20`, func(rows []row) {
		for _, r := range rows {
			st := r.s("state")
			sess := InspectSession{ID: r.s("id"), DB: r.s("db"), State: st, SQL: r.s("q")}
			switch {
			case strings.HasPrefix(st, "idle in transaction"):
				sess.Kind, sess.Seconds = "idle-trx", r.i("st_s")
			case st == "active" && r.i("q_s") >= int64(inspectSlowSec):
				sess.Kind, sess.Seconds = "query", r.i("q_s")
			default:
				sess.Kind, sess.Seconds = "trx", r.i("x_s")
			}
			s.Sessions = append(s.Sessions, sess)
		}
	})

	in.probe("blocking", `SELECT pid AS id, COALESCE(datname,'') AS db, array_to_string(pg_blocking_pids(pid), ',') AS blockers,
		COALESCE(EXTRACT(EPOCH FROM now() - query_start)::bigint, 0) AS secs,
		LEFT(COALESCE(query,''), `+strconv.Itoa(inspectSQLMax)+`) AS q
		FROM pg_stat_activity WHERE cardinality(pg_blocking_pids(pid)) > 0
		ORDER BY query_start LIMIT 20`, func(rows []row) {
		for _, r := range rows {
			s.Blocked = append(s.Blocked, InspectSession{Kind: "lock-wait", ID: r.s("id"), DB: r.s("db"),
				Seconds: r.i("secs"), SQL: r.s("q"), Blockers: r.s("blockers")})
		}
	})

	in.pgLockGraph()

	in.probe("cache_hit", `SELECT sum(blks_hit)::float8 AS hit, sum(blks_read)::float8 AS rd FROM pg_stat_database`, func(rows []row) {
		if len(rows) > 0 && rows[0].f("hit")+rows[0].f("rd") > 0 {
			v := rows[0].f("hit") / (rows[0].f("hit") + rows[0].f("rd")) * 100
			s.CacheHitPct = &v
		}
	})

	in.probe("xid_age", `SELECT datname AS db, age(datfrozenxid)::bigint AS age FROM pg_database ORDER BY 2 DESC LIMIT 1`, func(rows []row) {
		if len(rows) > 0 {
			s.XIDAge, s.XIDAgeDB = rows[0].ip("age"), rows[0].s("db")
		}
	})

	in.probe("database_size", `SELECT datname AS name,
		CASE WHEN has_database_privilege(datname, 'CONNECT') THEN pg_database_size(datname) ELSE 0 END AS bytes
		FROM pg_database WHERE datallowconn ORDER BY 2 DESC LIMIT 10`, func(rows []row) {
		for _, r := range rows {
			s.Databases = append(s.Databases, InspectTable{Name: r.s("name"), Bytes: r.i("bytes")})
		}
	})

	// 本机是主库:下游的复制状态
	in.probe("replication", `SELECT COALESCE(NULLIF(application_name,''), 'walreceiver') AS name,
		COALESCE(state,'') AS state, EXTRACT(EPOCH FROM replay_lag)::bigint AS lag
		FROM pg_stat_replication`, func(rows []row) {
		for _, r := range rows {
			st := r.s("state")
			rep := InspectReplica{Name: strings.TrimSpace(r.s("name")), Role: "downstream",
				IORunning: st == "streaming" || st == "catchup", SQLRunning: st == "streaming", LagSec: r.ip("lag")}
			if st != "streaming" {
				rep.LastError = "state: " + st
			}
			s.Replicas = append(s.Replicas, rep)
		}
	})
	// 本机是备库:上游 wal receiver 与回放延迟
	if s.ReadOnly != nil && *s.ReadOnly {
		in.probe("wal_receiver", `SELECT COALESCE((SELECT status FROM pg_stat_wal_receiver LIMIT 1), '') AS status,
			COALESCE(EXTRACT(EPOCH FROM now() - pg_last_xact_replay_timestamp())::bigint, 0) AS lag`, func(rows []row) {
			if len(rows) == 0 {
				return
			}
			st := rows[0].s("status")
			rep := InspectReplica{Name: "wal receiver", Role: "replica", IORunning: st == "streaming", SQLRunning: true, LagSec: rows[0].ip("lag")}
			switch st {
			case "streaming":
			case "":
				rep.LastError = "wal receiver not running"
			default:
				rep.LastError = "wal receiver: " + st
			}
			s.Replicas = append(s.Replicas, rep)
		})
	}

	in.probe("tables", `SELECT schemaname AS sch, relname AS name, n_live_tup AS n, pg_total_relation_size(relid) AS bytes, n_dead_tup AS dead
		FROM pg_stat_user_tables ORDER BY 4 DESC LIMIT 10`, func(rows []row) {
		for _, r := range rows {
			s.Tables = append(s.Tables, InspectTable{Schema: r.s("sch"), Name: r.s("name"), Rows: r.i("n"), Bytes: r.i("bytes"), FreeOrDead: r.i("dead")})
		}
	})

	in.probe("dead_tuples", `SELECT schemaname AS sch, relname AS name, n_live_tup AS n, n_dead_tup AS dead
		FROM pg_stat_user_tables
		WHERE n_live_tup + n_dead_tup >= 10000 AND n_dead_tup > 0.2 * (n_live_tup + n_dead_tup)
		ORDER BY n_dead_tup DESC LIMIT 10`, func(rows []row) {
		for _, r := range rows {
			s.DeadTuples = append(s.DeadTuples, InspectTable{Schema: r.s("sch"), Name: r.s("name"), Rows: r.i("n"), FreeOrDead: r.i("dead")})
		}
	})

	in.probe("no_primary_key", `SELECT n.nspname AS sch, c.relname AS name
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r','p') AND n.nspname NOT IN ('pg_catalog','information_schema') AND n.nspname NOT LIKE 'pg_toast%'
		  AND NOT EXISTS (SELECT 1 FROM pg_inherits i WHERE i.inhrelid = c.oid)
		  AND NOT EXISTS (SELECT 1 FROM pg_constraint k WHERE k.conrelid = c.oid AND k.contype = 'p')
		ORDER BY 1, 2 LIMIT `+strconv.Itoa(inspectNoPKMax+1), func(rows []row) {
		in.noPK(rows)
	})

	// pg_stat_statements:装了才有;PG 13 起列名是 total_exec_time / mean_exec_time。
	if rows, err := in.query(`SELECT n.nspname AS sch FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace
		WHERE e.extname = 'pg_stat_statements'`); err == nil && len(rows) > 0 {
		view := quotePGIdent(rows[0].s("sch")) + ".pg_stat_statements"
		q := func(total, mean string) string {
			return `SELECT s.queryid::text AS dg, COALESCE(d.datname,'') AS db, LEFT(s.query, ` + strconv.Itoa(inspectSQLMax) + `) AS q, s.calls AS calls,
				s.` + total + `/1000 AS total_s, s.` + mean + ` AS avg_ms, s.rows AS n
				FROM ` + view + ` s LEFT JOIN pg_database d ON d.oid = s.dbid
				ORDER BY s.` + total + ` DESC LIMIT 10`
		}
		top, err := in.query(q("total_exec_time", "mean_exec_time"))
		if err != nil {
			top, err = in.query(q("total_time", "mean_time"))
		}
		if err != nil {
			s.Skipped = append(s.Skipped, InspectSkipped{Probe: "pg_stat_statements", Error: clipText(err.Error(), 300)})
		}
		for _, r := range top {
			s.TopSQL = append(s.TopSQL, InspectStmt{Digest: r.s("dg"), DB: r.s("db"), SQL: r.s("q"), Calls: r.i("calls"),
				TotalSec: r.f("total_s"), AvgMs: r.f("avg_ms"), Rows: r.i("n")})
		}
	} else {
		s.Skipped = append(s.Skipped, InspectSkipped{Probe: "pg_stat_statements", Error: "未安装 pg_stat_statements 扩展"})
	}
	return nil
}

func quotePGIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
