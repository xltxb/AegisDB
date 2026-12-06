package bootstrap

// 功能矩阵(#226,ADR 0028):每个入口在"矩阵说不支持"时拒绝,错误码统一是 42700。
//
// 拿 Snowflake 当一个只声明了"执行 / 取消 / 审核"的引擎(假 Runner 挂上去,矩阵在测试里收窄),逐个入口
// 敲一遍。现有引擎(MySQL / PostgreSQL / Oracle)的入口各有自己的用例,这里不重复。
// 发布前预检与 OSC 不是接口入口,用例在 service 包(features_test.go)。

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/engines"
	"aegisdb/internal/gateway"
	"aegisdb/internal/model"
	"aegisdb/pkg/resp"
)

func TestEngineFeatures_EveryEntryRefusesWhatTheMatrixDenies(t *testing.T) {
	engines.MarkDrivableForTest(t, engines.Snowflake)
	engines.SetFeaturesForTest(t, engines.Snowflake, engines.FeatExec, engines.FeatCancel, engines.FeatReview)
	fake := &docRunner{readOnly: true}
	gateway.RegisterRunnerForTest(t, engines.Snowflake, func(*model.Connection) (gateway.Runner, error) { return fake, nil })
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")

	r := app.do(http.MethodPost, "/api/v1/connections", admin, map[string]any{
		"name": "sf-feat", "engine": "Snowflake", "env": "dev", "username": "GW", "password": "pw",
		"database": "ANALYTICS", "options": map[string]string{"account": "acme"}, "tags": "analytics",
	})
	if r.Code != 0 {
		t.Fatalf("新建连接: %s", r.Msg)
	}
	var conn model.Connection
	_ = json.Unmarshal(r.Data, &conn)
	id := itoa(conn.ID)

	refused := func(what string, r apiResp, word string) {
		t.Helper()
		if r.Code != resp.CodeEngineUnsupported || !strings.Contains(r.Msg, "Snowflake 不支持"+word) || len(r.MsgRef) == 0 {
			t.Errorf("%s: code=%d msg=%q ref=%s", what, r.Code, r.Msg, r.MsgRef)
		}
	}

	// ---- 元数据浏览:库表树、补全、对象、源码、程序包、失效对象、编译、元数据缓存与同步
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/connections/" + id + "/schema"},
		{http.MethodGet, "/connections/" + id + "/columns?table=t"},
		{http.MethodGet, "/connections/" + id + "/objects"},
		{http.MethodGet, "/connections/" + id + "/object-source?type=FUNCTION&name=f"},
		{http.MethodPost, "/connections/" + id + "/packages/download"},
		{http.MethodGet, "/connections/" + id + "/objects/invalid"},
		{http.MethodPost, "/connections/" + id + "/objects/compile"},
		{http.MethodPost, "/connections/" + id + "/objects/recompile"},
		{http.MethodGet, "/connections/" + id + "/metadata"},
		{http.MethodPost, "/connections/" + id + "/metadata/sync"},
		{http.MethodGet, "/connections/" + id + "/metadata/sync"},
	} {
		refused(c.method+" "+c.path, app.do(c.method, "/api/v1"+c.path, admin, map[string]any{}), "浏览库表结构")
	}

	// ---- 导出
	refused("导出", app.do(http.MethodPost, "/api/v1/export", admin, map[string]any{
		"connectionId": conn.ID, "sql": "SELECT 1", "name": "x",
	}), "数据导出")

	// ---- 结构对比:下拉里没有它,点名要也拒
	var diffConns []struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/schema-diff/connections", admin, nil).Data, &diffConns)
	for _, c := range diffConns {
		if c.ID == conn.ID {
			t.Error("结构对比的实例下拉里出现了不支持对比的引擎")
		}
	}
	refused("对比的库列表", app.do(http.MethodGet, "/api/v1/schema-diff/connections/"+id+"/databases", admin, nil), "结构对比")
	refused("对比的 schema 列表", app.do(http.MethodGet, "/api/v1/schema-diff/connections/"+id+"/schemas?database=x", admin, nil), "结构对比")
	side := map[string]any{"connectionId": conn.ID, "database": "ANALYTICS"}
	refused("对比", app.do(http.MethodPost, "/api/v1/schema-diff", admin, map[string]any{"left": side, "right": side}), "结构对比")

	// ---- 执行窗口:开不了;判定里也不放行(service 的 staysInDatabase)
	now := time.Now()
	refused("开执行窗口", app.do(http.MethodPost, "/api/v1/exec-windows", admin, map[string]any{
		"name": "w", "enabled": true, "connectionId": conn.ID, "database": "ANALYTICS", "kind": "once",
		"timezone": "Asia/Shanghai", "startsAt": now.Add(time.Hour), "endsAt": now.Add(2 * time.Hour),
	}), "执行窗口")

	// ---- 业务查询:标不了源;已经标过(矩阵收紧之前)的,源列表里没有它,查询 / 表 / 导出都拒
	refused("标记业务查询源", app.do(http.MethodPatch, "/api/v1/connections/"+id, admin, map[string]any{"bizQuery": true}), "业务查询")
	if err := app.repo.SetConnectionBizQuery(conn.ID, true); err != nil {
		t.Fatal(err)
	}
	me, _ := app.repo.FindUserByEmailCI("linwei@aegisdb.io")
	if err := app.repo.SaveQueryGrant(&model.QueryGrant{UserID: me.ID, ConnectionID: conn.ID, DBName: "ANALYTICS",
		AllowExport: true, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Status: model.GrantActive}); err != nil {
		t.Fatal(err)
	}
	biz := map[string]any{"sourceId": conn.ID, "database": "ANALYTICS", "sql": "SELECT name FROM t_person"}
	refused("业务查询", app.do(http.MethodPost, "/api/v1/bizquery/exec", admin, biz), "业务查询")
	refused("业务查询导出", app.do(http.MethodPost, "/api/v1/bizquery/export", admin, biz), "业务查询")
	refused("业务查询的表", app.do(http.MethodGet, "/api/v1/bizquery/tables?sourceId="+id+"&database=ANALYTICS", admin, nil), "业务查询")
	refused("申请时的库列表", app.do(http.MethodGet, "/api/v1/bizquery/apply/sources/"+id+"/databases", admin, nil), "业务查询")
	var applySources []struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/bizquery/apply/sources", admin, nil).Data, &applySources)
	for _, s := range applySources {
		if s.ID == conn.ID {
			t.Error("可申请的业务查询源里出现了不支持业务查询的引擎")
		}
	}
	// 开放接口:外部审批系统列不到它,也授不了
	owner, _ := app.repo.GetRoleByCode("owner")
	sa := app.createServiceAccount(admin, "审批系统", []int64{owner.ID}, nil).Email
	tok := app.issueClient(admin, "审批系统", sa, []string{"grant:read", "grant:write", "review:check"})
	var sources []struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(app.do(http.MethodGet, "/api/v1/open/query-sources", tok, nil).Data, &sources)
	for _, s := range sources {
		if s.ID == conn.ID {
			t.Error("开放接口的业务查询源里出现了不支持业务查询的引擎")
		}
	}
	refused("开放接口:源上的库", app.do(http.MethodGet, "/api/v1/open/query-sources/"+id+"/databases", tok, nil), "业务查询")

	// 业务查询声明了、导出没声明:查询的闸放过,导出的闸拦下
	engines.SetFeaturesForTest(t, engines.Snowflake, engines.FeatExec, engines.FeatBizQuery)
	refused("业务查询导出(只缺导出)", app.do(http.MethodPost, "/api/v1/bizquery/export", admin, biz), "数据导出")

	// ---- SQL 审核:矩阵里拿掉审核
	engines.SetFeaturesForTest(t, engines.Snowflake, engines.FeatExec, engines.FeatCancel)
	refused("SQL 审核", app.do(http.MethodPost, "/api/v1/sql-review/check", admin, map[string]any{
		"connectionId": conn.ID, "sql": "SELECT 1",
	}), " SQL 审核")
	refused("开放接口:SQL 审核", app.do(http.MethodPost, "/api/v1/open/sql-review", tok, map[string]any{
		"instance": "sf-feat", "sql": "SELECT 1",
	}), " SQL 审核")

	// ---- 执行路径:EXPLAIN、只读用户、执行本身。终端回的是一次失败的执行(code 0,failed),
	// 与驱动报错同一个形状;命令不到 Runner。
	termRefused := func(what, token string, connID int64, q, word string) {
		t.Helper()
		before := len(fake.commands())
		r := app.execSQL(token, connID, q)
		var o termOut
		_ = json.Unmarshal(r.Data, &o)
		if r.Code != 0 || !o.Failed || !strings.Contains(o.Output, "Snowflake 不支持"+word) {
			t.Errorf("%s: code=%d %+v", what, r.Code, o)
		}
		if len(fake.commands()) != before {
			t.Errorf("%s: 被拒的命令到了 Runner", what)
		}
	}
	if r := app.execSQL(admin, conn.ID, "SELECT name FROM t_person"); r.Code != 0 {
		t.Fatalf("矩阵声明了执行,应能执行: %s", r.Msg)
	}
	ro := app.login("zhaolei@aegisdb.io", "aegisdb123") // 研发只读,够得到 analytics 标签的实例
	r = app.do(http.MethodPost, "/api/v1/connections", admin, map[string]any{
		"name": "sf-feat-prod", "engine": "Snowflake", "env": "prod", "username": "GW", "password": "pw",
		"options": map[string]string{"account": "acme-prod"}, "tags": "analytics",
	})
	var prod model.Connection
	_ = json.Unmarshal(r.Data, &prod)
	termRefused("EXPLAIN", admin, conn.ID, "EXPLAIN SELECT name FROM t_person", "只取执行计划")
	// 只读用户:Runner 自己有只读手段(readOnly: true)也不行,矩阵没声明
	termRefused("只读用户", ro, prod.ID, "SELECT name FROM t_person", "只读用户执行")
	engines.SetFeaturesForTest(t, engines.Snowflake)
	termRefused("执行", admin, conn.ID, "SELECT name FROM t_person", "执行命令")
}
