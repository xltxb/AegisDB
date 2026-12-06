package gateway

// Cloud Spanner 的词法(#251,ADR 0039),GoogleSQL 方言:拆语句、给判定一份规范化的文本。
//
//   - 字符串与字节串:'…'、"…"、'''…'''、"""…""",前面可以带 r / b / rb / br。
//     反斜杠一律跳过下一个字符(raw 串里反斜杠不转义,但 \' 同样不结束字符串)。
//   - `…` 是标识符,里面也认反斜杠转义。
//   - 注释:-- 与 # 到行尾,/* … */ 不嵌套。
//   - 服务器一次只收一条语句,DDL 连结尾的分号也不收。驱动会把一次多条拆开逐条执行
//     (go-sql-spanner 的 multi-statement),所以网关在交给驱动之前拒绝多条(spanner_driver.go)。
//
// 规范化:开头的提示 @{…} 去掉,注释换成空格,字符串换成 '…'(内容里的引号、反斜杠换掉),反引号标识符换成 "…",
// 判定层的通用函数按标准 SQL 的样子读它。

import (
	"strings"
)

type spPiece struct {
	raw, norm string
}

// spIsIdent:标识符里的字符(用来认出字符串前缀 r / b / rb / br 是不是一个独立的词)。
func spIsIdent(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c|0x20 >= 'a' && c|0x20 <= 'z' || c >= 0x80
}

// spString 从 s[i](' 或 ")开始读字符串,返回结束后的位置与内容(转义不解,只给规范化用)。没有配对时读到结尾。
func spString(s string, i int) (int, string) {
	q := s[i]
	triple := i+2 < len(s) && s[i+1] == q && s[i+2] == q
	j := i + 1
	if triple {
		j = i + 3
	}
	start := j
	for j < len(s) {
		c := s[j]
		switch {
		case c == '\\':
			j += 2
		case c == q && !triple:
			return j + 1, s[start:j]
		case c == q && j+2 < len(s) && s[j+1] == q && s[j+2] == q:
			return j + 3, s[start:j]
		default:
			j++
		}
	}
	return len(s), s[min(start, len(s)):]
}

// spBacktick 读 `…`(反斜杠转义)。
func spBacktick(s string, i int) (int, string) {
	j := i + 1
	for j < len(s) {
		switch s[j] {
		case '\\':
			j += 2
			continue
		case '`':
			return j + 1, s[i+1 : j]
		}
		j++
	}
	return len(s), s[min(i+1, len(s)):]
}

func spPieces(sql string) []spPiece {
	var out []spPiece
	var norm strings.Builder
	start := 0
	flush := func(end int) {
		raw := strings.TrimSpace(sql[start:end])
		// 开头的提示 @{…} 不影响语句做什么:规范化时去掉,通用的判定函数(无 WHERE、字典)读得到动词
		n := spStripHint(norm.String())
		if n != "" {
			out = append(out, spPiece{raw: raw, norm: n})
		}
		norm.Reset()
	}
	i := 0
	for i < len(sql) {
		c := sql[i]
		switch {
		case c == '\'' || c == '"':
			j, body := spString(sql, i)
			norm.WriteString("'" + chSanitize(body) + "'")
			i = j
		case c == '`':
			j, body := spBacktick(sql, i)
			norm.WriteString(`"` + chSanitize(body) + `"`)
			i = j
		case c == '#' || c == '-' && i+1 < len(sql) && sql[i+1] == '-':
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
		case spIsIdent(c):
			// 一个词整个读完:r'…' / b"…" 的前缀跟着字符串走,词里的引号不会被当成字符串开头
			j := i
			for j < len(sql) && spIsIdent(sql[j]) {
				j++
			}
			w := sql[i:j]
			if j < len(sql) && (sql[j] == '\'' || sql[j] == '"') && spStringPrefix(w) {
				k, body := spString(sql, j)
				norm.WriteString("'" + chSanitize(body) + "'")
				i = k
				continue
			}
			norm.WriteString(w)
			i = j
		default:
			norm.WriteByte(c)
			i++
		}
	}
	flush(len(sql))
	return out
}

// spStringPrefix:字符串 / 字节串前缀。
func spStringPrefix(w string) bool {
	switch strings.ToLower(w) {
	case "r", "b", "rb", "br":
		return true
	}
	return false
}

// spJudgeUnits:判定要看的每一条语句(规范化之后)。
func spJudgeUnits(sql string) []string {
	var out []string
	for _, p := range spPieces(sql) {
		out = append(out, p.norm)
	}
	return out
}

// spExecUnits:下发的语句(原文,不带结尾分号)。
func spExecUnits(sql string) []string {
	var out []string
	for _, p := range spPieces(sql) {
		out = append(out, p.raw)
	}
	return out
}

// spNorm:一条语句规范化之后的文本。
func spNorm(stmt string) string {
	return strings.Join(spJudgeUnits(stmt), "; ")
}

func isSpanner(engine string) bool { return engineFamily(engine) == familySpanner }

// IsSpanner 供 service 层分辨引擎。
func IsSpanner(engine string) bool { return isSpanner(engine) }
