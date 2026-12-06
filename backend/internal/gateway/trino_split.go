package gateway

// Trino 的词法(#247,ADR 0037):拆语句、给判定一份规范化的文本。
//
// Trino 的词法比 Snowflake 简单,与它的语法定义(SqlBase.g4)逐条对应:
//
//   - 字符串 '…' 里只有 '' 是一个引号,反斜杠不转义(U&'…' 的转义在字符串里面,不影响边界)。
//   - "…" 是标识符,"" 是一个引号。
//   - 注释:-- 到行尾,/* … */ 不嵌套。没有 // 注释、没有 $$ 字符串。
//   - SQL 函数(CREATE FUNCTION … BEGIN … END、WITH FUNCTION … BEGIN … END)的函数体里有分号,
//     整个函数是一条语句。
//   - 服务器一次只收一条语句,结尾的分号也不收。
//
// 词法是 Snowflake 那套的子集:复用 sfPieces,三处 Snowflake 特有的读法全关掉。读法只有一种,
// 判定与下发按同一种切。

import (
	"regexp"
	"strings"
)

// trReading:反斜杠不转义、没有 // 注释、没有 $$ 字符串。
var trReading = sfReading{}

// trRoutineRe:一条带 BEGIN … END 函数体的 SQL 函数(建函数,或查询前面的内联函数)。
var (
	trRoutineHeadRe = regexp.MustCompile(`(?is)^\s*(?:CREATE\s+(?:OR\s+REPLACE\s+)?(?:TEMPORARY\s+)?FUNCTION|WITH\s+(?:RECURSIVE\s+)?FUNCTION)\b`)
	trBeginRe       = regexp.MustCompile(`(?i)\bBEGIN\b`)
)

// trBlockStart 报告一条语句是不是带 BEGIN 函数体的 SQL 函数的开头(函数体里的分号不分句)。
func trBlockStart(norm string) bool {
	return trRoutineHeadRe.MatchString(norm) && trBeginRe.MatchString(sfText(norm))
}

// trMergeBlock:从第一个带函数体的 SQL 函数开头到文本结尾并成一条(与 sfMergeBlock 同理:并多了
// 只会让服务器报语法错,并少了才是把一条语句拆开)。没有时原样返回。
func trMergeBlock(sql string, ps []sfPiece) []sfPiece {
	for k, p := range ps {
		if !trBlockStart(p.norm) {
			continue
		}
		var norms, lits []string
		for _, q := range ps[k:] {
			norms = append(norms, q.norm)
			lits = append(lits, q.lits...)
		}
		block := sfPiece{raw: strings.TrimSpace(sql[p.pos:]), norm: strings.Join(norms, "; "), lits: lits, pos: p.pos}
		// 下发的原文不带结尾的分号(服务器不收)
		block.raw = strings.TrimSpace(strings.TrimRight(block.raw, "; \t\r\n"))
		return append(append([]sfPiece(nil), ps[:k]...), block)
	}
	return ps
}

// trImmediateRe:EXECUTE IMMEDIATE 后面紧跟一个字符串(语句就在字符串里)。
var trImmediateRe = regexp.MustCompile(`(?is)^\s*EXECUTE\s+IMMEDIATE\s+'`)

// trJudgeUnits:判定要看的每一条语句(规范化之后)。函数体既逐段看,也整块看;
// EXECUTE IMMEDIATE '…' 再把字符串里的语句拆开看。
func trJudgeUnits(sql string) []string {
	return trJudgeUnitsDepth(sql, 0)
}

func trJudgeUnitsDepth(sql string, depth int) []string {
	var out []string
	seen := map[string]bool{}
	add := func(u string) {
		if !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	ps := sfPieces(sql, trReading)
	for _, p := range ps {
		add(p.norm)
		if depth < 3 && len(p.lits) > 0 && trImmediateRe.MatchString(p.norm) {
			for _, u := range trJudgeUnitsDepth(p.lits[0], depth+1) {
				add(u)
			}
		}
	}
	for _, p := range trMergeBlock(sql, ps) {
		add(p.norm)
	}
	return out
}

// trExecUnits:下发的语句(原文,不带结尾分号)。带函数体的 SQL 函数整块下发。
func trExecUnits(sql string) []string {
	var out []string
	for _, p := range trMergeBlock(sql, sfPieces(sql, trReading)) {
		out = append(out, p.raw)
	}
	return out
}

// trNorm:一条语句规范化之后的文本。
func trNorm(stmt string) string {
	var parts []string
	for _, p := range trMergeBlock(stmt, sfPieces(stmt, trReading)) {
		parts = append(parts, p.norm)
	}
	return strings.Join(parts, "; ")
}
