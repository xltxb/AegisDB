package sqlutil

import (
	"fmt"
	"strings"
)

// 单表 UPDATE / DELETE 的轮廓,给数据变更回滚脚本用(#365)。
//
// 回滚脚本要在执行前按原语句的条件锁读受影响的行,所以必须确切知道:改的是哪一张表、条件是什么。
// 这里只认识得出的单表写法,别的一律返回"认不出"与原因 —— 认错的代价是备份与实际改动对不上,
// 而认不出只会按环境策略处理(拦下或照常执行并写明没有回滚脚本)。条件原文原样交回数据库,不做改写。

// DMLDialect 是解析用的方言。
type DMLDialect int

const (
	DMLMySQL    DMLDialect = iota // MySQL、MariaDB、TiDB、OceanBase(MySQL 模式)、PolarDB …
	DMLPostgres                   // PostgreSQL、PolarDB-PG …
	DMLOracle                     // Oracle(#397):不加引号的名字按大写,q'[…]' 字符串,DELETE 可不写 FROM
	DMLMSSQL                      // SQL Server(#399):[方括号] 标识符,DELETE 可不写 FROM,一批里可以不写分号
)

// DML 是一条单表 UPDATE / DELETE 的轮廓。
type DML struct {
	Verb     string   // UPDATE / DELETE / INSERT
	Schema   string   // 库 / schema,没写时为 ""
	Table    string   // 表名(去掉引号)
	TableSQL string   // 原文里的表引用(带引号与库名),拼语句时原样用
	Only     bool     // PG 的 ONLY
	Alias    string   // 别名,没有时为 ""
	SetCols  []string // UPDATE 改的列(去掉引号与别名前缀)
	Where    string   // WHERE 之后的原文,没有 WHERE 时为 ""
	OrderBy  string   // ORDER BY 之后的原文(MySQL)
	Limit    string   // LIMIT 之后的原文(MySQL)
	Volatile string   // 条件或排序里出现的易变函数(RAND、NOW …),没有时为 ""

	// INSERT(#393):列清单(没写时为空);写法(values / select / default / set);VALUES 与 SET 写法
	// 每一行每一格的原文(顶层逗号分开),供按显式主键取插入了哪几行。
	InsertCols []string
	InsertKind string
	InsertRows [][]string
	// StmtEnd:语句原文在最后一个词之后的位置(去掉了结尾的分号与注释),要在语句后面接 RETURNING 时用。
	StmtEnd int
	// InsertBodyPos:INSERT 里 VALUES / SELECT / DEFAULT VALUES 开始的位置(SQL Server 在它前面插 OUTPUT,#399)。
	InsertBodyPos int
	// PGBackslash:PG 的普通字符串里有反斜杠。这里按 standard_conforming_strings=on 解析(反斜杠是普通字符);
	// 服务器不是 on 时两边对字符串在哪结束的看法会不同,执行器要先核对这个设置(#407)。
	PGBackslash bool
	// UpdateOutputPos:UPDATE 里 WHERE 关键字的位置,没有 WHERE 时是语句末尾。SQL Server 在这里插 OUTPUT 子句,
	// 取回实际改到的行(#452)。
	UpdateOutputPos int
}

// ErrDMLUnsupported 是"认不出"的原因。Format / Args 是原因的格式串与参数:调用方(gateway)按 Format
// 换成走文案表的句子,界面才能按读者语言显示。
type ErrDMLUnsupported struct {
	Reason string
	Format string
	Args   []any
}

func (e *ErrDMLUnsupported) Error() string { return e.Reason }

func unsupported(format string, a ...any) error {
	return &ErrDMLUnsupported{Reason: fmt.Sprintf(format, a...), Format: format, Args: a}
}

type dmlTok struct {
	kind byte // w 词、q 引号标识符、s 字符串、n 数字、p 标点 / 运算符
	text string
	pos  int // 在原文里的起点
	end  int // 在原文里的终点(不含)
}

func (t dmlTok) is(w string) bool { return t.kind == 'w' && strings.EqualFold(t.text, w) }

