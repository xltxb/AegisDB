package gateway

// Azure Cosmos DB(NoSQL API)的命令解析与判定(#283,ADR 0047)。
//
// 两种写法:
//   - 查询:Cosmos 的 SQL(只有 SELECT)。Cosmos 里 FROM 后面只是别名、不指定容器;网关约定 FROM 后面写容器名
//     (`SELECT * FROM orders o WHERE o.status = 'new'`),数据库在连接上配。这样审批单、脚本、审计里一眼看得出查的是哪个容器。
//   - 「操作名 + JSON」:条目的读写与容器管理(CreateItem {"container": "orders", "partitionKey": "u1", "item": {…}})。
//     只收白名单(cosmosOps)里的操作。
//
// 判定:SELECT 与 Read / List 读;条目的写按写;容器的建改删与吞吐量按结构;认不出的不当读(能力按写)并要高危审批。
// 成本护栏:WHERE 没有对分区键做等值 / IN 过滤的查询是跨分区查询(扇出到所有分区,按 RU 计费)。没有 WHERE 的只看文本
// 就知道(cosmosUnscoped);有 WHERE 的要看容器的分区键路径,由 EvaluateConn 按连接查容器定义判(cosmosScans)。

import (
	"regexp"
	"strings"

	"aegisdb/internal/apimsg"
)

// cosmosQuery 是一条查询的轮廓。
type cosmosQuery struct {
	Container string
	Alias     string
	HasWhere  bool
	Where     []ddbTok
}

// cosmosParseQuery:SELECT … FROM 容器 [[AS] 别名] [JOIN …] [WHERE …] …
func cosmosParseQuery(s string) (*cosmosQuery, error) {
	toks, err := lexTokens(s, true)
	if err != nil {
		return nil, err
	}
	for len(toks) > 0 && toks[len(toks)-1].kind == 'p' && toks[len(toks)-1].text == ";" {
		toks = toks[:len(toks)-1]
	}
	if len(toks) == 0 || !toks[0].is("SELECT") {
		return nil, apimsg.Errorf("Cosmos DB 的查询只能是 SELECT")
	}
	for _, t := range toks {
		if t.kind == 'p' && t.text == ";" {
			return nil, apimsg.Errorf("一次只能执行一条语句")
		}
	}
	q := &cosmosQuery{}
	depth := 0
	for i, t := range toks {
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
		if t.is("FROM") && q.Container == "" && i+1 < len(toks) {
			if n, ok := toks[i+1].name(); ok {
				q.Container, q.Alias = n, n
				j := i + 2
				if j < len(toks) && toks[j].is("AS") {
					j++
				}
				if j < len(toks) && toks[j].kind == 'w' && !cosmosKeyword(toks[j].text) {
					q.Alias = toks[j].text
				}
			}
		}
		if t.is("WHERE") && !q.HasWhere {
			q.HasWhere, q.Where = true, toks[i+1:]
		}
	}
	if q.Container == "" {
		return nil, apimsg.Errorf("查询要写 FROM 容器名,例如 SELECT * FROM orders o WHERE o.id = '1'")
	}
	return q, nil
}

var cosmosKeywords = map[string]bool{
	"WHERE": true, "JOIN": true, "ORDER": true, "GROUP": true, "OFFSET": true, "LIMIT": true, "IN": true,
}

func cosmosKeyword(w string) bool { return cosmosKeywords[strings.ToUpper(w)] }

