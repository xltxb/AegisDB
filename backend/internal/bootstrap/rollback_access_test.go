package bootstrap

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"aegisdb/internal/gateway"
	"aegisdb/internal/model"
)

// 回滚快照的可见口径比照来源单据(#409):能访问实例的别人看不到、预览不了、也发起不了对你那次改动的回滚;
// 原语句不下发;发起时按发起人复判;同一份快照并发发起只挂得上一张回滚单。
func TestRollback_AccessFollowsSource(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	other := app.login("chenhao@aegisdb.io", "aegisdb123")
	uid := app.userIDByEmail(admin, "linwei@aegisdb.io")
	t.Cleanup(func() {
		gateway.CloseTermSessionsOf(uid)
		time.Sleep(300 * time.Millisecond)
	})
	dev, _ := app.sameDBConns(admin, "rb-acc")
	for _, q := range []string{"CREATE TABLE t_acc2 (id int PRIMARY KEY, phone text)", "INSERT INTO t_acc2 VALUES (1, '13800001111'), (2, '13800002222')"} {
		if r := app.execSQL(admin, dev, q); r.Code != 0 {
			t.Fatalf("%s: %s", q, r.Msg)
		}
	}
	eq(t, app.do(http.MethodPatch, "/api/v1/connections/"+itoa(dev), admin, map[string]any{"tags": "orders"}).Code, 0, "打标签让另一个人也够得到")
	if r := app.do(http.MethodGet, "/api/v1/connections", other, nil); !strings.Contains(string(r.Data), `"id":`+itoa(dev)+`,`) {
		t.Fatalf("前提:另一个人也能访问这台实例: %s", r.Data)
	}
	r := app.do(http.MethodPost, "/api/v1/terminal/exec", admin, map[string]any{"connectionId": dev, "sql": "UPDATE t_acc2 SET phone = 'x' WHERE phone = '13800001111'"})
	var out struct {
		RollbackSourceID int64 `json:"rollbackSourceId"`
	}
	_ = json.Unmarshal(r.Data, &out)
	if r.Code != 0 || out.RollbackSourceID == 0 {
		t.Fatalf("终端执行应做快照: %d %s %s", r.Code, r.Msg, r.Data)
	}
	src := itoa(out.RollbackSourceID)
	list := app.do(http.MethodGet, "/api/v1/rollback-snapshots?sourceKind=terminal&sourceId="+src, admin, nil)
	var snaps []model.RollbackSnapshot
	_ = json.Unmarshal(list.Data, &snaps)
	if len(snaps) != 1 {
		t.Fatalf("本人应看得到: %s", list.Data)
	}
	if strings.Contains(string(list.Data), "13800001111") || strings.Contains(string(list.Data), `"statement"`) {
		t.Errorf("原语句(带敏感字面量)不该下发: %s", list.Data)
	}
	id := itoa(snaps[0].ID)

	// 别人:列不到、预览不了、发起不了(逐份、整单)
	var none []model.RollbackSnapshot
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/rollback-snapshots?sourceKind=terminal&sourceId="+src, other, nil).Data, &none)
	if len(none) != 0 {
		t.Errorf("别人不该列到这份快照: %+v", none)
	}
	if c := app.do(http.MethodGet, "/api/v1/rollback-snapshots/"+id+"/preview", other, nil).Code; c == 0 {
		t.Error("别人不该预览得到")
	}
	if c := app.do(http.MethodPost, "/api/v1/rollback-snapshots/"+id+"/rollback", other, map[string]any{"reason": "x"}).Code; c == 0 {
		t.Error("别人不该发起得了逐份回滚")
	}
	if c := app.do(http.MethodPost, "/api/v1/rollback-tickets", other, map[string]any{"sourceKind": "terminal", "sourceId": out.RollbackSourceID, "reason": "x"}).Code; c == 0 {
		t.Error("别人不该发起得了整单回滚")
	}
	if c := app.do(http.MethodPost, "/api/v1/rollback-tickets", admin, map[string]any{"sourceKind": "terminal", "sourceId": 0, "reason": "x"}).Code; c == 0 {
		t.Error("来源 id 为 0 应拒绝")
	}

	// 同一份快照并发发起:只挂得上一张
	var wg sync.WaitGroup
	var mu sync.Mutex
	okN := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if app.do(http.MethodPost, "/api/v1/rollback-snapshots/"+id+"/rollback", admin, map[string]any{"reason": "并发"}).Code == 0 {
				mu.Lock()
				okN++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if okN != 1 {
		t.Errorf("并发发起应只成功一张,实际 %d 张", okN)
	}
	var open int64
	app.repo.DB().Model(&model.Approval{}).Where("rollback_snapshot_id = ? AND status = ?", snaps[0].ID, model.StatusPending).Count(&open)
	if open != 1 {
		t.Errorf("待审批的回滚单应只有 1 张,实际 %d 张", open)
	}
}

// 发起回滚单时按发起人复判(#409):发起人对这台实例的写被禁止时,不能借回滚单把写送去审批。
func TestRollback_RequestRejudgesInitiator(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	dev, _ := app.sameDBConns(admin, "rb-cap")
	for _, q := range []string{"CREATE TABLE t_cap (id int PRIMARY KEY, v text)", "INSERT INTO t_cap VALUES (1, 'a')"} {
		if r := app.execSQL(admin, dev, q); r.Code != 0 {
			t.Fatalf("%s: %s", q, r.Msg)
		}
	}
	r := app.do(http.MethodPost, "/api/v1/terminal/exec", admin, map[string]any{"connectionId": dev, "sql": "UPDATE t_cap SET v = 'b' WHERE id = 1"})
	var out struct {
		RollbackSourceID int64 `json:"rollbackSourceId"`
	}
	_ = json.Unmarshal(r.Data, &out)
	if out.RollbackSourceID == 0 {
		t.Fatalf("终端执行应做快照: %s", r.Data)
	}
	eq(t, app.do(http.MethodPut, "/api/v1/roles/"+itoa(app.roleIDByCode(admin, "admin"))+"/capabilities", admin, map[string]any{
		"matrix": map[string]any{"write": map[string]string{"dev": "deny"}},
	}).Code, 0, "把管理员在 dev 的写改成禁止")
	rr := app.do(http.MethodPost, "/api/v1/rollback-tickets", admin, map[string]any{"sourceKind": "terminal", "sourceId": out.RollbackSourceID, "reason": "x"})
	if rr.Code == 0 {
		t.Fatalf("发起人的写被禁止时不该建出回滚单: %s", rr.Data)
	}
	if !strings.Contains(rr.Msg, "禁止") {
		t.Errorf("应说明被禁止: %s", rr.Msg)
	}
}

// 列快照记审计;预览按查看人与分层对那张表的读判定,读要审批时不给预览(#450)。
func TestRollback_ListAuditedPreviewRejudgesRead(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	uid := app.userIDByEmail(admin, "linwei@aegisdb.io")
	t.Cleanup(func() {
		gateway.CloseTermSessionsOf(uid)
		time.Sleep(300 * time.Millisecond)
	})
	dev, _ := app.sameDBConns(admin, "rb-read")
	for _, q := range []string{"CREATE TABLE t_rd (id int PRIMARY KEY, v text)", "INSERT INTO t_rd VALUES (1, 'a')"} {
		if r := app.execSQL(admin, dev, q); r.Code != 0 {
			t.Fatalf("%s: %s", q, r.Msg)
		}
	}
	r := app.do(http.MethodPost, "/api/v1/terminal/exec", admin, map[string]any{"connectionId": dev, "sql": "UPDATE t_rd SET v = 'b' WHERE id = 1"})
	var out struct {
		RollbackSourceID int64 `json:"rollbackSourceId"`
	}
	_ = json.Unmarshal(r.Data, &out)
	if out.RollbackSourceID == 0 {
		t.Fatalf("终端执行应做快照: %s", r.Data)
	}
	var snaps []model.RollbackSnapshot
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/rollback-snapshots?sourceKind=terminal&sourceId="+itoa(out.RollbackSourceID), admin, nil).Data, &snaps)
	if len(snaps) != 1 {
		t.Fatalf("应列出 1 份快照: %+v", snaps)
	}
	var n int64
	app.repo.DB().Model(&model.AuditLog{}).Where("command LIKE ?", "ROLLBACK-LIST terminal #"+itoa(out.RollbackSourceID)+"%").Count(&n)
	if n != 1 {
		t.Errorf("列快照应记一条审计,实际 %d 条", n)
	}
	if c := app.do(http.MethodGet, "/api/v1/rollback-snapshots/"+itoa(snaps[0].ID)+"/preview", admin, nil).Code; c != 0 {
		t.Fatalf("读放行时应能预览: %d", c)
	}
	eq(t, app.do(http.MethodPut, "/api/v1/roles/"+itoa(app.roleIDByCode(admin, "admin"))+"/capabilities", admin, map[string]any{
		"matrix": map[string]any{"select": map[string]string{"dev": "approve"}},
	}).Code, 0, "把管理员在 dev 的读改成需审批")
	pr := app.do(http.MethodGet, "/api/v1/rollback-snapshots/"+itoa(snaps[0].ID)+"/preview", admin, nil)
	if pr.Code == 0 || !strings.Contains(pr.Msg, "不能预览") {
		t.Errorf("读要审批时不该给预览: %d %s", pr.Code, pr.Msg)
	}
}
