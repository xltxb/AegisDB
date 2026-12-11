package bootstrap

import (
	"encoding/json"
	"net/http"
	"strings"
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

// 角色的「可申请」(#471):管理员 / 审计员 / 能审批 / 没有标签的角色不能标;天数在 1 到全局上限之间;
// 已标的角色清空标签或加上审批能力后,自动取消并撤销上面还没结束的临时授权;改动记审计。
func TestTempRole_RequestableRules(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	db := app.repo.DB()
	set := func(roleID int64, on bool, days int) apiResp {
		return app.do(http.MethodPut, "/api/v1/roles/"+itoa(roleID)+"/requestable", admin, map[string]any{"requestable": on, "maxDays": days})
	}
	for _, code := range []string{"admin", "audit", "owner"} {
		if r := set(app.roleIDByCode(admin, code), true, 7); r.Code == 0 {
			t.Errorf("%s 不应能标为可申请", code)
		}
	}
	tmp := model.Role{Code: "tmp-orders", Name: "订单库临时", Layer: "L3"}
	mustCreate(t, db, &tmp)
	if r := set(tmp.ID, true, 7); r.Code == 0 || !strings.Contains(r.Msg, "标签") {
		t.Errorf("没有标签的角色不应能标: %d %s", r.Code, r.Msg)
	}
	eq(t, app.do(http.MethodPut, "/api/v1/roles/"+itoa(tmp.ID)+"/tags", admin, map[string]any{"tags": []string{"orders"}}).Code, 0, "设标签")
	for _, d := range []int{0, 31} {
		if r := set(tmp.ID, true, d); r.Code == 0 {
			t.Errorf("天数 %d 不应收(全局上限 30)", d)
		}
	}
	r := set(tmp.ID, true, 7)
	eq(t, r.Code, 0, "标为可申请:"+r.Msg)
	var detail struct {
		Requestable bool `json:"requestable"`
		TempMaxDays int  `json:"tempMaxDays"`
	}
	_ = json.Unmarshal(r.Data, &detail)
	if !detail.Requestable || detail.TempMaxDays != 7 {
		t.Errorf("角色详情: %+v", detail)
	}
	app.setSettings(admin, map[string]any{"tempRole.maxDays": 60})
	eq(t, set(tmp.ID, true, 45).Code, 0, "全局上限调到 60 后 45 天可以")
	app.mustAudit("admin.role.requestable", "可申请的改动记审计")

	grant := func() *model.TempRoleGrant {
		g := model.TempRoleGrant{UserID: app.storedUser("zhaolei@aegisdb.io").ID, RoleID: tmp.ID, StartsAt: time.Now().Add(-time.Hour),
			EndsAt: time.Now().Add(24 * time.Hour), Status: model.TempRoleActive}
		mustCreate(t, db, &g)
		return &g
	}
	reload := func(g *model.TempRoleGrant) string {
		var x model.TempRoleGrant
		db.First(&x, g.ID)
		return x.Status
	}
	requestable := func() bool {
		var x model.Role
		db.First(&x, tmp.ID)
		return x.Requestable
	}

	// 清空标签:取消可申请,撤销临时授权
	g1 := grant()
	eq(t, app.do(http.MethodPut, "/api/v1/roles/"+itoa(tmp.ID)+"/tags", admin, map[string]any{"tags": []string{}}).Code, 0, "清空标签")
	if requestable() || reload(g1) != model.TempRoleRevoked {
		t.Errorf("清空标签后应取消可申请并撤销: requestable=%v status=%s", requestable(), reload(g1))
	}
	// 加上审批能力:同样
	eq(t, app.do(http.MethodPut, "/api/v1/roles/"+itoa(tmp.ID)+"/tags", admin, map[string]any{"tags": []string{"orders"}}).Code, 0, "再设标签")
	eq(t, set(tmp.ID, true, 7).Code, 0, "再标为可申请")
	g2 := grant()
	eq(t, app.do(http.MethodPatch, "/api/v1/roles/"+itoa(tmp.ID), admin, map[string]any{"canApprove": true}).Code, 0, "加上审批能力")
	if requestable() || reload(g2) != model.TempRoleRevoked {
		t.Errorf("加上审批能力后应取消可申请并撤销: requestable=%v status=%s", requestable(), reload(g2))
	}
	// 手动关掉:也撤销
	eq(t, app.do(http.MethodPatch, "/api/v1/roles/"+itoa(tmp.ID), admin, map[string]any{"canApprove": false}).Code, 0, "去掉审批能力")
	eq(t, set(tmp.ID, true, 7).Code, 0, "再标为可申请")
	g3 := grant()
	eq(t, set(tmp.ID, false, 0).Code, 0, "关掉可申请")
	if reload(g3) != model.TempRoleRevoked {
		t.Error("关掉可申请应撤销还没结束的临时授权")
	}
	app.mustAudit("admin.role.temp.revokeAll", "批量撤销记审计")
	if r := app.do(http.MethodPut, "/api/v1/roles/"+itoa(tmp.ID)+"/requestable", app.login("zhaolei@aegisdb.io", "aegisdb123"),
		map[string]any{"requestable": true, "maxDays": 7}); r.Code == 0 {
		t.Error("非管理员不能改")
	}
}
