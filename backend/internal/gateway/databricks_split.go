package gateway

// Databricks 的词法与脚本(#255,ADR 0041),Databricks SQL(Spark SQL)。
//
// 词法:
//   - '…' 与 "…" 都是字符串,反斜杠是转义符;r'…' / R"…" 是原样字符串(反斜杠不转义)。
//   - `…` 是标识符,`` 是一个反引号。
//   - $$…$$ 与 $标签$…$标签$ 是函数体(LANGUAGE PYTHON 的代码),里面的分号不切。
//   - 注释:-- 到行尾,/* … */ 可以嵌套(/*+ 提示 */ 也是注释)。
//   - 服务器一次只收一条语句。
//
// 脚本(SQL scripting):BEGIN … END 的复合语句是一条语句,里面有 DECLARE、SET VAR、IF、CASE、LOOP、WHILE、
// REPEAT、FOR、LEAVE、ITERATE、SIGNAL、DECLARE … HANDLER,以及 EXECUTE IMMEDIATE。所以:
//
//   - 下发:复合语句从它开头到结尾整段一个单元;别的逐条(不带结尾分号)。
//   - 判定:按分号拆开,去掉控制结构的开头,里面的每一条语句单独判;条件表达式包成 SELECT 判。
//     EXECUTE IMMEDIATE 后面紧跟字符串的,字符串里的语句另外拆开判;不是紧跟字符串的读不出动词,按最严。
//
// 规范化:注释换成空格,字符串换成 '…'(内容里的引号、反斜杠换掉),反引号标识符换成 "…"。

import (
	"regexp"
	"strings"
)

func isDatabricks(engine string) bool { return engineFamily(engine) == familyDatabricks }

// IsDatabricks 供 service 层分辨引擎。
func IsDatabricks(engine string) bool { return isDatabricks(engine) }

type dbxPiece struct {
	raw, norm string
	start     int // 原文里的起点
}

// dbxRawString:r'…' / R"…":读到配对的引号,反斜杠不转义。
func dbxRawString(s string, i int) (int, string) {
	q := s[i]
	if j := strings.IndexByte(s[i+1:], q); j >= 0 {
		return i + 1 + j + 1, s[i+1 : i+1+j]
	}
	return len(s), s[i+1:]
}

// dbxDollarTag:s[i] 是 $ 时,$$ 或 $标签$ 的开头标记;不是时返回 ""。
var dbxDollarTagRe = regexp.MustCompile(`^\$[A-Za-z_]?[A-Za-z0-9_]*\$`)

// dbxBlockComment:/* … */,可以嵌套。返回结束后的位置。
func dbxBlockComment(s string, i int) int {
	depth := 0
	for j := i; j < len(s)-1; {
		switch {
		case s[j] == '/' && s[j+1] == '*':
			depth++
			j += 2
		case s[j] == '*' && s[j+1] == '/':
			depth--
			j += 2
			if depth == 0 {
				return j
			}
		default:
			j++
		}
	}
	return len(s)
}

func dbxIdentByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func dbxPieces(sql string) []dbxPiece {
	var out []dbxPiece
	var norm strings.Builder
	start := 0
	flush := func(end int) {
		raw := strings.TrimSpace(sql[start:end])
		if n := strings.TrimSpace(norm.String()); n != "" {
			lead := start + strings.Index(sql[start:end], raw)
			out = append(out, dbxPiece{raw: raw, norm: n, start: lead})
		}
		norm.Reset()
	}
	i := 0
	for i < len(sql) {
		c := sql[i]
		switch {
		case (c == 'r' || c == 'R') && i+1 < len(sql) && (sql[i+1] == '\'' || sql[i+1] == '"') && (i == 0 || !dbxIdentByte(sql[i-1])):
			j, body := dbxRawString(sql, i+1)
			norm.WriteString("'" + chSanitize(body) + "'")
			i = j
		case c == '\'' || c == '"':
			j, body := hiveString(sql, i)
			norm.WriteString("'" + chSanitize(body) + "'")
			i = j
		case c == '`':
			j, body := hiveBacktick(sql, i)
			norm.WriteString(`"` + chSanitize(body) + `"`)
			i = j
		case c == '$' && dbxDollarTagRe.MatchString(sql[i:]):
			tag := dbxDollarTagRe.FindString(sql[i:])
			body := sql[i+len(tag):]
			j := strings.Index(body, tag)
			if j < 0 {
				norm.WriteString("'" + chSanitize(body) + "'")
				i = len(sql)
				break
			}
			norm.WriteString("'" + chSanitize(body[:j]) + "'")
			i += len(tag) + j + len(tag)
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-':
			norm.WriteByte(' ')
			if j := strings.IndexByte(sql[i:], '\n'); j >= 0 {
				i += j
			} else {
				i = len(sql)
			}
		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			i = dbxBlockComment(sql, i)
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

// dbxCompoundRe:复合语句的开头:[标签:] BEGIN,后面不是 TRANSACTION / WORK、也不是语句结尾。
var dbxCompoundRe = regexp.MustCompile(`(?is)^(?:[A-Za-z_][A-Za-z0-9_]*\s*:\s*)?BEGIN\b\s*(\S+)?`)

func dbxCompoundStart(norm string) bool {
	m := dbxCompoundRe.FindStringSubmatch(norm)
	if m == nil {
		return false
	}
	switch strings.ToUpper(strings.TrimSuffix(m[1], ";")) {
	case "", "TRANSACTION", "WORK":
		return false
	}
	return true
}

// dbxExecUnits:下发的单元。复合语句从开头到结尾整段一个单元(去掉结尾分号);别的逐条。
func dbxExecUnits(sql string) []string {
	var out []string
	for _, p := range dbxPieces(sql) {
		if dbxCompoundStart(p.norm) {
			rest := strings.TrimSpace(sql[p.start:])
			for strings.HasSuffix(rest, ";") {
				rest = strings.TrimSpace(strings.TrimSuffix(rest, ";"))
			}
			return append(out, rest)
		}
		out = append(out, p.raw)
	}
	return out
}

// dbxScript:这一段里有复合语句。
func dbxScript(sql string) bool {
	for _, p := range dbxPieces(sql) {
		if dbxCompoundStart(p.norm) {
			return true
		}
	}
	return false
}

// dbxJudgeUnits:判定要看的每一条语句(规范化之后,控制结构的开头去掉)。
func dbxJudgeUnits(sql string) []string { return dbxJudgeUnitsDepth(sql, 0) }

func dbxJudgeUnitsDepth(sql string, depth int) []string {
	var out []string
	for _, p := range dbxPieces(sql) {
		out = append(out, dbxStrip(p.norm)...)
		if depth < 3 {
			for _, lit := range bqImmediateLits(p.raw) {
				out = append(out, dbxJudgeUnitsDepth(lit, depth+1)...)
			}
		}
	}
	return out
}

// dbxNorm:一条语句规范化之后的文本(判定单元用 ; 连起来)。
func dbxNorm(stmt string) string { return strings.Join(dbxJudgeUnits(stmt), "; ") }

// dbxHandlerRe:DECLARE {CONTINUE | EXIT} HANDLER FOR,后面是条件清单与处理语句。
var (
	dbxHandlerRe = regexp.MustCompile(`(?is)^DECLARE\s+(?:CONTINUE|EXIT)\s+HANDLER\s+FOR\s+`)
	dbxCondRe    = regexp.MustCompile(`(?is)^(?:SQLEXCEPTION|SQLWARNING|NOT\s+FOUND|SQLSTATE(?:\s+VALUE)?\s*'[^']*'|[A-Za-z_][A-Za-z0-9_.]*)\s*`)
	dbxForNameRe = regexp.MustCompile(`(?is)^[A-Za-z_][A-Za-z0-9_]*\s+AS\s+`)
)

// dbxStrip:去掉一条语句开头的控制结构,返回要判的语句。条件包成 SELECT 单独判,FOR 的查询单独判;
// END IF / END LOOP 这类只剩控制结构的,返回 END(按读判)。BEGIN TRANSACTION 原样返回。
func dbxStrip(s string) []string {
	var out []string
	for range 16 {
		s = strings.TrimSpace(s)
		if s == "" {
			break
		}
		if bqLabelRe.MatchString(s) {
			s = s[strings.IndexByte(s, ':')+1:]
			continue
		}
		if m := dbxHandlerRe.FindStringIndex(s); m != nil {
			rest := s[m[1]:]
			for {
				c := dbxCondRe.FindStringIndex(rest)
				if c == nil {
					return append(out, s) // 读不出条件:原样判(DECLARE 以外的词读不出动词就按最严)
				}
				rest = strings.TrimSpace(rest[c[1]:])
				if !strings.HasPrefix(rest, ",") {
					break
				}
				rest = strings.TrimSpace(rest[1:])
			}
			s = rest
			continue
		}
		w := strings.ToUpper(firstWord(s))
		rest := strings.TrimSpace(s[len(w):])
		switch w {
		case "BEGIN":
			if !dbxCompoundStart(s) {
				return append(out, s) // 开事务
			}
			s = rest
			continue
		case "ELSE", "LOOP", "REPEAT":
			s = rest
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
				return append(out, s)
			}
			out = append(out, "SELECT "+cond)
			if w == "UNTIL" {
				return append(out, bqControl)
			}
			s = body
			continue
		case "CASE":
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
			// FOR [名字 AS] 查询 DO …
			head, body, ok := bqUntilWord(rest, "DO")
			if !ok {
				return append(out, s)
			}
			if m := dbxForNameRe.FindStringIndex(head); m != nil {
				head = head[m[1]:]
			}
			out = append(out, head)
			s = body
			continue
		case "END":
			return append(out, bqControl)
		}
		return append(out, s)
	}
	return out
}

// dbxSessionRe:改这个会话的语句(换库、改配置、会话变量、临时对象、事务):执行过的连接不回池。
var dbxSessionRe = regexp.MustCompile(`(?is)^\s*(?:USE|SET|RESET|DECLARE|BEGIN|COMMIT|ROLLBACK|ADD|CACHE|UNCACHE|CLEAR|(?:CREATE|DROP)\s+(?:OR\s+REPLACE\s+)?(?:GLOBAL\s+)?(?:TEMPORARY|TEMP)\b|DROP\s+(?:TEMPORARY\s+)?VARIABLE\b)`)

// dbxTouchesSession:这一段里有改会话的语句(复合语句里的 DECLARE、SET 只在块里有效,不算)。
func dbxTouchesSession(sql string) bool {
	for _, p := range dbxPieces(sql) {
		if dbxCompoundStart(p.norm) {
			return false
		}
		if dbxSessionRe.MatchString(p.norm) {
			return true
		}
	}
	return false
}
