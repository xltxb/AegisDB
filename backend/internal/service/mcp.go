package service

// 只读 MCP 服务(.scratch/ai-assist 工单 05,ADR 0025)。
//
// 挂在开放接口下(/api/v1/open/mcp):鉴权、限流、IP 白名单、审计来源都与开放接口同一套。
// 每个请求以 API 客户端绑定的服务账号身份执行 —— 实例可见性、能力矩阵照常生效;
// 工具全是只读的:提交变更、执行 SQL 不经 MCP。每次工具调用写一条审计(mcp.<工具名>,不记 SQL 原文)。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/dto"
	"aegisdb/internal/engines"
	"aegisdb/internal/gateway"
	"aegisdb/internal/model"
)

// MCPServerVersion 是 initialize 时报给客户端的版本。
const MCPServerVersion = "1.0.0"

// mcpSchemas 让每个请求新建的 Server 共用推断好的 JSON Schema(无状态模式下每个请求一个 Server)。
var mcpSchemas = mcp.NewSchemaCache()

const mcpInstructions = `AegisDB 是数据库管理网关。这里的工具都是只读的:
- list_instances 列出你能访问的数据库实例;其余工具的 instance 参数用这里返回的名字。
- list_tables / describe_table 读网关的元数据缓存(定期同步,可能略旧),不连目标库。
- review_sql 按网关的规范规则库审查 SQL(与发布流水线同一套规则),可附带 AI 意见。
- check_risk 预判一段 SQL 在网关上执行时会被放行、转审批还是拒绝,不会执行它。
- get_release 查询本凭据提交的发布单状态。
要真正执行或发布变更,请走网关的终端或发布流程,由人提交并按审批流处理。`

// MCPServer 建一个绑定到 u(服务账号)与 cl(API 客户端)的只读 MCP 服务。
func (s *Services) MCPServer(u *model.User, cl *model.APIClient) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "aegisdb", Title: "AegisDB", Version: MCPServerVersion},
		&mcp.ServerOptions{Instructions: mcpInstructions, SchemaCache: mcpSchemas})
	t := &mcpTools{s: s, u: u, cl: cl}
	ro := &mcp.ToolAnnotations{ReadOnlyHint: true}
	mcp.AddTool(srv, &mcp.Tool{Name: "list_instances", Title: "列出实例", Annotations: ro,
		Description: "列出这个凭据能访问的数据库实例:名字、环境、引擎、默认库、状态。"}, t.listInstances)
	mcp.AddTool(srv, &mcp.Tool{Name: "list_tables", Title: "列出表", Annotations: ro,
		Description: "列出一台实例某个库里的表和视图(来自网关的元数据缓存,不连目标库)。"}, t.listTables)
	mcp.AddTool(srv, &mcp.Tool{Name: "describe_table", Title: "查看表结构", Annotations: ro,
		Description: "查看一张表的列:名字、类型、是否可空、是否主键、默认值、注释(来自网关的元数据缓存)。"}, t.describeTable)
	mcp.AddTool(srv, &mcp.Tool{Name: "review_sql", Title: "规范审查", Annotations: ro,
		Description: "按网关的规范规则库审查 SQL,返回是否通过与每条发现;ai=true 时附带 AI 意见(需网关开启)。不建单、不执行。"}, t.reviewSQL)
	mcp.AddTool(srv, &mcp.Tool{Name: "check_risk", Title: "风险预判", Annotations: ro,
		Description: "预判一段 SQL 在指定实例上由这个凭据执行时,网关会放行(allow)、转审批(approve)还是拒绝(deny),以及命中的规则。不会执行 SQL。"}, t.checkRisk)
	mcp.AddTool(srv, &mcp.Tool{Name: "get_release", Title: "查询发布单", Annotations: ro,
		Description: "按单号查询本凭据提交的发布单的状态、阶段与执行日志。"}, t.getRelease)
	return srv
}

type mcpTools struct {
	s  *Services
	u  *model.User
	cl *model.APIClient
}