// dmlLex 把一条语句切成词。注释丢掉;字符串、标识符引号按方言认。
func dmlLex(sql string, d DMLDialect) ([]dmlTok, error) {
	var out []dmlTok
	s := sql
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f':
			i++
		case c == '-' && i+1 < len(s) && s[i+1] == '-':
			// MySQL 的 -- 注释后面要跟空白或控制字符(服务器把 0x00-0x20、0x7F 都当分隔);否则 1--1 是减负一
			if d == DMLMySQL && i+2 < len(s) && s[i+2] > ' ' && s[i+2] != 0x7f {
				out = append(out, dmlTok{'p', "-", i, i + 1})
				i++
				continue
			}
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case c == '#' && d == DMLMySQL:
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			// MariaDB 的 /*M!…*/ 也是可执行注释
			if d == DMLMySQL && i+2 < len(s) && (s[i+2] == '!' || s[i+2] == '+' ||
				(s[i+2] == 'M' || s[i+2] == 'm') && i+3 < len(s) && s[i+3] == '!') {
				return nil, unsupported("语句里有 MySQL 的可执行注释或优化器提示")
			}
			j := strings.Index(s[i+2:], "*/")
			if j < 0 {
				return nil, unsupported("注释没有合上")
			}
			// PG 与 SQL Server 的块注释可以嵌套:注释里再出现 /* 时,服务器和这里对注释在哪结束的看法会不同
			if (d == DMLPostgres || d == DMLMSSQL) && strings.Contains(s[i+2:i+2+j], "/*") {
				return nil, unsupported("块注释里套了块注释")
			}
			i += j + 4
		case d == DMLOracle && (c == 'q' || c == 'Q' || ((c == 'n' || c == 'N') && i+1 < len(s) && (s[i+1] == 'q' || s[i+1] == 'Q'))) &&
			oracleQQuote(s, i) > 0:
			j := oracleQQuote(s, i)
			out = append(out, dmlTok{'s', s[i:j], i, j})
			i = j
		case (c == 'n' || c == 'N') && d != DMLPostgres && i+1 < len(s) && s[i+1] == '\'':
			mode := quoteLiteral
			if d == DMLMySQL {
				mode = quoteRejectBackslash
			}
			j, err := dmlQuoted(s, i+1, '\'', mode)
			if err != nil {
				return nil, err
			}
			out = append(out, dmlTok{'s', s[i:j], i, j})
			i = j
		case c == '\'' || (c == '"' && d == DMLMySQL):
			mode := quoteLiteral
			switch d {
			case DMLMySQL:
				mode = quoteRejectBackslash
			}
			j, err := dmlQuoted(s, i, c, mode)
			if err != nil {
				return nil, err
			}
			out = append(out, dmlTok{'s', s[i:j], i, j})
			i = j
		case (c == 'E' || c == 'e') && d == DMLPostgres && i+1 < len(s) && s[i+1] == '\'':
			j, err := dmlQuoted(s, i+1, '\'', quoteEscape)
			if err != nil {
				return nil, err
			}
			out = append(out, dmlTok{'s', s[i:j], i, j})
			i = j
		case c == '$' && d == DMLPostgres:
			if tag, ok := dollarTag(s, i); ok {
				j := strings.Index(s[i+len(tag):], tag)
				if j < 0 {
					return nil, unsupported("美元引号没有合上")
				}
				end := i + len(tag) + j + len(tag)
				out = append(out, dmlTok{'s', s[i:end], i, end})
				i = end
				continue
			}
			j := i + 1 // $1 参数
			for j < len(s) && s[j] >= '0' && s[j] <= '9' {
				j++
			}
			out = append(out, dmlTok{'p', s[i:j], i, j})
			i = j
		case c == '[' && d == DMLMSSQL:
			j := i + 1
			var b strings.Builder
			for {
				if j >= len(s) {
					return nil, unsupported("标识符的引号没有合上")
				}
				if s[j] == ']' {
					if j+1 < len(s) && s[j+1] == ']' {
						b.WriteByte(']')
						j += 2
						continue
					}
					break
				}
				b.WriteByte(s[j])
				j++
			}
			out = append(out, dmlTok{'q', b.String(), i, j + 1})
			i = j + 1
		case c == '`' && d == DMLMySQL, c == '"' && (d == DMLPostgres || d == DMLOracle || d == DMLMSSQL):
			j := i + 1
			var b strings.Builder
			for {
				if j >= len(s) {
					return nil, unsupported("标识符的引号没有合上")
				}
				if s[j] == c {
					if j+1 < len(s) && s[j+1] == c {
						b.WriteByte(c)
						j += 2
						continue
					}
					break
				}
				b.WriteByte(s[j])
				j++
			}
			out = append(out, dmlTok{'q', b.String(), i, j + 1})
			i = j + 1
		case isWordStart(c):
			j := i
			for j < len(s) && (isWordPart(s[j]) || d == DMLOracle && s[j] == '#') {
				j++
			}
			out = append(out, dmlTok{'w', s[i:j], i, j})
			i = j
		case c >= '0' && c <= '9' || c == '.' && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9':
			j := i
			for j < len(s) && (isWordPart(s[j]) || s[j] == '.') {
				j++
			}
			out = append(out, dmlTok{'n', s[i:j], i, j})
			i = j
		default:
			out = append(out, dmlTok{'p', string(c), i, i + 1})
			i++
		}
	}
	return out, nil
}

