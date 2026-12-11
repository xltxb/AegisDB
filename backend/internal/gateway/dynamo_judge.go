package gateway

// DynamoDB 的命令解析与判定(#269,ADR 0045)。
//
// 两种写法:
//   - PartiQL:SELECT / INSERT / UPDATE / DELETE(DynamoDB 支持的 SQL 子集),数据读写用它;
//   - 「API 名 + JSON 参数」:建删表、改表、看表结构、备份等没有 PartiQL 写法的操作,参数与 AWS CLI / SDK 一致,
//     例如 `DescribeTable {"TableName": "orders"}`。只收白名单(dynamoAPIs)里的 API。
//
// 判定:PartiQL 按语句动词;API 按名字查表;ExecuteStatement / BatchExecuteStatement / ExecuteTransaction 按里面的
// PartiQL 逐条判。认不出的不当读(能力按写),也要高危审批。
//
// 成本护栏:DynamoDB 不允许没有完整主键的 UPDATE / DELETE,但 SELECT 没有按分区键做等值过滤时是全表扫描,按读取量
// 计费。没有 WHERE 的 SELECT 与 Scan 一定是全表扫描(dynamoUnscoped,只看文本);有 WHERE 的要看表的分区键,
// 由 EvaluateConn 按连接查表结构判(dynamo_scan.go)。

import (
	"regexp"
	"strings"

	"aegisdb/internal/apimsg"
)

// ddbStmt 是一条 PartiQL 语句的轮廓。
type ddbStmt struct {
	Verb     string   // 大写的第一个词
	Table    string   // 表名(去掉引号)
	Index    string   // FROM "表"."索引" 里的索引
	Where    []ddbTok // WHERE 之后的词
	HasWhere bool
	Cols     []string // SELECT 的投影里写明的属性名(* 时为空)
}

type ddbTok struct {
	kind byte // w 词、i 带引号的标识符、s 字符串、n 数字、p 符号
	text string
}

// ddbTokens 切 PartiQL:'字符串'(” 转义)、"标识符"("" 转义)、-- 与 /* */ 注释、词、数字、符号。
func ddbTokens(s string) ([]ddbTok, error) { return lexTokens(s, false) }

// lexTokens:backslash 为真时引号里认反斜杠转义(Cosmos DB 的字符串写法),与 cosmosDialect.Split 的口径一致。
func lexTokens(s string, backslash bool) ([]ddbTok, error) {
	var out []ddbTok
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '-' && i+1 < len(s) && s[i+1] == '-':
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			j := strings.Index(s[i+2:], "*/")
			if j < 0 {
				return nil, apimsg.Errorf("注释没有合上")
			}
			i += j + 4
		case c == '\'' || c == '"':
			var b strings.Builder
			j := i + 1
			for {
				if j >= len(s) {
					return nil, apimsg.Errorf("引号没有合上")
				}
				if backslash && s[j] == '\\' && j+1 < len(s) {
					b.WriteByte(s[j+1])
					j += 2
					continue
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
			k := byte('s')
			if c == '"' {
				k = 'i'
			}
			out = append(out, ddbTok{k, b.String()})
			i = j + 1
		case c == '_' || (c|0x20 >= 'a' && c|0x20 <= 'z'):
			j := i
			for j < len(s) && (s[j] == '_' || s[j] == '$' || (s[j]|0x20 >= 'a' && s[j]|0x20 <= 'z') || (s[j] >= '0' && s[j] <= '9')) {
				j++
			}
			out = append(out, ddbTok{'w', s[i:j]})
			i = j
		case c >= '0' && c <= '9':
			j := i
			for j < len(s) && (s[j] == '.' || s[j] == 'e' || s[j] == 'E' || (s[j] >= '0' && s[j] <= '9')) {
				j++
			}
			out = append(out, ddbTok{'n', s[i:j]})
			i = j
		default:
			if i+1 < len(s) && strings.Contains("<> <= >= != ", s[i:i+2]+" ") {
				out = append(out, ddbTok{'p', s[i : i+2]})
				i += 2
				continue
			}
			out = append(out, ddbTok{'p', string(c)})
			i++
		}
	}
	return out, nil
}

func (t ddbTok) is(word string) bool { return t.kind == 'w' && strings.EqualFold(t.text, word) }

// ddbName:标识符(带引号或不带)的名字。
func (t ddbTok) name() (string, bool) {
	if t.kind == 'w' || t.kind == 'i' {
		return t.text, true
	}
	return "", false
}