// conn 按实例名找到连接,并确认这个服务账号够得到它 —— 够不到的实例与不存在的实例说同一句话,
// 免得靠枚举名字问出哪些实例存在。
func (t *mcpTools) conn(name string) (*model.Connection, error) {
	c, err := t.s.resolveConnection(0, strings.TrimSpace(name))
	if err != nil || !t.s.canAccessConn(t.u, c) {
		return nil, apimsg.Errorf("实例不存在或无权访问:%s", name)
	}
	return c, nil
}

// browsable 是读元数据缓存的工具的闸:与控制台的 /connections/:id/metadata 等接口同一道
// (功能矩阵,ADR 0028)。不支持浏览库表的引擎不同步元数据,缓存里也许还留着它以前的行 —— 不给。
// 在 conn 之后调用:先确认够得到,才说这台实例是什么引擎、能不能浏览。
func (t *mcpTools) browsable(c *model.Connection) error {
	return gateway.RequireFeature(c, engines.FeatBrowse)
}

func (t *mcpTools) audit(conn *model.Connection, format string, args ...any) {
	t.s.recordAuditBy(t.u, apiOperator(t.cl), conn, fmt.Sprintf(format, args...), model.RiskLow, model.ResultExecuted, "", "")
}

// ---- list_instances

type mcpInstance struct {
	Instance string `json:"instance"`
	Env      string `json:"env"`
	Engine   string `json:"engine"`
	Database string `json:"database"`
	Status   string `json:"status"`
}

type mcpInstancesOut struct {
	Instances []mcpInstance `json:"instances"`
}

func (t *mcpTools) listInstances(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, mcpInstancesOut, error) {
	conns, err := t.s.AccessibleConnections(t.u)
	if err != nil {
		return nil, mcpInstancesOut{}, err
	}
	out := mcpInstancesOut{Instances: make([]mcpInstance, 0, len(conns))}
	for _, c := range conns {
		out.Instances = append(out.Instances, mcpInstance{Instance: c.Name, Env: c.Env, Engine: c.Engine, Database: c.Database, Status: c.Status})
	}
	t.audit(nil, "mcp.list_instances · %d 台", len(out.Instances))
	return nil, out, nil
}

// ---- list_tables

type mcpTablesIn struct {
	Instance string `json:"instance" jsonschema:"实例名(list_instances 返回的 instance)"`
	Database string `json:"database,omitempty" jsonschema:"库名;不填用实例的默认库"`
}

type mcpTable struct {
	Schema  string `json:"schema,omitempty"`
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Comment string `json:"comment,omitempty"`
}

type mcpTablesOut struct {
	Database  string     `json:"database"`
	Tables    []mcpTable `json:"tables"`
	Truncated bool       `json:"truncated,omitempty"`
	Note      string     `json:"note,omitempty"`
}

// mcpMaxTables:一次最多列这么多张表。上万张表的库全列出来,模型的上下文就满了。
const mcpMaxTables = 2000

func (t *mcpTools) listTables(_ context.Context, _ *mcp.CallToolRequest, in mcpTablesIn) (*mcp.CallToolResult, mcpTablesOut, error) {
	c, err := t.conn(in.Instance)
	if err != nil {
		return nil, mcpTablesOut{}, err
	}
	if err := t.browsable(c); err != nil {
		return nil, mcpTablesOut{}, err
	}
	db := strings.TrimSpace(in.Database)
	if db == "" {
		db = c.Database
	}
	rows, err := t.s.Repo.MetaTablesOf(c.ID, db)
	if err != nil {
		return nil, mcpTablesOut{}, err
	}
	out := mcpTablesOut{Database: db, Tables: make([]mcpTable, 0, min(len(rows), mcpMaxTables))}
	for i, r := range rows {
		if i >= mcpMaxTables {
			out.Truncated = true
			break
		}
		out.Tables = append(out.Tables, mcpTable{Schema: r.SchemaName, Name: r.Name, Kind: r.Kind, Comment: r.Comment})
	}
	if len(rows) == 0 {
		out.Note = apimsg.T("元数据缓存里没有这个库的表:可能还没有同步过元数据,或者库名不对").S
	}
	t.audit(c, "mcp.list_tables · 实例 %s · 库 %s · %d 张", c.Name, orDash(db), len(out.Tables))
	return nil, out, nil
}

