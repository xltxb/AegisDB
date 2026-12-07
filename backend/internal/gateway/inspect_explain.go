package gateway

// 诊断单"Top SQL 与执行计划"(.scratch/ai-incident 一期):按语句摘要回库取一条样本语句,只取执行计划。
//
// 快照里只存抹过字面量的语句文本,EXPLAIN 不了;所以按摘要标识回库取样本:
//
//	MySQL:events_statements_summary_by_digest.QUERY_SAMPLE_TEXT(8.0),EXPLAIN FORMAT=JSON;
//	       之后 SHOW WARNINGS 取"类型 / 排序规则转换导致用不上索引"这类提示。
//	PG   :pg_stat_statements.query(参数是 $1 …),EXPLAIN (GENERIC_PLAN, FORMAT JSON),需要 PG 16+。
//
// 只对 SELECT 取计划,而且包在只读事务里、只 EXPLAIN 不 ANALYZE —— 语句本身不会被执行。
// 返回的计划节点里的条件文本(attached_condition / Filter)可能带着字面量,由 service 抹掉再给出去。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/engines"
	"aegisdb/internal/model"
)

// PlanNode 是归一化后的执行计划节点(两种引擎同一形状,前端画成树)。
type PlanNode struct {
	Op       string      `json:"op"`               // 节点类型:Seq Scan / table(ALL) / nested_loop …
	Table    string      `json:"table,omitempty"`  // 表
	Index    string      `json:"index,omitempty"`  // 用到的索引
	Detail   string      `json:"detail,omitempty"` // 条件(已由 service 抹字面量)
	Rows     float64     `json:"rows"`             // 估算行数
	Cost     float64     `json:"cost,omitempty"`   // 估算代价
	Warn     []string    `json:"warn,omitempty"`   // 全表扫描 / 行数放大 / 隐式转换 / 文件排序 …
	Children []*PlanNode `json:"children,omitempty"`
}

// ExplainResult 是一次按需 EXPLAIN 的结果。SQL 是样本语句(调用方抹字面量后再给出去)。
type ExplainResult struct {
	SQL      string    `json:"sql"`
	DB       string    `json:"db,omitempty"`
	Plan     *PlanNode `json:"plan"`
	Warnings []string  `json:"warnings,omitempty"` // MySQL SHOW WARNINGS 里与计划相关的提示
}

var (
	// ErrExplainNotSelect:样本语句不是 SELECT,不取计划(写语句的 EXPLAIN 不在只读诊断的范围里)。
	ErrExplainNotSelect = errors.New("只对 SELECT 语句取执行计划")
	// ErrExplainNoSample:库里没有这条摘要的样本语句(已被淘汰、或版本不提供样本)。
	ErrExplainNoSample = errors.New("实例上已没有这条语句的样本,无法取执行计划")
)

var leadingComment = regexp.MustCompile(`^(\s|/\*.*?\*/|--[^\n]*\n)+`)

// isPlainSelect:去掉开头的注释与括号后以 SELECT 开头,且只有一条语句。
func isPlainSelect(q string) bool {
	q = leadingComment.ReplaceAllString(q, "")
	q = strings.TrimLeft(q, "( \t\r\n")
	if !strings.HasPrefix(strings.ToUpper(q), "SELECT") {
		return false
	}
	t := strings.TrimRight(strings.TrimSpace(q), ";")
	return !strings.Contains(t, ";")
}

// RealExplainDigest 按摘要标识取样本语句并只取执行计划。
func RealExplainDigest(ctx context.Context, conn *model.Connection, digest string) (*ExplainResult, error) {
	if err := RequireFeature(conn, engines.FeatInspect); err != nil {
		return nil, err
	}
	if !SupportsInspect(conn) {
		return nil, FeatureErr(conn.Engine, engines.FeatInspect)
	}
	if !RealExecSupported(conn) {
		return nil, apimsg.Errorf("实例未配置真实执行凭据,无法巡检")
	}
	digest = strings.TrimSpace(digest)
	if digest == "" || len(digest) > 128 {
		return nil, ErrExplainNoSample
	}
	switch inspectDialect(conn.Engine) {
	case dialectMongo, dialectRedis:
		return nil, ErrExplainNoSample // 语句统计里没有可回放的样本(MongoDB 按命名空间聚合、Redis 只有命令名)
	}
	db, release, err := openConn(conn)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	c, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	switch inspectDialect(conn.Engine) {
	case dialectMySQL:
		return explainMySQL(ctx, c, digest)
	case dialectPostgres:
		return explainPG(ctx, c, digest)
	case dialectTiDB:
		return explainTiDB(ctx, c, digest)
	case dialectOceanBase:
		return explainOceanBase(ctx, c, digest)
	case dialectMSSQL:
		return explainMSSQL(ctx, c, digest)
	case dialectOracle:
		return explainOracle(ctx, c, digest)
	}
	return nil, FeatureErr(conn.Engine, engines.FeatInspect)
}

