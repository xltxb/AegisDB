package gateway

// BigQuery 的词法与脚本(#253,ADR 0040),GoogleSQL。
//
// 词法与 Spanner 相同(spanner_split.go):'…'、"…"、三引号串,r / b 前缀,反斜杠转义,反引号标识符
// (BigQuery 的里面可以有 - 与 .),注释 --、# 与 /* */。
//
// 和别的引擎不一样的是脚本:一个查询作业可以是一整段脚本(DECLARE、SET、BEGIN … END、IF、LOOP、
// WHILE、REPEAT、FOR、EXECUTE IMMEDIATE、事务),变量与临时表只在这个作业里有效。所以:
//
//   - 下发:有脚本语句时,整段作为一个作业下发;没有时逐条下发(一条一个作业)。
//   - 判定:按分号拆开,去掉控制结构的开头(IF … THEN、WHILE … DO、标签 …),里面的每一条语句单独判;
//     条件表达式包成 SELECT 判(里面可能调用有副作用的函数)。EXECUTE IMMEDIATE 后面紧跟字符串的,
//     把字符串里的语句拆开判;不是紧跟字符串的(变量、拼出来的)读不出动词,按最严处理。

import (
	"regexp"
	"strings"
)

func isBigQuery(engine string) bool { return engineFamily(engine) == familyBigQuery }

// IsBigQuery 供 service 层分辨引擎。
func IsBigQuery(engine string) bool { return isBigQuery(engine) }

// bqScriptWords:出现在语句开头就说明这是一段脚本的词。
var bqScriptWords = map[string]bool{
	"DECLARE": true, "SET": true, "BEGIN": true, "IF": true, "ELSEIF": true, "ELSE": true, "END": true,
	"LOOP": true, "WHILE": true, "REPEAT": true, "UNTIL": true, "FOR": true, "CASE": true, "WHEN": true,
	"EXCEPTION": true, "RAISE": true, "RETURN": true, "BREAK": true, "LEAVE": true, "CONTINUE": true,
	"ITERATE": true, "EXECUTE": true, "COMMIT": true, "ROLLBACK": true,
}

// bqLabelRe:语句开头的标签 `name:`(不是 ::)。
var bqLabelRe = regexp.MustCompile(`^\s*[A-Za-z_][A-Za-z0-9_]*\s*:(?:[^:]|$)`)

// bqIsScript:一条(规范化之后的)语句是不是脚本语句。
func bqIsScript(norm string) bool {
	return bqScriptWords[strings.ToUpper(firstWord(norm))] || bqLabelRe.MatchString(norm)
}

// bqExecUnits:下发的单元。有脚本语句时整段一个单元(作业),否则逐条(不带结尾分号)。
func bqExecUnits(sql string) []string {
	ps := spPieces(sql)
	for _, p := range ps {
		if bqIsScript(p.norm) {
			return []string{strings.TrimSpace(sql)}
		}
	}
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.raw)
	}
	return out
}

// bqScript:这一段要作为脚本下发(有脚本语句)。
func bqScript(sql string) bool {
	for _, p := range spPieces(sql) {
		if bqIsScript(p.norm) {
			return true
		}
	}
	return false
}

// bqJudgeUnits:判定要看的每一条语句(规范化之后,控制结构的开头去掉)。
func bqJudgeUnits(sql string) []string {
	return bqJudgeUnitsDepth(sql, 0)
}

func bqJudgeUnitsDepth(sql string, depth int) []string {
	var out []string
	for _, p := range spPieces(sql) {
		out = append(out, bqStrip(p.norm)...)
		if depth < 3 {
			for _, lit := range bqImmediateLits(p.raw) {
				out = append(out, bqJudgeUnitsDepth(lit, depth+1)...)
			}
		}
	}
	return out
}

// bqNorm:一条语句规范化之后的文本(判定单元用 ; 连起来)。
func bqNorm(stmt string) string { return strings.Join(bqJudgeUnits(stmt), "; ") }

// bqControl:只剩控制结构、本身什么都不做的语句(END IF、END LOOP …),动词按读(bigquery_judge.go)。
const bqControl = "END"

