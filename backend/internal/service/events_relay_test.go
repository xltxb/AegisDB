package service

// 跨副本实时推送(#276):两个 Services 共用一个存储库,模拟两个副本。PostgreSQL 总跑;
// MySQL 要设 AEGISDB_TEST_STORE_MYSQL=user:pw@tcp(host:port)/ 才跑。

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"aegisdb/internal/model"
	"aegisdb/internal/repository"
	"aegisdb/internal/sqlmigrate"
	"aegisdb/migrations"
)

// relayPair 起两个"副本"并让它们的总线跑起来;返回的两个订阅分别在 a、b 上。
func relayPair(t *testing.T, db *gorm.DB) (a, b *Services, subA, subB <-chan LiveEvent) {
	t.Helper()
	a, b = New(repository.New(db), nil, nil), New(repository.New(db), nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{}, 2)
	for _, s := range []*Services{a, b} {
		go func(s *Services) { s.RunEventRelay(ctx); done <- struct{}{} }(s)
	}
	t.Cleanup(func() {
		cancel()
		for range 2 {
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Error("总线没有随 ctx 结束退出")
				return
			}
		}
	})
	var ua, ub func()
	subA, ua = a.SubscribeEvents()
	subB, ub = b.SubscribeEvents()
	t.Cleanup(ua)
	t.Cleanup(ub)
	return
}

// crossDeliver:from 上发布,to 上要收到;总线刚起来时 LISTEN 可能还没就位,所以换着 ID 重发直到收到。
// 返回发过的 ID 与收到的那一个。
func crossDeliver(t *testing.T, from *Services, to <-chan LiveEvent, base int64) (sent []int64, got int64) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for i := int64(0); time.Now().Before(deadline); i++ {
		id := base + i
		sent = append(sent, id)
		from.publish(LiveEvent{Kind: "incident", ID: id, Status: "pending"})
		wait := time.After(1500 * time.Millisecond)
		for {
			select {
			case e := <-to:
				if e.Kind == "incident" && e.ID >= base && e.ID <= id {
					return sent, e.ID
				}
				continue
			case <-wait:
			}
			break
		}
	}
	t.Fatalf("15 秒内另一个副本没收到事件(发过 %v)", sent)
	return
}

// drain 收集 d 时间内到达的事件 ID。
func drain(ch <-chan LiveEvent, d time.Duration) map[int64]int {
	out := map[int64]int{}
	end := time.After(d)
	for {
		select {
		case e := <-ch:
			out[e.ID]++
		case <-end:
			return out
		}
	}
}

// checkRelay:双向都送得到;发布方自己的订阅者每个事件只收到一次(本地投递,不会再从总线回声一份)。
func checkRelay(t *testing.T, db *gorm.DB) {
	a, b, subA, subB := relayPair(t, db)

	sentAB, _ := crossDeliver(t, a, subB, 1000)
	sentBA, _ := crossDeliver(t, b, subA, 2000)
	t.Logf("a→b 发了 %d 次、b→a 发了 %d 次后送达(总线刚起来时 LISTEN 可能还没就位)", len(sentAB), len(sentBA))

	// 回声:a 发的事件,a 自己的订阅者只收到本地投递那一份;b 收到一份
	drain(subA, 1500*time.Millisecond) // 清掉上面重发留下的
	drain(subB, 1500*time.Millisecond)
	a.publish(LiveEvent{Kind: "alert", ID: 9001, Status: "firing"})
	gotA, gotB := drain(subA, 2500*time.Millisecond), drain(subB, 0)
	if gotA[9001] != 1 {
		t.Errorf("发布方自己只该收到一次(本地投递),实际 %d 次", gotA[9001])
	}
	if gotB[9001] == 0 {
		gotB = drain(subB, 2500*time.Millisecond)
	}
	if gotB[9001] != 1 {
		t.Errorf("另一个副本该收到一次,实际 %d 次", gotB[9001])
	}
}

func TestEventRelay_PostgreSQL(t *testing.T) {
	checkRelay(t, openStore(t))
}

// mysqlStore 在真 MySQL 上建一个跑过生产迁移的空库;没设 AEGISDB_TEST_STORE_MYSQL 就跳过。
func mysqlStore(t *testing.T, tag string) *gorm.DB {
	t.Helper()
	base := os.Getenv("AEGISDB_TEST_STORE_MYSQL")
	if base == "" {
		t.Skip("未设置 AEGISDB_TEST_STORE_MYSQL,跳过真实 MySQL 存储库用例")
	}
	name := fmt.Sprintf("vt_%s_%d", tag, os.Getpid())
	admin, err := sql.Open("mysql", base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	_, _ = admin.Exec("DROP DATABASE IF EXISTS " + name)
	if _, err := admin.Exec("CREATE DATABASE " + name + " CHARACTER SET utf8mb4"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP DATABASE IF EXISTS " + name) })
	g, err := gorm.Open(mysql.Open(base+name+"?charset=utf8mb4&parseTime=true&loc=Local"),
		&gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	if s, e := g.DB(); e == nil {
		t.Cleanup(func() { s.Close() })
	}
	if err := sqlmigrate.Run(g, migrations.FS); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestEventRelay_MySQL(t *testing.T) {
	g := mysqlStore(t, "relay")
	// 启动前就在表里的事件不重放
	repo := repository.New(g)
	if err := repo.AddLiveEvent(&model.LiveEvent{Origin: "other", Kind: "incident", RefID: 777, Status: "pending"}); err != nil {
		t.Fatal(err)
	}
	_, _, _, subB := relayPair(t, g)
	if got := drain(subB, 2500*time.Millisecond); got[777] != 0 {
		t.Errorf("启动前的事件被重放了: %v", got)
	}
	checkRelay(t, g)

	// 清理:过期的删掉
	if err := g.Exec("UPDATE tbl_live_event SET created_at = created_at - INTERVAL 1 HOUR").Error; err != nil {
		t.Fatal(err)
	}
	if err := repo.PruneLiveEvents(liveKeep); err != nil {
		t.Fatal(err)
	}
	var n int64
	g.Model(&model.LiveEvent{}).Count(&n)
	if n != 0 {
		t.Errorf("过期事件没清掉:还剩 %d 条", n)
	}
}
