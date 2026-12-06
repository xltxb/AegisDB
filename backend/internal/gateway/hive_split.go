package gateway

// Hive 的词法(#249,ADR 0038):拆语句、给判定一份规范化的文本。与 HiveLexer.g 对应:
//
//   - '…' 与 "…" 都是字符串,反斜杠是转义符(\' 是一个引号);相邻的字符串拼成一个。
//   - `…` 是标识符,`` 是一个反引号。
//   - 注释:-- 到行尾,/* … */ 不嵌套。
//   - 服务器一次只收一条语句,结尾的分号也不收(Beeline 在客户端按分号切)。
//
// 规范化:注释换成空格,字符串换成 '…'(内容里的引号、反斜杠换掉),反引号标识符换成 "…",
// 判定层的通用函数按标准 SQL 的样子读它。

import (
	"regexp"
	"strings"
)

type hivePiece struct {
	raw, norm string
	lits      []string
}

// hiveString 从 s[i](' 或 ")开始读字符串,返回结束后的位置与解出来的内容。没有配对时读到结尾。
func hiveString(s string, i int) (int, string) {
	q := s[i]
	var b strings.Builder
	j := i + 1
	for j < len(s) {
		c := s[j]
		switch {
		case c == '\\' && j+1 < len(s):
			b.WriteByte(s[j+1])
			j += 2
		case c == q:
			return j + 1, b.String()
		default:
			b.WriteByte(c)
			j++
		}
	}
	return len(s), b.String()
}

// hiveBacktick 读 `…`(“ 是一个反引号)。
func hiveBacktick(s string, i int) (int, string) {
	var b strings.Builder
	j := i + 1
	for j < len(s) {
		if s[j] == '`' {
			if j+1 < len(s) && s[j+1] == '`' {
				b.WriteByte('`')
				j += 2
				continue
			}
			return j + 1, b.String()
		}
		b.WriteByte(s[j])
		j++
	}
	return len(s), b.String()
}

func hivePieces(sql string) []hivePiece {
	var out []hivePiece
	var norm strings.Builder
	var lits []string
	start := 0
	flush := func(end int) {
		raw := strings.TrimSpace(sql[start:end])
		n := strings.TrimSpace(norm.String())
		if n != "" {
			out = append(out, hivePiece{raw: raw, norm: n, lits: lits})
		}
		norm.Reset()
		lits = nil
	}
	i := 0
	for i < len(sql) {
		c := sql[i]
		switch {
		case c == '\'' || c == '"':
			j, body := hiveString(sql, i)
			norm.WriteString("'" + chSanitize(body) + "'")
			lits = append(lits, body)
			i = j
		case c == '`':
			j, body := hiveBacktick(sql, i)
			norm.WriteString(`"` + chSanitize(body) + `"`)
			i = j
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-':
			norm.WriteByte(' ')
			if j := strings.IndexByte(sql[i:], '\n'); j >= 0 {
				i += j
			} else {
				i = len(sql)
			}
		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			if j := strings.Index(sql[i+2:], "*/"); j < 0 {
				i = len(sql)
			} else {
				i += 2 + j + 2
			}
			norm.WriteByte(' ')
		case c == ';':
			flush(i)
			start = i + 1
			i++
		default:
			norm.WriteByte(c)
			i++
		}
	}
	flush(len(sql))
	return out
}

// hiveJudgeUnits:判定要看的每一条语句(规范化之后)。
func hiveJudgeUnits(sql string) []string {
	var out []string
	for _, p := range hivePieces(sql) {
		out = append(out, p.norm)
	}
	return out
}

// hiveExecUnits:下发的语句(原文,不带结尾分号)。
func hiveExecUnits(sql string) []string {
	var out []string
	for _, p := range hivePieces(sql) {
		out = append(out, p.raw)
	}
	return out
}

// hiveNorm:一条语句规范化之后的文本。
func hiveNorm(stmt string) string {
	return strings.Join(hiveJudgeUnits(stmt), "; ")
}

// hiveTempRe:建会话级的临时对象(临时函数、临时表、临时宏):执行过的连接不回池。
var hiveTempRe = regexp.MustCompile(`(?is)^\s*(?:CREATE|DROP)\s+(?:TEMPORARY|TEMP)\b`)

func isHive(engine string) bool { return engineFamily(engine) == familyHive }

// IsHive 供 service 层分辨引擎。
func IsHive(engine string) bool { return isHive(engine) }
