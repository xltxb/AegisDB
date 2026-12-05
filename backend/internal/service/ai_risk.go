package service

// AI 风险判定:只能加严(.scratch/ai-assist 工单 03,ADR 0025)。
//
// 规则判"放行"的写操作,AI 认为高风险就升为"需审批";别的情况一律不动。它只接在**提交时**的入口
// (终端执行与预检、异步执行提交、发布单提交),不接执行复核:模型的回答不确定,提交时没拦、
// 执行前复判时拦下,一张走完流程的单子就会被莫名其妙地挡住。

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"aegisdb/internal/ai"
	"aegisdb/internal/gateway"
	"aegisdb/internal/model"
)

// aiRiskAnswer 是模型对一批语句的判断。
type aiRiskAnswer struct {
	HighRisk bool   `json:"highRisk"`
	Risk     string `json:"risk"` // high | mid | low
	Reason   string `json:"reason"`
}

var aiRiskSchema = map[string]any{
	"type":                 "object",
	"additionalProperties": false,
	"required":             []string{"highRisk", "risk", "reason"},
	"properties": map[string]any{
		"highRisk": map[string]any{"type": "boolean", "description": "是否应当先经人工审批再执行"},
		"risk":     map[string]any{"type": "string", "enum": []string{"high", "mid", "low"}},
		"reason":   map[string]any{"type": "string", "description": "一句中文,说明具体风险;低风险时说明为什么安全"},
	},
}

const aiRiskSystem = `你是数据库变更的风险评审员,在 SQL 执行前判断它是否需要先经人工审批。

你看到的 SQL 里,字符串、长数字、小数等字面量都已替换为 ?(出于隐私),这是正常的,不要因此判高风险,
也不要在理由里猜测或复述这些值。表结构来自元数据缓存,可能缺失或略旧。

这些语句已经通过了网关的确定性规则(能力矩阵、高危命令字典、无 WHERE 拦截),你要找的是规则看不出来的风险。
判为高风险(highRisk=true)的典型情形:
- 过滤条件起不到限制作用,可能改 / 删远超预期的行:恒真条件、条件写反、只按非唯一的低区分度列过滤、
  UPDATE / DELETE 带 JOIN 或子查询可能放大范围;
- 会长时间锁表或阻塞业务的结构变更,或不可逆、可能丢数据的结构变更(删列、缩短列宽、改类型、改字符集);
- 关闭约束 / 外键 / binlog 等安全机制,或修改账号、权限;
- 批量写入或删除且看不出有分批、限量。
按主键 / 唯一键定位的少量行修改、新增可空列或带默认值的列、新建表、普通 INSERT 一般不是高风险。

拿不准时宁可判 mid 并说明原因,而不是 high。highRisk 只在 risk 为 high 或你确信需要人工复核的 mid 时为 true。
reason 用一句中文,不超过 60 个字。`

// aiRiskTTL:同一批语句的判断记多久。终端先预检、再执行,两次之间不能变卦。
const aiRiskTTL = 10 * time.Minute

// aiEscalate 在规则判"放行"时,问一次模型要不要升为"需审批"。
//
// 什么情况都不调用模型、原样返回 v:
//   - 执行窗口已放行(win 非空:那是人批过的);规则已判审批 / 拒绝(AI 只能加严,而它已经够严了);
//   - AI 关着、风险判定关着,或目标分层不在 ai.riskTiers 里;
//   - 全是只读语句(读权限由能力矩阵管,也不该给每一次查询加上模型调用的延迟)。
//
// 模型不可用、超时、拒答、回答不合格式:原样返回 v,记一条日志 —— AI 是附加的一层,它挂了不该让网关变得不可用。
func (s *Services) aiEscalate(ctx context.Context, conn *model.Connection, stmts []string, v gateway.Verdict, win *model.ExecWindow) gateway.Verdict {
	if win != nil || v.Action != gateway.ActionAllow || len(stmts) == 0 {
		return v
	}
	c := s.AISettingsNow()
	if !c.Enabled || !c.RiskJudge {
		return v
	}
	tier, err := s.tierCodeOf(conn)
	if err != nil || !slices.ContainsFunc(c.RiskTiers, func(t string) bool { return strings.EqualFold(t, tier) }) {
		return v
	}
	d := gateway.DialectFor(conn.Engine)
	var writes []string
	for _, st := range stmts {
		if !d.IsRead(st) {
			writes = append(writes, ai.Sanitize(conn.Engine, st))
		}
	}
	if len(writes) == 0 {
		return v
	}
	p, err := s.aiProvider(c)
	if err != nil {
		slog.Warn("ai risk judgement skipped", "conn", conn.Name, "err", err)
		return v
	}
	schema := s.aiSchemaContext(conn, writes)
	user := aiRiskPrompt(conn, tier, writes, schema)
	key := ai.Key("risk", p.Name(), p.Model(), conn.Engine, tier, conn.Database, user)
	ans, ok := s.aiRiskCache().Get(key)
	if !ok {
		cctx, cancel := context.WithTimeout(ctx, c.Timeout)
		defer cancel()
		res, err := p.Complete(cctx, ai.Request{System: aiRiskSystem, User: user, Schema: aiRiskSchema, MaxTokens: 2048, Effort: "low"})
		if err == nil {
			err = json.Unmarshal(res.JSON, &ans)
		}
		if err == nil && !slices.Contains([]string{"high", "mid", "low"}, ans.Risk) {
			err = ai.ErrBadOutput
		}
		if err != nil {
			slog.Warn("ai risk judgement skipped", "conn", conn.Name, "provider", p.Name(), "err", err)
			return v
		}
		s.aiRiskCache().Put(key, ans)
	}
	if !ans.HighRisk {
		return v
	}
	risk := model.RiskHigh
	if ans.Risk != "high" {
		risk = model.RiskMid
	}
	ref := model.NewRuleRef(model.RuleAIRisk, "reason", clipRunes(strings.TrimSpace(ans.Reason), 120))
	return gateway.Verdict{Action: gateway.ActionApprove, Risk: risk, Rule: model.RenderRule(ref), Ref: ref, Command: v.Command}
}

