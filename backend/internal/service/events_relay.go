package service

// 跨副本实时推送(#276)。多副本部署时,一个副本上产生的诊断单 / 告警变化要推给连在别的副本上的浏览器。
// 复用存储库做总线,不引入新组件(用户确认):
//
//   - PostgreSQL:pg_notify / LISTEN,即时送达。监听占一条专用连接,用完一律丢弃(不回池 —— 回池的连接
//     还挂着 LISTEN,别的查询会被通知塞满)。
//   - MySQL:没有通知机制,写进 tbl_live_event,各副本每秒轮询一次;几分钟前的事件定期删掉。
//
// 每个进程有一个随机 origin:自己发的事件已经在 publish 里本地投递过,从总线上收到的同 origin 事件跳过。
// 总线断了只是回到"各推各的":页面本来就有轮询兜底,所以这里出错只记日志、退避重连,从不影响业务。

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/stdlib"

	"aegisdb/internal/model"
	"aegisdb/internal/presence"
)

const (
	liveChannel     = "aegisdb_live"
	livePollEvery   = time.Second
	liveKeep        = 5 * time.Minute
	livePruneEvery  = time.Minute
	liveReorderSpan = 1000 // MySQL 自增 ID 不按提交顺序可见:回看这么多个 ID,用 seen 去重
)

type relayMsg struct {
	Origin string `json:"o"`
	LiveEvent
}

func newOrigin() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// RunEventRelay 把本进程的推送转给别的副本,并把别的副本的推送投给本进程的订阅者。阻塞到 ctx 结束。
// 由 main 启动;测试里不启动时 publish 只在本进程投递(与从前一样)。
func (s *Services) RunEventRelay(ctx context.Context) {
	origin := s.replica
	out := make(chan LiveEvent, 256)
	s.events.mu.Lock()
	s.events.out = out
	s.events.mu.Unlock()
	defer func() {
		s.events.mu.Lock()
		s.events.out = nil
		s.events.mu.Unlock()
	}()

	db := s.Repo.DB()
	switch db.Dialector.Name() {
	case "postgres":
		sqlDB, err := db.DB()
		if err != nil {
			slog.Warn("跨副本推送未启动", "err", err)
			return
		}
		go s.pgSend(ctx, origin, out)
		retry(ctx, "listen", func() error { return s.pgListen(ctx, sqlDB, origin) })
	case "mysql":
		go s.tableSend(ctx, origin, out)
		go s.tablePrune(ctx)
		retry(ctx, "poll", func() error { return s.tablePoll(ctx, origin) })
	default:
		<-ctx.Done()
	}
}

// retry 反复跑 f 直到 ctx 结束;f 返回错误后退避 1s → 30s。
func retry(ctx context.Context, what string, f func() error) {
	wait := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := f()
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > time.Minute {
			wait = time.Second // 跑了一阵才断:不是一直连不上,从头退避
		}
		slog.Warn("跨副本推送中断,稍后重连", "step", what, "err", err, "retry_in", wait)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, 30*time.Second)
	}
}

func (s *Services) receive(origin string, m relayMsg) {
	if m.Origin == origin || m.Kind == "" {
		return
	}
	if m.Kind == kindPresenceDrop { // 副本之间的内部消息,不推给浏览器
		presence.Default.DropUserLocal(m.ID)
		return
	}
	s.deliverLocal(m.LiveEvent)
}

// kindPresenceDrop:某人的 token 全部作废了(退出、停用、重置口令、改角色),各副本删掉他的在线会话(#278)。
const kindPresenceDrop = "presence-drop"

// publishRemote 只发给别的副本(总线没跑就什么都不做)。
func (s *Services) publishRemote(e LiveEvent) {
	s.events.mu.Lock()
	out := s.events.out
	s.events.mu.Unlock()
	if out != nil {
		select {
		case out <- e:
		default:
		}
	}
}

// ---------------- PostgreSQL ----------------

func (s *Services) pgSend(ctx context.Context, origin string, out <-chan LiveEvent) {
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-out:
			b, _ := json.Marshal(relayMsg{Origin: origin, LiveEvent: e})
			c, cancel := context.WithTimeout(ctx, 5*time.Second)
			if err := s.Repo.DB().WithContext(c).Exec("SELECT pg_notify(?, ?)", liveChannel, string(b)).Error; err != nil && ctx.Err() == nil {
				slog.Debug("跨副本推送:发送失败", "err", err)
			}
			cancel()
		}
	}
}

func (s *Services) pgListen(ctx context.Context, sqlDB *sql.DB, origin string) error {
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	err = conn.Raw(func(dc any) error {
		sc, ok := dc.(*stdlib.Conn)
		if !ok {
			return fmt.Errorf("%w: not a pgx connection (%T)", driver.ErrBadConn, dc) // 内部错误,不给用户看
		}
		pc := sc.Conn()
		if _, err := pc.Exec(ctx, "LISTEN "+liveChannel); err != nil {
			return fmt.Errorf("%w: %v", driver.ErrBadConn, err)
		}
		for {
			n, err := pc.WaitForNotification(ctx)
			if err != nil {
				// 不论什么原因退出,这条连接都挂着 LISTEN:标成坏连接,不回池
				return fmt.Errorf("%w: %v", driver.ErrBadConn, err)
			}
			var m relayMsg
			if json.Unmarshal([]byte(n.Payload), &m) == nil {
				s.receive(origin, m)
			}
		}
	})
	if errors.Is(err, driver.ErrBadConn) {
		err = errors.Unwrap(err)
		if err == nil {
			err = errors.New("listen connection closed")
		}
	}
	return err
}

// ---------------- MySQL ----------------

func (s *Services) tableSend(ctx context.Context, origin string, out <-chan LiveEvent) {
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-out:
			if err := s.Repo.AddLiveEvent(&model.LiveEvent{Origin: origin, Kind: e.Kind, RefID: e.ID, Status: e.Status}); err != nil && ctx.Err() == nil {
				slog.Debug("跨副本推送:写入失败", "err", err)
			}
		}
	}
}

func (s *Services) tablePrune(ctx context.Context) {
	t := time.NewTicker(livePruneEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_ = s.Repo.PruneLiveEvents(liveKeep)
		}
	}
}

// tablePoll 每秒取一次新事件。自增 ID 在并发写入时不按提交顺序出现(后拿到号的先提交),所以不是只取
// "比见过的最大 ID 大"的,而是取下沿 floor 之上的全部、用 seen 去重;floor 跟在最大 ID 后面 liveReorderSpan 个。
// 启动时 floor 就是当前最大 ID:不重放启动前的事件。
func (s *Services) tablePoll(ctx context.Context, origin string) error {
	floor, err := s.Repo.MaxLiveEventID()
	if err != nil {
		return err
	}
	maxID := floor
	seen := map[int64]bool{}
	t := time.NewTicker(livePollEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		rows, err := s.Repo.LiveEventsAfter(floor, 2000)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if seen[r.ID] {
				continue
			}
			seen[r.ID] = true
			maxID = max(maxID, r.ID)
			s.receive(origin, relayMsg{Origin: r.Origin, LiveEvent: LiveEvent{Kind: r.Kind, ID: r.RefID, Status: r.Status}})
		}
		floor = max(floor, maxID-liveReorderSpan)
		for id := range seen {
			if id <= floor {
				delete(seen, id)
			}
		}
	}
}
