package bootstrap

// 只读 MCP 服务(.scratch/ai-assist 工单 05,ADR 0025):用官方 SDK 的客户端走一遍 Streamable HTTP。

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"aegisdb/internal/engines"
	"aegisdb/internal/model"
)

type bearer struct {
	token string
	rt    http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.rt.RoundTrip(r)
}

func (a *testApp) mcpSession(t *testing.T, token string) (*mcp.ClientSession, error) {
	t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "test-ide", Version: "1"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	s, err := c.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   a.srv.URL + "/api/v1/open/mcp",
		HTTPClient: &http.Client{Transport: bearer{token, http.DefaultTransport}},
		MaxRetries: -1,
	}, nil)
	if err == nil {
		t.Cleanup(func() { s.Close() })
	}
	return s, err
}

// callJSON 调一个工具,把结构化结果解到 out;返回是否是工具层面的错误及其文字。
func callJSON(t *testing.T, s *mcp.ClientSession, name string, args map[string]any, out any) (isErr bool, text string) {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text += tc.Text
		}
	}
	if !res.IsError && out != nil {
		raw, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("%s 的结构化结果: %v (%s)", name, err, raw)
		}
	}
	return res.IsError, text
}

type mcpEnv struct {
	app   *testApp
	admin string
	token string
	conn  int64
	db    string
}

func newMCPEnv(t *testing.T, scopes ...string) *mcpEnv {
	t.Helper()
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	conn, db := app.newPGConn(admin, "mcp-pg", "dev", `CREATE TABLE orders (id INTEGER PRIMARY KEY, phone TEXT, status TEXT)`)
	tables := []model.MetaTable{{ConnectionID: conn, DBName: db, SchemaName: "public", Name: "orders", Kind: "table", Comment: "订单", SyncedAt: time.Now()}}
	cols := []model.MetaColumn{
		{ConnectionID: conn, DBName: db, SchemaName: "public", TableName_: "orders", Ordinal: 1, Name: "id", DataType: "integer", IsPK: true},
		{ConnectionID: conn, DBName: db, SchemaName: "public", TableName_: "orders", Ordinal: 2, Name: "phone", DataType: "text", Nullable: true, Comment: "手机号"},
	}
	if err := app.repo.ReplaceMetadata(conn, tables, cols); err != nil {
		t.Fatal(err)
	}
	owner, _ := app.repo.GetRoleByCode("owner")
	sa := app.createServiceAccount(admin, "IDE 助手", []int64{owner.ID}, nil).Email
	if len(scopes) == 0 {
		scopes = []string{model.ScopeMCPRead}
	}
	return &mcpEnv{app: app, admin: admin, token: app.issueClient(admin, "IDE", sa, scopes), conn: conn, db: db}
}

func TestMCP_ReadOnlyToolsOverStreamableHTTP(t *testing.T) {
	e := newMCPEnv(t)
	s, err := e.app.mcpSession(t, e.token)
	if err != nil {
		t.Fatalf("连接 MCP: %v", err)
	}
	if ir := s.InitializeResult(); ir == nil || ir.ServerInfo.Name != "aegisdb" || !strings.Contains(ir.Instructions, "只读") {
		t.Fatalf("initialize 应报出服务名与说明: %+v", ir)
	}
	tools, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range tools.Tools {
		names = append(names, tl.Name)
		if tl.Annotations == nil || !tl.Annotations.ReadOnlyHint {
			t.Errorf("%s 应标为只读", tl.Name)
		}
	}
	if strings.Join(names, ",") != "check_risk,describe_table,get_release,list_instances,list_tables,review_sql" &&
		len(names) != 6 {
		t.Fatalf("应有 6 个只读工具: %v", names)
	}

	var inst struct {
		Instances []struct{ Instance, Env, Engine string }
	}
	callJSON(t, s, "list_instances", nil, &inst)
	found := false
	for _, i := range inst.Instances {
		found = found || i.Instance == "mcp-pg"
	}
	if !found {
		t.Fatalf("应列出 mcp-pg: %+v", inst)
	}

	var tbl struct {
		Database string
		Tables   []struct{ Name, Kind, Comment string }
	}
	callJSON(t, s, "list_tables", map[string]any{"instance": "mcp-pg"}, &tbl)
	if tbl.Database != e.db || len(tbl.Tables) != 1 || tbl.Tables[0].Name != "orders" || tbl.Tables[0].Comment != "订单" {
		t.Fatalf("list_tables: %+v", tbl)
	}
	var desc struct {
		Columns []struct {
			Name       string
			Type       string
			PrimaryKey bool
		}
	}
	callJSON(t, s, "describe_table", map[string]any{"instance": "mcp-pg", "table": "orders"}, &desc)
	if len(desc.Columns) != 2 || desc.Columns[0].Name != "id" || !desc.Columns[0].PrimaryKey || desc.Columns[1].Type != "text" {
		t.Fatalf("describe_table: %+v", desc)
	}

	var rev struct {
		Passed   bool
		Findings []struct{ Rule, Level string }
	}
	callJSON(t, s, "review_sql", map[string]any{"instance": "mcp-pg", "sql": "DELETE FROM orders;"}, &rev)
	if rev.Passed || len(rev.Findings) == 0 {
		t.Fatalf("无 WHERE 的 DELETE 应审查不通过: %+v", rev)
	}

	var risk struct {
		Action           string
		RequiresApproval bool
	}
	callJSON(t, s, "check_risk", map[string]any{"instance": "mcp-pg", "sql": "UPDATE orders SET status = 'x' WHERE id = 1"}, &risk)
	if risk.Action == "" {
		t.Fatalf("check_risk 应给出结论: %+v", risk)
	}
	// 预判不执行
	if isErr, _ := callJSON(t, s, "check_risk", map[string]any{"instance": "mcp-pg", "sql": "DROP TABLE orders"}, &risk); isErr {
		t.Fatal("预判 DROP 不应报错")
	}
	pgExecDB(t, e.db, "SELECT 1 FROM orders") // 表还在

	if isErr, text := callJSON(t, s, "get_release", map[string]any{"relNo": "REL-999999"}, nil); !isErr || !strings.Contains(text, "REL-999999") {
		t.Fatalf("不存在的发布单应是工具层面的错误: %v %s", isErr, text)
	}

	// 每次工具调用都进审计,来源是开放接口,不记 SQL 原文
	// 无状态模式:不提供 SSE 流,GET 按规范回 405(文档里这么写的)
	req, _ := http.NewRequest(http.MethodGet, e.app.srv.URL+"/api/v1/open/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+e.token)
	req.Header.Set("Accept", "text/event-stream")
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /open/mcp 应回 405: %v %v", err, res)
	} else {
		res.Body.Close()
	}

	var rows []model.AuditLog
	e.app.repo.DB().Where("command LIKE ?", "mcp.%").Find(&rows)
	if len(rows) < 5 {
		t.Fatalf("工具调用应写审计: %d 条", len(rows))
	}
	for _, r := range rows {
		if r.Source != model.AuditSourceAPI || strings.Contains(r.Command, "DROP") || !strings.HasPrefix(r.Operator, "API:") {
			t.Fatalf("审计来源应是 api、操作者是凭据、不含 SQL: %+v", r)
		}
	}
}

