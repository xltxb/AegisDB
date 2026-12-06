package gateway

// Cloud Spanner 的判定方言(#251,ADR 0039),GoogleSQL。拿到的是 spanner_split.go 规范化之后的一条语句。
//
// 与通用读法不同的地方:
//
//   - 语句前面可以带提示 @{…}:规范化时已经去掉(spanner_split.go)。
//   - FROM 开头(管道语法)、GRAPH 开头(图查询)是查询。
//   - DDL 经管理接口执行(UpdateDatabaseDdl),ANALYZE 也是其中之一;CREATE / DROP ROLE 管授权。
//   - go-sql-spanner 在客户端解释一批语句(SET、BEGIN、START BATCH、RUN BATCH …)。它们按自己的动词判,
//     执行时网关拒绝(spanner_driver.go):网关逐条执行,连接回池时这些设置都会重置,执行了也不生效。
//   - 越出这次查询的:ML.PREDICT 把行发给 Vertex AI 上的模型(库外调用);GET_NEXT_SEQUENCE_VALUE
//     会推进序列;CREATE MODEL … REMOTE 把库连到外部的模型端点;CALL cancel_query 停掉别人的查询。
//   - 没有写文件的语句:导出、导入都在管理接口上,不在 SQL 里。

import (
	"regexp"
	"strings"
)

type spDialect struct{}

func (spDialect) Name() string              { return "spanner" }
func (spDialect) Split(cmd string) []string { return spJudgeUnits(cmd) }

// Verb:逐条取最严的。有文本却读不出动词的一条,按读不出返回 ""。
func (d spDialect) Verb(cmd string) string {
	best, rank := "", -1
	for _, u := range spJudgeUnits(cmd) {
		v := spVerb(u)
		if v == "" || !isCHWordStart(v) {
			return ""
		}
		if r := chCapRank[d.Capability(v)]; r > rank {
			best, rank = v, r
		}
	}
	return best
}

func (d spDialect) IsRead(cmd string) bool { return d.Capability(d.Verb(cmd)) == "select" }

func (spDialect) UnscopedMutation(cmd string) bool {
	for _, u := range spJudgeUnits(cmd) {
		if NoWhere(u) {
			return true
		}
	}
	return false
}

// spCapability:Spanner 自己的语句。其余按通用映射。
var spCapability = map[string]string{
	"GRAPH": "select",
	// 统计信息:经管理接口执行,与别的 DDL 一样排队
	"ANALYZE": "ddl",
	// 角色
	"CREATE ACCESS": "grant", "DROP ACCESS": "grant",
}

func (spDialect) Capability(verb string) string {
	if c, ok := spCapability[verb]; ok {
		return c
	}
	return MapVerbToCapability(verb)
}

var (
	spRoleRe = regexp.MustCompile(`(?is)^\s*(CREATE|DROP)\s+ROLE\b`)
	spDMLRe  = regexp.MustCompile(`(?is)^\s*(INSERT|UPDATE|DELETE)\b`)
)

// spStripHint:去掉语句开头的提示 @{…}(可以有多个)。
func spStripHint(s string) string {
	s = strings.TrimSpace(s)
	for strings.HasPrefix(s, "@") {
		rest := strings.TrimSpace(s[1:])
		if !strings.HasPrefix(rest, "{") {
			return s
		}
		end := strings.IndexByte(rest, '}')
		if end < 0 {
			return s
		}
		s = strings.TrimSpace(rest[end+1:])
	}
	return s
}

// spExplain:EXPLAIN [ANALYZE] 后面那条语句;不是 EXPLAIN 时 ok = false。
func spExplain(s string) (inner string, analyze, ok bool) {
	s = spStripHint(s)
	if !strings.EqualFold(firstWord(s), "EXPLAIN") {
		return "", false, false
	}
	rest := strings.TrimSpace(s[len("EXPLAIN"):])
	if strings.EqualFold(firstWord(rest), "ANALYZE") {
		return strings.TrimSpace(rest[len("ANALYZE"):]), true, true
	}
	return rest, false, true
}

// spVerb:一条规范化语句的动词。EXPLAIN 给出里面那条的动词。
func spVerb(stmt string) string {
	s := spStripHint(stmt)
	if inner, _, ok := spExplain(s); ok {
		if inner == "" {
			return "EXPLAIN"
		}
		return spVerb(inner)
	}
	if m := spRoleRe.FindStringSubmatch(s); m != nil {
		return strings.ToUpper(m[1]) + " ACCESS"
	}
	lead := strings.ToUpper(firstWord(s))
	switch lead {
	case "FROM", "GRAPH":
		return "SELECT"
	case "SELECT", "WITH":
		return ParseVerb(s)
	}
	if strings.HasPrefix(s, "(") {
		return ParseVerb(s)
	}
	return lead
}

// spUnitRead:一条语句按自己的动词只是读。读不出动词的不算。
func spUnitRead(u string) bool {
	v := spVerb(u)
	return v != "" && spDialect{}.Capability(v) == "select"
}

var (
	// 库外调用、推进序列
	spEffectfulFnRe = regexp.MustCompile(`(?i)\b((?:SAFE\s*\.\s*)?ML\s*\.\s*PREDICT|GET_NEXT_SEQUENCE_VALUE)\s*\(`)
	spRemoteModelRe = regexp.MustCompile(`(?is)^\s*CREATE\s+(?:OR\s+REPLACE\s+)?MODEL\b.*\bREMOTE\b`)
	spCancelQueryRe = regexp.MustCompile(`(?is)^\s*CALL\s+cancel_query\s*\(`)
)

// spEffectful:读语句里有副作用的调用(大写名字;"" 表示没有)。
func spEffectful(stmt string) string {
	for _, u := range spJudgeUnits(stmt) {
		if m := spEffectfulFnRe.FindStringSubmatch(sfText(u)); m != nil {
			return strings.ToUpper(strings.Join(strings.Fields(strings.ReplaceAll(m[1], ".", " . ")), ""))
		}
	}
	return ""
}

// SpannerHighRisk 返回 Spanner 上越出这次查询的操作(大写;"" 表示没有)。
func SpannerHighRisk(stmt string) string {
	if fn := spEffectful(stmt); fn != "" {
		return fn
	}
	for _, u := range spJudgeUnits(stmt) {
		u = spStripHint(u)
		switch {
		case spRemoteModelRe.MatchString(u):
			return "CREATE MODEL … REMOTE"
		case spCancelQueryRe.MatchString(u):
			return "CALL CANCEL_QUERY"
		}
	}
	return ""
}

// spIsDML:改数据的语句(INSERT / UPDATE / DELETE,前面可以有提示)。
func spIsDML(norm string) bool { return spDMLRe.MatchString(spStripHint(norm)) }

// spThenReturnRe:带 THEN RETURN 的 DML 返回行,走 Query。
var spThenReturnRe = regexp.MustCompile(`(?is)\bTHEN\s+RETURN\b`)
