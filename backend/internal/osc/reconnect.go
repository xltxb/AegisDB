package osc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"time"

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
	conn    *sql.Conn // nil = 断了、还没接上
	release func()
}

func (m *Migration) pin(ctx context.Context) (*pinnedSession, error) {
	c, release, err := m.session(ctx)
	if err != nil {
		return nil, err
	}
	return &pinnedSession{m: m, conn: c, release: release}, nil
}

func (p *pinnedSession) Close() {
	if p.conn != nil {
		p.release()
		p.conn = nil
	}
}

// 断线重连:间隔从 connBackoff 起翻倍、最长 connBackoffMax;连续 connRetries 次都没做成才算失败
// (默认合计约两分钟)。做成一次就重新计数。
var (
	connRetries    = 6
	connBackoff    = time.Second
	connBackoffMax = 30 * time.Second
)

// run 在这条连接上执行 f;f 因为连接断了而失败时,换一条新的、准备好的会话(SET NAMES binary 等,
// 见 prepareSession)重做 f。f 必须能整体重做:拷贝块(INSERT 与查警告在同一个事务里)、
// 重放批(写的是每行的最终样子,重做一遍结果相同)都满足。迁移本身被停下(ctx 结束)时不重连。
func (p *pinnedSession) run(ctx context.Context, f func(*sql.Conn) error) error {
	var err error
	if p.conn != nil {
		if err = f(p.conn); err == nil || !isConnLost(err) {
			return err
		}
	}
	wait := connBackoff
	for i := 0; i < connRetries && ctx.Err() == nil; i++ {
		if i > 0 || p.conn != nil {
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
		c, release, oerr := p.m.session(ctx)
		if oerr != nil {
			err = oerr // 连不上:接着等、接着连
			continue
		}
		p.conn, p.release = c, release
		if err = f(c); err == nil || !isConnLost(err) {
			return err
		}
	}
	return err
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
