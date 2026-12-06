package gateway

// Snowflake 的词法(#245,ADR 0036):拆语句、给判定一份规范化的文本。
//
// 和共用切分器(MySQL / PG 的读法)不一样的地方:
//
//   - 字符串 '…' 里反斜杠是转义符('\'' 是一个引号),'' 也是一个引号。
//   - $$ … $$ 也是字符串,里面什么都不转义(存储过程、EXECUTE IMMEDIATE 的语句体常这样写)。
//     $ 能出现在不加引号的标识符里(a$b),这时不是字符串的开头。
//   - "…" 是标识符,"" 是一个引号;反斜杠不转义。
//   - 注释:-- 与 // 到行尾,/* … */(不嵌套)。
//   - 匿名块(DECLARE … BEGIN … END、BEGIN … END)里有分号,整个块是一条语句。
//
// 认错一处,字符串里的东西就成了代码,或者代码被藏进了字符串。没有把握的三处(反斜杠转义、// 注释、
// $$ 字符串)判定时每种读法都看,取最严的;下发按服务器的读法切。
//
// 规范化:注释换成空格;字符串、$$ 换成 '…',里面的反斜杠写成 /、引号写成 _;引号标识符换成 "…",
// 里面的引号与反斜杠同样换掉。这样共用的那些判断读到的东西没有歧义。

import (
	"regexp"
	"strings"
)

// sfReading 是一种读法。服务器的读法三项都是 true。
type sfReading struct{ backslash, slashComment, dollar bool }

var sfServerReading = sfReading{true, true, true}

// sfPiece 是一条语句:raw 是原文(下发用),norm 是规范化之后的文本(判定用),lits 是里面字符串字面量
// 解出来的内容(EXECUTE IMMEDIATE 要判它)。
type sfPiece struct {
	raw, norm string
	lits      []string
	pos       int // 在原文里的起点
}

// sfString 从 s[i](')开始读字符串,返回结束后的位置与解出来的内容。没有配对时读到结尾。
func sfString(s string, i int, backslash bool) (int, string) {
	var b strings.Builder
	j := i + 1
	for j < len(s) {
		c := s[j]
		switch {
		case backslash && c == '\\' && j+1 < len(s):
			switch n := s[j+1]; n {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			case '0':
				b.WriteByte(0)
			default:
				b.WriteByte(n)
			}
			j += 2
			continue
		case c == '\'' && j+1 < len(s) && s[j+1] == '\'':
			b.WriteByte('\'')
			j += 2
			continue
		case c == '\'':
			return j + 1, b.String()
		}
		b.WriteByte(c)
		j++
	}
	return len(s), b.String()
}

// sfIdent 从 s[i](")开始读引号标识符。
func sfIdent(s string, i int) (int, string) {
	j := i + 1
	for j < len(s) {
		if s[j] == '"' {
			if j+1 < len(s) && s[j+1] == '"' {
				j += 2
				continue
			}
			return j + 1, s[i+1 : j]
		}
		j++
	}
	return len(s), s[i+1:]
}

// sfPieces 按一种读法把文本拆成语句。
func sfPieces(sql string, rd sfReading) []sfPiece {
	var out []sfPiece
	var norm strings.Builder
	var lits []string
	start := 0
	flush := func(end int) {
		raw := strings.TrimSpace(sql[start:end])
		n := strings.TrimSpace(norm.String())
		if n != "" {
			out = append(out, sfPiece{raw: raw, norm: n, lits: lits, pos: start})
		}
		norm.Reset()
		lits = nil
	}
	lineEnd := func(i int) int {
		if j := strings.IndexByte(sql[i:], '\n'); j >= 0 {
			return i + j
		}
		return len(sql)
	}
	i := 0
	for i < len(sql) {
		c := sql[i]
		switch {
		case c == '\'':
			j, body := sfString(sql, i, rd.backslash)
			norm.WriteString("'" + chSanitize(body) + "'")
			lits = append(lits, body)
			i = j
		case c == '"':
			j, body := sfIdent(sql, i)
			norm.WriteString(`"` + chSanitize(body) + `"`)
			i = j
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-',
			rd.slashComment && c == '/' && i+1 < len(sql) && sql[i+1] == '/':
			norm.WriteByte(' ')
			i = lineEnd(i)
		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			j := strings.Index(sql[i+2:], "*/")
			if j < 0 {
				i = len(sql)
			} else {
				i += 2 + j + 2
			}
			norm.WriteByte(' ')
		case rd.dollar && c == '$' && i+1 < len(sql) && sql[i+1] == '$' && (i == 0 || !isCHIdentByte(sql[i-1])):
			if e := strings.Index(sql[i+2:], "$$"); e >= 0 {
				body := sql[i+2 : i+2+e]
				norm.WriteString("'" + chSanitize(body) + "'")
				lits = append(lits, body)
				i += 2 + e + 2
				continue
			}
			norm.WriteString("$$")
			i += 2
		case c == ';':
			flush(i)
			start = i + 1
			i++
		default:
			if isCHIdentByte(c) { // 标识符整段抄过去:里面的 $ 不是 $$ 的开头
				j := i
				for j < len(sql) && isCHIdentByte(sql[j]) {
					j++
				}
				norm.WriteString(sql[i:j])
				i = j
				continue
			}
			norm.WriteByte(c)
			i++
		}
	}
	flush(len(sql))
	return out
}