// ddbParseStmt 解析一条 PartiQL。结尾的 ; 可以有。
func ddbParseStmt(s string) (*ddbStmt, error) {
	toks, err := ddbTokens(s)
	if err != nil {
		return nil, err
	}
	for len(toks) > 0 && toks[len(toks)-1].kind == 'p' && toks[len(toks)-1].text == ";" {
		toks = toks[:len(toks)-1]
	}
	if len(toks) == 0 || toks[0].kind != 'w' {
		return nil, apimsg.Errorf("没有命令")
	}
	for _, t := range toks {
		if t.kind == 'p' && t.text == ";" {
			return nil, apimsg.Errorf("一次只能执行一条语句")
		}
	}
	st := &ddbStmt{Verb: strings.ToUpper(toks[0].text)}
	// 表名:SELECT … FROM t、DELETE FROM t、INSERT INTO t、UPDATE t
	at := -1
	switch st.Verb {
	case "SELECT", "DELETE", "EXISTS":
		for i, t := range toks {
			if t.is("FROM") {
				at = i + 1
				break
			}
		}
	case "INSERT":
		for i, t := range toks {
			if t.is("INTO") {
				at = i + 1
				break
			}
		}
	case "UPDATE":
		at = 1
	}
	if at > 0 && at < len(toks) {
		if n, ok := toks[at].name(); ok {
			st.Table = n
			if at+2 < len(toks) && toks[at+1].kind == 'p' && toks[at+1].text == "." {
				if ix, ok := toks[at+2].name(); ok {
					st.Index = ix
				}
			}
		}
	}
	depth := 0
	for i, t := range toks {
		if t.kind == 'p' {
			switch t.text {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				depth--
			}
		}
		if depth == 0 && t.is("WHERE") {
			st.HasWhere, st.Where = true, toks[i+1:]
			break
		}
	}
	if st.Verb == "SELECT" {
		for i := 1; i < len(toks) && !toks[i].is("FROM"); i++ {
			if n, ok := toks[i].name(); ok && (i+1 >= len(toks) || toks[i+1].text != "(") && !toks[i].is("DISTINCT") {
				st.Cols = append(st.Cols, n)
			}
		}
	}
	return st, nil
}

// ddbKeyed:WHERE 在最外层(没有 OR)对 key 写了等值或 IN 条件。
func ddbKeyed(where []ddbTok, key string) bool {
	depth := 0
	keyed := false
	for i, t := range where {
		if t.kind == 'p' {
			switch t.text {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				depth--
			}
			continue
		}
		if depth != 0 {
			continue
		}
		if t.is("OR") || t.is("NOT") {
			return false
		}
		// 顶层的分区键属性(前面不是 . 或 [ —— x.pk 是嵌套路径),与字面量 / 参数 / 列表比较(pk = pk 不算,#353)
		if n, ok := t.name(); ok && n == key && i+2 < len(where) && !ddbAfterPath(where, i) {
			nx, rhs := where[i+1], where[i+2]
			switch {
			case nx.kind == 'p' && nx.text == "=" && ddbLiteral(rhs):
				keyed = true
			case nx.is("IN") && rhs.kind == 'p' && (rhs.text == "[" || rhs.text == "("):
				keyed = true
			}
		}
	}
	return keyed
}

// ---------------------------------------------------------------- API 名 + JSON

// dynamoAPIs:白名单里的 API → 能力。
var dynamoAPIs = map[string]string{}

func init() {
	add := func(cap, names string) {
		for _, n := range strings.Fields(names) {
			dynamoAPIs[n] = cap
		}
	}
	add("select", `ListTables DescribeTable DescribeTimeToLive DescribeContinuousBackups ListTagsOfResource DescribeLimits
		ListBackups DescribeBackup ListGlobalTables DescribeGlobalTable DescribeGlobalTableSettings ListExports DescribeExport
		ListImports DescribeImport DescribeKinesisStreamingDestination DescribeContributorInsights ListContributorInsights
		DescribeTableReplicaAutoScaling GetResourcePolicy DescribeEndpoints
		GetItem BatchGetItem Query Scan TransactGetItems`)
	add("write", `PutItem UpdateItem DeleteItem BatchWriteItem TransactWriteItems`)
	add("ddl", `CreateTable UpdateTable DeleteTable UpdateTimeToLive UpdateContinuousBackups TagResource UntagResource
		CreateBackup DeleteBackup RestoreTableFromBackup RestoreTableToPointInTime CreateGlobalTable UpdateGlobalTable
		UpdateGlobalTableSettings ExportTableToPointInTime ImportTable EnableKinesisStreamingDestination
		DisableKinesisStreamingDestination UpdateKinesisStreamingDestination UpdateContributorInsights
		UpdateTableReplicaAutoScaling`)
	add("grant", `PutResourcePolicy DeleteResourcePolicy`)
	add("partiql", `ExecuteStatement BatchExecuteStatement ExecuteTransaction`)
}