// bqStrip:去掉一条语句开头的控制结构,返回要判的语句。条件、FOR 的查询包成 SELECT 单独判;
// END IF / END LOOP 这类只剩控制结构的,返回 END(按读判)。BEGIN 后面直接是分号的是开事务,不是块。
func bqStrip(s string) []string {
	var out []string
	for range 16 {
		s = strings.TrimSpace(s)
		if s == "" {
			break
		}
		if m := bqLabelRe.FindStringIndex(s); m != nil {
			s = s[strings.IndexByte(s, ':')+1:]
			continue
		}
		w := strings.ToUpper(firstWord(s))
		rest := strings.TrimSpace(s[len(w):])
		switch w {
		case "BEGIN":
			switch strings.ToUpper(firstWord(rest)) {
			case "TRANSACTION", "":
				return append(out, s) // 开事务
			}
			s = rest
			continue
		case "ELSE", "LOOP", "REPEAT":
			s = rest
			continue
		case "EXCEPTION":
			// EXCEPTION WHEN ERROR THEN …
			_, body, ok := bqUntilWord(rest, "THEN")
			if !ok {
				return append(out, s)
			}
			s = body
			continue
		case "IF", "ELSEIF", "WHEN", "WHILE", "UNTIL":
			kw := "THEN"
			if w == "WHILE" {
				kw = "DO"
			}
			if w == "UNTIL" {
				kw = "END"
			}
			cond, body, ok := bqUntilWord(rest, kw)
			if !ok {
				return append(out, s) // 读不出结构:原样判(读不出动词就按最严)
			}
			out = append(out, "SELECT "+cond)
			if w == "UNTIL" {
				return append(out, bqControl) // UNTIL … END REPEAT
			}
			s = body
			continue
		case "CASE":
			// CASE [expr] WHEN … THEN …:WHEN 之前的 expr 包成 SELECT 判
			expr, body, ok := bqUntilWord(rest, "WHEN")
			if !ok {
				return append(out, s)
			}
			if strings.TrimSpace(expr) != "" {
				out = append(out, "SELECT "+expr)
			}
			s = "WHEN " + body
			continue
		case "FOR":
			// FOR x IN (查询) DO …
			head, body, ok := bqUntilWord(rest, "DO")
			if !ok {
				return append(out, s)
			}
			if _, q, ok := bqUntilWord(head, "IN"); ok {
				out = append(out, "SELECT * FROM "+q)
			}
			s = body
			continue
		case "END":
			return append(out, bqControl) // END、END IF、END LOOP …(后面可以跟标签)
		}
		return append(out, s)
	}
	return out
}

// bqUntilWord:在 s 里找第一个不在括号里、不在 CASE … END 里的词 kw,返回它前后的两段。
func bqUntilWord(s, kw string) (before, after string, ok bool) {
	depth, cases := 0, 0
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '(' || c == '[':
			depth++
			i++
		case c == ')' || c == ']':
			depth--
			i++
		case c == '\'' || c == '"':
			j, _ := spString(s, i)
			i = j
		case spIsIdent(c) && (i == 0 || !spIsIdent(s[i-1])):
			j := i
			for j < len(s) && spIsIdent(s[j]) {
				j++
			}
			w := strings.ToUpper(s[i:j])
			if depth == 0 {
				switch {
				case w == kw && cases == 0:
					return strings.TrimSpace(s[:i]), strings.TrimSpace(s[j:]), true
				case w == "CASE" && kw != "WHEN":
					cases++
				case w == "END" && cases > 0:
					cases--
				}
			}
			i = j
		default:
			i++
		}
	}
	return "", "", false
}

// bqImmediateRe:EXECUTE IMMEDIATE 后面紧跟一个字符串(可带 r 前缀、三引号)。
var bqImmediateRe = regexp.MustCompile(`(?is)\bEXECUTE\s+IMMEDIATE\s+(?:[rR](?:['"]))?`)

// bqImmediateLits:一条语句原文里 EXECUTE IMMEDIATE 后面紧跟的字符串字面量(解出来的内容)。
// 字符串、注释里出现的也算上:只会多判。
func bqImmediateLits(raw string) []string {
	var out []string
	for _, m := range bqImmediateRe.FindAllStringIndex(raw, -1) {
		i := m[1]
		for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\n' || raw[i] == '\r') {
			i++
		}
		rawStr := false
		if i < len(raw) && (raw[i] == 'r' || raw[i] == 'R') {
			rawStr = true
			i++
		}
		if i >= len(raw) || (raw[i] != '\'' && raw[i] != '"') {
			continue
		}
		_, body := spString(raw, i)
		if !rawStr {
			body = bqUnescape(body)
		}
		out = append(out, body)
	}
	return out
}

// bqUnescape:字符串里的反斜杠转义(\n \t \r \' \" \\ \xHH 等,够判定用)。
func bqUnescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '\\' || i+1 >= len(s) {
			b.WriteByte(c)
			continue
		}
		i++
		switch n := s[i]; n {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		default:
			b.WriteByte(n)
		}
	}
	return b.String()
}