func explainMySQL(ctx context.Context, c *sql.Conn, digest string) (*ExplainResult, error) {
	var sample, schema sql.NullString
	err := c.QueryRowContext(ctx, `SELECT QUERY_SAMPLE_TEXT, SCHEMA_NAME FROM performance_schema.events_statements_summary_by_digest
		WHERE DIGEST = ? AND QUERY_SAMPLE_TEXT IS NOT NULL AND QUERY_SAMPLE_TEXT <> '' LIMIT 1`, digest).Scan(&sample, &schema)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrExplainNoSample
	}
	if err != nil {
		return nil, err
	}
	res := &ExplainResult{SQL: sample.String, DB: schema.String}
	if !isPlainSelect(sample.String) {
		return nil, ErrExplainNotSelect
	}
	if schema.String != "" {
		if _, err := c.ExecContext(ctx, "USE `"+strings.ReplaceAll(schema.String, "`", "``")+"`"); err != nil {
			return nil, err
		}
	}
	if _, err := c.ExecContext(ctx, "START TRANSACTION READ ONLY"); err != nil {
		return nil, err
	}
	defer c.ExecContext(context.Background(), "ROLLBACK") //nolint:errcheck
	var raw string
	if err := c.QueryRowContext(ctx, "EXPLAIN FORMAT=JSON "+sample.String).Scan(&raw); err != nil {
		return nil, apimsg.Errorf("取执行计划失败(样本语句可能被截断):%w", err)
	}
	if rows, err := c.QueryContext(ctx, "SHOW WARNINGS"); err == nil {
		for rows.Next() {
			var level, msg string
			var code int
			if rows.Scan(&level, &code, &msg) == nil && (code == 1739 || strings.Contains(strings.ToLower(msg), "conversion")) {
				res.Warnings = append(res.Warnings, msg)
			}
		}
		rows.Close()
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return nil, err
	}
	res.Plan = mysqlPlan("query_block", doc["query_block"])
	if res.Plan == nil {
		res.Plan = &PlanNode{Op: "query_block"}
	}
	if len(res.Warnings) > 0 {
		res.Plan.Warn = append(res.Plan.Warn, "implicit-conversion")
	}
	markAmplification(res.Plan)
	return res, nil
}

func num(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	}
	return 0
}

// mysqlPlan 把 EXPLAIN FORMAT=JSON 的一层归一化成节点。容器类的键(nested_loop、ordering_operation …)
// 成为一个操作节点,table 成为叶子。
func mysqlPlan(key string, v any) *PlanNode {
	switch x := v.(type) {
	case []any:
		n := &PlanNode{Op: key}
		for _, it := range x {
			if m, ok := it.(map[string]any); ok {
				for k, vv := range m {
					if c := mysqlPlan(k, vv); c != nil {
						n.Children = append(n.Children, c)
					}
				}
			}
		}
		return n
	case map[string]any:
		if key == "table" {
			t := &PlanNode{Op: "table", Table: fmt.Sprint(x["table_name"])}
			at, _ := x["access_type"].(string)
			if at != "" {
				t.Op = "table (" + at + ")"
			}
			if k, ok := x["key"].(string); ok {
				t.Index = k
			}
			t.Rows = num(x["rows_examined_per_scan"])
			if ci, ok := x["cost_info"].(map[string]any); ok {
				t.Cost = num(ci["prefix_cost"])
			}
			if cond, ok := x["attached_condition"].(string); ok {
				t.Detail = cond
			}
			switch at {
			case "ALL":
				t.Warn = append(t.Warn, "full-scan")
			case "index":
				t.Warn = append(t.Warn, "full-index-scan")
			}
			for k, vv := range x {
				if k == "materialized_from_subquery" || k == "attached_subqueries" {
					if c := mysqlPlan(k, vv); c != nil {
						t.Children = append(t.Children, c)
					}
				}
			}
			return t
		}
		n := &PlanNode{Op: key}
		if ci, ok := x["cost_info"].(map[string]any); ok {
			n.Cost = num(ci["query_cost"])
		}
		if b, _ := x["using_filesort"].(bool); b {
			n.Warn = append(n.Warn, "filesort")
		}
		if b, _ := x["using_temporary_table"].(bool); b {
			n.Warn = append(n.Warn, "temporary")
		}
		for _, k := range []string{"table", "nested_loop", "ordering_operation", "grouping_operation", "duplicates_removal",
			"windowing", "query_block", "materialized_from_subquery", "attached_subqueries", "union_result", "query_specifications"} {
			if vv, ok := x[k]; ok {
				if c := mysqlPlan(k, vv); c != nil {
					n.Children = append(n.Children, c)
				}
			}
		}
		// 只包了一层的容器折叠掉,树更好读
		if len(n.Children) == 1 && n.Cost == 0 && len(n.Warn) == 0 {
			return n.Children[0]
		}
		return n
	}
	return nil
}

