package bootstrap

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/chat"
	"aegisdb/internal/model"
)

// 临时角色(#469):生效期内并进这个人的有效角色 —— 菜单与实例范围跟着来;过期即失效,不等清理;
// 撤销即失效;临时成员不出现在「角色成员」里(不会成为审批人或收件人)。
func TestTempRole_EffectiveWhileActiveOnly(t *testing.T) {
	app := newTestApp(t)
	db := app.repo.DB()
	// 只读角色(夹具里已收窄到 analytics);临时角色带 orders 标签与「结构对比」菜单
	tmp := model.Role{Code: "tmp-orders", Name: "订单库临时", Layer: "L3", Requestable: true, TempMaxDays: 7}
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

// 申请与审批(#473):只有平台管理员能批、申请人不能批(开了自审批也不行);批准即生效、起算申请的天数;
// 已持有、天数越界、没写理由、重复申请都不收;撤回后可以再申请;批准前再核一次,角色不可申请了就不让批。
func TestTempRole_ApplyAndApprove(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	db := app.repo.DB()
	tmp := model.Role{Code: "tmp-orders", Name: "订单库临时", Layer: "L3"}
	mustCreate(t, db, &tmp)
	mustCreate(t, db, &model.RoleTag{RoleID: tmp.ID, Tag: "orders"})
	eq(t, app.do(http.MethodPut, "/api/v1/roles/"+itoa(tmp.ID)+"/requestable", admin, map[string]any{"requestable": true, "maxDays": 7}).Code, 0, "可申请")

	zl := app.login("zhaolei@aegisdb.io", "aegisdb123")
	apply := func(tok string, days int, reason string) apiResp {
		return app.do(http.MethodPost, "/api/v1/temp-roles/apply", tok, map[string]any{"roleId": tmp.ID, "days": days, "reason": reason})
	}
	r := app.do(http.MethodGet, "/api/v1/temp-roles/requestable", zl, nil)
	if r.Code != 0 || !strings.Contains(string(r.Data), `"code":"tmp-orders"`) || !strings.Contains(string(r.Data), `"maxDays":7`) {
		t.Fatalf("可申请的角色: %d %s", r.Code, r.Data)
	}
	if apply(zl, 8, "查订单").Code == 0 || apply(zl, 0, "查订单").Code == 0 || apply(zl, 3, " ").Code == 0 {
		t.Error("天数越界或没写理由不应收")
	}
	r = apply(zl, 3, "排查订单对账")
	eq(t, r.Code, 0, "申请:"+r.Msg)
	var res struct {
		ApNo       string `json:"apNo"`
		ApprovalID int64  `json:"approvalId"`
	}
	_ = json.Unmarshal(r.Data, &res)
	if apply(zl, 3, "再来一张").Code == 0 {
		t.Error("同一角色只能有一张待审批的申请")
	}
	if has(app.listConnNames(zl), "order-cluster") {
		t.Error("申请中不生效")
	}
	decide := func(tok string, verb string) apiResp {
		return app.do(http.MethodPost, "/api/v1/approvals/"+itoa(res.ApprovalID)+"/"+verb, tok, nil)
	}
	if decide(app.login("zhangwei@aegisdb.io", "aegisdb123"), "approve").Code == 0 {
		t.Error("DBA 负责人不是平台管理员,不能批")
	}
	if decide(zl, "approve").Code == 0 {
		t.Error("申请人不能批自己的")
	}
	r = decide(app.login("wangmin@aegisdb.io", "aegisdb123"), "approve")
	eq(t, r.Code, 0, "平台管理员批准:"+r.Msg)
	if !has(app.listConnNames(zl), "order-cluster") {
		t.Error("批准后应生效")
	}
	var mine []struct {
		Status string    `json:"status"`
		EndsAt time.Time `json:"endsAt"`
		ApNo   string    `json:"apNo"`
	}
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/temp-roles/mine", zl, nil).Data, &mine)
	if len(mine) != 1 || mine[0].Status != "active" || mine[0].ApNo != res.ApNo ||
		mine[0].EndsAt.Sub(time.Now()) < 71*time.Hour || mine[0].EndsAt.Sub(time.Now()) > 73*time.Hour {
		t.Errorf("我的临时角色: %+v", mine)
	}
	if r := apply(zl, 3, "续一下"); r.Code == 0 || !strings.Contains(r.Msg, "已经持有") {
		t.Errorf("已持有的不能再申请: %d %s", r.Code, r.Msg)
	}
	app.mustAudit("temprole.grant role=tmp-orders", "生效记审计")

	// 撤回后可再申请;开了自审批也不能批自己的
	ch := app.login("chenhao@aegisdb.io", "aegisdb123")
	r = apply(ch, 2, "临时排查")
	eq(t, r.Code, 0, "陈浩申请")
	var g1 struct{ GrantID int64 }
	_ = json.Unmarshal(r.Data, &g1)
	eq(t, app.do(http.MethodPost, "/api/v1/temp-roles/"+itoa(g1.GrantID)+"/cancel", ch, nil).Code, 0, "撤回")
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/temp-roles/mine", ch, nil).Data, &mine)
	if len(mine) != 1 || mine[0].Status != "cancelled" {
		t.Errorf("撤回后的状态: %+v", mine)
	}
	app.setSettings(admin, map[string]any{"approval.allowSelfApprove": true})
	r = apply(admin, 2, "管理员自己也申请")
	eq(t, r.Code, 0, "管理员申请")
	_ = json.Unmarshal(r.Data, &res)
	// 审批链本来不含申请人;这里硬塞一步进去,验的是决定那一刻的「不能自批」这道闸本身
	mustCreate(t, db, &model.ApprovalStep{ApprovalID: res.ApprovalID, StepOrder: 9, ApproverID: app.storedUser("linwei@aegisdb.io").ID, Approver: "Lin Wei", Status: "waiting"})
	if decide(admin, "approve").Code == 0 {
		t.Error("开了自审批,临时角色申请也不能自己批")
	}
	app.setSettings(admin, map[string]any{"approval.allowSelfApprove": false})

	// 建单之后审批人不再是平台管理员:决定那一刻再核,不能批
	r = apply(app.login("sunqi@aegisdb.io", "aegisdb123"), 2, "孙琪申请")
	eq(t, r.Code, 0, "孙琪申请")
	_ = json.Unmarshal(r.Data, &res)
	wm := app.storedUser("wangmin@aegisdb.io")
	l2 := app.roleIDByCode(admin, "l2")
	db.Model(&model.User{}).Where("id = ?", wm.ID).Update("role_id", l2)
	db.Where("user_id = ? AND role_id = ?", wm.ID, app.roleIDByCode(admin, "admin")).Delete(&model.RoleMember{})
	if r := decide(app.login("wangmin@aegisdb.io", "aegisdb123"), "approve"); r.Code == 0 {
		t.Error("已不是平台管理员的审批人不能批")
	}
	db.Model(&model.User{}).Where("id = ?", wm.ID).Update("role_id", app.roleIDByCode(admin, "admin"))
	mustCreate(t, db, &model.RoleMember{RoleID: app.roleIDByCode(admin, "admin"), UserID: wm.ID})

	// 批准前再核:角色不可申请了就不让批
	r = apply(ch, 2, "再申请")
	eq(t, r.Code, 0, "陈浩再申请")
	_ = json.Unmarshal(r.Data, &res)
	eq(t, app.do(http.MethodPut, "/api/v1/roles/"+itoa(tmp.ID)+"/requestable", admin, map[string]any{"requestable": false}).Code, 0, "关掉可申请")
	if r := decide(app.login("wangmin@aegisdb.io", "aegisdb123"), "approve"); r.Code == 0 || !strings.Contains(r.Msg, "不能申请") {
		t.Errorf("角色已不可申请,不应能批,且要说明原因: %d %s", r.Code, r.Msg)
	}
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/temp-roles/mine", ch, nil).Data, &mine)
	if len(mine) == 0 || mine[0].Status != "pending" {
		t.Errorf("没批准应仍在申请中: %+v", mine)
	}
}

// tempRoleSetup 建一个可申请的角色(orders 标签,最长 7 天),并让赵磊经申请 + 平台管理员批准拿到 3 天。
func tempRoleSetup(t *testing.T, app *testApp) (role model.Role, grantID int64) {
	t.Helper()
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	role = model.Role{Code: "tmp-orders", Name: "订单库临时", Layer: "L3"}
	mustCreate(t, app.repo.DB(), &role)
	mustCreate(t, app.repo.DB(), &model.RoleTag{RoleID: role.ID, Tag: "orders"})
	eq(t, app.do(http.MethodPut, "/api/v1/roles/"+itoa(role.ID)+"/requestable", admin, map[string]any{"requestable": true, "maxDays": 7}).Code, 0, "可申请")
	zl := app.login("zhaolei@aegisdb.io", "aegisdb123")
	r := app.do(http.MethodPost, "/api/v1/temp-roles/apply", zl, map[string]any{"roleId": role.ID, "days": 3, "reason": "对账"})
	eq(t, r.Code, 0, "申请:"+r.Msg)
	var res struct {
		ApprovalID int64 `json:"approvalId"`
		GrantID    int64 `json:"grantId"`
	}
	_ = json.Unmarshal(r.Data, &res)
	eq(t, app.do(http.MethodPost, "/api/v1/approvals/"+itoa(res.ApprovalID)+"/approve", app.login("wangmin@aegisdb.io", "aegisdb123"), nil).Code, 0, "批准")
	return role, res.GrantID
}

// 续期(#475):走审批,批准后原授权的结束时间往后延、提醒清空;待审批时不能再提;结束了的不能续;天数受上限。
func TestTempRole_Renew(t *testing.T) {
	app := newTestApp(t)
	db := app.repo.DB()
	_, gid := tempRoleSetup(t, app)
	zl := app.login("zhaolei@aegisdb.io", "aegisdb123")
	var before model.TempRoleGrant
	db.First(&before, gid)
	db.Model(&before).Update("reminded_at", time.Now())
	renew := func(days int) apiResp {
		return app.do(http.MethodPost, "/api/v1/temp-roles/"+itoa(gid)+"/renew", zl, map[string]any{"days": days, "reason": "还没查完"})
	}
	if renew(8).Code == 0 {
		t.Error("续期天数也受上限")
	}
	r := renew(2)
	eq(t, r.Code, 0, "续期申请:"+r.Msg)
	var res struct {
		ApprovalID int64 `json:"approvalId"`
	}
	_ = json.Unmarshal(r.Data, &res)
	if renew(2).Code == 0 {
		t.Error("已有待审批的续期,不能再提")
	}
	if r := app.do(http.MethodPost, "/api/v1/temp-roles/"+itoa(gid)+"/renew", app.login("chenhao@aegisdb.io", "aegisdb123"),
		map[string]any{"days": 2, "reason": "x"}); r.Code == 0 {
		t.Error("不能续别人的")
	}
	eq(t, app.do(http.MethodPost, "/api/v1/approvals/"+itoa(res.ApprovalID)+"/approve", app.login("wangmin@aegisdb.io", "aegisdb123"), nil).Code, 0, "批准续期")
	var after model.TempRoleGrant
	db.First(&after, gid)
	if d := after.EndsAt.Sub(before.EndsAt); d < 47*time.Hour || d > 49*time.Hour || after.RemindedAt != nil || after.Status != model.TempRoleActive {
		t.Errorf("续期后应往后延 2 天并清掉提醒: %v → %v reminded=%v status=%s", before.EndsAt, after.EndsAt, after.RemindedAt, after.Status)
	}
	if !has(app.listConnNames(zl), "order-cluster") {
		t.Error("续期后仍生效")
	}
	app.mustAudit("temprole.renew role=tmp-orders", "续期记审计")

	db.Model(&after).Update("ends_at", time.Now().Add(-time.Minute))
	if renew(2).Code == 0 {
		t.Error("结束了的不能续,要重新申请")
	}
}

// 放弃与撤销(#475):本人可放弃自己的、不能放弃别人的;平台管理员可撤销、非管理员不能;撤销即失效、通知本人、记审计。
func TestTempRole_RelinquishAndRevoke(t *testing.T) {
	app := newTestApp(t)
	db := app.repo.DB()
	role, gid := tempRoleSetup(t, app)
	zl := app.login("zhaolei@aegisdb.io", "aegisdb123")
	ch := app.login("chenhao@aegisdb.io", "aegisdb123")
	if app.do(http.MethodPost, "/api/v1/temp-roles/"+itoa(gid)+"/relinquish", ch, nil).Code == 0 {
		t.Error("不能放弃别人的")
	}
	eq(t, app.do(http.MethodPost, "/api/v1/temp-roles/"+itoa(gid)+"/relinquish", zl, nil).Code, 0, "本人放弃")
	if has(app.listConnNames(zl), "order-cluster") {
		t.Error("放弃后即失效")
	}
	app.mustAudit("temprole.relinquish role=tmp-orders", "放弃记审计")

	g := model.TempRoleGrant{UserID: app.storedUser("zhaolei@aegisdb.io").ID, RoleID: role.ID, StartsAt: time.Now().Add(-time.Hour),
		EndsAt: time.Now().Add(time.Hour), Status: model.TempRoleActive}
	mustCreate(t, db, &g)
	if app.do(http.MethodPost, "/api/v1/temp-roles/"+itoa(g.ID)+"/revoke", zl, nil).Code == 0 {
		t.Error("非管理员不能撤销")
	}
	// 服务层自己也挡(接口之外的调用方不靠路由那道闸)
	if err := app.svc.RevokeTempRole(app.storedUser("zhangwei@aegisdb.io"), g.ID, ""); err == nil {
		t.Error("服务层也应挡住非管理员撤销")
	}
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	eq(t, app.do(http.MethodPost, "/api/v1/temp-roles/"+itoa(g.ID)+"/revoke", admin, map[string]any{"reason": "已离岗"}).Code, 0, "撤销")
	if has(app.listConnNames(zl), "order-cluster") {
		t.Error("撤销后即失效")
	}
	if app.do(http.MethodPost, "/api/v1/temp-roles/"+itoa(g.ID)+"/revoke", admin, nil).Code == 0 {
		t.Error("已结束的不能再撤销")
	}
	var n int64
	db.Model(&model.Notification{}).Where("user_id = ? AND type = ?", g.UserID, model.NotifTempRoleRevoked).Count(&n)
	eq(t, n, int64(1), "撤销通知本人")
	app.mustAudit("temprole.revoke role=tmp-orders", "撤销记审计")
}

// 到期清理与提醒(#475):到期的标成 expired 并记审计;一天内到期的提醒一次(站内 + 聊天私信),再跑不重复;
// 更晚到期的不提醒;管理员列表可按状态筛。
func TestTempRole_SweepExpireAndRemind(t *testing.T) {
	app := newTestApp(t)
	db := app.repo.DB()
	role := model.Role{Code: "tmp-x", Name: "临时 X", Layer: "L3"}
	mustCreate(t, db, &role)
	lark := newFakeChat(chatBot, "AegisBot")
	app.svc.SetChatTransport(chat.Lark, lark)
	app.bindRow("zhaolei@aegisdb.io", chat.Lark, chatBot)
	uid := app.storedUser("zhaolei@aegisdb.io").ID
	now := time.Now()
	mk := func(ends time.Duration) *model.TempRoleGrant {
		g := model.TempRoleGrant{UserID: uid, RoleID: role.ID, StartsAt: now.Add(-48 * time.Hour), EndsAt: now.Add(ends), Status: model.TempRoleActive}
		mustCreate(t, db, &g)
		return &g
	}
	ended, soon, later := mk(-time.Minute), mk(12*time.Hour), mk(72*time.Hour)

	exp, rem := app.svc.SweepTempRoles(now)
	if exp != 1 || rem != 1 {
		t.Fatalf("应过期 1 条、提醒 1 条,实际 %d / %d", exp, rem)
	}
	status := func(g *model.TempRoleGrant) model.TempRoleGrant {
		var x model.TempRoleGrant
		db.First(&x, g.ID)
		return x
	}
	if status(ended).Status != model.TempRoleExpired || status(soon).RemindedAt == nil || status(later).RemindedAt != nil {
		t.Errorf("清理结果: ended=%s soon=%v later=%v", status(ended).Status, status(soon).RemindedAt, status(later).RemindedAt)
	}
	app.mustAudit("temprole.expire role=tmp-x", "到期记审计")
	var n int64
	db.Model(&model.Notification{}).Where("user_id = ? AND type = ?", uid, model.NotifTempRoleExpiring).Count(&n)
	eq(t, n, int64(1), "站内提醒一次")
	if s := lark.sends(); len(s) != 1 || s[0].Card.Token != "" || !strings.Contains(s[0].Card.Title, "临时 X") {
		t.Errorf("聊天私信: %+v", s)
	}
	if exp, rem := app.svc.SweepTempRoles(now.Add(time.Minute)); exp != 0 || rem != 0 {
		t.Errorf("再跑不重复: %d / %d", exp, rem)
	}
	// 两个副本同时取到同一条:只有先标上的那个提醒
	if n, _ := app.repo.MarkTempRoleReminded(later.ID, now); n != 1 {
		t.Error("第一次标记应成功")
	}
	if n, _ := app.repo.MarkTempRoleReminded(later.ID, now); n != 0 {
		t.Error("已提醒过的不能再标(多副本不重复提醒)")
	}

	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	r := app.do(http.MethodGet, "/api/v1/temp-roles?status=expired", admin, nil)
	var rows []struct {
		ID       int64  `json:"id"`
		RoleName string `json:"roleName"`
		Email    string `json:"email"`
	}
	_ = json.Unmarshal(r.Data, &rows)
	if r.Code != 0 || len(rows) != 1 || rows[0].ID != ended.ID || rows[0].Email != "zhaolei@aegisdb.io" {
		t.Errorf("管理员按状态筛: %d %s", r.Code, r.Data)
	}
	if app.do(http.MethodGet, "/api/v1/temp-roles", app.login("zhaolei@aegisdb.io", "aegisdb123"), nil).Code == 0 {
		t.Error("非管理员不能看全部")
	}
}

// 权限复核(#479):角色、单独设的标签、临时角色、查询授权、最近登录;很久没用与快到期的标记;
// 只给平台管理员与审计员;导出 CSV 带 BOM、防公式注入、记审计。
func TestAccessReview(t *testing.T) {
	app := newTestApp(t)
	db := app.repo.DB()
	admin := app.login("linwei@aegisdb.io", "aegisdb123") // 登录 = 有一条 login 审计
	role := model.Role{Code: "tmp-x", Name: "临时 X", Layer: "L3", Requestable: true, TempMaxDays: 7}
	mustCreate(t, db, &role)
	zl := app.storedUser("zhaolei@aegisdb.io")
	mustCreate(t, db, &model.TempRoleGrant{UserID: zl.ID, RoleID: role.ID, StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(48 * time.Hour), Status: model.TempRoleActive})
	ch := app.storedUser("chenhao@aegisdb.io")
	conn := app.connIDByName(admin, "analytics-ro")
	mustCreate(t, db, &model.QueryGrant{UserID: ch.ID, ConnectionID: conn, DBName: "events", StartsAt: time.Now().Add(-time.Hour),
		EndsAt: time.Now().AddDate(0, 0, 30), Status: "active"})
	eq(t, app.setUserTags(admin, ch.ID, []string{"analytics"}).Code, 0, "陈浩单独设标签")
	db.Model(&model.User{}).Where("id = ?", app.storedUser("sunqi@aegisdb.io").ID).Update("dept", "=HYPERLINK(\"http://x\")")

	r := app.do(http.MethodGet, "/api/v1/access-review", app.login("hujun@aegisdb.io", "aegisdb123"), nil)
	eq(t, r.Code, 0, "审计员可看:"+r.Msg)
	var d struct {
		Rows []struct {
			Email       string `json:"email"`
			Roles       []string
			Tags        []string
			TempRoles   []struct{ Role string }       `json:"tempRoles"`
			QueryGrants []struct{ Source, DB string } `json:"queryGrants"`
			LastLogin   *time.Time                    `json:"lastLogin"`
			Stale       bool                          `json:"stale"`
			Expiring    bool                          `json:"expiring"`
		} `json:"rows"`
	}
	_ = json.Unmarshal(r.Data, &d)
	row := func(email string) int {
		for i, x := range d.Rows {
			if x.Email == email {
				return i
			}
		}
		t.Fatalf("没有 %s", email)
		return -1
	}
	if x := d.Rows[row("zhaolei@aegisdb.io")]; len(x.TempRoles) != 1 || x.TempRoles[0].Role != "临时 X" || !x.Expiring {
		t.Errorf("赵磊:临时角色 2 天后到期,应标快到期: %+v", x)
	}
	if x := d.Rows[row("chenhao@aegisdb.io")]; len(x.QueryGrants) != 1 || x.QueryGrants[0].DB != "events" || x.Expiring ||
		len(x.Tags) != 1 || x.Tags[0] != "analytics" {
		t.Errorf("陈浩:查询授权 30 天后到期不算快到期、单独设了标签: %+v", x)
	}
	if x := d.Rows[row("linwei@aegisdb.io")]; x.LastLogin == nil || x.Stale || len(x.Roles) == 0 {
		t.Errorf("林薇刚登录过,不算很久没用: %+v", x)
	}
	if x := d.Rows[row("sunqi@aegisdb.io")]; !x.Stale {
		t.Errorf("孙琪从没登录过,应标很久没用: %+v", x)
	}
	if x := d.Rows[row("qianyi@aegisdb.io")]; x.Stale {
		t.Error("停用的账号不算很久没用(它本来就用不了)")
	}
	if app.do(http.MethodGet, "/api/v1/access-review", app.login("zhangwei@aegisdb.io", "aegisdb123"), nil).Code == 0 {
		t.Error("DBA 负责人不能看")
	}

	raw := string(app.raw(http.MethodGet, "/api/v1/access-review/export", admin))
	if !strings.HasPrefix(raw, "\xef\xbb\xbf用户,邮箱") || !strings.Contains(raw, "临时 X(") || !strings.Contains(raw, `'=HYPERLINK`) {
		t.Errorf("CSV: %.400s", raw)
	}
	app.mustAudit("access.review.export rows=", "导出记审计")

	// 阈值是设置项(#489):查询授权 40 天内到期算快到期 → 陈浩 30 天后到期的那条就算了;越界的值不收
	app.setSettings(admin, map[string]any{"review.grantExpiringDays": 40, "review.staleDays": 30})
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/access-review", admin, nil).Data, &d)
	if x := d.Rows[row("chenhao@aegisdb.io")]; !x.Expiring {
		t.Errorf("调大阈值后应算快到期: %+v", x)
	}
	for _, bad := range []map[string]any{{"review.staleDays": 0}, {"review.tempExpiringDays": 91}, {"tempRole.maxDays": 366}} {
		if r := app.do(http.MethodPut, "/api/v1/settings", admin, bad); r.Code == 0 {
			t.Errorf("越界的值不应收: %v", bad)
		}
	}
}

// 权限申请自助化端到端验收(#481,真实 PG):管理员把角色标为可申请 → 只读用户申请 → 平台管理员批准 →
// 在那台实例上真的能执行 → 到期后执行被拒 → 清理任务标成过期并记审计 → 复核里不再列出这条临时角色。
func TestTempRole_AcceptanceEndToEnd(t *testing.T) {
	app := newTestApp(t)
	db := app.repo.DB()
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	conn := app.realPGConnIn(admin, "dev", "tr-acc")
	db.Model(&model.Connection{}).Where("id = ?", conn).Update("tags", "tr-acc")
	role := model.Role{Code: "tmp-tracc", Name: "验收临时", Layer: "L3"}
	mustCreate(t, db, &role)
	mustCreate(t, db, &model.RoleTag{RoleID: role.ID, Tag: "tr-acc"})
	eq(t, app.do(http.MethodPut, "/api/v1/roles/"+itoa(role.ID)+"/requestable", admin, map[string]any{"requestable": true, "maxDays": 7}).Code, 0, "标为可申请")

	zl := app.login("zhaolei@aegisdb.io", "aegisdb123")
	exec := func() apiResp {
		return app.do(http.MethodPost, "/api/v1/terminal/exec", zl, map[string]any{"connectionId": conn, "sql": "SELECT 1 AS ok", "reason": "验收"})
	}
	if r := exec(); r.Code == 0 {
		t.Fatal("前提:没有临时角色时不能在这台实例上执行")
	}
	r := app.do(http.MethodPost, "/api/v1/temp-roles/apply", zl, map[string]any{"roleId": role.ID, "days": 1, "reason": "验收:排查"})
	eq(t, r.Code, 0, "申请:"+r.Msg)
	var res struct {
		ApprovalID int64 `json:"approvalId"`
		GrantID    int64 `json:"grantId"`
	}
	_ = json.Unmarshal(r.Data, &res)
	eq(t, app.do(http.MethodPost, "/api/v1/approvals/"+itoa(res.ApprovalID)+"/approve", app.login("wangmin@aegisdb.io", "aegisdb123"), nil).Code, 0, "批准")

	if r := exec(); r.Code != 0 || !strings.Contains(string(r.Data), `"ok"`) {
		t.Fatalf("批准后应能执行: %d %s %.200s", r.Code, r.Msg, r.Data)
	}

	// 到期:改结束时间模拟时间过去,状态仍是 active(清理还没跑)—— 执行照样被拒
	db.Model(&model.TempRoleGrant{}).Where("id = ?", res.GrantID).Update("ends_at", time.Now().Add(-time.Minute))
	if r := exec(); r.Code == 0 {
		t.Fatal("到期后应不能执行")
	}
	if exp, _ := app.svc.SweepTempRoles(time.Now()); exp != 1 {
		t.Errorf("清理应标 1 条过期,实际 %d", exp)
	}
	app.mustAudit("temprole.expire role=tmp-tracc", "过期记审计")
	app.mustAudit("temprole.grant role=tmp-tracc", "生效记审计")

	rv := app.do(http.MethodGet, "/api/v1/access-review", admin, nil)
	if rv.Code != 0 || strings.Contains(string(rv.Data), "验收临时") {
		t.Errorf("复核里不应再列出过期的临时角色: %d %.300s", rv.Code, rv.Data)
	}
}

// 安全复查的收紧(#483)。
func TestTempRole_ReviewHardening(t *testing.T) {
	app := newTestApp(t)
	db := app.repo.DB()
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	role, gid := tempRoleSetup(t, app)
	zl := app.login("zhaolei@aegisdb.io", "aegisdb123")
	uid := app.storedUser("zhaolei@aegisdb.io").ID

	// T1:批准即生效的临时角色单不能撤回(撤回改不了已生效的授权)
	var g model.TempRoleGrant
	db.First(&g, gid)
	if r := app.do(http.MethodPost, "/api/v1/approvals/"+itoa(g.ApprovalID)+"/cancel", zl, nil); r.Code == 0 {
		t.Error("已批准的临时角色单不应能撤回")
	}
	if r := app.do(http.MethodPost, "/api/v1/approvals/"+itoa(g.ApprovalID)+"/cancel", admin, nil); r.Code == 0 {
		t.Error("管理员也不能撤回它(收回走撤销)")
	}

	// T5:同一人同一角色有两条生效记录时,放弃一并结束
	mustCreate(t, db, &model.TempRoleGrant{UserID: uid, RoleID: role.ID, StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour), Status: model.TempRoleActive})
	eq(t, app.do(http.MethodPost, "/api/v1/temp-roles/"+itoa(gid)+"/relinquish", zl, nil).Code, 0, "放弃")
	var left int64
	db.Model(&model.TempRoleGrant{}).Where("user_id = ? AND role_id = ? AND status = ?", uid, role.ID, model.TempRoleActive).Count(&left)
	eq(t, left, int64(0), "同角色的生效记录应全部结束")

	// T3:角色已不可申请时,残留的生效记录(批准与角色变化之间的时间差里批下来的)不生效
	g2 := model.TempRoleGrant{UserID: uid, RoleID: role.ID, StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour), Status: model.TempRoleActive}
	mustCreate(t, db, &g2)
	if !has(app.listConnNames(zl), "order-cluster") {
		t.Fatal("前提:可申请的角色上生效")
	}
	db.Model(&model.Role{}).Where("id = ?", role.ID).Update("requestable", false) // 直接改库:模拟没走撤销的那一下
	if has(app.listConnNames(zl), "order-cluster") {
		t.Error("角色已不可申请,残留的临时授权不应生效")
	}
	db.Model(&model.Role{}).Where("id = ?", role.ID).Update("requestable", true)

	// T4:用读出时的旧对象写回基本信息,不覆盖别处改过的可申请 / 最长天数
	stale, _ := app.repo.GetRole(role.ID)
	db.Model(&model.Role{}).Where("id = ?", role.ID).Updates(map[string]any{"requestable": false, "temp_max_days": 0})
	stale.Name = "订单库临时(改名)"
	if err := app.repo.UpdateRole(stale); err != nil {
		t.Fatal(err)
	}
	var after model.Role
	db.First(&after, role.ID)
	if after.Requestable || after.Name != "订单库临时(改名)" {
		t.Errorf("改名不应把可申请写回: %+v", after)
	}

	// T2:DBA 负责人(owner)即使去掉审批能力、设了标签也不能开放申请
	owner := app.roleIDByCode(admin, "owner")
	db.Model(&model.Role{}).Where("id = ?", owner).Update("can_approve", false)
	mustCreate(t, db, &model.RoleTag{RoleID: owner, Tag: "orders"})
	if r := app.do(http.MethodPut, "/api/v1/roles/"+itoa(owner)+"/requestable", admin, map[string]any{"requestable": true, "maxDays": 3}); r.Code == 0 {
		t.Error("owner 不应能开放申请(它按代号拿到全员审计)")
	}

	// T6:复核导出的邮箱列同样防公式注入
	db.Model(&model.User{}).Where("id = ?", uid).Update("email", "=1+2@x.co")
	if raw := string(app.raw(http.MethodGet, "/api/v1/access-review/export", admin)); !strings.Contains(raw, "'=1+2@x.co") {
		t.Errorf("邮箱列应垫单引号: %.300s", raw)
	}
}