// ---- describe_table

type mcpDescribeIn struct {
	Instance string `json:"instance" jsonschema:"实例名"`
	Database string `json:"database,omitempty" jsonschema:"库名;不填用实例的默认库"`
	Schema   string `json:"schema,omitempty" jsonschema:"模式名(PostgreSQL / Oracle 等);不填则按表名找"`
	Table    string `json:"table" jsonschema:"表名"`
}

type mcpColumn struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	Nullable   bool   `json:"nullable"`
	PrimaryKey bool   `json:"primaryKey"`
	Default    string `json:"default,omitempty"`
	Comment    string `json:"comment,omitempty"`
}

type mcpDescribeOut struct {
	Database string      `json:"database"`
	Table    string      `json:"table"`
	Columns  []mcpColumn `json:"columns"`
}

func (t *mcpTools) describeTable(_ context.Context, _ *mcp.CallToolRequest, in mcpDescribeIn) (*mcp.CallToolResult, mcpDescribeOut, error) {
	c, err := t.conn(in.Instance)
	if err != nil {
		return nil, mcpDescribeOut{}, err
	}
	if err := t.browsable(c); err != nil {
		return nil, mcpDescribeOut{}, err
	}
	db := strings.TrimSpace(in.Database)
	if db == "" {
		db = c.Database
	}
	cols, err := t.s.Repo.MetaColumnsOf(c.ID, db, strings.TrimSpace(in.Schema), strings.TrimSpace(in.Table))
	if err != nil {
		return nil, mcpDescribeOut{}, err
	}
	if len(cols) == 0 {
		return nil, mcpDescribeOut{}, apimsg.Errorf("元数据缓存里没有这张表:%s", in.Table)
	}
	out := mcpDescribeOut{Database: db, Table: in.Table, Columns: make([]mcpColumn, 0, len(cols))}
	for _, col := range cols {
		out.Columns = append(out.Columns, mcpColumn{Name: col.Name, Type: col.DataType, Nullable: col.Nullable, PrimaryKey: col.IsPK, Default: col.ColDefault, Comment: col.Comment})
	}
	t.audit(c, "mcp.describe_table · 实例 %s · %s", c.Name, in.Table)
	return nil, out, nil
}

// ---- review_sql

type mcpReviewIn struct {
	Instance string `json:"instance,omitempty" jsonschema:"目标实例名;给了就按实例的引擎选规则"`
	Dialect  string `json:"dialect,omitempty" jsonschema:"没有实例时的方言:mysql / tidb / dws / oracle(也认 generic、postgres)"`
	SQL      string `json:"sql" jsonschema:"要审查的 SQL,可以是多条"`
	AI       bool   `json:"ai,omitempty" jsonschema:"附带 AI 意见(网关开启了 AI 辅助审查才有)"`
}

type mcpFinding struct {
	Rule    string `json:"rule"`
	Level   string `json:"level"`
	Stmt    int    `json:"stmt"`
	Line    int    `json:"line"`
	Message string `json:"message"`
}

type mcpReviewOut struct {
	Instance   string       `json:"instance,omitempty"`
	Dialect    string       `json:"dialect"`
	Passed     bool         `json:"passed"`
	Statements int          `json:"statements"`
	Errors     int          `json:"errors"`
	Warnings   int          `json:"warnings"`
	Infos      int          `json:"infos"`
	Findings   []mcpFinding `json:"findings"`
	AINote     string       `json:"aiNote,omitempty"`
}