func TestMCP_ScopeAndVisibility(t *testing.T) {
	// 没勾 mcp:read 的凭据(哪怕是默认的那一组范围)连不上
	e := newMCPEnv(t, model.ScopeReleaseCreate, model.ScopeReleaseRead, model.ScopeReviewCheck)
	if _, err := e.app.mcpSession(t, e.token); err == nil {
		t.Fatal("没有 mcp:read 的凭据不应连上 MCP")
	}
	// 错误的密钥
	if _, err := e.app.mcpSession(t, "nope.nope"); err == nil {
		t.Fatal("错误的凭据不应连上 MCP")
	}

	// 看不到的实例和不存在的实例说同一句话:服务账号只够得到 team-a 标签的实例,mcp-pg 没有这个标签
	owner, _ := e.app.repo.GetRoleByCode("owner")
	sa := e.app.createServiceAccount(e.admin, "受限助手", []int64{owner.ID}, []string{"team-a"}).Email
	s, err := e.app.mcpSession(t, e.app.issueClient(e.admin, "受限 IDE", sa, []string{model.ScopeMCPRead}))
	if err != nil {
		t.Fatal(err)
	}
	var inst struct{ Instances []struct{ Instance string } }
	callJSON(t, s, "list_instances", nil, &inst)
	for _, i := range inst.Instances {
		if i.Instance == "mcp-pg" {
			t.Fatal("够不到的实例不应列出")
		}
	}
	_, hidden := callJSON(t, s, "describe_table", map[string]any{"instance": "mcp-pg", "table": "orders"}, nil)
	_, missing := callJSON(t, s, "describe_table", map[string]any{"instance": "no-such", "table": "orders"}, nil)
	if !strings.Contains(hidden, "不存在或无权访问") || strings.Replace(hidden, "mcp-pg", "X", 1) != strings.Replace(missing, "no-such", "X", 1) {
		t.Fatalf("看不到与不存在应同一句话: %q / %q", hidden, missing)
	}
}

// 功能矩阵(ADR 0028):引擎不支持浏览库表时,读元数据缓存的两个工具与控制台的元数据接口一样拒绝 ——
// 哪怕缓存里还留着它以前的行。
func TestMCP_BrowseToolsFollowTheFeatureMatrix(t *testing.T) {
	e := newMCPEnv(t)
	s, err := e.app.mcpSession(t, e.token)
	if err != nil {
		t.Fatal(err)
	}
	conn, _ := e.app.repo.GetConnection(e.conn)
	id := engines.Resolve(conn.Engine).ID
	engines.SetFeaturesForTest(t, id, engines.FeatExec, engines.FeatCancel, engines.FeatReview)

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"list_tables", map[string]any{"instance": "mcp-pg"}},
		{"describe_table", map[string]any{"instance": "mcp-pg", "table": "orders"}},
	} {
		isErr, text := callJSON(t, s, tc.tool, tc.args, nil)
		if !isErr || !strings.Contains(text, "不支持浏览库表结构") {
			t.Fatalf("%s 应按功能矩阵拒绝: %v %q", tc.tool, isErr, text)
		}
	}
	// 控制台的同一个问题,同一个回答
	if r := e.app.do(http.MethodGet, "/api/v1/connections/"+itoa(e.conn)+"/metadata", e.admin, nil); r.Code != 42700 {
		t.Fatalf("控制台的元数据接口应报 42700: %+v", r)
	}
	// 不读元数据的工具照常
	var rev struct{ Passed bool }
	if isErr, text := callJSON(t, s, "review_sql", map[string]any{"instance": "mcp-pg", "sql": "SELECT 1;"}, &rev); isErr {
		t.Fatalf("review_sql 不受浏览功能影响: %s", text)
	}
}