// dynamoHighAPIs:要高危审批的 API:删表、恢复 / 导入导出(数据离开或整表覆盖)、改备份与全局表、流出到 Kinesis、
// 资源策略。
var dynamoHighAPIs = map[string]bool{
	"DeleteTable": true, "DeleteBackup": true, "RestoreTableFromBackup": true, "RestoreTableToPointInTime": true,
	"ImportTable": true, "ExportTableToPointInTime": true, "UpdateContinuousBackups": true, "CreateGlobalTable": true,
	"UpdateGlobalTable": true, "UpdateGlobalTableSettings": true, "EnableKinesisStreamingDestination": true,
	"UpdateKinesisStreamingDestination": true, "PutResourcePolicy": true, "DeleteResourcePolicy": true,
	// 开启 TTL:按那个属性批量过期删除;停止流出:下游按变更同步的数据断掉(#353)
	"UpdateTimeToLive": true, "DisableKinesisStreamingDestination": true,
}

// ddbAfterPath:第 i 个词前面是 . 或 [ —— 它是嵌套路径里的一段,不是顶层属性。
func ddbAfterPath(toks []ddbTok, i int) bool {
	return i > 0 && toks[i-1].kind == 'p' && (toks[i-1].text == "." || toks[i-1].text == "[")
}

// ddbLiteral:字面量(字符串、数字)或参数占位符。
func ddbLiteral(t ddbTok) bool {
	return t.kind == 's' || t.kind == 'n' || (t.kind == 'p' && t.text == "?")
}

// ddbCaseDupKey:任一层里只差大小写的两个键,返回其中一个;没有时返回 ""。
func ddbCaseDupKey(v any) string {
	switch x := v.(type) {
	case map[string]any:
		seen := map[string]bool{}
		for k, sub := range x {
			lk := strings.ToLower(k)
			if seen[lk] {
				return k
			}
			seen[lk] = true
			if d := ddbCaseDupKey(sub); d != "" {
				return d
			}
		}
	case []any:
		for _, e := range x {
			if d := ddbCaseDupKey(e); d != "" {
				return d
			}
		}
	}
	return ""
}

// ddbCmd 是解析好的一条命令:PartiQL 语句,或 API 调用。
type ddbCmd struct {
	API   string         // API 名;PartiQL 时为 ""
	Body  map[string]any // API 的参数
	Raw   string         // 原样的 JSON 参数
	Stmts []*ddbStmt     // PartiQL(直接写的,或 ExecuteStatement 一类里面的)
	Texts []string       // Stmts 的原文
}

var (
	ddbAPIRe      = regexp.MustCompile(`^\s*([A-Z][A-Za-z]+)\s*(\{[\s\S]*\})?\s*;?\s*$`)
	ddbPartiQLRe  = regexp.MustCompile(`(?is)^\s*(select|insert|update|delete|exists)\b`)
	ddbStartAPIRe = regexp.MustCompile(`^\s*([A-Z][A-Za-z]+)\s*(\{|$)`)
)

