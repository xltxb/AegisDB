package ai

import (
	"strings"
	"unicode"

	"aegisdb/internal/engines"
)

// Sanitize 是发给模型之前必过的一道:把 SQL 里可能是业务数据的东西抹掉,只留结构。
//
//   - 字符串字面量('…'、MySQL 的 "…"、PG 的 $tag$…$tag$、Oracle 的 q'[…]')→ '?'
//   - 5 位及以上的数字、带小数点或指数的数字、十六进制(0x…)→ ?
//     手机号、身份证号、卡号、金额都在此列;VARCHAR(255)、LIMIT 100 这类短整数留着,
//     它们是结构,模型判断风险用得上。
//   - 注释去掉(可能写着任何东西);MySQL 的 /*! … */ 与优化器提示 /*+ … */ 是会执行的代码,
//     保留并照样抹字面量。
//   - 标识符原样保留:反引号、PG / Oracle 的双引号、方括号。
//
// engine 是连接的引擎名(MySQL / TiDB / PostgreSQL / Oracle …),只用来判断双引号是字符串还是标识符。
// 抹不干净的边角(例如引擎的非标准字面量写法)宁可多抹:输出只给模型看,不会被执行。
func Sanitize(engine, sql string) string {
	e := strings.ToLower(engine)
	// OceanBase / Doris / StarRocks speak MySQL's lexical rules too but are not in the engine
	// catalogue yet; a label naming them is still read the MySQL way.
	// Hive 的字面量规则与 MySQL 一样:"…" 也是字符串、反斜杠转义、反引号标识符(# 不是注释,多抹无妨)。
	// Spanner(GoogleSQL)也是:"…" 是字符串、反斜杠转义、反引号标识符、# 是注释;三引号串按几段单引号串抹。
	mysqlish := engines.FamilyOf(engine) == engines.FamilyMySQL || engines.FamilyOf(engine) == engines.FamilyHive ||
		engines.FamilyOf(engine) == engines.FamilySpanner || engines.FamilyOf(engine) == engines.FamilyBigQuery ||
		engines.FamilyOf(engine) == engines.FamilyDatabricks ||
		strings.Contains(e, "oceanbase") || strings.Contains(e, "doris") || strings.Contains(e, "starrocks")
	// ClickHouse:'…' 里反斜杠是转义符,`# ` 是注释,$tag$…$tag$ 是字符串
	chish := engines.FamilyOf(engine) == engines.FamilyClickHouse
	// Snowflake:'…' 里反斜杠是转义符,// 是注释,$$…$$ 是字符串(由下面 PG 的 $tag$ 分支处理)
	sfish := engines.FamilyOf(engine) == engines.FamilySnowflake
	// PostgreSQL:E'…' 里反斜杠是转义符;块注释可以嵌套(/* a /* b */ c */ 整段是注释)
	pgish := engines.FamilyOf(engine) == engines.FamilyPostgres
	// Cosmos DB:"…" 是字符串,不是标识符
	cosmosish := engines.FamilyOf(engine) == engines.FamilyCosmos
	hashComment := mysqlish || chish
	backslash := mysqlish || chish || sfish

	r := []rune(sql)
	n := len(r)
	var b strings.Builder
	b.Grow(len(sql))
	identChar := func(c rune) bool {
		return c == '_' || c == '$' || c == '#' || unicode.IsLetter(c) || unicode.IsDigit(c)
	}
	prevIdent := func(i int) bool { return i > 0 && identChar(r[i-1]) }

	// skipQuoted 从 r[i](开引号)起找配对的 q,返回闭引号之后的位置。'' 与(MySQL 的)\' 都是转义。
	skipQuoted := func(i int, q rune) int {
		j := i + 1
		for j < n {
			switch {
			case backslash && r[j] == '\\' && j+1 < n:
				j += 2
				continue
			case r[j] == q && j+1 < n && r[j+1] == q:
				j += 2
				continue
			case r[j] == q:
				return j + 1
			}
			j++
		}
		return n
	}

	for i := 0; i < n; {
		c := r[i]
		switch {
		// 注释
		case c == '-' && i+1 < n && r[i+1] == '-':
			for i < n && r[i] != '\n' {
				i++
			}
			b.WriteByte(' ')
		case c == '/' && sfish && i+1 < n && r[i+1] == '/':
			for i < n && r[i] != '\n' {
				i++
			}
			b.WriteByte(' ')
		case c == '#' && hashComment && !prevIdent(i):
			for i < n && r[i] != '\n' {
				i++
			}
			b.WriteByte(' ')
		case c == '/' && i+1 < n && r[i+1] == '*':
			if i+2 < n && (r[i+2] == '!' || r[i+2] == '+') {
				b.WriteString(string(r[i : i+3])) // 可执行注释 / 提示:内容按 SQL 继续处理
				i += 3
				continue
			}
			if pgish {
				// 嵌套:数着 /* 与 */ 配对,到最外层闭合为止
				depth, j := 1, i+2
				for j < n && depth > 0 {
					switch {
					case r[j] == '/' && j+1 < n && r[j+1] == '*':
						depth++
						j += 2
					case r[j] == '*' && j+1 < n && r[j+1] == '/':
						depth--
						j += 2
					default:
						j++
					}
				}
				i = j
				b.WriteByte(' ')
				continue
			}
			end := strings.Index(string(r[i+2:]), "*/")
			if end < 0 {
				i = n
			} else {
				i += 2 + len([]rune(string(r[i+2:])[:end])) + 2
			}
			b.WriteByte(' ')

		// ClickHouse 的 heredoc:$tag$ … $tag$(tag 不含 $,可以为空)
		case c == '$' && chish && !prevIdent(i):
			rest := string(r[i+1:])
			if k := strings.IndexByte(rest, '$'); k >= 0 {
				tag := "$" + rest[:k+1]
				if e := strings.Index(rest[k+1:], tag); e >= 0 {
					i += 1 + len([]rune(rest[:k+1+e])) + len([]rune(tag))
					b.WriteString("'?'")
					continue
				}
			}
			b.WriteRune(c)
			i++

		// 字符串
		case pgish && (c == 'E' || c == 'e') && i+1 < n && r[i+1] == '\'' && !prevIdent(i):
			// PG 的转义字符串 E'…':\' 是被转义的引号,不是结束
			j := i + 2
			for j < n {
				if r[j] == '\\' && j+1 < n {
					j += 2
					continue
				}
				if r[j] == '\'' && j+1 < n && r[j+1] == '\'' {
					j += 2
					continue
				}
				if r[j] == '\'' {
					j++
					break
				}
				j++
			}
			i = j
			b.WriteString("'?'")
		case c == '\'':
			i = skipQuoted(i, '\'')
			b.WriteString("'?'")
		case c == '"' && (mysqlish || cosmosish):
			i = skipQuoted(i, '"')
			b.WriteString("'?'")
		case (c == 'q' || c == 'Q') && i+2 < n && r[i+1] == '\'' && !prevIdent(i):
			// Oracle 的 q'[…]' / q'{…}' / q'!…!'
			open := r[i+2]
			closeCh := map[rune]rune{'[': ']', '{': '}', '(': ')', '<': '>'}[open]
			if closeCh == 0 {
				closeCh = open
			}
			j := i + 3
			for j+1 < n && !(r[j] == closeCh && r[j+1] == '\'') {
				j++
			}
			i = j + 2
			if i > n {
				i = n
			}
			b.WriteString("'?'")
		case c == '$' && !mysqlish && !prevIdent(i):
			// PG 的 $tag$…$tag$;$1 这类占位符原样留着
			j := i + 1
			for j < n && (r[j] == '_' || unicode.IsLetter(r[j]) || (j > i+1 && unicode.IsDigit(r[j]))) {
				j++
			}
			if j < n && r[j] == '$' {
				tag := string(r[i : j+1])
				rest := string(r[j+1:])
				if k := strings.Index(rest, tag); k >= 0 {
					i = j + 1 + len([]rune(rest[:k])) + len([]rune(tag))
				} else {
					i = n
				}
				b.WriteString("'?'")
				continue
			}
			b.WriteRune(c)
			i++

		// 标识符的引号:原样 —— 除非里面看起来是数据(PG / Oracle 里把值误写进双引号时)
		case c == '`' || (c == '"' && !mysqlish):
			j := i + 1
			for j < n && r[j] != c {
				j++
			}
			if j < n {
				j++
			}
			if looksLikeData(string(r[i+1 : max(i+1, j-1)])) {
				b.WriteString("'?'")
			} else {
				b.WriteString(string(r[i:j]))
			}
			i = j
		case c == '[' && engines.FamilyOf(engine) == engines.FamilyMSSQL:
			j := i + 1
			for j < n && r[j] != ']' {
				j++
			}
			if j < n {
				j++
			}
			b.WriteString(string(r[i:j]))
			i = j

		// 数字
		case unicode.IsDigit(c) && !prevIdent(i):
			j := i
			for j < n && (identChar(r[j]) || r[j] == '.' ||
				((r[j] == '+' || r[j] == '-') && j > i && (r[j-1] == 'e' || r[j-1] == 'E'))) {
				j++
			}
			tok := string(r[i:j])
			if isShortInt(tok) {
				b.WriteString(tok)
			} else {
				b.WriteByte('?')
			}
			i = j

		// 标识符、关键字:整段原样(免得把 t1、col2 里的数字当成字面量)
		case identChar(c):
			j := i
			for j < n && identChar(r[j]) {
				j++
			}
			b.WriteString(string(r[i:j]))
			i = j
		default:
			b.WriteRune(c)
			i++
		}
	}
	return strings.TrimSpace(b.String())
}

// looksLikeData:一个被引号括起来的"标识符"更像数据而不是列名 —— 没有字母,或者有 5 位以上的连续数字。
func looksLikeData(s string) bool {
	letters, run := false, 0
	for _, c := range s {
		if unicode.IsLetter(c) {
			letters = true
		}
		if c >= '0' && c <= '9' {
			if run++; run >= 5 {
				return true
			}
		} else {
			run = 0
		}
	}
	return !letters && s != ""
}

// isShortInt:不超过 4 位的十进制整数。
func isShortInt(tok string) bool {
	if len(tok) == 0 || len(tok) > 4 {
		return false
	}
	for _, c := range tok {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