func (t *mcpTools) reviewSQL(_ context.Context, _ *mcp.CallToolRequest, in mcpReviewIn) (*mcp.CallToolResult, mcpReviewOut, error) {
	// 与开放接口的 /open/sql-review 同一条路(审计在其中:只记结论,不记 SQL)
	res, err := t.s.CheckSQLForClient(t.u, t.cl, dto.OpenReviewReq{Instance: in.Instance, Dialect: in.Dialect, SQL: in.SQL, AI: in.AI})
	if err != nil {
		return nil, mcpReviewOut{}, err
	}
	r := res.Result
	out := mcpReviewOut{Instance: res.Instance, Dialect: r.Dialect, Passed: r.Passed, Statements: r.Statements,
		Errors: r.Errors, Warnings: r.Warnings, Infos: r.Infos, Findings: make([]mcpFinding, 0, len(r.Findings))}
	for _, f := range r.Findings {
		out.Findings = append(out.Findings, mcpFinding{Rule: f.Name, Level: f.Level, Stmt: f.Stmt, Line: f.Line, Message: f.Message})
	}
	if res.AI != nil && !res.AI.Ran {
		out.AINote = res.AI.Error
	}
	return nil, out, nil
}

// ---- check_risk

type mcpRiskIn struct {
	Instance string `json:"instance" jsonschema:"目标实例名"`
	SQL      string `json:"sql" jsonschema:"要预判的 SQL"`
	Database string `json:"database,omitempty" jsonschema:"在哪个库上执行;不填用实例的默认库"`
}

type mcpRiskOut struct {
	Action           string `json:"action" jsonschema:"allow 放行 / approve 需审批 / deny 拒绝"`
	Risk             string `json:"risk"`
	RequiresApproval bool   `json:"requiresApproval"`
	Rule             string `json:"rule,omitempty" jsonschema:"命中的规则"`
	Command          string `json:"command,omitempty"`
	Notice           string `json:"notice,omitempty"`
}

func (t *mcpTools) checkRisk(_ context.Context, _ *mcp.CallToolRequest, in mcpRiskIn) (*mcp.CallToolResult, mcpRiskOut, error) {
	c, err := t.conn(in.Instance)
	if err != nil {
		return nil, mcpRiskOut{}, err
	}
	if strings.TrimSpace(in.SQL) == "" {
		return nil, mcpRiskOut{}, apimsg.Errorf("请提供 sql 内容")
	}
	if len(in.SQL) > maxStoredSQLBytes {
		return nil, mcpRiskOut{}, storedSQLTooLong(len(in.SQL))
	}
	r, err := t.s.RiskCheck(t.u, c.ID, in.SQL, in.Database)
	if err != nil {
		return nil, mcpRiskOut{}, apimsg.Errorf("预判失败:%s", err.Error())
	}
	t.audit(c, "mcp.check_risk · 实例 %s · 结论 %s / %s", c.Name, r.Action, r.Risk)
	return nil, mcpRiskOut{Action: r.Action, Risk: r.Risk, RequiresApproval: r.RequiresApproval, Rule: r.MatchedRule, Command: r.Command, Notice: r.Notice}, nil
}

// ---- get_release

type mcpReleaseIn struct {
	RelNo string `json:"relNo" jsonschema:"发布单号,如 REL-12"`
}

func (t *mcpTools) getRelease(_ context.Context, _ *mcp.CallToolRequest, in mcpReleaseIn) (*mcp.CallToolResult, map[string]any, error) {
	v, err := t.s.ReleaseStatusForClient(t.u, t.cl, strings.TrimSpace(in.RelNo))
	if err != nil {
		return nil, nil, apimsg.Errorf("发布单不存在,或不是本凭据提交的:%s", in.RelNo)
	}
	// 与 GET /open/releases/:relNo 同一个形状
	raw, _ := json.Marshal(t.s.OpenReleaseResp(&v.Release, true))
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	t.audit(nil, "mcp.get_release · %s", v.Release.RelNo)
	return nil, out, nil
}
