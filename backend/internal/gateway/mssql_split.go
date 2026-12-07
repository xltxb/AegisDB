package gateway

// T-SQL 的拆分与判定文本(#241,ADR 0034)。
//
// SQL Server 的词法和共用拆分器(sqlutil)认的标准 SQL 有四处不一样,每一处都能把两条语句"合"成一条,
// 而合并正是拆分器绝不能犯的错(SplitStatements 的总原则):
//
//   - [标识符]:方括号里的引号、分号、注释记号都只是名字的一部分。`SELECT [x;] DELETE …` 在标准
//     词法下 `;` 是分隔符,`[x;` 之后的东西又被当成另一条语句 —— 而服务器把整段当一个批次。
//   - 块注释可以嵌套:`/* /* */ DELETE FROM t */` 在服务器眼里整段都是注释,标准词法在第一个 */
//     就出了注释。两边认的语句不一样,判的就不是执行的。
//   - 语句之间不用分号:`SET NOCOUNT ON DELETE FROM t` 是两条语句。按分号拆只得到一条 SET,
//     会话设置短路只过 select 一道闸,DELETE 就跟着放行了。
//   - GO 是客户端(SSMS、sqlcmd)认的批次分隔,单独占一行,服务器不认识它。
//
// 所以 SQL Server 的拆分在这里自己做,一处词法同时给出下发单元和判定单元:
//
//   - 下发单元是 GO 分开的批次(mssqlBatches),整批原文交给服务器 —— 与 SSMS 一样。不能再按分号拆:
//     DECLARE 的变量只在本批次里有效,CREATE PROCEDURE 的过程体里本来就有分号。
//   - 判定单元(mssqlStatements)是批次里的每一条语句:按分号拆,再在语句开头的关键字处拆。认不准的
//     地方宁可多拆(多拆只会多判),并且把注释抹掉、方括号换成双引号或裸名,得到标准 SQL 词法下
//     与服务器读法一致的文本,交给共用的判定函数。

import (
	"strings"

	"aegisdb/pkg/sqlutil"
)

func isMSSQL(engine string) bool { return engineFamily(engine) == familyMSSQL }

// IsMSSQL 报告引擎是不是 SQL Server。
func IsMSSQL(engine string) bool { return isMSSQL(engine) }

// tsqlScanner 是 T-SQL 的词法状态:字符串、双引号标识符、方括号标识符、行注释、嵌套块注释。
// 批次切分与语句规范化共用它,两处对"哪里是代码"的认识就不会分岔。
type tsqlScanner struct {
	s string
	i int
}

// tsqlSpan 是一段词法单元:kind 为 c(代码字节)、单引号(字符串)、双引号(双引号标识符)、
// [(方括号标识符)、-(注释)。text 是原文。
type tsqlSpan struct {
	kind byte
	text string
}

// next 返回从当前位置开始的一个词法单元;到结尾时 ok 为 false。代码按单个字节返回。
// 没有结束的字符串、标识符、注释一直延伸到结尾(服务器会报语法错,整批不执行)。
func (sc *tsqlScanner) next() (tsqlSpan, bool) {
	s, i := sc.s, sc.i
	if i >= len(s) {
		return tsqlSpan{}, false
	}
	start := i
	switch c := s[i]; {
	case c == '\'' || c == '"' || c == '[':
		end := byte('\'')
		switch c {
		case '"':
			end = '"'
		case '[':
			end = ']'
		}
		i++
		for i < len(s) {
			if s[i] == end {
				if i+1 < len(s) && s[i+1] == end { // '' "" ]] 是转义
					i += 2
					continue
				}
				i++
				break
			}
			i++
		}
		sc.i = i
		return tsqlSpan{kind: c, text: s[start:i]}, true
	case c == '-' && i+1 < len(s) && s[i+1] == '-':
		for i < len(s) && s[i] != '\n' {
			i++
		}
		sc.i = i
		return tsqlSpan{kind: '-', text: s[start:i]}, true
	case c == '/' && i+1 < len(s) && s[i+1] == '*':
		depth := 0
		for i < len(s) {
			switch {
			case s[i] == '/' && i+1 < len(s) && s[i+1] == '*':
				depth++
				i += 2
			case s[i] == '*' && i+1 < len(s) && s[i+1] == '/':
				depth--
				i += 2
			default:
				i++
			}
			if depth == 0 {
				break
			}
		}
		sc.i = i
		return tsqlSpan{kind: '-', text: s[start:i]}, true
	}
	sc.i = i + 1
	return tsqlSpan{kind: 'c', text: s[i : i+1]}, true
}