// sfBlockStart 报告一条语句是不是匿名块的开头:DECLARE …,或 BEGIN 后面跟的不是 TRANSACTION / WORK /
// NAME(那是开事务)。
func sfBlockStart(norm string) bool {
	switch strings.ToUpper(firstWord(norm)) {
	case "DECLARE":
		return true
	case "BEGIN":
		rest := strings.TrimSpace(norm[len("BEGIN"):])
		switch strings.ToUpper(firstWord(rest)) {
		case "", "TRANSACTION", "WORK", "NAME":
			return false
		}
		return true
	}
	return false
}

// sfMergeBlock:从第一个匿名块的开头到文本结尾并成一条(块里的分号不分句,块后面的语句也算在块里
// —— 判成一条读不出动词的语句,最严)。没有块时原样返回。
func sfMergeBlock(sql string, ps []sfPiece) []sfPiece {
	for k, p := range ps {
		if !sfBlockStart(p.norm) {
			continue
		}
		var norms []string
		var lits []string
		for _, q := range ps[k:] {
			norms = append(norms, q.norm)
			lits = append(lits, q.lits...)
		}
		block := sfPiece{raw: strings.TrimSpace(sql[p.pos:]), norm: strings.Join(norms, "; "), lits: lits, pos: p.pos}
		return append(append([]sfPiece(nil), ps[:k]...), block)
	}
	return ps
}

// sfReadings:判定要看的全部读法。
func sfReadings() []sfReading {
	var out []sfReading
	for _, b := range []bool{true, false} {
		for _, sc := range []bool{true, false} {
			for _, d := range []bool{true, false} {
				out = append(out, sfReading{b, sc, d})
			}
		}
	}
	return out
}

// sfImmediateRe:EXECUTE IMMEDIATE 后面紧跟一个字符串(语句就在字符串里)。
var sfImmediateRe = regexp.MustCompile(`(?is)^\s*EXECUTE\s+IMMEDIATE\s+'`)

// sfJudgeUnits:判定要看的每一条语句(规范化之后)。每种读法的语句都在里面,去重;匿名块既逐段看,
// 也整块看;EXECUTE IMMEDIATE '…' 再把字符串里的语句拆开看。
func sfJudgeUnits(sql string) []string {
	return sfJudgeUnitsDepth(sql, 0)
}

func sfJudgeUnitsDepth(sql string, depth int) []string {
	var out []string
	seen := map[string]bool{}
	add := func(u string) {
		if !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	for _, rd := range sfReadings() {
		ps := sfPieces(sql, rd)
		for _, p := range ps {
			add(p.norm)
			if depth < 3 && len(p.lits) > 0 && sfImmediateRe.MatchString(p.norm) {
				for _, u := range sfJudgeUnitsDepth(p.lits[0], depth+1) {
					add(u)
				}
			}
		}
		for _, p := range sfMergeBlock(sql, ps) {
			add(p.norm)
		}
	}
	return out
}

// sfExecUnits:下发的语句(原文),按服务器的读法切;匿名块整块下发。服务器一次只收一条语句。
func sfExecUnits(sql string) []string {
	var out []string
	for _, p := range sfMergeBlock(sql, sfPieces(sql, sfServerReading)) {
		out = append(out, p.raw)
	}
	return out
}

// sfNorm:一条语句按服务器读法规范化之后的文本。
func sfNorm(stmt string) string {
	var parts []string
	for _, p := range sfMergeBlock(stmt, sfPieces(stmt, sfServerReading)) {
		parts = append(parts, p.norm)
	}
	return strings.Join(parts, "; ")
}