// dynamoParse 解析一条命令。
func dynamoParse(text string) (*ddbCmd, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, apimsg.Errorf("没有命令")
	}
	if ddbPartiQLRe.MatchString(text) {
		st, err := ddbParseStmt(text)
		if err != nil {
			return nil, err
		}
		return &ddbCmd{Stmts: []*ddbStmt{st}, Texts: []string{strings.TrimSuffix(strings.TrimSpace(text), ";")}}, nil
	}
	m := ddbAPIRe.FindStringSubmatch(text)
	if m == nil {
		return nil, apimsg.Errorf("DynamoDB 的命令写 PartiQL(SELECT / INSERT / UPDATE / DELETE),或「API 名 + JSON 参数」,例如 DescribeTable {\"TableName\": \"orders\"}")
	}
	c := &ddbCmd{API: m[1], Raw: m[2], Body: map[string]any{}}
	if m[2] != "" {
		v, err := esDecode([]byte(m[2]))
		if err != nil {
			return nil, err
		}
		b, ok := v.(map[string]any)
		if !ok {
			return nil, apimsg.Errorf("API 的参数要是一个 JSON 对象")
		}
		if k := ddbCaseDupKey(b); k != "" { // 判定只认其中一个,服务器怎么读说不准(#353)
			return nil, apimsg.Errorf("参数里有只差大小写的键:%s", k)
		}
		c.Body = b
	}
	// ExecuteStatement 一类:里面的 PartiQL 逐条解析
	var texts []string
	switch c.API {
	case "ExecuteStatement":
		s, _ := c.Body["Statement"].(string)
		texts = append(texts, s)
	case "BatchExecuteStatement", "ExecuteTransaction":
		key := "Statements"
		if c.API == "ExecuteTransaction" {
			key = "TransactStatements"
		}
		arr, _ := c.Body[key].([]any)
		for _, e := range arr {
			if o, ok := e.(map[string]any); ok {
				s, _ := o["Statement"].(string)
				texts = append(texts, s)
			}
		}
		if len(texts) == 0 {
			return nil, apimsg.Errorf("%s 里没有语句", c.API)
		}
	}
	for _, s := range texts {
		st, err := ddbParseStmt(s)
		if err != nil {
			return nil, err
		}
		c.Stmts = append(c.Stmts, st)
		c.Texts = append(c.Texts, s)
	}
	return c, nil
}

var ddbRank = map[string]int{"select": 0, "write": 1, "grant": 2, "ddl": 3}

// ddbStmtCap:一条 PartiQL 的能力。认不出的动词按写。
func ddbStmtCap(st *ddbStmt) string {
	switch st.Verb {
	case "SELECT", "EXISTS":
		return "select"
	}
	return "write"
}

// dynamoClassify 给出动词与能力。PartiQL 的动词是语句的第一个词(多条时按最严的一条),API 的动词是 API 名。
func dynamoClassify(c *ddbCmd) (verb, cap string) {
	if c.API != "" && c.API != "ExecuteStatement" && c.API != "BatchExecuteStatement" && c.API != "ExecuteTransaction" {
		if cp, ok := dynamoAPIs[c.API]; ok {
			return c.API, cp
		}
		return c.API, "write"
	}
	verb, cap = "", "select"
	for _, st := range c.Stmts {
		if sc := ddbStmtCap(st); verb == "" || ddbRank[sc] > ddbRank[cap] {
			verb, cap = st.Verb, sc
		}
	}
	return verb, cap
}

// dynamoUnscoped:只看文本就知道的全量操作:没有 WHERE 的 SELECT / UPDATE / DELETE,Scan。
func dynamoUnscoped(c *ddbCmd) bool {
	if c.API == "Scan" {
		return true
	}
	for _, st := range c.Stmts {
		switch st.Verb {
		case "SELECT", "UPDATE", "DELETE":
			if !st.HasWhere {
				return true
			}
		}
	}
	return false
}

// DynamoHighRisk 给出要高危审批的操作:删表、恢复 / 导入导出、改备份与全局表、流出到 Kinesis、资源策略、
// 认不出的 API 与 PartiQL 动词。不需要时返回 ""。
func DynamoHighRisk(text string) string {
	c, err := dynamoParse(text)
	if err != nil {
		return ""
	}
	if c.API != "" {
		if dynamoHighAPIs[c.API] {
			return c.API
		}
		if _, ok := dynamoAPIs[c.API]; !ok {
			return c.API
		}
	}
	for _, st := range c.Stmts {
		switch st.Verb {
		case "SELECT", "INSERT", "UPDATE", "DELETE", "EXISTS":
		default:
			return st.Verb
		}
	}
	return ""
}

// dynamoDictText:给高危字典扫的 SQL 词。
func dynamoDictText(text string) string {
	c, err := dynamoParse(text)
	if err != nil {
		return ""
	}
	var words []string
	switch c.API {
	case "DeleteTable":
		words = append(words, "DROP")
	case "UpdateTable":
		words = append(words, "ALTER")
	case "DeleteItem":
		words = append(words, "DELETE")
	case "BatchWriteItem", "TransactWriteItems":
		found := false
		esWalk(c.Body, func(k string, _ any) bool {
			found = found || k == "DeleteRequest" || k == "Delete"
			return !found
		})
		if found {
			words = append(words, "DELETE")
		}
	case "PutResourcePolicy":
		words = append(words, "GRANT")
	case "DeleteResourcePolicy":
		words = append(words, "REVOKE")
	}
	for _, st := range c.Stmts {
		if st.Verb == "DELETE" {
			words = append(words, "DELETE")
		}
	}
	return strings.Join(words, " ")
}

