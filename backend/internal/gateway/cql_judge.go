package gateway

// Cassandra 的 CQL 解析与判定(#275,ADR 0046)。
//
// 词法:'字符串'('' 转义)、$$字符串$$、"标识符"("" 转义)、-- 与 // 与 /* */ 注释。语句以 ; 分开;
// BEGIN [UNLOGGED | COUNTER] BATCH … APPLY BATCH 整段一条,里面的语句逐条判,取最严的。
//
// 判定按语句动词(与操作对象):SELECT / DESCRIBE / LIST 读;INSERT / UPDATE / DELETE 写;TRUNCATE 与建删改
// (KEYSPACE / TABLE / INDEX / VIEW / TYPE / FUNCTION / AGGREGATE / TRIGGER)是结构;ROLE / USER 的建删改与
// GRANT / REVOKE 是权限。cqlsh 的客户端命令(CONSISTENCY、USE、TRACING、COPY、SOURCE …)不执行。认不出的不当读。
//
// 全表扫描(成本护栏):没有 WHERE 的 SELECT、带 ALLOW FILTERING 的 SELECT 只看文本就知道(cqlUnscoped);
// 有 WHERE 的要看表的分区键,由 EvaluateConn 按连接查表结构判(cqlScans)。

import (
	"regexp"
	"strings"

	"aegisdb/internal/apimsg"
)

