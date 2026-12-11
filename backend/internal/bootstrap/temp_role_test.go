package bootstrap

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"aegisdb/internal/model"
)

// 临时角色(#469):生效期内并进这个人的有效角色 —— 菜单与实例范围跟着来;过期即失效,不等清理;
// 撤销即失效;临时成员不出现在「角色成员」里(不会成为审批人或收件人)。
func TestTempRole_EffectiveWhileActiveOnly(t *testing.T) {
	app := newTestApp(t)
	db := app.repo.DB()
	// 只读角色(夹具里已收窄到 analytics);临时角色带 orders 标签与「结构对比」菜单
	tmp := model.Role{Code: "tmp-orders", Name: "订单库临时", Layer: "L3"}
	mustCreate(t, db, &tmp)
	mustCreate(t, db, &model.RoleTag{RoleID: tmp.ID, Tag: "orders"})
	mustCreate(t, db, &model.RoleMenu{RoleID: tmp.ID, MenuKey: "schemadiff", Enabled: true})

	zl := app.storedUser("zhaolei@aegisdb.io")
	tok := app.login("zhaolei@aegisdb.io", "aegisdb123")
	menus := func() map[string]bool {
		r := app.do(http.MethodGet, "/api/v1/auth/me", tok, nil)
		var me struct {
			Menus map[string]bool `json:"menus"`
		}
		_ = json.Unmarshal(r.Data, &me)
		return me.Menus
	}
	if has(app.listConnNames(tok), "order-cluster") || menus()["schemadiff"] {
		t.Fatal("前提:没有临时角色时看不到订单实例,也没有结构对比菜单")
	}

	g := model.TempRoleGrant{UserID: zl.ID, RoleID: tmp.ID, StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour), Status: model.TempRoleActive}
	mustCreate(t, db, &g)
	if !has(app.listConnNames(tok), "order-cluster") || !menus()["schemadiff"] {
		t.Error("生效期内应看到订单实例并有结构对比菜单")
	}
	if !has(app.listConnNames(tok), "analytics-ro") {
		t.Error("原有的实例范围应保留(并集)")
	}
	members, _ := app.repo.MembersOfRole(tmp.ID)
	if len(members) != 0 {
		t.Errorf("临时成员不应出现在角色成员里: %+v", members)
	}

	// 过期:只改结束时间,状态仍是 active(清理任务还没跑)—— 照样失效
	db.Model(&g).Update("ends_at", time.Now().Add(-time.Minute))
	if has(app.listConnNames(tok), "order-cluster") || menus()["schemadiff"] {
		t.Error("过期即失效,不等清理任务")
	}
	// 还没开始的也不生效
	db.Model(&g).Updates(map[string]any{"starts_at": time.Now().Add(time.Hour), "ends_at": time.Now().Add(2 * time.Hour)})
	if has(app.listConnNames(tok), "order-cluster") {
		t.Error("还没开始的不生效")
	}
	// 撤销
	db.Model(&g).Updates(map[string]any{"starts_at": time.Now().Add(-time.Hour), "status": model.TempRoleRevoked})
	if has(app.listConnNames(tok), "order-cluster") {
		t.Error("撤销即失效")
	}
}
