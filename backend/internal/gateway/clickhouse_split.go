package gateway

// ClickHouse 的词法(#243,ADR 0035):拆语句、给判定一份规范化的文本。
//
// 和共用切分器(MySQL / PG 的读法)不一样的地方,实测 24.8:
//
//   - 块注释可以嵌套:/* a /* b */ c */ 是一个注释。
//   - `--` 总是注释;`#` 后面跟空格或 `!` 才是注释(`#x` 是语法错误)。
//   - 字符串 '…' 里反斜杠是转义符,'' 也是一个引号。"…" 与 `…` 是标识符,同样认反斜杠转义。
//   - $tag$ … $tag$ 是字符串(heredoc);tag 是两个 $ 之间除 $ 以外的任何字符,可以为空。
//     而 $ 也能出现在不加引号的标识符里(a$b、x$$)。
//
// 一个 $ 是不是 heredoc 的开头,要看它前面是不是标识符 —— 认错了,字符串里的东西就成了代码,或者
// 反过来。所以判定两种读法都看(认 heredoc / 不认),取更严的;下发按服务器的读法(认 heredoc)切。
//
// 规范化:注释换成空格;字符串、heredoc 换成 '…',里面的反斜杠写成 /、引号写成 _;引号标识符换成
// `…`,里面的引号与反斜杠同样换掉。这样共用的那些判断(StripComments、blankQuoted、反斜杠读法)
// 读到的东西没有歧义,和服务器看到的结构一致。

import "strings"

// chPiece 是一条语句:raw 是原文(下发用),norm 是规范化之后的文本(判定用)。
type chPiece struct{ raw, norm string }

func isCHIdentByte(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 || (c >= '0' && c <= '9') || (c|0x20 >= 'a' && c|0x20 <= 'z')
}

// chQuoted 从 s[i](一个引号)开始读到配对的引号,返回结束后的位置与内容(原样,不解转义)。
// 没有配对时读到结尾。
func chQuoted(s string, i int) (int, string) {
	q := s[i]
	j := i + 1
	for j < len(s) {
		switch {
		case s[j] == '\\' && j+1 < len(s):
			j += 2
			continue
		case s[j] == q && j+1 < len(s) && s[j+1] == q:
			j += 2
			continue
		case s[j] == q:
			return j + 1, s[i+1 : j]
		}
		j++
	}
	return len(s), s[i+1:]
}

// chSanitize:字面量 / 标识符的内容里去掉会让别的词法器读歧义的字符。
func chSanitize(body string) string {
	return strings.NewReplacer(`\`, "/", `'`, "_", `"`, "_", "`", "_").Replace(body)
}

// chPieces 按 ClickHouse 的词法把文本拆成语句。heredoc=false 是"不认 heredoc"的那种读法。
func chPieces(sql string, heredoc bool) []chPiece {
	var out []chPiece
	var norm strings.Builder
	start := 0
	flush := func(end int) {
		raw := strings.TrimSpace(sql[start:end])
		n := strings.TrimSpace(norm.String())
		if n != "" {
			out = append(out, chPiece{raw: raw, norm: n})
		}
		norm.Reset()
	}
	i := 0
	for i < len(sql) {
		c := sql[i]
		switch {
		case c == '\'':
			j, body := chQuoted(sql, i)
			norm.WriteString("'" + chSanitize(body) + "'")
			i = j
		case c == '"' || c == '`':
			j, body := chQuoted(sql, i)
			norm.WriteString("`" + chSanitize(body) + "`")
			i = j
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-':
			j := strings.IndexByte(sql[i:], '\n')
			if j < 0 {
				j = len(sql) - i
			}
			norm.WriteByte(' ')
			i += j
		case c == '#' && i+1 < len(sql) && (sql[i+1] == ' ' || sql[i+1] == '!'):
			j := strings.IndexByte(sql[i:], '\n')
			if j < 0 {
				j = len(sql) - i
			}
			norm.WriteByte(' ')
			i += j
		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			depth, j := 1, i+2
			for j < len(sql) && depth > 0 {
				switch {
				case sql[j] == '/' && j+1 < len(sql) && sql[j+1] == '*':
					depth++
					j += 2
				case sql[j] == '*' && j+1 < len(sql) && sql[j+1] == '/':
					depth--
					j += 2
				default:
					j++
				}
			}
			norm.WriteByte(' ')
			i = j
		case c == '$' && heredoc && (i == 0 || !isCHIdentByte(sql[i-1])):
			// $tag$ … $tag$;找不到收尾的 tag 就不是 heredoc
			if k := strings.IndexByte(sql[i+1:], '$'); k >= 0 {
				tag := sql[i : i+k+2]
				if e := strings.Index(sql[i+len(tag):], tag); e >= 0 {
					body := sql[i+len(tag) : i+len(tag)+e]
					norm.WriteString("'" + chSanitize(body) + "'")
					i += len(tag) + e + len(tag)
					continue
				}
			}
			norm.WriteByte(c)
			i++
		case c == ';':
			flush(i)
			start = i + 1
			i++
		default:
			// 标识符整段抄过去:里面的 $ 不是 heredoc 的开头
			if isCHIdentByte(c) {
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

// chJudgeUnits:判定要看的每一条语句(规范化之后)。两种读法(认 / 不认 heredoc)的都在里面,去重。
func chJudgeUnits(sql string) []string {
	var out []string
	seen := map[string]bool{}
	for _, heredoc := range []bool{true, false} {
		for _, p := range chPieces(sql, heredoc) {
			if !seen[p.norm] {
				seen[p.norm] = true
				out = append(out, p.norm)
			}
		}
	}
	return out
}

// chExecUnits:下发的语句(原文),按服务器的读法切。服务器一次只收一条语句。
func chExecUnits(sql string) []string {
	var out []string
	for _, p := range chPieces(sql, true) {
		out = append(out, p.raw)
	}
	return out
}

// chNorm:一条语句按服务器读法规范化之后的文本(多条时用分号连起来;判定不靠它)。
func chNorm(stmt string) string {
	var parts []string
	for _, p := range chPieces(stmt, true) {
		parts = append(parts, p.norm)
	}
	return strings.Join(parts, "; ")
}

// SingleStatement 报告按这个引擎的词法,文本是不是恰好一条语句(ClickHouse 以外按通用切分)。
func SingleStatement(engine, sql string) bool {
	stmts, _ := SplitExec(engine, sql)
	return len(stmts) == 1
}