// dynamoReadOnlyCmd:只读执行能放行的命令:判定为读。
func dynamoReadOnlyCmd(c *ddbCmd) bool {
	_, cap := dynamoClassify(c)
	return cap == "select"
}

// dynamoTables:命令涉及的表(原样大小写):PartiQL 的表、参数里的 TableName 与 RequestItems 的键。
func dynamoTables(c *ddbCmd) []string {
	seen := map[string]bool{}
	var out []string
	add := func(t string) {
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, st := range c.Stmts {
		add(st.Table)
	}
	esWalk(c.Body, func(k string, v any) bool {
		switch k {
		case "TableName":
			if s, ok := v.(string); ok {
				add(s)
			}
		case "RequestItems":
			if m, ok := v.(map[string]any); ok {
				for t := range m {
					add(t)
				}
			}
		}
		return true
	})
	return out
}

// ---------------------------------------------------------------- 方言

type dynamoDialect struct{}

func (dynamoDialect) Name() string { return "dynamodb" }

// Split:PartiQL 到 ; 为止;行首是 API 名(驼峰)或 PartiQL 动词、且不在括号 / 字符串里的行开始新的一条。
func (dynamoDialect) Split(text string) []string {
	var out []string
	var b strings.Builder
	depth := 0
	var quote byte
	flush := func() {
		if s := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(b.String()), ";")); s != "" {
			out = append(out, s)
		}
		b.Reset()
	}
	for _, line := range strings.Split(text, "\n") {
		if depth == 0 && quote == 0 && (ddbStartsAPI(line) || ddbPartiQLRe.MatchString(line)) {
			flush()
		}
		for i := 0; i < len(line); i++ {
			c := line[i]
			switch {
			case quote != 0:
				if c == '\\' && quote == '"' && i+1 < len(line) {
					b.WriteByte(c)
					i++
					c = line[i]
				} else if c == quote {
					quote = 0
				}
			case c == '\'' || c == '"':
				quote = c
			case c == '{' || c == '[' || c == '(':
				depth++
			case c == '}' || c == ']' || c == ')':
				if depth > 0 {
					depth--
				}
			case c == ';' && depth == 0:
				flush()
				continue
			}
			b.WriteByte(c)
		}
		b.WriteByte('\n')
	}
	flush()
	return out
}

// ddbStartsAPI:这一行以白名单里的 API 名开头(后面是 { 或行尾)。
func ddbStartsAPI(line string) bool {
	m := ddbStartAPIRe.FindStringSubmatch(line)
	if m == nil {
		return false
	}
	_, ok := dynamoAPIs[m[1]]
	return ok
}

func (dynamoDialect) Verb(text string) string {
	c, err := dynamoParse(text)
	if err != nil {
		return ""
	}
	v, _ := dynamoClassify(c)
	return v
}

// Capability:动词推不回 ExecuteStatement 里的语句;判定走 StatementCapability。
// KnownVerb:PartiQL 的 SELECT / EXISTS 或 API 表里有的(#446)。
func (dynamoDialect) KnownVerb(verb string) bool {
	switch verb {
	case "SELECT", "EXISTS", "INSERT", "UPDATE", "DELETE":
		return true
	}
	_, ok := dynamoAPIs[verb]
	return ok
}

func (dynamoDialect) Capability(verb string) string {
	switch verb {
	case "SELECT", "EXISTS":
		return "select"
	}
	if cp, ok := dynamoAPIs[verb]; ok && cp != "partiql" {
		return cp
	}
	return "write"
}

// StatementCapability 实现 stmtCapabilityDialect。解析不了的按写。
func (dynamoDialect) StatementCapability(text string) (string, string) {
	c, err := dynamoParse(text)
	if err != nil {
		return "", "write"
	}
	return dynamoClassify(c)
}

func (dynamoDialect) IsRead(text string) bool {
	c, err := dynamoParse(text)
	return err == nil && dynamoReadOnlyCmd(c)
}

func (dynamoDialect) UnscopedMutation(text string) bool {
	c, err := dynamoParse(text)
	return err == nil && dynamoUnscoped(c)
}
