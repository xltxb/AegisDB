package osc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"time"

	"aegisdb/internal/apimsg"

	gosqlmysql "github.com/go-sql-driver/mysql"
)

// pinnedSession 是迁移全程固定占用的一条连接(拷贝一条、重放一条),断了就换一条新的(#196)。
//
// 迁移一跑就是几个小时,这期间连接被断开并不稀奇:库端 KILL、暂停 / 限流时空闲超过 wait_timeout
// 或代理的空闲超时、网络闪断。从前第一次断线就让整个迁移失败,影子表随之删掉,几个小时的拷贝与
// 重放全部作废(AP-3003:跑了 7 小时 50 分钟,"读取分块边界: driver: bad connection")。
// binlog 流本来就会断线重连,这两条连接也应该如此。
type pinnedSession struct {
	m       *Migration
	name    string    // copy / replay,只用于日志
	conn    *sql.Conn // nil = 断了、还没接上
	release func()
	self    sessionID // 这条连接在库端的身份;换连接前按它 KILL 掉旧会话
}

// sessionID 认出库端的一个会话。连接号只在一次启动之内唯一:库重启过,同一个号可能已经是
// 别人的会话(甚至是业务连接),所以同时记下是哪台库、哪一次启动。
type sessionID struct {
	id     int64
	server string // @@server_uuid
	boot   int64  // 库的启动时刻(秒),由 UNIX_TIMESTAMP() - Uptime 算出
}

func (m *Migration) pin(ctx context.Context, name string) (*pinnedSession, error) {
	p := &pinnedSession{m: m, name: name}
	if err := p.open(ctx); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *pinnedSession) open(ctx context.Context) error {
	c, release, err := p.m.session(ctx)
	if err != nil {
		return err
	}
	p.conn, p.release = c, release
	p.self, _ = whoAmI(ctx, c) // 认不出也照样用:只是断了之后不去 KILL 旧会话
	return nil
}

func (p *pinnedSession) Close() {
	if p.conn != nil {
		p.release()
		p.conn = nil
	}
}

// whoAmI 读这条连接在库端的身份(连接号、库的 server_uuid 与启动时刻)。
func whoAmI(ctx context.Context, q queryer) (sessionID, error) {
	var s sessionID
	var now int64
	if err := q.QueryRowContext(ctx, "SELECT CONNECTION_ID(), @@server_uuid, UNIX_TIMESTAMP()").Scan(&s.id, &s.server, &now); err != nil {
		return sessionID{}, err
	}
	var name string
	var uptime int64
	if err := q.QueryRowContext(ctx, "SHOW GLOBAL STATUS LIKE 'Uptime'").Scan(&name, &uptime); err != nil {
		return sessionID{}, err
	}
	s.boot = now - uptime
	return s, nil
}

// killOrphan 结束断掉的那条连接在库端留下的会话(#200)。
//
// 只是网关这一侧看到连接断了(代理重置、NAT 超时、半开的 TCP)时,库端的会话可能还活着:事务
// 没结束、INSERT ... SELECT 还在跑,手里攥着原表上的共享锁、影子表上的排他锁。不结束它,重做的
// 那一步会卡在它的锁上直到锁等待超时;业务写入也被挡着,直到库端按 wait_timeout(默认 8 小时)
// 把它清掉。确认还是同一台库、同一次启动才 KILL:否则旧会话早已随重启消失,那个号可能是别人的。
func (p *pinnedSession) killOrphan(ctx context.Context) {
	old := p.self
	p.self = sessionID{}
	if old.id == 0 {
		return
	}
	kctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	now, err := whoAmI(kctx, p.m.db)
	if err != nil || now.server != old.server || now.boot-old.boot > 2 || old.boot-now.boot > 2 {
		return
	}
	if _, err := p.m.db.ExecContext(kctx, fmt.Sprintf("KILL %d", old.id)); err != nil {
		var me *gosqlmysql.MySQLError
		if !errors.As(err, &me) || me.Number != 1094 { // 1094:会话已经不在了,正是想要的
			slog.Warn("osc: could not kill the orphaned session", "table", p.m.schema+"."+p.m.table, "session", p.name, "id", old.id, "err", err)
		}
	}
}

// 断线重连:间隔从 connBackoff 起翻倍、最长 connBackoffMax;连续 connRetries 次都没做成才算失败
// (等待合计约一分钟,加上每次建连的超时,最多约两分钟)。
var (
	connRetries    = 6
	connBackoff    = time.Second
	connBackoffMax = 30 * time.Second
)

// run 在这条连接上执行 f;f 因为连接断了而失败时,换一条新的、准备好的会话(SET NAMES binary 等,
// 见 prepareSession)重做 f。f 必须能整体重做:拷贝块(INSERT 与查警告在同一个事务里)、
// 重放批(写的是每行的最终样子,重做一遍结果相同)都满足。迁移本身被停下(ctx 结束)时不重连。
//
// 每次重连都记一条日志 —— 连接反复被断本身就是要有人去查的问题。重试用尽时,返回的错误同时带着
// 最初那次断线(是哪一步、怎么断的)和最后一次的原因。
func (p *pinnedSession) run(ctx context.Context, f func(*sql.Conn) error) error {
	var err error
	if p.conn != nil {
		if err = f(p.conn); err == nil || !isConnLost(err) {
			return err
		}
	}
	first := err
	wait := connBackoff
	attempts := 0
	for ; attempts < connRetries && ctx.Err() == nil; attempts++ {
		slog.Warn("osc: connection lost, reconnecting", "table", p.m.schema+"."+p.m.table, "session", p.name,
			"attempt", attempts+1, "err", err)
		if attempts > 0 || p.conn != nil {
			select {
			case <-ctx.Done():
				return err
			case <-time.After(wait):
			}
			if wait *= 2; wait > connBackoffMax {
				wait = connBackoffMax
			}
		}
		p.Close()
		p.killOrphan(ctx)
		if oerr := p.open(ctx); oerr != nil {
			err = oerr // 连不上:接着等、接着连
			if first == nil {
				first = oerr
			}
			continue
		}
		if err = f(p.conn); err == nil || !isConnLost(err) {
			if err == nil {
				slog.Info("osc: reconnected", "table", p.m.schema+"."+p.m.table, "session", p.name, "attempts", attempts+1)
			}
			return err
		}
	}
	if ctx.Err() != nil || first == nil {
		return err
	}
	return apimsg.Errorf("连接断开,重连 %d 次仍未做成;最初的错误: %w;最后一次: %s", attempts, first, err.Error())
}

// isConnLost:这个错误说明连接本身没了,而不是语句有问题 —— 换一条连接重做就行。
func isConnLost(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false // 超时 / 取消是调用方自己的决定(context 的超时错误也满足 net.Error)
	}
	if errors.Is(err, driver.ErrBadConn) || errors.Is(err, gosqlmysql.ErrInvalidConn) || errors.Is(err, sql.ErrConnDone) {
		return true
	}
	var me *gosqlmysql.MySQLError
	if errors.As(err, &me) {
		switch me.Number {
		case 1053, // 服务器正在关闭
			1927, // 连接被 KILL
			2006, // server has gone away
			2013, // 查询中途连接断开
			4031: // 空闲超过 wait_timeout 被服务器断开(8.0.24 起)
			return true
		}
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne)
}
