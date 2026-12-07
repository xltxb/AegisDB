package service

// 「在线用户」跨副本可见(#278)。presence.Default 是进程级的,所以"别的副本"的快照直接以行的形式写进存储库;
// 跨副本作废走真实的总线(relayPair)。

import (
	"encoding/json"
	"testing"
	"time"

	"aegisdb/internal/presence"
	"aegisdb/internal/repository"
)

func TestPresence_OnlineSessionsMergesReplicas(t *testing.T) {
	db := openStore(t)
	s := New(repository.New(db), nil, nil)
	tr := presence.Default
	tr.Touch(presence.Visit{SessionID: "p278-local", UserID: 27801, Name: "本副本", Path: "/api/v1/approvals"})
	t.Cleanup(func() { tr.DropUserLocal(27801) })

	now := time.Now()
	put := func(replica string, snaps []presence.Snapshot) {
		t.Helper()
		b, _ := json.Marshal(snaps)
		if err := s.Repo.SavePresenceReplica(replica, string(b)); err != nil {
			t.Fatal(err)
		}
	}
	put("replica-b", []presence.Snapshot{{Session: presence.Session{SessionID: "p278-b", UserID: 27802, Name: "B 副本", LastSeen: now, LastAction: now},
		Terms: []presence.Term{{ID: "tb", Instance: "order-prod", OpenedAt: now}}}})
	put("replica-dead", []presence.Snapshot{{Session: presence.Session{SessionID: "p278-dead", UserID: 27803, LastSeen: now, LastAction: now}}})
	// 下线的副本:快照停在 1 分钟前,不再计入
	if err := db.Exec("UPDATE tbl_presence_replica SET updated_at = updated_at - INTERVAL '1 minute' WHERE replica = 'replica-dead'").Error; err != nil {
		t.Fatal(err)
	}
	// 本副本自己的行不重复计入(本地实时快照才是准的)
	put(s.replica, []presence.Snapshot{{Session: presence.Session{SessionID: "p278-self-stale", UserID: 27804, LastSeen: now, LastAction: now}}})

	got := map[string]presence.Snapshot{}
	for _, x := range s.OnlineSessions() {
		got[x.SessionID] = x
	}
	if _, ok := got["p278-local"]; !ok {
		t.Error("本副本的会话不见了")
	}
	if b, ok := got["p278-b"]; !ok || len(b.Terms) != 1 {
		t.Errorf("别的副本的会话(连同终端)要算进来: %+v", b)
	}
	if _, ok := got["p278-dead"]; ok {
		t.Error("超过 45 秒没刷新的副本不该再计入")
	}
	if _, ok := got["p278-self-stale"]; ok {
		t.Error("本副本存储库里的旧行不该再计入")
	}

	// 作废:别的副本的快照还没刷新,也不再显示
	tr.DropUserLocal(27802)
	for _, x := range s.OnlineSessions() {
		if x.UserID == 27802 {
			t.Errorf("作废后别的副本的旧快照还在: %+v", x)
		}
	}
}

// token 作废经总线通知别的副本:内部消息不推给浏览器。
func TestPresence_DropTravelsOverRelay(t *testing.T) {
	db := openStore(t)
	a, _, _, _ := relayPair(t, db)
	tr := presence.Default
	defer tr.DropUserLocal(27810)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		tr.Touch(presence.Visit{SessionID: "p278-drop", UserID: 27810, Path: "/api/v1/approvals"})
		a.publishRemote(LiveEvent{Kind: kindPresenceDrop, ID: 27810}) // 只有 b 收到后才会删
		time.Sleep(800 * time.Millisecond)
		gone := true
		for _, x := range tr.Online() {
			if x.UserID == 27810 {
				gone = false
			}
		}
		if gone {
			return
		}
	}
	t.Fatal("15 秒内别的副本没有按通知删掉会话")
}

func TestPresence_DropNotPushedToBrowsers(t *testing.T) {
	db := openStore(t)
	a, _, _, subB := relayPair(t, db)
	crossDeliver(t, a, subB, 5000) // 等总线就位
	drain(subB, time.Second)
	a.publishRemote(LiveEvent{Kind: kindPresenceDrop, ID: 27820})
	end := time.After(2500 * time.Millisecond)
	for {
		select {
		case e := <-subB:
			if e.Kind == kindPresenceDrop {
				t.Fatalf("内部消息被推给了浏览器: %+v", e)
			}
		case <-end:
			return
		}
	}
}

// MySQL 存储库:改写同一副本的行(ON DUPLICATE KEY)、按数据库时钟算新旧。
func TestPresence_ReplicaRowsMySQL(t *testing.T) {
	g := mysqlStore(t, "presence")
	repo := repository.New(g)
	for _, p := range []string{"[]", `[{"SessionID":"x","UserID":1}]`} {
		if err := repo.SavePresenceReplica("r1", p); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.Exec("UPDATE tbl_presence_replica SET updated_at = updated_at - INTERVAL 2 MINUTE").Error; err != nil {
		t.Fatal(err)
	}
	if err := repo.SavePresenceReplica("r2", "[]"); err != nil {
		t.Fatal(err)
	}
	rows, err := repo.ListPresenceReplicas()
	if err != nil {
		t.Fatal(err)
	}
	age := map[string]time.Duration{}
	for _, r := range rows {
		age[r.Replica] = r.Age
		if r.Replica == "r1" && r.Payload != `[{"SessionID":"x","UserID":1}]` {
			t.Errorf("同一副本要改写成新快照: %q", r.Payload)
		}
	}
	if len(rows) != 2 || age["r1"] < 110*time.Second || age["r1"] > 130*time.Second || age["r2"] < 0 || age["r2"] > 5*time.Second {
		t.Errorf("行数 / 新旧不对: %v", age)
	}
}