const (
	quoteLiteral         = iota // 反斜杠是普通字符(PG 的标准字符串)
	quoteEscape                 // 反斜杠转义下一个字符(PG 的 E'')
	quoteRejectBackslash        // 遇到反斜杠就拒绝(MySQL)
)

// dmlQuoted 读一个引号串,返回它之后的位置。
// MySQL 的字符串遇到反斜杠时拒绝:它是不是转义取决于 sql_mode(NO_BACKSLASH_ESCAPES),边界读错会让
// 备份用的条件与实际执行的条件不一致。
func dmlQuoted(s string, i int, q byte, mode int) (int, error) {
	j := i + 1
	for {
		if j >= len(s) {
			return 0, unsupported("字符串的引号没有合上")
		}
		switch {
		case s[j] == '\\' && mode == quoteRejectBackslash:
			return 0, unsupported("字符串里有反斜杠,它是不是转义取决于服务器的 sql_mode")
		case s[j] == '\\' && mode == quoteEscape:
			j += 2
			continue
		case s[j] == q:
			if j+1 < len(s) && s[j+1] == q {
				j += 2
				continue
			}
			return j + 1, nil
		}
		j++
	}
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' }
func isWordStart(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}
func isWordPart(c byte) bool { return isWordStart(c) || c >= '0' && c <= '9' || c == '$' }

// dmlVolatile:在锁读与执行之间可能取到不同值的函数。条件里有它们时,锁读出来的行与实际改动的行可能不一致。
var dmlVolatile = map[string]bool{
	"RAND": true, "RANDOM": true, "UUID": true, "UUID_SHORT": true, "GEN_RANDOM_UUID": true, "UUID_GENERATE_V4": true,
	"NOW": true, "SYSDATE": true, "CURRENT_TIMESTAMP": true, "LOCALTIMESTAMP": true, "LOCALTIME": true,
	"CURTIME": true, "CURRENT_TIME": true, "CURDATE": true, "CURRENT_DATE": true, "UTC_TIMESTAMP": true,
	"UNIX_TIMESTAMP": true, "CLOCK_TIMESTAMP": true, "STATEMENT_TIMESTAMP": true, "TIMEOFDAY": true,
	"NEXTVAL": true, "SETVAL": true, "LAST_INSERT_ID": true, "CONNECTION_ID": true, "SLEEP": true, "PG_SLEEP": true,
	// Oracle(#397)
	"SYSTIMESTAMP": true, "ROWNUM": true, "SYS_GUID": true, "DBMS_RANDOM": true,
	// SQL Server(#399)
	"GETDATE": true, "GETUTCDATE": true, "SYSDATETIME": true, "SYSUTCDATETIME": true, "SYSDATETIMEOFFSET": true,
	"NEWID": true, "NEWSEQUENTIALID": true, "CRYPT_GEN_RANDOM": true,
}

// oracleBareVolatile:Oracle 里不带括号就生效的易变写法。ROWNUM 常用来分批删(WHERE ROWNUM <= 1000),但锁读与执行
// 可能挑中不同的行。
var oracleBareVolatile = map[string]bool{"SYSDATE": true, "SYSTIMESTAMP": true, "ROWNUM": true, "DBMS_RANDOM": true, "CURRENT_DATE": true}

// oracleUpper:Oracle 不加引号的名字按大写存(与数据字典一致)。toks 是表名那几个词,parts 与它的标识符一一对应。
func oracleUpper(toks []dmlTok, parts []string) {
	k := 0
	for _, t := range toks {
		if t.kind == 'w' {
			parts[k] = strings.ToUpper(t.text)
			k++
		} else if t.kind == 'q' {
			k++
		}
	}
}

// pgLower:PG 不加引号的名字按小写存(只折 ASCII,与服务器一致)。
func pgLower(toks []dmlTok, parts []string) {
	k := 0
	for _, t := range toks {
		if t.kind == 'w' {
			b := []byte(t.text)
			for x, c := range b {
				if c >= 'A' && c <= 'Z' {
					b[x] = c + 32
				}
			}
			parts[k] = string(b)
			k++
		} else if t.kind == 'q' {
			k++
		}
	}
}

// oracleChecks:Oracle 里认不出的写法:表后面接 @dblink;顶层的 RETURN / RETURNING、LOG ERRORS。
func oracleChecks(toks []dmlTok, i int) error {
	if i < len(toks) && toks[i].kind == 'p' && toks[i].text == "@" {
		return unsupported("表后面带 %s", "@dblink")
	}
	depth := 0
	for j := i; j < len(toks); j++ {
		t := toks[j]
		if t.kind == 'p' && t.text == "(" {
			depth++
		} else if t.kind == 'p' && t.text == ")" {
			depth--
		}
		if depth != 0 {
			continue
		}
		if t.is("RETURN") || t.is("RETURNING") {
			return unsupported("带 RETURNING 的写法")
		}
		if t.is("LOG") && j+1 < len(toks) && toks[j+1].is("ERRORS") {
			return unsupported("带 %s 的写法", "LOG ERRORS")
		}
	}
	return nil
}

// clauseEnd:顶层出现这些词时,当前子句结束。
var dmlClauseWords = map[string]bool{"WHERE": true, "ORDER": true, "LIMIT": true, "RETURNING": true, "FROM": true, "USING": true}

// ParseDML 解析一条单表 UPDATE / DELETE;认不出时返回 *ErrDMLUnsupported。
func ParseDML(sql string, d DMLDialect) (*DML, error) {
	toks, err := dmlLex(sql, d)
	if err != nil {
		return nil, err
	}
	for len(toks) > 0 && toks[len(toks)-1].kind == 'p' && toks[len(toks)-1].text == ";" {
		toks = toks[:len(toks)-1]
	}
	for _, t := range toks {
		if t.kind == 'p' && t.text == ";" {
			return nil, unsupported("一次只能是一条语句")
		}
	}
	if len(toks) == 0 {
		return nil, unsupported("空语句")
	}
	out := &DML{}
	i := 0
	switch {
	case toks[0].is("UPDATE"):
		out.Verb = "UPDATE"
		i = 1
	case toks[0].is("DELETE"):
		out.Verb = "DELETE"
		i = 1
	case toks[0].is("INSERT"):
		return parseInsert(sql, toks, d)
	case toks[0].is("WITH"):
		return nil, unsupported("带 WITH 的语句")
	default:
		return nil, unsupported("不是 UPDATE / DELETE / INSERT")
	}
	// 修饰词
	for i < len(toks) {
		switch {
		case d == DMLMySQL && (toks[i].is("LOW_PRIORITY") || toks[i].is("QUICK")):
			i++
			continue
		case toks[i].is("IGNORE"):
			return nil, unsupported("带 IGNORE 的写法")
		case d == DMLMSSQL && toks[i].is("TOP"):
			return nil, unsupported("带 %s 的写法", "TOP")
		}
		break
	}
	if out.Verb == "DELETE" {
		if i < len(toks) && toks[i].is("FROM") {
			i++
		} else if d != DMLOracle && d != DMLMSSQL { // Oracle / SQL Server 的 DELETE 可以不写 FROM
			return nil, unsupported("多表 DELETE")
		}
	}
	if d == DMLPostgres && i < len(toks) && toks[i].is("ONLY") {
		out.Only = true
		i++
	}
	// 表
	start := i
	var parts []string
	for {
		if i >= len(toks) || (toks[i].kind != 'w' && toks[i].kind != 'q') {
			return nil, unsupported("认不出表名")
		}
		if toks[i].kind == 'w' && dmlReserved[strings.ToUpper(toks[i].text)] {
			return nil, unsupported("认不出表名")
		}
		parts = append(parts, toks[i].text)
		i++
		if i < len(toks) && toks[i].kind == 'p' && toks[i].text == "." {
			i++
			continue
		}
		break
	}
	if len(parts) > 2 {
		return nil, unsupported("表名层级太多:%s", strings.Join(parts, "."))
	}
	if d == DMLPostgres {
		pgLower(toks[start:i], parts)
		for _, t := range toks {
			if t.kind == 's' && strings.HasPrefix(t.text, "'") && strings.Contains(t.text, `\`) {
				out.PGBackslash = true
			}
		}
	}
	if d == DMLOracle {
		oracleUpper(toks[start:i], parts)
		if err := oracleChecks(toks, i); err != nil {
			return nil, err
		}
	}
	if d == DMLMSSQL {
		if err := mssqlChecks(toks, i, out.Verb); err != nil {
			return nil, err
		}
	}
	out.Table = parts[len(parts)-1]
	if len(parts) == 2 {
		out.Schema = parts[0]
	}
	out.TableSQL = sql[toks[start].pos:toks[i-1].end]
	if d == DMLPostgres && i < len(toks) && toks[i].kind == 'p' && toks[i].text == "*" {
		i++ // UPDATE t * —— 与不写相同(含子表)
	}
	// 别名
	if i < len(toks) && toks[i].is("AS") {
		i++
		if i >= len(toks) || (toks[i].kind != 'w' && toks[i].kind != 'q') {
			return nil, unsupported("认不出别名")
		}
		out.Alias = toks[i].text
		i++
	} else if i < len(toks) && (toks[i].kind == 'q' || toks[i].kind == 'w' && !dmlReserved[strings.ToUpper(toks[i].text)]) {
		out.Alias = toks[i].text
		i++
	}
	if i < len(toks) && toks[i].kind == 'p' && toks[i].text == "," {
		return nil, unsupported("多表写法")
	}
	if i < len(toks) && (toks[i].is("JOIN") || toks[i].is("INNER") || toks[i].is("LEFT") || toks[i].is("RIGHT") ||
		toks[i].is("CROSS") || toks[i].is("STRAIGHT_JOIN") || toks[i].is("NATURAL")) {
		return nil, unsupported("多表写法")
	}
	if i < len(toks) && (toks[i].is("PARTITION") || toks[i].is("USE") || toks[i].is("FORCE") || toks[i].is("TABLESAMPLE")) {
		return nil, unsupported("表后面带 %s", strings.ToUpper(toks[i].text))
	}
	out.StmtEnd = toks[len(toks)-1].end
	// 子句
	clauses := dmlClauses(toks, i)
	if out.Verb == "UPDATE" {
		set, ok := clauses["SET"]
		if !ok || len(set) == 0 {
			return nil, unsupported("UPDATE 没有 SET")
		}
		cols, err := setColumns(set, out)
		if err != nil {
			return nil, err
		}
		out.SetCols = cols
	} else if _, ok := clauses["SET"]; ok {
		return nil, unsupported("认不出的 DELETE")
	}
	if _, ok := clauses["?"]; ok {
		return nil, unsupported("认不出表之后的内容")
	}
	for _, k := range []string{"FROM", "USING"} {
		if _, ok := clauses[k]; ok {
			return nil, unsupported("带 %s 的多表写法", k)
		}
	}
	if _, ok := clauses["RETURNING"]; ok {
		return nil, unsupported("带 RETURNING 的写法")
	}
	out.UpdateOutputPos = out.StmtEnd
	if w, ok := clauses["WHERE"]; ok {
		if len(w) == 0 {
			return nil, unsupported("WHERE 后面是空的")
		}
		for j := 1; j < len(toks); j++ {
			if toks[j].pos == w[0].pos {
				out.UpdateOutputPos = toks[j-1].pos // WHERE 关键字本身
				break
			}
		}
		if w[0].is("CURRENT") && len(w) > 1 && w[1].is("OF") {
			return nil, unsupported("WHERE CURRENT OF 游标")
		}
		out.Where = sql[w[0].pos:w[len(w)-1].end]
	}
	if o, ok := clauses["ORDER"]; ok {
		if d != DMLMySQL || len(o) < 2 || !o[0].is("BY") {
			return nil, unsupported("认不出 ORDER BY")
		}
		out.OrderBy = sql[o[1].pos:o[len(o)-1].end]
	}
	if l, ok := clauses["LIMIT"]; ok {
		if d != DMLMySQL || len(l) == 0 {
			return nil, unsupported("认不出 LIMIT")
		}
		out.Limit = sql[l[0].pos:l[len(l)-1].end]
	}
	for _, k := range []string{"WHERE", "ORDER", "LIMIT"} {
		ts := clauses[k]
		for j, t := range ts {
			if t.kind != 'w' || !dmlVolatile[strings.ToUpper(t.text)] {
				continue
			}
			// 列名恰好叫 now 时不算:函数后面跟括号,或是不带括号的 CURRENT_* / LOCALTIME* 写法,或 Oracle 不带括号的那几个
			u := strings.ToUpper(t.text)
			call := j+1 < len(ts) && ts[j+1].kind == 'p' && ts[j+1].text == "("
			if call || strings.HasPrefix(u, "CURRENT_") || strings.HasPrefix(u, "LOCAL") || d == DMLOracle && oracleBareVolatile[u] {
				out.Volatile = u
				break
			}
		}
		if out.Volatile != "" {
			break
		}
	}
	return out, nil
}

// dmlReserved:不能当别名的词。
var dmlReserved = map[string]bool{
	"SET": true, "WHERE": true, "ORDER": true, "LIMIT": true, "RETURNING": true, "FROM": true, "USING": true,
	"JOIN": true, "INNER": true, "LEFT": true, "RIGHT": true, "CROSS": true, "NATURAL": true, "STRAIGHT_JOIN": true,
	"PARTITION": true, "USE": true, "FORCE": true, "IGNORE": true, "TABLESAMPLE": true, "ONLY": true, "AS": true,
}

// dmlClauses 把表之后的词按顶层的子句关键字分开。"?" 收开头不属于任何子句的词。
// 顶层的 FROM 一律当子句(PG 的 IS DISTINCT FROM 也会被当成 FROM,结果是"认不出",方向是保守的)。
func dmlClauses(toks []dmlTok, i int) map[string][]dmlTok {
	out := map[string][]dmlTok{}
	key := "?"
	depth := 0
	for ; i < len(toks); i++ {
		t := toks[i]
		if t.kind == 'p' {
			switch t.text {
			case "(", "[":
				depth++
			case ")", "]":
				depth--
			}
		}
		if depth == 0 && t.kind == 'w' {
			u := strings.ToUpper(t.text)
			_, seen := out[u]
			if !seen && (u == "SET" && key == "?" || dmlClauseWords[u]) {
				key = u
				out[key] = []dmlTok{}
				continue
			}
		}
		out[key] = append(out[key], t)
	}
	if len(out["?"]) == 0 {
		delete(out, "?")
	}
	return out
}

// setColumns 读出 SET 里被赋值的列(顶层逗号分开的 列 = 表达式)。
func setColumns(set []dmlTok, d *DML) ([]string, error) {
	var cols []string
	depth := 0
	expectCol := true
	for j := 0; j < len(set); j++ {
		t := set[j]
		if t.kind == 'p' {
			switch t.text {
			case "(":
				if expectCol {
					return nil, unsupported("SET 里的行构造写法")
				}
				depth++
			case ")":
				depth--
			case ",":
				if depth == 0 {
					expectCol = true
				}
			}
			continue
		}
		if !expectCol || depth != 0 {
			continue
		}
		if t.kind != 'w' && t.kind != 'q' {
			return nil, unsupported("认不出 SET 的列")
		}
		name := t.text
		k := j + 1
		if k+1 < len(set) && set[k].kind == 'p' && set[k].text == "." {
			// 别名.列 或 表.列
			if !strings.EqualFold(t.text, d.Alias) && !strings.EqualFold(t.text, d.Table) {
				return nil, unsupported("SET 里的列属于别的表:%s", t.text)
			}
			name = set[k+1].text
			k += 2
		}
		if k >= len(set) || set[k].kind != 'p' || set[k].text != "=" {
			return nil, unsupported("认不出 SET 的列")
		}
		cols = append(cols, name)
		expectCol = false
		j = k
	}
	if len(cols) == 0 {
		return nil, unsupported("UPDATE 没有改任何列")
	}
	return cols, nil
}

// oracleQQuote:Oracle 的替代引号 q'X…X'(nq'…' 同理),返回它之后的位置;不是时返回 0。
// X 是 [ { ( < 时用对应的右括号收尾,否则用同一个字符。
func oracleQQuote(s string, i int) int {
	j := i
	if s[j] == 'n' || s[j] == 'N' {
		j++
	}
	if j+2 >= len(s) || (s[j] != 'q' && s[j] != 'Q') || s[j+1] != '\'' {
		return 0
	}
	open := s[j+2]
	closeCh := open
	switch open {
	case '[':
		closeCh = ']'
	case '{':
		closeCh = '}'
	case '(':
		closeCh = ')'
	case '<':
		closeCh = '>'
	}
	k := strings.Index(s[j+3:], string(closeCh)+"'")
	if k < 0 {
		return 0
	}
	return j + 3 + k + 2
}

// mssqlStmtWords:SQL Server 里会开始一条新语句的词。一批里可以不写分号,"UPDATE … WHERE a = 1 UPDATE t2 …"
// 是两条语句 —— 把后一条当成条件的一部分拼进锁读语句,它会被真的执行。顶层出现这些词一律认不出(#399)。
var mssqlStmtWords = map[string]bool{
	"UPDATE": true, "DELETE": true, "INSERT": true, "MERGE": true, "EXEC": true, "EXECUTE": true, "DECLARE": true,
	"BEGIN": true, "IF": true, "WHILE": true, "CREATE": true, "DROP": true, "ALTER": true, "TRUNCATE": true,
	"USE": true, "PRINT": true, "RETURN": true, "GO": true, "GRANT": true, "REVOKE": true, "DENY": true, "COMMIT": true,
	"ROLLBACK": true, "SAVE": true, "WAITFOR": true, "RAISERROR": true, "THROW": true, "BULK": true, "DBCC": true,
	"BACKUP": true, "RESTORE": true, "KILL": true, "SHUTDOWN": true, "SELECT": true, "WITH": true, "OUTPUT": true, "OPTION": true,
	"CHECKPOINT": true, "RECONFIGURE": true, "OPEN": true, "FETCH": true, "CLOSE": true, "DEALLOCATE": true, "GOTO": true,
	"RECEIVE": true, "SEND": true, "GET": true, "MOVE": true, "READTEXT": true, "UPDATETEXT": true, "WRITETEXT": true,
	"SETUSER": true, "REVERT": true, "ENABLE": true, "DISABLE": true,
}

// mssqlChecks:表之后(i 起)认不出的写法:表提示 WITH (…)、顶层的语句关键字、OUTPUT、OPTION;UPDATE 的 SET 只许一次。
// INSERT 的 VALUES / SELECT 由 parseInsert 另外处理,这里只看它前面的部分(列清单之前)。
func mssqlChecks(toks []dmlTok, i int, verb string) error {
	depth := 0
	sets := 0
	for j := i; j < len(toks); j++ {
		t := toks[j]
		if t.kind == 'p' && t.text == "(" {
			depth++
			continue
		}
		if t.kind == 'p' && t.text == ")" {
			depth--
			continue
		}
		if depth != 0 || t.kind != 'w' {
			continue
		}
		u := strings.ToUpper(t.text)
		if verb == "INSERT" && (u == "VALUES" || u == "SELECT" || u == "DEFAULT") {
			return nil
		}
		if j == i && u == "WITH" {
			return unsupported("表后面带 %s", "WITH (…)")
		}
		if u == "SET" && verb == "UPDATE" {
			sets++
			if sets == 1 {
				continue
			}
		}
		if u == "OUTPUT" || u == "OPTION" {
			return unsupported("带 %s 的写法", u)
		}
		if mssqlStmtWords[u] || u == "SET" {
			return unsupported("一次只能是一条语句")
		}
	}
	return nil
}