// cosmosKeyed:WHERE 的最外层 AND 链里,每一个分区键路径都有一项 别名.路径 = 字面量或参数,或
// 别名.路径 IN (字面量或参数, …)。路径写成 别名.a.b 或 别名["a"]["b"](paths 是容器定义里的 /a/b)。
// 这一项前面只能是 WHERE 开头或 AND,后面只能是结尾、AND 或 ORDER / GROUP / OFFSET / LIMIT:
// 两边接别的运算符(?:、??、再一个 = …)时它不再是一个过滤条件;右边是别的路径(o.pk = o.pk)时恒真。
// 最外层出现 OR / NOT 时整体不算。
func cosmosKeyed(q *cosmosQuery, paths []string) bool {
	if len(paths) == 0 {
		return false
	}
	have := map[string]bool{}
	w := q.Where
	depth := 0
	for _, t := range w {
		if t.kind == 'p' {
			switch t.text {
			case "(", "{", "[":
				depth++
			case ")", "}", "]":
				depth--
			}
			continue
		}
		if depth == 0 && (t.is("OR") || t.is("NOT")) {
			return false
		}
	}
	for i := 0; i < len(w); i++ {
		if i > 0 && !w[i-1].is("AND") {
			continue
		}
		if w[i].kind != 'w' || w[i].text != q.Alias {
			continue
		}
		var segs []string
		j := i + 1
		for j < len(w) {
			switch {
			case w[j].kind == 'p' && w[j].text == "." && j+1 < len(w) && w[j+1].kind == 'w':
				segs = append(segs, w[j+1].text)
				j += 2
				continue
			case w[j].kind == 'p' && w[j].text == "[" && j+2 < len(w) && (w[j+1].kind == 'i' || w[j+1].kind == 's') && w[j+2].text == "]":
				segs = append(segs, w[j+1].text)
				j += 3
				continue
			}
			break
		}
		if len(segs) == 0 || j >= len(w) {
			continue
		}
		end := -1
		switch {
		case w[j].kind == 'p' && w[j].text == "=":
			end = cosmosLiteral(w, j+1)
		case w[j].is("IN") && j+1 < len(w) && w[j+1].kind == 'p' && w[j+1].text == "(":
			k := j + 2
			for k < len(w) {
				e := cosmosLiteral(w, k)
				if e < 0 {
					break
				}
				if e < len(w) && w[e].kind == 'p' && w[e].text == "," {
					k = e + 1
					continue
				}
				if e < len(w) && w[e].kind == 'p' && w[e].text == ")" {
					end = e + 1
				}
				break
			}
		}
		if end < 0 {
			continue
		}
		if end < len(w) {
			n := w[end]
			if !(n.is("AND") || n.is("ORDER") || n.is("GROUP") || n.is("OFFSET") || n.is("LIMIT")) {
				continue
			}
		}
		have["/"+strings.Join(segs, "/")] = true
	}
	for _, p := range paths {
		if !have[p] {
			return false
		}
	}
	return true
}

// cosmosLiteral:w[i] 起是字面量(字符串、数字、true / false / null,数字前可带负号)或参数 @名字,
// 返回它之后的位置;不是时返回 -1。
func cosmosLiteral(w []ddbTok, i int) int {
	if i >= len(w) {
		return -1
	}
	t := w[i]
	switch {
	case t.kind == 's' || t.kind == 'n':
		return i + 1
	case t.kind == 'w' && (t.is("true") || t.is("false") || t.is("null")):
		return i + 1
	case t.kind == 'p' && t.text == "@" && i+1 < len(w) && w[i+1].kind == 'w':
		return i + 2
	case t.kind == 'p' && t.text == "-" && i+1 < len(w) && w[i+1].kind == 'n':
		return i + 2
	}
	return -1
}

// ---------------------------------------------------------------- 操作名 + JSON

// cosmosOps:白名单里的操作 → 能力。
var cosmosOps = map[string]string{
	"ReadItem": "select", "ListContainers": "select", "ReadContainer": "select", "ReadThroughput": "select",
	"CreateItem": "write", "UpsertItem": "write", "ReplaceItem": "write", "PatchItem": "write", "DeleteItem": "write",
	"CreateContainer": "ddl", "ReplaceContainer": "ddl", "DeleteContainer": "ddl", "ReplaceThroughput": "ddl",
}

// cosmosHighOps:要高危审批的操作:删容器、改吞吐量(按它计费)。
var cosmosHighOps = map[string]bool{"DeleteContainer": true, "ReplaceThroughput": true}

// cosmosCmd 是解析好的一条命令:查询,或操作调用。
type cosmosCmd struct {
	Query *cosmosQuery
	Text  string // 查询的原文(去掉结尾的 ;)
	Op    string
	Body  map[string]any
}

var (
	cosmosOpRe     = regexp.MustCompile(`^\s*([A-Z][A-Za-z]+)\s*(\{[\s\S]*\})?\s*;?\s*$`)
	cosmosSelectRe = regexp.MustCompile(`(?is)^\s*select\b`)
)