func (s *Services) aiRiskCache() *ai.Cache[aiRiskAnswer] {
	st := &s.ai
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.risk == nil {
		st.risk = ai.NewCache[aiRiskAnswer](2000, aiRiskTTL)
	}
	return st.risk
}

func clipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// aiRiskPrompt 是发给模型的材料:引擎、分层、库名、抹过字面量的语句、相关表的结构。
func aiRiskPrompt(conn *model.Connection, tier string, stmts []string, schema string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "数据库引擎:%s\n环境分层:%s\n", conn.Engine, tier)
	if conn.Database != "" {
		fmt.Fprintf(&b, "当前库:%s\n", conn.Database)
	}
	b.WriteString("\n待执行的语句:\n")
	for i, st := range stmts {
		fmt.Fprintf(&b, "[%d] %s\n", i+1, clipRunes(st, 4000))
	}
	if schema != "" {
		b.WriteString("\n相关表的结构:\n")
		b.WriteString(schema)
	} else {
		b.WriteString("\n(没有相关表的结构信息)\n")
	}
	return b.String()
}

// aiTableRe 从(抹过字面量的)语句里找表名:FROM / JOIN / UPDATE / INTO / TABLE 之后的那个名字。
var aiTableRe = regexp.MustCompile("(?i)\\b(?:from|join|update|into|table|exists)\\s+((?:[`\"]?[\\w$#]+[`\"]?\\.)?[`\"]?[\\w$#]+[`\"]?)")

// 表结构上下文的上限:表数、每张表的列数、整段长度。表结构是辅助,不能把请求撑大到拖慢判定。
const (
	aiMaxTables      = 6
	aiMaxColumns     = 60
	aiMaxSchemaRunes = 12000
)

// aiSchemaContext 取语句里提到的表在元数据缓存里的结构:列名、类型、可空、主键、注释。只读缓存,
// 不连目标库 —— 判定在提交路径上,不能为了它多一次远端往返。缓存里没有就不给。
func (s *Services) aiSchemaContext(conn *model.Connection, stmts []string) string {
	if conn.Database == "" {
		return ""
	}
	seen := map[string]bool{}
	var b strings.Builder
	for _, st := range stmts {
		for _, m := range aiTableRe.FindAllStringSubmatch(st, -1) {
			name := strings.NewReplacer("`", "", `"`, "").Replace(m[1])
			schema, table := "", name
			if i := strings.LastIndex(name, "."); i >= 0 {
				schema, table = name[:i], name[i+1:]
			}
			key := strings.ToLower(schema + "." + table)
			if seen[key] || len(seen) >= aiMaxTables {
				continue
			}
			seen[key] = true
			cols, err := s.Repo.MetaColumnsOf(conn.ID, conn.Database, schema, table)
			if err != nil || len(cols) == 0 {
				// MySQL 系把库名写在 schema 的位置(db.table);缓存里 schema 是空的
				cols, err = s.Repo.MetaColumnsOf(conn.ID, conn.Database, "", table)
			}
			if err != nil || len(cols) == 0 {
				continue
			}
			fmt.Fprintf(&b, "表 %s:\n", name)
			for i, c := range cols {
				if i >= aiMaxColumns {
					fmt.Fprintf(&b, "  …另有 %d 列\n", len(cols)-aiMaxColumns)
					break
				}
				flags := ""
				if c.IsPK {
					flags += " 主键"
				}
				if !c.Nullable {
					flags += " NOT NULL"
				}
				if c.Comment != "" {
					flags += " -- " + clipRunes(ai.Sanitize(conn.Engine, c.Comment), 40)
				}
				fmt.Fprintf(&b, "  %s %s%s\n", c.Name, c.DataType, flags)
			}
		}
	}
	return clipRunes(b.String(), aiMaxSchemaRunes)
}