// cqlTokens 切 CQL。
func cqlTokens(s string) ([]ddbTok, error) {
	var out []ddbTok
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case (c == '-' && i+1 < len(s) && s[i+1] == '-') || (c == '/' && i+1 < len(s) && s[i+1] == '/'):
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			j := strings.Index(s[i+2:], "*/")
			if j < 0 {
				return nil, apimsg.Errorf("注释没有合上")
			}
			i += j + 4
		case c == '$' && i+1 < len(s) && s[i+1] == '$':
			j := strings.Index(s[i+2:], "$$")
			if j < 0 {
				return nil, apimsg.Errorf("引号没有合上")
			}
			out = append(out, ddbTok{'s', s[i+2 : i+2+j]})
			i += j + 4
		case c == '\'' || c == '"':
			var b strings.Builder
			j := i + 1
			for {
				if j >= len(s) {
					return nil, apimsg.Errorf("引号没有合上")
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
			for j < len(s) && (s[j] == '_' || (s[j]|0x20 >= 'a' && s[j]|0x20 <= 'z') || (s[j] >= '0' && s[j] <= '9')) {
				j++
			}
			out = append(out, ddbTok{'w', s[i:j]})
			i = j
		case c >= '0' && c <= '9':
			// UUID / TIMEUUID 常量(8-4-4-4-12 位十六进制)整个是一个词;别的数字里的 - 只出现在
			// 指数里(1e-5),否则 1--注释 会把注释吞进数字。
			if m := cqlUUIDRe.FindString(s[i:]); m != "" {
				out = append(out, ddbTok{'n', m})
				i += len(m)
				continue
			}
			j := i
			for j < len(s) {
				d := s[j]
				if d == '.' || (d|0x20 >= 'a' && d|0x20 <= 'f') || (d >= '0' && d <= '9') {
					j++
					continue
				}
				if (d == '-' || d == '+') && s[j-1]|0x20 == 'e' && j+1 < len(s) && s[j+1] >= '0' && s[j+1] <= '9' && cqlDecimalRe.MatchString(s[i:j]) {
					j++
					continue
				}
				break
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

var (
	cqlUUIDRe    = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`)
	cqlDecimalRe = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?[eE]$`)
)

// cqlStmt 是一条 CQL 语句的轮廓。
type cqlStmt struct {
	Verb      string // 大写的第一个词(BATCH 写成 BATCH)
	Object    string // CREATE / ALTER / DROP 的对象(KEYSPACE、TABLE …)
	Keyspace  string
	Table     string
	HasWhere  bool
	Where     []ddbTok
	Filtering bool       // ALLOW FILTERING
	Inner     []*cqlStmt // BATCH 里的语句
}

// cqlClientCmds:cqlsh 的客户端命令(不是 CQL),网关不执行。值是能力:不碰数据的按读,读写文件、换身份的按写。
var cqlClientCmds = map[string]string{
	"USE": "select", "CONSISTENCY": "select", "SERIAL": "select", "TRACING": "select", "PAGING": "select",
	"EXPAND": "select", "SHOW": "select", "CLEAR": "select", "CLS": "select", "EXIT": "select", "QUIT": "select",
	"HELP": "select", "LOGIN": "write", "CAPTURE": "write", "SOURCE": "write", "COPY": "write",
}

// cqlObjects:CREATE / ALTER / DROP 后面的对象(两个词的写成一个)。
var cqlObjects = map[string]bool{
	"KEYSPACE": true, "SCHEMA": true, "TABLE": true, "COLUMNFAMILY": true, "INDEX": true, "CUSTOM INDEX": true,
	"MATERIALIZED VIEW": true, "TYPE": true, "FUNCTION": true, "AGGREGATE": true, "TRIGGER": true, "ROLE": true, "USER": true,
}

// cqlParse 解析一条 CQL(结尾的 ; 可以有)。
func cqlParse(s string) (*cqlStmt, error) {
	toks, err := cqlTokens(s)
	if err != nil {
		return nil, err
	}
	for len(toks) > 0 && toks[len(toks)-1].kind == 'p' && toks[len(toks)-1].text == ";" {
		toks = toks[:len(toks)-1]
	}
	if len(toks) == 0 || toks[0].kind != 'w' {
		return nil, apimsg.Errorf("没有命令")
	}
	if toks[0].is("BEGIN") {
		return cqlParseBatch(toks)
	}
	for _, t := range toks {
		if t.kind == 'p' && t.text == ";" {
			return nil, apimsg.Errorf("一次只能执行一条语句")
		}
	}
	return cqlParseToks(toks), nil
}

func cqlParseToks(toks []ddbTok) *cqlStmt {
	st := &cqlStmt{Verb: strings.ToUpper(toks[0].text)}
	// 限定名:[ks .] name
	// 不带引号的名字在 Cassandra 里折成小写,带引号的原样
	fold := func(t ddbTok) (string, bool) {
		n, ok := t.name()
		if ok && t.kind == 'w' {
			n = strings.ToLower(n)
		}
		return n, ok
	}
	name := func(at int) {
		if at >= len(toks) {
			return
		}
		n, ok := fold(toks[at])
		if !ok {
			return
		}
		if at+2 < len(toks) && toks[at+1].kind == 'p' && toks[at+1].text == "." {
			if n2, ok := fold(toks[at+2]); ok {
				st.Keyspace, st.Table = n, n2
				return
			}
		}
		st.Table = n
	}
	skipIf := func(at int) int { // IF [NOT] EXISTS
		if at < len(toks) && toks[at].is("IF") {
			at++
			if at < len(toks) && toks[at].is("NOT") {
				at++
			}
			if at < len(toks) && toks[at].is("EXISTS") {
				at++
			}
		}
		return at
	}
	switch st.Verb {
	case "SELECT", "DELETE":
		for i, t := range toks {
			if t.is("FROM") {
				name(i + 1)
				break
			}
		}
	case "INSERT":
		if len(toks) > 1 && toks[1].is("INTO") {
			name(2)
		}
	case "UPDATE":
		name(1)
	case "TRUNCATE":
		at := 1
		if at < len(toks) && (toks[at].is("TABLE") || toks[at].is("COLUMNFAMILY")) {
			at++
		}
		name(at)
	case "CREATE", "ALTER", "DROP":
		at := 1
		if at+1 < len(toks) && toks[at].is("OR") && toks[at+1].is("REPLACE") {
			at += 2
		}
		if at < len(toks) {
			one := strings.ToUpper(toks[at].text)
			two := ""
			if at+1 < len(toks) {
				two = one + " " + strings.ToUpper(toks[at+1].text)
			}
			switch {
			case cqlObjects[two]:
				st.Object, at = two, at+2
			case cqlObjects[one]:
				st.Object, at = one, at+1
			}
			if st.Object == "SCHEMA" {
				st.Object = "KEYSPACE"
			}
			if st.Object == "COLUMNFAMILY" {
				st.Object = "TABLE"
			}
			name(skipIf(at))
			if st.Object == "KEYSPACE" {
				st.Keyspace, st.Table = st.Table, ""
			}
		}
	}
	for i, t := range toks {
		if t.is("WHERE") {
			st.HasWhere = true
			st.Where = toks[i+1:]
		}
		if t.is("ALLOW") && i+1 < len(toks) && toks[i+1].is("FILTERING") {
			st.Filtering = true
		}
	}
	return st
}

// cqlParseBatch:BEGIN [UNLOGGED | COUNTER] BATCH [USING TIMESTAMP n] 语句; … APPLY BATCH
func cqlParseBatch(toks []ddbTok) (*cqlStmt, error) {
	n := len(toks)
	if n < 4 || !toks[n-1].is("BATCH") || !toks[n-2].is("APPLY") {
		return nil, apimsg.Errorf("BATCH 要以 APPLY BATCH 结尾")
	}
	at := 1
	if toks[at].is("UNLOGGED") || toks[at].is("COUNTER") || toks[at].is("LOGGED") {
		at++
	}
	if at >= n || !toks[at].is("BATCH") {
		return nil, apimsg.Errorf("BATCH 的写法不对")
	}
	at++
	if at+2 < n && toks[at].is("USING") && toks[at+1].is("TIMESTAMP") {
		at += 3
	}
	st := &cqlStmt{Verb: "BATCH"}
	var cur []ddbTok
	flush := func() error {
		if len(cur) == 0 {
			return nil
		}
		in := cqlParseToks(cur)
		switch in.Verb {
		case "INSERT", "UPDATE", "DELETE":
		default:
			return apimsg.Errorf("BATCH 里只能有 INSERT / UPDATE / DELETE")
		}
		st.Inner = append(st.Inner, in)
		cur = nil
		return nil
	}
	for _, t := range toks[at : n-2] {
		if t.kind == 'p' && t.text == ";" {
			if err := flush(); err != nil {
				return nil, err
			}
			continue
		}
		cur = append(cur, t)
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if len(st.Inner) == 0 {
		return nil, apimsg.Errorf("BATCH 里没有语句")
	}
	return st, nil
}

var cqlRank = map[string]int{"select": 0, "write": 1, "grant": 2, "ddl": 3}

// cqlCapOf:一条语句的能力。
func cqlCapOf(st *cqlStmt) string {
	switch st.Verb {
	case "SELECT", "DESCRIBE", "DESC", "LIST":
		return "select"
	case "INSERT", "UPDATE", "DELETE":
		return "write"
	case "BATCH":
		cap := "write"
		for _, in := range st.Inner {
			if c := cqlCapOf(in); cqlRank[c] > cqlRank[cap] {
				cap = c
			}
		}
		return cap
	case "TRUNCATE":
		return "ddl"
	case "GRANT", "REVOKE":
		return "grant"
	case "CREATE", "ALTER", "DROP":
		switch st.Object {
		case "ROLE", "USER":
			return "grant"
		case "":
			return "write" // 认不出的对象
		}
		return "ddl"
	}
	if c, ok := cqlClientCmds[st.Verb]; ok {
		return c
	}
	return "write"
}

// cqlVerb:动词(建删改带上对象:DROP KEYSPACE)。
func cqlVerb(st *cqlStmt) string {
	if st.Object != "" {
		return st.Verb + " " + st.Object
	}
	return st.Verb
}

// cqlUnscoped:只看文本就知道的全量操作:没有 WHERE 或带 ALLOW FILTERING 的 SELECT(全表扫描)、没有 WHERE 的
// UPDATE / DELETE、TRUNCATE;BATCH 里有一条是就是。
func cqlUnscoped(st *cqlStmt) bool {
	switch st.Verb {
	case "SELECT":
		return !st.HasWhere || st.Filtering
	case "UPDATE", "DELETE":
		return !st.HasWhere
	case "TRUNCATE":
		return true
	case "BATCH":
		for _, in := range st.Inner {
			if cqlUnscoped(in) {
				return true
			}
		}
	}
	return false
}

// cqlKeyed:WHERE 在最外层对每一个分区键列都写了等值或 IN 条件。
func cqlKeyed(where []ddbTok, pks []string) bool {
	if len(pks) == 0 {
		return false
	}
	have := map[string]bool{}
	depth := 0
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
		if n, ok := t.name(); ok && i+1 < len(where) {
			if nx := where[i+1]; (nx.kind == 'p' && nx.text == "=") || nx.is("IN") {
				if t.kind == 'w' {
					n = strings.ToLower(n) // 不带引号的标识符不分大小写
				}
				have[n] = true
			}
		}
	}
	for _, pk := range pks {
		if !have[pk] {
			return false
		}
	}
	return true
}

// CassandraHighRisk 给出要高危审批的操作:删 keyspace、改 keyspace(复制策略)、在服务器上加载代码(UDF、自定义聚合、
// 触发器)、读写客户端文件与换身份的 cqlsh 命令、认不出的命令。不需要时返回 ""。
func CassandraHighRisk(text string) string {
	st, err := cqlParse(text)
	if err != nil {
		return ""
	}
	switch v := cqlVerb(st); {
	case v == "DROP KEYSPACE", v == "ALTER KEYSPACE", v == "CREATE FUNCTION", v == "CREATE AGGREGATE", v == "CREATE TRIGGER":
		return v
	case st.Verb == "LOGIN" || st.Verb == "COPY" || st.Verb == "SOURCE" || st.Verb == "CAPTURE":
		return st.Verb
	}
	switch st.Verb {
	case "SELECT", "DESCRIBE", "DESC", "LIST", "INSERT", "UPDATE", "DELETE", "BATCH", "TRUNCATE", "GRANT", "REVOKE":
		return ""
	case "CREATE", "ALTER", "DROP":
		if (st.Verb == "CREATE" || st.Verb == "ALTER") && (st.Object == "ROLE" || st.Object == "USER") && cqlGrantsSuperuser(text) {
			return st.Verb + " " + st.Object + " SUPERUSER"
		}
		if st.Object != "" {
			return ""
		}
	}
	if _, client := cqlClientCmds[st.Verb]; client {
		return ""
	}
	return cqlVerb(st)
}

// cqlGrantsSuperuser:建 / 改角色时赋超级用户:WITH SUPERUSER = true,或旧写法 CREATE / ALTER USER … SUPERUSER。
func cqlGrantsSuperuser(text string) bool {
	toks, err := cqlTokens(text)
	if err != nil {
		return false
	}
	for i, t := range toks {
		if t.kind != 'w' || !t.is("SUPERUSER") {
			continue
		}
		if i+2 < len(toks) && toks[i+1].kind == 'p' && toks[i+1].text == "=" {
			if toks[i+2].is("true") {
				return true
			}
			continue
		}
		return true // 旧写法:SUPERUSER 单独出现
	}
	return false
}

// cqlDictText:给高危字典扫的 SQL 词。
func cqlDictText(text string) string {
	st, err := cqlParse(text)
	if err != nil {
		return ""
	}
	var words []string
	add := func(s *cqlStmt) {
		switch s.Verb {
		case "DROP", "TRUNCATE", "DELETE", "ALTER", "GRANT", "REVOKE":
			words = append(words, s.Verb)
		}
	}
	add(st)
	for _, in := range st.Inner {
		add(in)
	}
	return strings.Join(words, " ")
}

// cqlReadOnlyCmd:只读执行能放行的命令:判定为读的 CQL(cqlsh 的客户端命令不算)。
func cqlReadOnlyCmd(st *cqlStmt) bool {
	if _, client := cqlClientCmds[st.Verb]; client {
		return false
	}
	return cqlCapOf(st) == "select"
}

// ---------------------------------------------------------------- 方言

type cqlDialect struct{}

func (cqlDialect) Name() string { return "cql" }

var (
	cqlBatchStartRe = regexp.MustCompile(`(?is)^\s*BEGIN\s+((UNLOGGED|COUNTER|LOGGED)\s+)?BATCH\b`)
	cqlBatchEndRe   = regexp.MustCompile(`(?is)\bAPPLY\s+BATCH\s*$`)
)

// Split:以 ; 分开(字符串、注释里的不算);BEGIN BATCH … APPLY BATCH 并成一条。
func (cqlDialect) Split(text string) []string {
	var segs []string
	var b strings.Builder
	flush := func() {
		if s := strings.TrimSpace(b.String()); s != "" {
			segs = append(segs, s)
		}
		b.Reset()
	}
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case c == '\'' || c == '"':
			j := i + 1
			for j < len(text) {
				if text[j] == c {
					if j+1 < len(text) && text[j+1] == c {
						j += 2
						continue
					}
					break
				}
				j++
			}
			j = min(j+1, len(text))
			b.WriteString(text[i:j])
			i = j - 1
		case c == '$' && i+1 < len(text) && text[i+1] == '$':
			j := strings.Index(text[i+2:], "$$")
			end := len(text)
			if j >= 0 {
				end = i + 2 + j + 2
			}
			b.WriteString(text[i:end])
			i = end - 1
		case (c == '-' && i+1 < len(text) && text[i+1] == '-') || (c == '/' && i+1 < len(text) && text[i+1] == '/'):
			j := strings.IndexByte(text[i:], '\n')
			if j < 0 {
				j = len(text) - i
			}
			b.WriteString(text[i : i+j])
			i += j - 1
		case c == '/' && i+1 < len(text) && text[i+1] == '*':
			j := strings.Index(text[i+2:], "*/")
			end := len(text)
			if j >= 0 {
				end = i + 2 + j + 2
			}
			b.WriteString(text[i:end])
			i = end - 1
		case c == ';':
			flush()
		default:
			b.WriteByte(c)
		}
	}
	flush()
	// BATCH 并成一条
	var out []string
	for i := 0; i < len(segs); i++ {
		if cqlBatchStartRe.MatchString(segs[i]) && !cqlBatchEndRe.MatchString(segs[i]) {
			j := i
			for j+1 < len(segs) && !cqlBatchEndRe.MatchString(segs[j]) {
				j++
			}
			out = append(out, strings.Join(segs[i:j+1], ";\n"))
			i = j
			continue
		}
		out = append(out, segs[i])
	}
	return out
}

func (cqlDialect) Verb(text string) string {
	st, err := cqlParse(text)
	if err != nil {
		return ""
	}
	return cqlVerb(st)
}

// Capability:BATCH 的能力看里面的语句,判定走 StatementCapability;这里按动词给保守的答案。
func (cqlDialect) Capability(verb string) string {
	v, obj, _ := strings.Cut(verb, " ")
	return cqlCapOf(&cqlStmt{Verb: v, Object: obj})
}

// StatementCapability 实现 stmtCapabilityDialect。解析不了的按写。
func (cqlDialect) StatementCapability(text string) (string, string) {
	st, err := cqlParse(text)
	if err != nil {
		return "", "write"
	}
	return cqlVerb(st), cqlCapOf(st)
}

func (cqlDialect) IsRead(text string) bool {
	st, err := cqlParse(text)
	return err == nil && cqlReadOnlyCmd(st)
}

func (cqlDialect) UnscopedMutation(text string) bool {
	st, err := cqlParse(text)
	return err == nil && cqlUnscoped(st)
}
