package gateway

// 诊断单二期止血(.scratch/ai-incident/PRD-phase2.md):动手前现场核对会话,再终止它。
//
// 终止整个会话(用户确认):MySQL KILL <id>、PG pg_terminate_backend(<pid>)。根阻塞源多是"事务中空闲",
// 只取消当前语句解不开它手里的锁;终止会话会回滚它未提交的事务。
//
// 语句由这里按会话号拼,只接受整数 —— 模型给的文本一个字也不进这条语句。

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/engines"
	"aegisdb/internal/model"
)

// SessionPrint 是某个会话"此刻"的指纹:动手前与快照里的那份比对。
type SessionPrint struct {
	Exists  bool   `json:"exists"`
	User    string `json:"user,omitempty"`
	Client  string `json:"client,omitempty"`
	DB      string `json:"db,omitempty"`
	State   string `json:"state,omitempty"`
	TrxSec  int64  `json:"trxSec"`
	System  bool   `json:"system,omitempty"`
	Blocked int    `json:"blocked"` // 此刻直接在等它的会话数
	// TakenAt 取指纹的时刻:TakenAt - TrxSec 就是事务开始时间,与快照的那个比
	TakenAt time.Time `json:"takenAt"`
	// Runaway:按"失控操作"核对(没有锁图的引擎,见 KillScopeRunaway):不要求它此刻还挡着人
	Runaway bool `json:"runaway,omitempty"`
}

// ErrBadSessionID:会话号不是正整数。
var ErrBadSessionID = errors.New("会话号不合法")

// oracleSessionRe:Oracle 的会话号是 "sid,serial#"(serial# 防止 sid 被复用后误杀)
var oracleSessionRe = regexp.MustCompile(`^([0-9]+),([0-9]+)$`)

// validSessionID 按方言校验会话号:Oracle 是 "sid,serial#",其余是正整数。
func validSessionID(engine, id string) error {
	id = strings.TrimSpace(id)
	if inspectDialect(engine) == dialectOracle {
		if !oracleSessionRe.MatchString(id) {
			return ErrBadSessionID
		}
		return nil
	}
	_, err := sessionID(id)
	return err
}

// NormalizeSessionTarget 从一段文本(模型给的 target 字段)里取出会话号:Oracle 取 "sid,serial#",其余取第一串数字。
// 取不到返回 ""。
func NormalizeSessionTarget(engine, raw string) string {
	if inspectDialect(engine) == dialectOracle {
		if m := oracleTargetRe.FindStringSubmatch(raw); m != nil {
			return m[1] + "," + m[2]
		}
		return ""
	}
	return digitsRe.FindString(raw)
}

var (
	oracleTargetRe = regexp.MustCompile(`([0-9]+)\s*,\s*([0-9]+)`)
	digitsRe       = regexp.MustCompile(`[0-9]+`)
)

func sessionID(id string) (uint64, error) {
	n, err := strconv.ParseUint(strings.TrimSpace(id), 10, 64)
	if err != nil || n == 0 {
		return 0, ErrBadSessionID
	}
	return n, nil
}

// KillStatement 是终止会话的语句。只由会话号拼出。
func KillStatement(engine, id string) (string, error) {
	switch inspectDialect(engine) {
	case dialectMongo:
		n, err := sessionID(id)
		if err != nil {
			return "", err
		}
		return "db.killOp(" + strconv.FormatUint(n, 10) + ")", nil
	case dialectRedis:
		n, err := sessionID(id)
		if err != nil {
			return "", err
		}
		return "CLIENT KILL ID " + strconv.FormatUint(n, 10), nil
	}
	if inspectDialect(engine) == dialectOracle {
		m := oracleSessionRe.FindStringSubmatch(strings.TrimSpace(id))
		if m == nil {
			return "", ErrBadSessionID
		}
		return "ALTER SYSTEM KILL SESSION '" + m[1] + "," + m[2] + "' IMMEDIATE", nil
	}
	n, err := sessionID(id)
	if err != nil {
		return "", err
	}
	switch inspectDialect(engine) {
	case dialectMySQL, dialectOceanBase, dialectMSSQL:
		return "KILL " + strconv.FormatUint(n, 10), nil
	case dialectTiDB:
		// TiDB 6.1 起连接号全局唯一(global kill),KILL 在任一 TiDB 节点上都能终止别的节点上的会话
		return "KILL " + strconv.FormatUint(n, 10), nil
	case dialectPostgres:
		return "SELECT pg_terminate_backend(" + strconv.FormatUint(n, 10) + ")", nil
	}
	return "", FeatureErr(engine, engines.FeatInspect)
}