// mssqlBatches 按 GO 行把脚本分成批次(原文,去掉首尾空白,空批次不要)。GO 行是只有 GO 的一行,
// 后面可以跟重复次数和 -- 注释;次数不认(每批只执行一次)。字符串、注释、方括号里的 GO 不算。
func mssqlBatches(sql string) []string {
	var out []string
	sc := &tsqlScanner{s: sql}
	batchStart, lineStart := 0, 0
	flush := func(end int) {
		if b := strings.TrimSpace(sql[batchStart:end]); b != "" && hasTSQLCode(b) {
			out = append(out, b)
		}
	}
	for {
		at := sc.i
		if at == lineStart {
			if end, ok := goLine(sql, at); ok {
				flush(at)
				sc.i, batchStart, lineStart = end, end, end
				continue
			}
		}
		sp, ok := sc.next()
		if !ok {
			break
		}
		// 行首:换行之后、本行还没有别的东西。字符串和块注释里的换行不算(它们整个是一个单元)。
		if sp.kind == 'c' && sp.text == "\n" {
			lineStart = sc.i
		} else if sp.kind == 'c' && (sp.text == " " || sp.text == "\t" || sp.text == "\r") && lineStart == at {
			lineStart = sc.i
		}
	}
	flush(len(sql))
	return out
}

// goLine 判断从 at 开始的一行是不是 GO 分隔行,是的话返回下一行的开头。
func goLine(s string, at int) (int, bool) {
	end := strings.IndexByte(s[at:], '\n')
	line := s[at:]
	next := len(s)
	if end >= 0 {
		line, next = s[at:at+end], at+end+1
	}
	if k := strings.Index(line, "--"); k >= 0 {
		line = line[:k]
	}
	f := strings.Fields(line)
	if len(f) == 0 || !strings.EqualFold(f[0], "GO") || len(f) > 2 {
		return 0, false
	}
	if len(f) == 2 {
		for _, r := range f[1] {
			if r < '0' || r > '9' {
				return 0, false
			}
		}
	}
	return next, true
}

// hasTSQLCode:除了注释和空白还有没有东西。
func hasTSQLCode(b string) bool {
	sc := &tsqlScanner{s: b}
	for {
		sp, ok := sc.next()
		if !ok {
			return false
		}
		if sp.kind != '-' && strings.TrimSpace(sp.text) != "" {
			return true
		}
	}
}

// tsqlTok 是规范化文本里的一个词法单元。
type tsqlTok struct {
	word   string // 未加引号的词(大写);引号里的名字、字符串、符号为空
	punct  byte   // 单字节符号 ; ( ) , : 等
	start  int    // 在规范化文本里的起点
	quoted bool
}