func cosmosParse(text string) (*cosmosCmd, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, apimsg.Errorf("没有命令")
	}
	if cosmosSelectRe.MatchString(text) {
		q, err := cosmosParseQuery(text)
		if err != nil {
			return nil, err
		}
		return &cosmosCmd{Query: q, Text: strings.TrimSuffix(strings.TrimSpace(text), ";")}, nil
	}
	m := cosmosOpRe.FindStringSubmatch(text)
	if m == nil {
		return nil, apimsg.Errorf("Cosmos DB 的命令写 SELECT 查询,或「操作名 + JSON 参数」,例如 ReadItem {\"container\": \"orders\", \"id\": \"1\", \"partitionKey\": \"u1\"}")
	}
	c := &cosmosCmd{Op: m[1], Body: map[string]any{}}
	if m[2] != "" {
		v, err := esDecode([]byte(m[2]))
		if err != nil {
			return nil, err
		}
		b, ok := v.(map[string]any)
		if !ok {
			return nil, apimsg.Errorf("操作的参数要是一个 JSON 对象")
		}
		c.Body = b
	}
	return c, nil
}

// cosmosClassify:动词与能力。查询的动词是 SELECT,操作的动词是操作名。
func cosmosClassify(c *cosmosCmd) (string, string) {
	if c.Query != nil {
		return "SELECT", "select"
	}
	if cap, ok := cosmosOps[c.Op]; ok {
		return c.Op, cap
	}
	return c.Op, "write"
}

// cosmosUnscoped:只看文本就知道的跨分区查询:没有 WHERE 的 SELECT。
func cosmosUnscoped(c *cosmosCmd) bool { return c.Query != nil && !c.Query.HasWhere }

// CosmosHighRisk:删容器、改吞吐量、认不出的操作。不需要时返回 ""。
func CosmosHighRisk(text string) string {
	c, err := cosmosParse(text)
	if err != nil || c.Query != nil {
		return ""
	}
	if _, ok := cosmosOps[c.Op]; !ok || cosmosHighOps[c.Op] {
		return c.Op
	}
	return ""
}

// cosmosDictText:给高危字典扫的 SQL 词。
func cosmosDictText(text string) string {
	c, err := cosmosParse(text)
	if err != nil {
		return ""
	}
	switch c.Op {
	case "DeleteContainer":
		return "DROP"
	case "DeleteItem":
		return "DELETE"
	case "ReplaceContainer", "ReplaceThroughput":
		return "ALTER"
	}
	return ""
}

func cosmosReadOnlyCmd(c *cosmosCmd) bool {
	_, cap := cosmosClassify(c)
	return cap == "select"
}

// cosmosContainerOf:命令涉及的容器。
func cosmosContainerOf(c *cosmosCmd) string {
	if c.Query != nil {
		return c.Query.Container
	}
	s, _ := c.Body["container"].(string)
	return s
}

// ---------------------------------------------------------------- 方言

type cosmosDialect struct{}

func (cosmosDialect) Name() string { return "cosmos" }

// Split:SELECT 到 ;;行首是白名单里的操作名、且不在括号 / 字符串里的行开始新的一条。
func (cosmosDialect) Split(text string) []string {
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
	startsOp := func(line string) bool {
		m := ddbStartAPIRe.FindStringSubmatch(line)
		if m == nil {
			return false
		}
		_, ok := cosmosOps[m[1]]
		return ok
	}
	for _, line := range strings.Split(text, "\n") {
		if depth == 0 && quote == 0 && (startsOp(line) || cosmosSelectRe.MatchString(line)) {
			flush()
		}
		for i := 0; i < len(line); i++ {
			c := line[i]
			switch {
			case quote != 0:
				if c == '\\' && i+1 < len(line) {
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

func (cosmosDialect) Verb(text string) string {
	c, err := cosmosParse(text)
	if err != nil {
		return ""
	}
	v, _ := cosmosClassify(c)
	return v
}

func (cosmosDialect) Capability(verb string) string {
	if verb == "SELECT" {
		return "select"
	}
	if cap, ok := cosmosOps[verb]; ok {
		return cap
	}
	return "write"
}

// KnownVerb:SELECT 或操作表里有的(#446)。
func (cosmosDialect) KnownVerb(verb string) bool {
	_, ok := cosmosOps[verb]
	return ok || verb == "SELECT"
}

// StatementCapability 实现 stmtCapabilityDialect。解析不了的按写。
func (cosmosDialect) StatementCapability(text string) (string, string) {
	c, err := cosmosParse(text)
	if err != nil {
		return "", "write"
	}
	return cosmosClassify(c)
}

func (cosmosDialect) IsRead(text string) bool {
	c, err := cosmosParse(text)
	return err == nil && cosmosReadOnlyCmd(c)
}

func (cosmosDialect) UnscopedMutation(text string) bool {
	c, err := cosmosParse(text)
	return err == nil && cosmosUnscoped(c)
}