// RealSessionPrint 现场取一个会话的指纹:它是谁、事务开了多久、此刻挡着几个人。
func RealSessionPrint(ctx context.Context, conn *model.Connection, id string) (*SessionPrint, error) {
	if err := validSessionID(conn.Engine, id); err != nil {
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
		return mongoSessionPrint(ctx, conn, id)
	case dialectRedis:
		return redisSessionPrint(ctx, conn, id)
	}
	return retryBrokenConn(conn, func() (*SessionPrint, error) {
		db, release, err := openConn(conn)
		if err != nil {
			return nil, err
		}
		defer release()
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		in := &inspector{ctx: cctx, db: db, snap: &InspectSnapshot{Family: engineFamily(conn.Engine), Dialect: inspectDialect(conn.Engine)}}
		in.lockGraph()
		p := &SessionPrint{TakenAt: time.Now()}
		for _, e := range in.snap.LockEdges {
			if e.Blocker == id {
				p.Blocked++
			}
		}
		for _, n := range in.snap.LockNodes {
			if n.ID == id {
				p.Exists, p.User, p.Client, p.DB, p.State, p.TrxSec, p.System = true, n.User, n.Client, n.DB, n.State, n.TrxSec, n.System
				return p, nil
			}
		}
		// 不在锁图上(已经不挡人了):单独查一下它还在不在
		var q string
		switch in.snap.Dialect {
		case dialectTiDB:
			q = `SELECT p.ID AS id, IFNULL(p.USER,'') AS u, IFNULL(p.HOST,'') AS h, IFNULL(p.DB,'') AS db, IFNULL(p.COMMAND,'') AS st,
				IFNULL(TIMESTAMPDIFF(SECOND, t.START_TIME, NOW()),0) AS ts
				FROM information_schema.CLUSTER_PROCESSLIST p LEFT JOIN information_schema.CLUSTER_TIDB_TRX t ON t.SESSION_ID = p.ID
				WHERE p.ID = ` + id
		case dialectOceanBase:
			q = obSessionLookup(id)
		case dialectMSSQL:
			q = mssqlSessionLookup(id)
		case dialectOracle:
			q = oracleSessionLookup(id)
		case dialectMySQL:
			q = `SELECT p.ID AS id, IFNULL(p.USER,'') AS u, IFNULL(p.HOST,'') AS h, IFNULL(p.DB,'') AS db, IFNULL(p.COMMAND,'') AS st,
				IFNULL(TIMESTAMPDIFF(SECOND, t.trx_started, NOW()),0) AS ts
				FROM information_schema.PROCESSLIST p LEFT JOIN information_schema.INNODB_TRX t ON t.trx_mysql_thread_id = p.ID
				WHERE p.ID = ` + id
		default:
			q = `SELECT pid::text AS id, COALESCE(usename,'') AS u, COALESCE(host(client_addr),'') AS h, COALESCE(datname,'') AS db,
				COALESCE(state,'') AS st, COALESCE(EXTRACT(EPOCH FROM now() - xact_start)::bigint, 0) AS ts
				FROM pg_stat_activity WHERE pid = ` + id
		}
		rows, err := in.query(q)
		if err != nil {
			return nil, err
		}
		if len(rows) > 0 {
			r := rows[0]
			p.Exists, p.User, p.Client, p.DB, p.State, p.TrxSec = true, r.s("u"), clientHost(r.s("h")), r.s("db"), r.s("st"), r.i("ts")
		}
		return p, nil
	})
}

// RealKillSession 终止一个会话。语句只由会话号拼出(KillStatement)。
func RealKillSession(ctx context.Context, conn *model.Connection, id string) error {
	stmt, err := KillStatement(conn.Engine, id)
	if err != nil {
		return err
	}
	if !RealExecSupported(conn) {
		return apimsg.Errorf("实例未配置真实执行凭据,无法巡检")
	}
	switch inspectDialect(conn.Engine) {
	case dialectMongo:
		return mongoKill(ctx, conn, id)
	case dialectRedis:
		return redisKill(ctx, conn, id)
	}
	db, release, err := openConn(conn)
	if err != nil {
		return err
	}
	defer release()
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if engineFamily(conn.Engine) == familyPostgres {
		var ok bool
		if err := db.QueryRowContext(cctx, stmt).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return apimsg.Errorf("会话 %s 已不存在或无权终止", id)
		}
		return nil
	}
	_, err = db.ExecContext(cctx, stmt)
	return err
}