// tsqlNormalize 把一个批次改写成标准 SQL 词法下读法与服务器一致的文本,并给出词法单元:
//
//   - 注释换成一个空格(嵌套的块注释整个换掉);
//   - 字符串、双引号标识符原样(里面的反斜杠换成 /:T-SQL 不认反斜杠转义,别的读法不能让它认);
//   - [名字]:是普通的词、又不是关键字时去掉方括号(`[dbo].[xp_cmdshell]` 要认得出是 xp_cmdshell),
//     否则换成双引号标识符(里面的 " 双写);
//   - 引号外面的反引号、反斜杠换成空格,$ 换成 _:T-SQL 里它们不是引号也不是转义,标准词法的别的读法
//     (MySQL 的反引号、PG 的 $$)会把一段代码当成字面量藏起来。
func tsqlNormalize(batch string) (string, []tsqlTok) {
	var b strings.Builder
	b.Grow(len(batch) + 8)
	var toks []tsqlTok
	sc := &tsqlScanner{s: batch}
	var word strings.Builder
	wordStart := -1
	endWord := func() {
		if wordStart >= 0 {
			toks = append(toks, tsqlTok{word: strings.ToUpper(word.String()), start: wordStart})
			word.Reset()
			wordStart = -1
		}
	}
	for {
		sp, ok := sc.next()
		if !ok {
			break
		}
		switch sp.kind {
		case '-':
			endWord()
			b.WriteByte(' ')
			continue
		case '\'', '"':
			endWord()
			toks = append(toks, tsqlTok{start: b.Len(), quoted: true})
			b.WriteString(strings.ReplaceAll(sp.text, `\`, "/"))
			continue
		case '[':
			endWord()
			name := strings.TrimPrefix(sp.text, "[")
			if strings.HasSuffix(name, "]") {
				name = strings.TrimSuffix(name, "]")
			}
			name = strings.ReplaceAll(name, "]]", "]")
			toks = append(toks, tsqlTok{start: b.Len(), quoted: true})
			if plainName(name) && !tsqlKeywords[strings.ToUpper(name)] {
				b.WriteString(name)
			} else {
				b.WriteString(`"` + strings.ReplaceAll(strings.ReplaceAll(name, `\`, "/"), `"`, `""`) + `"`)
			}
			continue
		}
		c := sp.text[0]
		switch {
		case isTSQLWordByte(c):
			if wordStart < 0 {
				wordStart = b.Len()
			}
			if c == '$' {
				c = '_'
			}
			word.WriteByte(c)
			b.WriteByte(c)
		default:
			endWord()
			switch c {
			case '`', '\\':
				c = ' '
			}
			if c > ' ' {
				toks = append(toks, tsqlTok{punct: c, start: b.Len()})
			}
			b.WriteByte(c)
		}
	}
	endWord()
	return b.String(), toks
}

func isTSQLWordByte(c byte) bool {
	return isWordChar(c) || c == '@' || c == '#' || c == '$' || c >= 0x80
}

func plainName(s string) bool {
	if s == "" || !(s[0] == '_' || (s[0]|0x20) >= 'a' && (s[0]|0x20) <= 'z') {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isWordChar(s[i]) {
			return false
		}
	}
	return true
}

// tsqlStarts 是能开始一条语句的关键字。语句之间可以不写分号,遇到它们就是下一条(除了下面
// splitHere 认出的那些"其实是本条的一部分"的位置)。
var tsqlStarts = map[string]bool{
	"SELECT": true, "INSERT": true, "UPDATE": true, "DELETE": true, "MERGE": true, "TRUNCATE": true,
	"CREATE": true, "ALTER": true, "DROP": true, "GRANT": true, "REVOKE": true, "DENY": true,
	"EXEC": true, "EXECUTE": true, "DECLARE": true, "SET": true, "IF": true, "ELSE": true, "WHILE": true,
	"BEGIN": true, "END": true, "COMMIT": true, "ROLLBACK": true, "SAVE": true, "RETURN": true,
	"PRINT": true, "RAISERROR": true, "THROW": true, "WAITFOR": true, "USE": true, "BACKUP": true,
	"RESTORE": true, "DBCC": true, "KILL": true, "BULK": true, "OPEN": true, "CLOSE": true, "FETCH": true,
	"DEALLOCATE": true, "GOTO": true, "BREAK": true, "CONTINUE": true, "CHECKPOINT": true,
	"RECONFIGURE": true, "SHUTDOWN": true, "READTEXT": true, "WRITETEXT": true, "UPDATETEXT": true,
	"REVERT": true, "SETUSER": true, "SEND": true, "RECEIVE": true, "ENABLE": true, "DISABLE": true,
	"WITH": true,
}

// tsqlKeywords:方括号里是这些词时换成双引号,不去掉括号 —— 否则 [delete] 这样的列名会被当成语句开头。
var tsqlKeywords = func() map[string]bool {
	m := map[string]bool{"CASE": true, "GO": true, "AS": true, "ON": true, "FOR": true, "THEN": true,
		"FROM": true, "INTO": true, "TO": true, "WHERE": true, "UNION": true, "ALL": true}
	for k := range tsqlStarts {
		m[k] = true
	}
	return m
}()

// tsqlRoutineHeads:CREATE / ALTER 这些对象时,整个批次是它的定义(过程体一直到批次结束,服务器
// 要求它是批次里唯一的语句),不再往下拆 —— 定义不会被执行。
var tsqlRoutineHeads = map[string]bool{"PROC": true, "PROCEDURE": true, "FUNCTION": true, "TRIGGER": true, "VIEW": true}

// mssqlStatements 把一个批次拆成判定单元(规范化之后的文本)。
func mssqlStatements(batch string) []string {
	norm, toks := tsqlNormalize(batch)
	if isRoutineDefinition(toks) {
		if t := strings.TrimSpace(norm); t != "" {
			return []string{t}
		}
		return nil
	}
	var out []string
	emit := func(from, to int) {
		if t := strings.Trim(strings.TrimSpace(norm[from:to]), ";"); strings.TrimSpace(t) != "" {
			out = append(out, strings.TrimSpace(t))
		}
	}
	st := &tsqlStmt{}
	begin := 0
	var extra []int // 不拆、但要另判的位置(见 splitHere)
	for k, t := range toks {
		if t.punct == ';' {
			emit(begin, t.start)
			for _, x := range extra {
				emit(x, t.start)
			}
			extra = nil
			begin, st = t.start+1, &tsqlStmt{}
			continue
		}
		var next tsqlTok
		if k+1 < len(toks) {
			next = toks[k+1]
		}
		split, alsoJudge := st.splitHere(t, next)
		if split {
			emit(begin, t.start)
			for _, x := range extra {
				emit(x, t.start)
			}
			extra = nil
			begin, st = t.start, &tsqlStmt{}
		} else if alsoJudge {
			extra = append(extra, t.start)
		}
		st.observe(t)
	}
	emit(begin, len(norm))
	for _, x := range extra {
		emit(x, len(norm))
	}
	return out
}

func isRoutineDefinition(toks []tsqlTok) bool {
	var w []string
	for _, t := range toks {
		if t.punct == ';' && len(w) == 0 {
			continue
		}
		if t.word == "" {
			break
		}
		w = append(w, t.word)
		if len(w) == 4 {
			break
		}
	}
	if len(w) < 2 || (w[0] != "CREATE" && w[0] != "ALTER") {
		return false
	}
	if tsqlRoutineHeads[w[1]] {
		return true
	}
	// CREATE OR ALTER PROC …
	return len(w) >= 4 && w[1] == "OR" && w[2] == "ALTER" && tsqlRoutineHeads[w[3]]
}

// tsqlStmt 记一条语句读到哪了,决定下一个开头关键字是不是新语句。
type tsqlStmt struct {
	head      string // 第一个词
	prev      tsqlTok
	n         int // 已读的词法单元数
	depth     int // 括号层数
	caseDepth int
	sawSet    bool
	sawTarget bool // GRANT / REVOKE / DENY 读到了 TO / FROM
	sawMain   bool // WITH 开头的语句读到了主句的动词
}

func (s *tsqlStmt) observe(t tsqlTok) {
	switch {
	case t.punct == '(':
		s.depth++
	case t.punct == ')':
		if s.depth > 0 {
			s.depth--
		}
	case t.word == "CASE" && s.n > 0:
		s.caseDepth++
	case t.word == "END" && s.caseDepth > 0:
		s.caseDepth--
	case t.word == "SET" && s.depth == 0:
		s.sawSet = true
	case (t.word == "TO" || t.word == "FROM") && s.depth == 0:
		s.sawTarget = true
	}
	if s.head == "WITH" && s.depth == 0 && cteMainVerbs[t.word] {
		s.sawMain = true
	}
	if s.n == 0 {
		s.head = t.word
		if t.word == "CASE" {
			s.caseDepth++
		}
	}
	s.prev = t
	s.n++
}

// splitHere:t 是不是新语句的开头。不拆的时候,alsoJudge 说要不要把从 t 开始到本条结束的那段
// 另外再判一次 —— 本条的开头是读(SELECT、SET、DECLARE …),而 t 是会写的动词时:不拆是因为
// 它多半是本条的一部分(DECLARE … CURSOR FOR UPDATE、… WITH ROLLBACK IMMEDIATE),可万一
// 不是,也不能让它沾读的光。
func (s *tsqlStmt) splitHere(t, next tsqlTok) (split, alsoJudge bool) {
	w := t.word
	if s.n == 0 || w == "" || !tsqlStarts[w] {
		return false, false
	}
	// EXPLAIN [ANALYZE] <语句>:<语句> 是本条(执行层在 SHOWPLAN 下发出,不执行,见 mssql_exec.go)
	if s.head == "EXPLAIN" && (s.n == 1 || (s.n == 2 && (s.prev.word == "ANALYZE" || s.prev.word == "ANALYSE"))) {
		return false, false
	}
	if s.depth > 0 || s.caseDepth > 0 || s.continues(t, next) {
		return false, tsqlMutating[w] && !tsqlWritingHead(s.head)
	}
	return true, false
}

// continues 认出语句中间出现的开头关键字。
func (s *tsqlStmt) continues(t, next tsqlTok) bool {
	w, p := t.word, s.prev.word
	switch w {
	case "WITH":
		// CTE 只能出现在语句开头(前一条必须用分号结束);语句中间的 WITH 是表提示、选项。
		return true
	case "SELECT":
		if p == "UNION" || p == "ALL" || p == "EXCEPT" || p == "INTERSECT" || p == "FOR" || p == "AS" {
			return true
		}
	case "INSERT", "UPDATE", "DELETE":
		if w == "INSERT" && p == "BULK" {
			return true
		}
		if p == "THEN" || p == "FOR" || p == "AFTER" || p == "OF" || s.prev.punct == ',' {
			return true
		}
		if p == "ON" && (s.head == "CREATE" || s.head == "ALTER") { // ON DELETE CASCADE
			return true
		}
	case "SET":
		if p == "UPDATE" || p == "DELETE" { // MERGE … THEN UPDATE SET;ON DELETE SET NULL
			return true
		}
		if (s.head == "UPDATE" || s.head == "ALTER") && !s.sawSet {
			return true
		}
	case "FETCH":
		if p == "ROWS" || p == "ROW" { // OFFSET … ROWS FETCH NEXT … ROWS ONLY
			return true
		}
	case "IF":
		if s.head == "DROP" && s.n <= 3 { // DROP TABLE IF EXISTS
			return true
		}
	case "ROLLBACK", "EXECUTE", "EXEC":
		if p == "WITH" { // WITH ROLLBACK IMMEDIATE、WITH EXECUTE AS
			return true
		}
	case "ENABLE", "DISABLE":
		// 只有 ENABLE / DISABLE TRIGGER 是语句;ALTER INDEX … DISABLE 不是
		return next.word != "TRIGGER"
	}
	if (s.head == "GRANT" || s.head == "REVOKE" || s.head == "DENY") && !s.sawTarget {
		return true // 权限列表:GRANT SELECT, INSERT, EXECUTE ON …
	}
	if s.head == "WITH" && !s.sawMain && cteMainVerbs[w] {
		return true // WITH x AS (…) SELECT / INSERT …:主句是本条
	}
	return false
}

// tsqlMutating:会改东西的开头关键字。
var tsqlMutating = map[string]bool{
	"INSERT": true, "UPDATE": true, "DELETE": true, "MERGE": true, "TRUNCATE": true, "CREATE": true,
	"ALTER": true, "DROP": true, "GRANT": true, "REVOKE": true, "DENY": true, "EXEC": true,
	"EXECUTE": true, "ROLLBACK": true, "BULK": true, "BACKUP": true, "RESTORE": true, "DBCC": true,
	"KILL": true, "SHUTDOWN": true, "RECONFIGURE": true, "SEND": true, "RECEIVE": true,
	"ENABLE": true, "DISABLE": true, "WRITETEXT": true, "UPDATETEXT": true, "SETUSER": true,
}

func tsqlWritingHead(head string) bool {
	return tsqlMutating[head] && head != "ROLLBACK"
}

// mssqlJudgeUnits:整段脚本的判定单元(每个批次的每一条语句)。
func mssqlJudgeUnits(sql string) []string {
	var out []string
	for _, b := range mssqlBatches(sql) {
		out = append(out, mssqlStatements(b)...)
	}
	return out
}

// SplitExec 返回一段命令的下发单元,以及与之一一对应、给逐条处理(显示、计数、动词)用的文本。
//
// 绝大多数引擎是共用拆分器按分号拆出的语句(下发的那份保留可执行注释标记)。SQL Server 是 GO 分开
// 的批次,两份相同 —— 批次里每一条语句由 EvaluateFor / SplitForJudge 另外拆开判。
func SplitExec(engine, sql string) (stmts, execs []string) {
	if isMSSQL(engine) {
		b := mssqlBatches(sql)
		return b, b
	}
	if isClickHouse(engine) { // 按 ClickHouse 的词法(clickhouse_split.go)
		u := chExecUnits(sql)
		return u, u
	}
	if isSnowflake(engine) { // 按 Snowflake 的词法,匿名块整块(snowflake_split.go)
		u := sfExecUnits(sql)
		return u, u
	}
	if isTrino(engine) { // 按 Trino 的词法,SQL 函数体整块,不带结尾分号(trino_split.go)
		u := trExecUnits(sql)
		return u, u
	}
	if isHive(engine) { // 按 Hive 的词法,不带结尾分号(hive_split.go)
		u := hiveExecUnits(sql)
		return u, u
	}
	if isSpanner(engine) { // 按 GoogleSQL 的词法,不带结尾分号(spanner_split.go)
		u := spExecUnits(sql)
		return u, u
	}
	if isBigQuery(engine) { // 有脚本语句时整段一个作业,否则逐条(bigquery_split.go)
		u := bqExecUnits(sql)
		return u, u
	}
	if engineFamily(engine) == familyMongo { // 一条命令一个单元;判定与下发同一份(dialect.go)
		u := mongoDialect{}.Split(sql)
		return u, u
	}
	if engineFamily(engine) == familyRedis { // 一行一条;判定与下发同一份(redis_judge.go)
		u := redisDialect{}.Split(sql)
		return u, u
	}
	if engineFamily(engine) == familyES { // 一条命令一个单元;判定与下发同一份(es_judge.go)
		u := esDialect{}.Split(sql)
		return u, u
	}
	if engineFamily(engine) == familyCosmos { // 一条命令一个单元;判定与下发同一份(cosmos_judge.go)
		u := cosmosDialect{}.Split(sql)
		return u, u
	}
	if engineFamily(engine) == familyCassandra { // 一条语句一个单元,BATCH 整段;判定与下发同一份(cql_judge.go)
		u := cqlDialect{}.Split(sql)
		return u, u
	}
	if engineFamily(engine) == familyDynamo { // 一条命令一个单元;判定与下发同一份(dynamo_judge.go)
		u := dynamoDialect{}.Split(sql)
		return u, u
	}
	if isDatabricks(engine) { // 复合语句整段一个单元,否则逐条(databricks_split.go)
		u := dbxExecUnits(sql)
		return u, u
	}
	return sqlutil.SplitStatements(sql), sqlutil.SplitStatementsExec(sql)
}

// JudgeUnits 把 SplitExec 给出的下发单元展开成逐条要判的语句。SQL Server 的一个批次里可以有好几条
// 语句,展开成规范化之后的每一条;别的引擎下发单元就是一条语句,原样返回。给不经 EvaluateFor、
// 自己逐条查动词的通道(发布的备份步骤)用。
func JudgeUnits(engine string, stmts []string) []string {
	if !isMSSQL(engine) && !isClickHouse(engine) && !isSnowflake(engine) && !isTrino(engine) && !isHive(engine) && !isSpanner(engine) && !isBigQuery(engine) && !isDatabricks(engine) {
		return stmts
	}
	var out []string
	for _, s := range stmts {
		if isTrino(engine) {
			out = append(out, trJudgeUnits(s)...)
			continue
		}
		if isHive(engine) {
			out = append(out, hiveJudgeUnits(s)...)
			continue
		}
		if isSpanner(engine) {
			out = append(out, spJudgeUnits(s)...)
			continue
		}
		if isBigQuery(engine) {
			out = append(out, bqJudgeUnits(s)...)
			continue
		}
		if isDatabricks(engine) {
			out = append(out, dbxJudgeUnits(s)...)
			continue
		}
		if isSnowflake(engine) {
			out = append(out, sfJudgeUnits(s)...)
			continue
		}
		if isClickHouse(engine) {
			out = append(out, chJudgeUnits(s)...)
			continue
		}
		out = append(out, mssqlJudgeUnits(s)...)
	}
	return out
}
