package service

// 「在线用户」跨副本可见(#278)。presence 只记打到本副本的请求;每个副本每 presenceEvery 把自己的快照写进存储库,
// 查询时(OnlineSessions)合并本副本的实时快照与别的副本 presenceFresh 之内刷新过的快照。
// token 作废经跨副本总线通知(kindPresenceDrop),各副本立刻删人,并且合并时滤掉作废前的旧快照。

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"aegisdb/internal/presence"
)

const (
	presenceEvery = 10 * time.Second
	// presenceFresh:别的副本的快照多旧就不算了(它可能已经下线)。三个写入周期多一点,容得下一两次写失败。
	presenceFresh = 45 * time.Second
	// presenceKeep:多旧的行删掉(下线的副本留下的)。
	presenceKeep = 10 * time.Minute
)

// RunPresenceSync 定期写本副本的快照,并把 token 作废接到跨副本总线上。阻塞到 ctx 结束;退出时删掉自己那一行。
func (s *Services) RunPresenceSync(ctx context.Context) {
	tr := presence.Default
	kick := make(chan struct{}, 1)
	tr.SetOnDrop(func(userID int64) {
		s.publishRemote(LiveEvent{Kind: kindPresenceDrop, ID: userID})
		select { // 本副本的快照里也立刻没有他,不等下一轮
		case kick <- struct{}{}:
		default:
		}
	})
	defer tr.SetOnDrop(nil)
	defer func() { _ = s.Repo.DeletePresenceReplica(s.replica) }()

	t := time.NewTicker(presenceEvery)
	defer t.Stop()
	prune := time.NewTicker(time.Minute)
	defer prune.Stop()
	s.writePresence(tr)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-kick:
		case <-prune.C:
			s.prunePresence()
			continue
		}
		s.writePresence(tr)
	}
}

func (s *Services) writePresence(tr *presence.Tracker) {
	b, err := json.Marshal(tr.Online())
	if err != nil {
		return
	}
	if err := s.Repo.SavePresenceReplica(s.replica, string(b)); err != nil {
		slog.Debug("在线快照写入失败", "err", err)
	}
}

func (s *Services) prunePresence() {
	rows, err := s.Repo.ListPresenceReplicas()
	if err != nil {
		return
	}
	for _, r := range rows {
		if r.Age > presenceKeep && r.Replica != s.replica {
			_ = s.Repo.DeletePresenceReplica(r.Replica)
		}
	}
}

// OnlineSessions 此刻在线的会话:本副本的实时快照 + 别的副本新鲜的快照,按会话合并。
// 存储库读不到时退回只看本副本(管理页不该因此打不开)。
func (s *Services) OnlineSessions() []presence.Snapshot {
	tr := presence.Default
	local := tr.Online()
	rows, err := s.Repo.ListPresenceReplicas()
	if err != nil {
		return tr.Merge(local)
	}
	var remote [][]presence.Snapshot
	for _, r := range rows {
		if r.Replica == s.replica || r.Age > presenceFresh {
			continue
		}
		var snaps []presence.Snapshot
		if json.Unmarshal([]byte(r.Payload), &snaps) == nil {
			remote = append(remote, snaps)
		}
	}
	return tr.Merge(local, remote...)
}
