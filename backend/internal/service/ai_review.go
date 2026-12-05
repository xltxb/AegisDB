package service

// AI 辅助规范审查(.scratch/ai-assist 工单 04,ADR 0025)。
//
// 规则先审,AI 的意见追加在后面。AI 的意见**只到 warn / info**:是否通过(以及 CI 门禁)只由规则决定,
// 模型的误判最多多一条提示,不能挡住一次提交。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"aegisdb/internal/ai"
	"aegisdb/internal/apimsg"
	"aegisdb/internal/dto"
	"aegisdb/internal/model"
	"aegisdb/internal/review"
	"aegisdb/pkg/sqlutil"
)

// AIReviewCodePrefix:AI 意见的规则代码前缀。每条意见一个代码(ai.review.1、ai.review.2 …),
// 审查结果按代码分组显示,同一个代码会把几条不相干的意见合成一行。
const AIReviewCodePrefix = "ai.review."

// 一次审查最多送多少条语句、多长的文本给模型,最多收几条意见。大脚本只看前面这些:
// AI 是辅助,完整的检查由规则负责。
const (
	aiReviewMaxStmts    = 80
	aiReviewMaxRunes    = 30000
	aiReviewMaxFindings = 8
)

type aiReviewAnswer struct {
	Findings []aiReviewFinding `json:"findings"`
}

type aiReviewFinding struct {
	Stmt    int    `json:"stmt"`
	Level   string `json:"level"`
	Title   string `json:"title"`
	Message string `json:"message"`
}

var aiReviewSchema = map[string]any{
	"type":                 "object",
	"additionalProperties": false,
	"required":             []string{"findings"},
	"properties": map[string]any{
		"findings": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"stmt", "level", "title", "message"},
				"properties": map[string]any{
					"stmt":    map[string]any{"type": "integer", "description": "语句编号,从 1 开始;针对整段脚本时填 0"},
					"level":   map[string]any{"type": "string", "enum": []string{"warn", "info"}},
					"title":   map[string]any{"type": "string", "description": "不超过 20 个字的中文标题"},
					"message": map[string]any{"type": "string", "description": "不超过 80 个字的中文说明,给出怎么改"},
				},
			},
		},
	},
}

const aiReviewSystem = `你是资深 DBA,在 SQL 上线前做审查,给出规则检查之外的意见。

你看到的 SQL 里,字符串、长数字、小数等字面量都已替换为 ?(出于隐私),这是正常的,不要就此提意见。
"规则已报"列出了确定性规则已经指出的问题,不要重复它们。

关注规则看不出来的问题:
- 性能:可能的全表扫描、缺少合适的索引、隐式类型转换导致索引失效、大事务、一次改动过多行、深分页;
- 正确性:条件可能写反或遗漏、JOIN 条件不完整导致笛卡尔积、NULL 比较写法错误、依赖未定义的顺序;
- 变更安全:不可逆或会锁表的结构变更、缺少回滚手段、改列类型可能截断数据;
- 可维护性:语义不清的命名、缺少注释的复杂逻辑。

没有值得说的就返回空数组,不要凑数。最多 8 条,按重要程度排序。level 用 warn 表示建议修改,info 表示供参考。
title 与 message 用中文。`

func (s *Services) aiReviewOn() bool {
	c := s.AISettingsNow()
	return c.Enabled && c.ReviewAssist
}

// aiReview 给 res 追加 AI 的意见,返回这次 AI 的执行情况。失败不影响规则结果。
func (s *Services) aiReview(ctx context.Context, conn *model.Connection, dialect, sql string, res *review.Result) *dto.AIReviewStatus {
	c := s.AISettingsNow()
	if !c.Enabled || !c.ReviewAssist {
		return aiReviewFailed(apimsg.T("AI 辅助审查未开启"))
	}
	p, err := s.aiProvider(c)
	if err != nil {
		return aiReviewFailed(apimsg.FromErr(aiUserError(err)))
	}
	engine := dialect
	if conn != nil {
		engine = conn.Engine
	}
	stmts := sqlutil.SplitStatements(sql)
	clean := make([]string, 0, min(len(stmts), aiReviewMaxStmts))
	for i, st := range stmts {
		if i >= aiReviewMaxStmts {
			break
		}
		clean = append(clean, ai.Sanitize(engine, st))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "方言:%s\n", dialect)
	if conn != nil {
		fmt.Fprintf(&b, "目标引擎:%s\n", conn.Engine)
	}
	if len(stmts) > len(clean) {
		fmt.Fprintf(&b, "(脚本共 %d 条语句,只给出前 %d 条)\n", len(stmts), len(clean))
	}
	b.WriteString("\n语句:\n")
	for i, st := range clean {
		fmt.Fprintf(&b, "[%d] %s\n", i+1, clipRunes(st, 4000))
	}
	if hits := res.Rules; len(hits) > 0 {
		b.WriteString("\n规则已报:\n")
		for _, h := range hits {
			fmt.Fprintf(&b, "- %s(%s)\n", h.Name, h.Level)
		}
	}
	if conn != nil {
		if schema := s.aiSchemaContext(conn, clean); schema != "" {
			b.WriteString("\n相关表的结构:\n")
			b.WriteString(schema)
		}
	}
	cctx, cancel := context.WithTimeout(ctx, 2*c.Timeout) // 审查不在终端的提交路径上,给模型多一点时间
	defer cancel()
	out, err := p.Complete(cctx, ai.Request{System: aiReviewSystem, User: clipRunes(b.String(), aiReviewMaxRunes), Schema: aiReviewSchema, MaxTokens: 8192, Effort: "medium"})
	if err != nil {
		return aiReviewFailed(apimsg.FromErr(aiUserError(err)))
	}
	var ans aiReviewAnswer
	if err := json.Unmarshal(out.JSON, &ans); err != nil {
		return aiReviewFailed(apimsg.FromErr(aiUserError(ai.ErrBadOutput)))
	}
	n := 0
	for _, f := range ans.Findings {
		if n >= aiReviewMaxFindings {
			break
		}
		title, msg := strings.TrimSpace(f.Title), strings.TrimSpace(f.Message)
		if title == "" || msg == "" {
			continue
		}
		level := review.LevelInfo
		if f.Level == "warn" {
			level = review.LevelWarn // 永远不是 error:AI 的意见不决定是否通过
		}
		stmt, line, excerpt := 0, 0, ""
		if f.Stmt >= 1 && f.Stmt <= len(clean) {
			stmt, line = f.Stmt, review.StatementLine(sql, f.Stmt)
			excerpt = clipRunes(clean[f.Stmt-1], 240) // 给人看的摘录也用抹过的那份,和模型看到的一致
		}
		n++
		res.AddFinding(review.Finding{
			Code: fmt.Sprintf("%s%d", AIReviewCodePrefix, n), Name: "AI · " + clipRunes(title, 40),
			Level: level, Category: review.CatAI, Stmt: stmt, Line: line, SQL: excerpt, Message: clipRunes(msg, 300),
		})
	}
	// AI 的意见只到 warn / info,但 AddFinding 会重算计数;passed 只看规则的 error,在这里钉住
	res.Passed = res.Errors == 0
	return &dto.AIReviewStatus{Ran: true, Model: out.Model, Findings: n}
}

func aiReviewFailed(m apimsg.M) *dto.AIReviewStatus {
	return &dto.AIReviewStatus{Error: m.S, ErrorRef: m.Ref}
}