func explainPG(ctx context.Context, c *sql.Conn, digest string) (*ExplainResult, error) {
	if _, err := strconv.ParseInt(digest, 10, 64); err != nil {
		return nil, ErrExplainNoSample
	}
	var ver int
	if err := c.QueryRowContext(ctx, `SELECT current_setting('server_version_num')::int`).Scan(&ver); err != nil {
		return nil, err
	}
	if ver < 160000 {
		return nil, apimsg.Errorf("按语句模板取执行计划需要 PostgreSQL 16 及以上(EXPLAIN GENERIC_PLAN)")
	}
	var sch string
	if err := c.QueryRowContext(ctx, `SELECT n.nspname FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace
		WHERE e.extname = 'pg_stat_statements'`).Scan(&sch); err != nil {
		return nil, ErrExplainNoSample
	}
	var q, dbname string
	err := c.QueryRowContext(ctx, `SELECT s.query, COALESCE(d.datname,'') FROM `+quotePGIdent(sch)+`.pg_stat_statements s
		LEFT JOIN pg_database d ON d.oid = s.dbid WHERE s.queryid = $1::bigint LIMIT 1`, digest).Scan(&q, &dbname)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrExplainNoSample
	}
	if err != nil {
		return nil, err
	}
	res := &ExplainResult{SQL: q, DB: dbname}
	if !isPlainSelect(q) {
		return nil, ErrExplainNotSelect
	}
	var cur string
	_ = c.QueryRowContext(ctx, `SELECT current_database()`).Scan(&cur)
	if dbname != "" && dbname != cur {
		return nil, apimsg.Errorf("这条语句在库 %s 上执行,而实例连接的是 %s,无法取执行计划", dbname, cur)
	}
	if _, err := c.ExecContext(ctx, "BEGIN READ ONLY"); err != nil {
		return nil, err
	}
	defer c.ExecContext(context.Background(), "ROLLBACK") //nolint:errcheck
	var raw string
	if err := c.QueryRowContext(ctx, "EXPLAIN (GENERIC_PLAN, FORMAT JSON) "+q).Scan(&raw); err != nil {
		return nil, apimsg.Errorf("取执行计划失败:%w", err)
	}
	var doc []map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil || len(doc) == 0 {
		return nil, fmt.Errorf("unexpected EXPLAIN output: %w", err)
	}
	res.Plan = pgPlan(doc[0]["Plan"])
	if res.Plan == nil {
		res.Plan = &PlanNode{Op: "plan"}
	}
	markAmplification(res.Plan)
	return res, nil
}

// pgCast:条件里对列做了类型转换(((phone)::numeric = …)),索引多半用不上。
var pgCast = regexp.MustCompile(`\(\(?[A-Za-z_][\w.]*\)?::[a-z]`)

func pgPlan(v any) *PlanNode {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	n := &PlanNode{Op: fmt.Sprint(m["Node Type"]), Rows: num(m["Plan Rows"]), Cost: num(m["Total Cost"])}
	if s, ok := m["Relation Name"].(string); ok {
		n.Table = s
		if sch, ok := m["Schema"].(string); ok && sch != "" {
			n.Table = sch + "." + s
		}
	}
	if s, ok := m["Index Name"].(string); ok {
		n.Index = s
	}
	var conds []string
	for _, k := range []string{"Index Cond", "Filter", "Hash Cond", "Join Filter", "Recheck Cond"} {
		if s, ok := m[k].(string); ok {
			conds = append(conds, k+": "+s)
		}
	}
	n.Detail = strings.Join(conds, "; ")
	if n.Op == "Seq Scan" {
		n.Warn = append(n.Warn, "full-scan")
	}
	if pgCast.MatchString(n.Detail) {
		n.Warn = append(n.Warn, "implicit-conversion")
	}
	if n.Op == "Sort" {
		if _, ok := m["Sort Method"]; !ok {
			n.Warn = append(n.Warn, "filesort")
		}
	}
	if subs, ok := m["Plans"].([]any); ok {
		for _, sp := range subs {
			if c := pgPlan(sp); c != nil {
				n.Children = append(n.Children, c)
			}
		}
	}
	return n
}

// markAmplification 标出"行数异常放大"的节点:估算行数比它的最大子节点大两个数量级以上,而且上万。
func markAmplification(n *PlanNode) {
	if n == nil {
		return
	}
	maxChild := 0.0
	for _, c := range n.Children {
		markAmplification(c)
		maxChild = max(maxChild, c.Rows)
	}
	if maxChild > 0 && n.Rows >= 10000 && n.Rows > 100*maxChild {
		n.Warn = append(n.Warn, "row-amplification")
	}
}
