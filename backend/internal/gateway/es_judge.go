package gateway

// Elasticsearch 的命令解析与判定(#263,ADR 0044)。
//
// 命令照 Kibana Dev Tools 的写法:第一行是「方法 路径[?参数]」,后面(同一行或接下来几行)是 JSON 请求体;
// _bulk / _msearch 的请求体是一行一个 JSON(NDJSON)。直接写 SELECT / SHOW / DESCRIBE 是 SQL 接口(POST /_sql)
// 的简写。一次粘贴多条时,行首是 GET / POST / PUT / DELETE / HEAD(或 SQL 的简写)且不在 JSON 里的,开始新的一条。
//
// 判定按「方法 + 路径端点 + 关键参数」查表(esClassify):
//   - 端点是路径里第一个以 _ 开头的段(_search、_doc、_delete_by_query、_security …),之前的段是索引;
//   - 同一个端点,方法决定读写(GET _mapping 读,PUT _mapping 改结构);
//   - 少数请求体决定性质:没有条件的 _delete_by_query / _update_by_query 是全量写(严格模式),带脚本的
//     (script、painless)在服务器上执行代码(高危);
//   - 表里没有的端点不当读(能力按写),也要高危审批。

import (
	"bytes"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"

	"aegisdb/internal/apimsg"
)

// esCmd 是解析好的一条命令。
type esCmd struct {
	Method string     // 大写
	Path   string     // 不带参数,以 / 开头
	Query  url.Values // 路径上的参数
	Body   []byte     // 原样的请求体(NDJSON 时是多行)
	Docs   []any      // 解析后的请求体:JSON 一份,NDJSON 每行一份
	NDJSON bool

	Index string   // 端点之前的段(逗号分隔的索引 / 别名 / 通配),没有时为 ""
	API   string   // 端点,如 "_search";没有端点时为 ""
	Rest  []string // 端点之后的段(_security/user/x → ["user", "x"])
	SQL   bool     // SELECT … 的简写
}

var esMethods = map[string]bool{"GET": true, "POST": true, "PUT": true, "DELETE": true, "HEAD": true}

var esSQLShortRe = regexp.MustCompile(`(?is)^\s*(select|show|describe|desc)\b`)

// esParse 解析一条命令。
func esParse(text string) (*esCmd, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, apimsg.Errorf("没有命令")
	}
	if esSQLShortRe.MatchString(text) {
		q := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(text), ";"))
		body, _ := json.Marshal(map[string]any{"query": q})
		c, err := esParse("POST /_sql?format=json\n" + string(body))
		if err != nil {
			return nil, err
		}
		c.SQL = true
		return c, nil
	}
	line, rest, _ := strings.Cut(text, "\n")
	line = strings.TrimSpace(line)
	// 方法 路径 [请求体的开头]
	parts := strings.Fields(line)
	if len(parts) < 2 || !esMethods[strings.ToUpper(parts[0])] {
		return nil, apimsg.Errorf("Elasticsearch 命令的写法是「方法 路径 [JSON 请求体]」,例如 GET /orders/_search")
	}
	c := &esCmd{Method: strings.ToUpper(parts[0])}
	target := parts[1]
	if i := strings.Index(line, target); i >= 0 {
		if tail := strings.TrimSpace(line[i+len(target):]); tail != "" {
			rest = tail + "\n" + rest
		}
	}
	if strings.Contains(target, "://") || strings.HasPrefix(target, "//") {
		return nil, apimsg.Errorf("路径不能带地址:%s", target)
	}
	p, q, _ := strings.Cut(target, "?")
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	// 百分号编码不收(#349):判定与脱敏按原样的段认索引与端点,服务器按解码后的认,两边会对不上
	if strings.Contains(p, "%") {
		return nil, apimsg.Errorf("路径里不能有百分号编码:%s", target)
	}
	if dec, err := url.PathUnescape(p); err != nil || strings.Contains(dec, "..") || strings.ContainsAny(dec, "\\#") {
		return nil, apimsg.Errorf("路径写法不对:%s", target)
	}
	vals, err := url.ParseQuery(q)
	if err != nil {
		return nil, apimsg.Errorf("路径上的参数写法不对:%s", q)
	}
	for k, v := range vals { // 重复的参数:判定取一个,服务器可能取另一个(#351)
		if len(v) > 1 {
			return nil, apimsg.Errorf("路径上的参数 %s 写了不止一次", k)
		}
	}
	// 请求体经 source 参数传进来时,判定只看正文就看不到它(#428):一律写在正文里
	if vals.Has("source") || vals.Has("source_content_type") {
		return nil, apimsg.Errorf("请求体请写在正文里,不收 source 参数")
	}
	c.Path, c.Query = p, vals
	segs := []string{}
	for _, s := range strings.Split(strings.Trim(p, "/"), "/") {
		if s != "" {
			segs = append(segs, s)
		}
	}
	for i, s := range segs {
		if strings.HasPrefix(s, "_") && !(i == 0 && s == "_all") { // _all 是"全部索引",不是端点
			c.API, c.Rest = s, segs[i+1:]
			c.Index = strings.Join(segs[:i], "/")
			break
		}
	}
	if c.API == "" {
		c.Index = strings.Join(segs, "/")
		if len(segs) > 1 { // /idx/x 没有端点:认不出
			c.API = "?"
		}
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return c, nil
	}
	c.Body = []byte(rest)
	c.NDJSON = c.API == "_bulk" || c.API == "_msearch" || c.API == "_msearch_template" ||
		(c.API == "_fleet" && len(c.Rest) > 0 && c.Rest[len(c.Rest)-1] == "_fleet_msearch")
	if c.NDJSON {
		var b bytes.Buffer
		for _, l := range strings.Split(rest, "\n") {
			l = strings.TrimSpace(l)
			if l == "" {
				continue
			}
			v, err := esDecode([]byte(l))
			if err != nil {
				return nil, err
			}
			c.Docs = append(c.Docs, v)
			b.WriteString(l)
			b.WriteByte('\n')
		}
		c.Body = b.Bytes()
		return c, nil
	}
	v, err := esDecode(c.Body)
	if err != nil {
		return nil, err
	}
	c.Docs = []any{v}
	return c, nil
}

// esDecode 解析一份 JSON:只能有一个值,对象里的键不能重复(服务器取哪个说不准)。
func esDecode(b []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	v, err := esDecodeValue(d)
	if err != nil {
		return nil, apimsg.Errorf("请求体不是合法的 JSON:%s", err.Error())
	}
	if _, err := d.Token(); err == nil {
		return nil, apimsg.Errorf("请求体里只能有一份 JSON")
	}
	return v, nil
}

func esDecodeValue(d *json.Decoder) (any, error) {
	t, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch x := t.(type) {
	case json.Delim:
		switch x {
		case '{':
			m := map[string]any{}
			for d.More() {
				kt, err := d.Token()
				if err != nil {
					return nil, err
				}
				k := kt.(string)
				if _, dup := m[k]; dup {
					return nil, apimsg.Errorf("对象里的键重复了:%s", k)
				}
				v, err := esDecodeValue(d)
				if err != nil {
					return nil, err
				}
				m[k] = v
			}
			_, err := d.Token()
			return m, err
		case '[':
			a := []any{}
			for d.More() {
				v, err := esDecodeValue(d)
				if err != nil {
					return nil, err
				}
				a = append(a, v)
			}
			_, err := d.Token()
			return a, err
		}
	}
	return t, nil
}

// esWalk 遍历请求体里的每个键与值;f 返回 false 时停。
func esWalk(v any, f func(k string, v any) bool) bool {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			if !f(k, e) || !esWalk(e, f) {
				return false
			}
		}
	case []any:
		for _, e := range x {
			if !esWalk(e, f) {
				return false
			}
		}
	}
	return true
}

// esReadAPIs:不管 GET 还是 POST 都是读的端点。
var esReadAPIs = map[string]bool{
	"_search": true, "_msearch": true, "_count": true, "_mget": true, "_explain": true, "_validate": true,
	"_field_caps": true, "_termvectors": true, "_mtermvectors": true, "_search_shards": true, "_knn_search": true,
	"_rank_eval": true, "_terms_enum": true, "_render": true, "_msearch_template": true, "_analyze": true,
	"_sql": true, "_eql": true, "_query": true, "_async_search": true, "_pit": true, "_resolve": true,
}

// esGetOnlyReads:GET(与 HEAD)是读、别的方法改结构的端点。
var esGetOnlyReads = map[string]string{
	"_mapping": "ddl", "_mappings": "ddl", "_settings": "ddl", "_alias": "ddl", "_aliases": "ddl",
	"_index_template": "ddl", "_component_template": "ddl", "_template": "ddl", "_data_stream": "ddl",
	"_ingest": "ddl", "_ilm": "ddl", "_slm": "ddl", "_scripts": "ddl", "_snapshot": "ddl", "_cluster": "ddl",
	"_nodes": "ddl", "_license": "ddl", "_xpack": "ddl", "_enrich": "ddl", "_transform": "ddl", "_ml": "ddl",
	"_watcher": "ddl", "_ccr": "ddl", "_rollup": "ddl", "_features": "ddl", "_migration": "ddl",
	"_tasks": "write", "_cat": "ddl", "_stats": "ddl", "_segments": "ddl", "_recovery": "ddl",
	"_shard_stores": "ddl", "_health_report": "ddl", "_info": "ddl", "_remote": "ddl", "_field_usage_stats": "ddl",
}

// esMaintenance:改索引状态或做运维的端点(POST),按结构判。
var esMaintenance = map[string]bool{
	"_refresh": true, "_flush": true, "_forcemerge": true, "_cache": true, "_open": true, "_close": true,
	"_rollover": true, "_shrink": true, "_split": true, "_clone": true, "_block": true, "_unfreeze": true,
	"_freeze": true, "_disk_usage": true, "_downsample": true,
}

// esIngestSimulate:_ingest/_simulate、_ingest/pipeline/_simulate、_ingest/pipeline/{id}/_simulate。
func esIngestSimulate(rest []string) bool {
	switch {
	case len(rest) == 1:
		return rest[0] == "_simulate"
	case len(rest) == 2:
		return rest[0] == "pipeline" && rest[1] == "_simulate"
	case len(rest) == 3:
		return rest[0] == "pipeline" && rest[2] == "_simulate"
	}
	return false
}

// esSecurityRead:安全接口里只读的那几个确切路由(GET /_security/_authenticate、GET|POST /_security/user/_has_privileges、
// GET|POST /_security/user/{用户}/_has_privileges、GET /_security/user/_privileges)。
func esSecurityRead(m string, rest []string) bool {
	switch {
	case len(rest) == 1 && rest[0] == "_authenticate":
		return m == "GET"
	case len(rest) == 2 && rest[0] == "user" && rest[1] == "_has_privileges",
		len(rest) == 3 && rest[0] == "user" && rest[2] == "_has_privileges":
		return m == "GET" || m == "POST"
	case len(rest) == 2 && rest[0] == "user" && rest[1] == "_privileges":
		return m == "GET"
	}
	return false
}

// esClassify 给出一条命令的动词与能力。动词写成「方法 端点[/子端点]」,没有端点的写成「方法 索引」。
func esClassify(c *esCmd) (verb, cap string) {
	m := c.Method
	if m == "HEAD" {
		return "HEAD " + esVerbPath(c), "select"
	}
	verb = m + " " + esVerbPath(c)
	switch {
	case c.API == "" && c.Index == "":
		if m == "GET" {
			return verb, "select" // 集群信息
		}
		return verb, "write"
	case c.API == "":
		switch m {
		case "GET":
			return verb, "select"
		case "PUT", "DELETE":
			return verb, "ddl" // 建 / 删索引
		}
		return verb, "write"
	case c.API == "_security":
		// 看自己是谁、有什么权限:读。只认确切的路由与方法(#347),别的路径上同名的段不算 ——
		// 服务器把它们当成用户 / 角色名之类的路径参数。
		if c.Index == "" && esSecurityRead(m, c.Rest) {
			return verb, "select"
		}
		return verb, "grant"
	case esReadAPIs[c.API]:
		// 只有 GET / POST / HEAD 是读;DELETE 之类是删搜索上下文、异步结果、游标(#351)
		if m != "GET" && m != "POST" && m != "HEAD" {
			return verb, "write"
		}
		return verb, "select"
	case c.API == "_doc" || c.API == "_source":
		if m == "GET" {
			return verb, "select"
		}
		return verb, "write"
	case c.API == "_create" || c.API == "_update" || c.API == "_bulk" || c.API == "_update_by_query" ||
		c.API == "_delete_by_query" || c.API == "_reindex":
		return verb, "write"
	case c.API == "_ingest" && (m == "GET" || m == "POST") && esIngestSimulate(c.Rest): // 只认确切的形状(#351)
		return verb, "select"
	case esMaintenance[c.API]:
		return verb, "ddl"
	}
	if cap, ok := esGetOnlyReads[c.API]; ok {
		if m == "GET" {
			return verb, "select"
		}
		if c.API == "_cluster" && len(c.Rest) > 1 && c.Rest[0] == "allocation" && c.Rest[1] == "explain" {
			return verb, "select"
		}
		return verb, cap
	}
	return verb, "write" // 认不出的端点不当读
}

// esVerbPath:动词里的路径部分:端点与它的子端点(不含 id 一类的取值),没有端点时是 "索引"。
func esVerbPath(c *esCmd) string {
	switch c.API {
	case "":
		if c.Index == "" {
			return "/"
		}
		return "索引"
	case "?":
		return "?"
	}
	v := c.API
	switch c.API {
	case "_security", "_cluster", "_nodes", "_ingest", "_cat", "_snapshot", "_ml", "_transform", "_tasks", "_sql",
		"_ilm", "_slm", "_license", "_xpack", "_search", "_eql", "_async_search", "_query", "_cache", "_enrich":
		for _, r := range c.Rest {
			if r == "" {
				continue
			}
			if strings.HasPrefix(r, "_") || esKnownSub[r] { // id、名字之类的取值不进动词
				v += "/" + r
			}
		}
	}
	return v
}

// esKnownSub:动词里保留的子端点名。
var esKnownSub = map[string]bool{
	"user": true, "role": true, "role_mapping": true, "api_key": true, "privilege": true, "service": true,
	"settings": true, "health": true, "state": true, "stats": true, "reroute": true, "allocation": true,
	"explain": true, "pipeline": true, "indices": true, "aliases": true, "shards": true, "nodes": true,
	"translate": true, "close": true, "scroll": true, "search": true, "async": true, "policy": true,
	"hot_threads": true, "reload_secure_settings": true, "usage": true, "info": true, "clear": true,
	"restore": true, "anomaly_detectors": true, "datafeeds": true, "trained_models": true,
}

// esScripted:请求体里有在服务器上执行的脚本(script、带 painless 的运行时字段等)。键名里带 script 的一律算
// (minimum_should_match_script、script_fields …);wrapper 查询把整段查询 base64 编码,里面是什么看不到,
// 也按脚本算(#428)。
func esScripted(c *esCmd) bool {
	found := false
	for _, d := range c.Docs {
		esWalk(d, func(k string, v any) bool {
			lk := strings.ToLower(k)
			if strings.Contains(lk, "script") || lk == "bucket_selector" || lk == "wrapper" {
				found = true
			}
			return !found
		})
	}
	return found
}

// esWildIndex:索引写的是通配、_all 或多个索引。
func esWildIndex(idx string) bool {
	return idx == "_all" || idx == "*" || strings.ContainsAny(idx, "*,")
}

// esUnscoped:没有条件的全量写:_delete_by_query / _update_by_query 没写 query(或 match_all),路径上也没有 q;
// 删多个索引(通配、_all)。
func esUnscoped(c *esCmd) bool {
	if c.API == "" && c.Method == "DELETE" && c.Index != "" && esWildIndex(c.Index) {
		return true
	}
	if c.API != "_delete_by_query" && c.API != "_update_by_query" {
		return false
	}
	if q := strings.TrimSpace(c.Query.Get("q")); q != "" {
		return q == "*" || q == "*:*" // 匹配所有文档的 q 也是不带条件(#351)
	}
	if len(c.Docs) == 0 {
		return true
	}
	body, ok := c.Docs[0].(map[string]any)
	if !ok {
		return true
	}
	q, ok := body["query"].(map[string]any)
	if !ok || len(q) == 0 {
		return true
	}
	if _, all := q["match_all"]; all && len(q) == 1 {
		return true
	}
	if b, ok := q["bool"].(map[string]any); ok && len(q) == 1 && len(b) == 0 { // 空的 bool 匹配所有文档
		return true
	}
	return false
}

// ElasticsearchHighRisk 给出一条命令里需要高危审批的操作:服务器上的脚本、删多个索引、改集群设置 / 节点 /
// 快照与恢复 / 许可、改安全配置、从远端集群搬数据、停别的任务、认不出的端点。不需要时返回 ""。
func ElasticsearchHighRisk(text string) string {
	c, err := esParse(text)
	if err != nil {
		return ""
	}
	verb, cap := esClassify(c)
	switch {
	case esScripted(c):
		return "script"
	case c.API == "" && c.Method == "DELETE" && esWildIndex(c.Index):
		return "DELETE " + c.Index
	case c.API == "_data_stream" && c.Method == "DELETE" && (len(c.Rest) == 0 || esWildIndex(c.Rest[0])):
		return "DELETE _data_stream/" + strings.Join(c.Rest, "/")
	case cap == "select":
		return ""
	case c.API == "_cluster" || c.API == "_nodes" || c.API == "_snapshot" || c.API == "_slm" || c.API == "_license" ||
		c.API == "_xpack" || c.API == "_security" || c.API == "_scripts" || c.API == "_tasks" || c.API == "_features":
		return verb
	case c.API == "_reindex":
		if len(c.Docs) > 0 {
			if b, ok := c.Docs[0].(map[string]any); ok {
				if src, ok := b["source"].(map[string]any); ok && src["remote"] != nil {
					return "_reindex remote"
				}
			}
		}
		return ""
	}
	if _, known := esGetOnlyReads[c.API]; known || c.API == "" || esMaintenance[c.API] || esReadAPIs[c.API] {
		return ""
	}
	switch c.API {
	case "_doc", "_source", "_create", "_update", "_bulk", "_update_by_query", "_delete_by_query", "_ingest":
		return ""
	}
	return verb // 认不出的端点
}

// esDictWord:给高危字典扫的 SQL 词。
func esDictWord(c *esCmd) string {
	switch {
	case c.API == "" && c.Method == "DELETE" && c.Index != "":
		return "DROP"
	case c.API == "_delete_by_query", c.API == "_doc" && c.Method == "DELETE":
		return "DELETE"
	case c.API == "_bulk":
		for _, d := range c.Docs {
			if m, ok := d.(map[string]any); ok && m["delete"] != nil {
				return "DELETE"
			}
		}
	case (c.API == "_mapping" || c.API == "_mappings" || c.API == "_settings") && c.Method != "GET":
		return "ALTER"
	case c.API == "_close":
		return "ALTER"
	case c.API == "_cluster" && c.Method == "PUT":
		return "ALTER"
	case c.API == "_security" && c.Method == "DELETE":
		return "REVOKE"
	case c.API == "_security" && (c.Method == "PUT" || c.Method == "POST"):
		if len(c.Rest) > 0 && !strings.HasPrefix(c.Rest[0], "_") {
			return "GRANT"
		}
	}
	return ""
}

func esDictText(text string) string {
	c, err := esParse(text)
	if err != nil {
		return ""
	}
	return esDictWord(c)
}

// esReadOnlyCmd:只读执行能放行的命令:判定为读。SQL 接口只放行查询(服务器本来也只能查)。
func esReadOnlyCmd(c *esCmd) bool {
	_, cap := esClassify(c)
	return cap == "select"
}

// esReferencedNames:一条命令涉及的"表"(小写):路径里的索引(逗号分开)与 SQL 里的字样。
func esReferencedNames(c *esCmd) map[string]bool {
	out := map[string]bool{}
	for _, i := range strings.Split(c.Index, ",") {
		if i = strings.ToLower(strings.TrimSpace(i)); i != "" {
			out[i] = true
		}
	}
	if c.API == "_sql" && len(c.Docs) > 0 {
		if m, ok := c.Docs[0].(map[string]any); ok {
			if q, ok := m["query"].(string); ok {
				for t := range referencedTables(blankStringLiterals(q)) {
					out[t] = true
				}
			}
		}
	}
	// 目标写在请求体里的(#349):ES|QL 的 FROM、多重搜索每段的头行、批量取文档的 _index
	addIdx := func(v any) {
		switch x := v.(type) {
		case string:
			for _, i := range strings.Split(x, ",") {
				if i = strings.ToLower(strings.TrimSpace(i)); i != "" {
					out[i] = true
				}
			}
		case []any:
			for _, e := range x {
				if s, ok := e.(string); ok {
					out[strings.ToLower(strings.TrimSpace(s))] = true
				}
			}
		}
	}
	switch c.API {
	case "_query":
		if len(c.Docs) > 0 {
			if m, ok := c.Docs[0].(map[string]any); ok {
				if q, ok := m["query"].(string); ok {
					if mm := esqlFromRe.FindStringSubmatch(q); mm != nil {
						addIdx(mm[1])
					}
				}
			}
		}
	case "_msearch":
		for _, d := range c.Docs {
			if m, ok := d.(map[string]any); ok {
				addIdx(m["index"])
			}
		}
	case "_mget":
		for _, d := range c.Docs {
			if m, ok := d.(map[string]any); ok {
				if docs, ok := m["docs"].([]any); ok {
					for _, e := range docs {
						if dm, ok := e.(map[string]any); ok {
							addIdx(dm["_index"])
						}
					}
				}
			}
		}
	}
	return out
}

// esqlFromRe:ES|QL 的 FROM 源(逗号分隔,到 METADATA 或管道符为止)。
var esqlFromRe = regexp.MustCompile(`(?is)^\s*from\s+(.+?)(?:\s+metadata\b[^|]*)?\s*(?:\||$)`)

// ---------------------------------------------------------------- 方言

type esDialect struct{}

func (esDialect) Name() string { return "elasticsearch" }

// esCommandStartRe:一行是一条命令的开头。
var esCommandStartRe = regexp.MustCompile(`(?i)^\s*(GET|POST|PUT|DELETE|HEAD)\s+\S`)

// Split:行首是方法(或 SQL 的简写)且不在 JSON 里的行开始新的一条。SQL 的简写一条到 ; 或下一条命令为止。
func (esDialect) Split(text string) []string {
	var out []string
	var b strings.Builder
	depth := 0
	inStr := false
	sql := false
	flush := func() {
		if s := strings.TrimSpace(b.String()); s != "" {
			out = append(out, s)
		}
		b.Reset()
		sql = false
	}
	for _, line := range strings.Split(text, "\n") {
		if depth == 0 && !inStr && (esCommandStartRe.MatchString(line) || esSQLShortRe.MatchString(line)) {
			flush()
			sql = esSQLShortRe.MatchString(line)
		}
		if b.Len() == 0 && strings.TrimSpace(line) == "" {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
		for i := 0; i < len(line); i++ {
			ch := line[i]
			switch {
			case inStr:
				if ch == '\\' {
					i++
				} else if ch == '"' {
					inStr = false
				}
			case ch == '"' && !sql:
				inStr = true
			case (ch == '{' || ch == '[') && !sql:
				depth++
			case (ch == '}' || ch == ']') && !sql && depth > 0:
				depth--
			}
		}
		if sql && strings.HasSuffix(strings.TrimSpace(line), ";") {
			flush()
		}
	}
	flush()
	return out
}

func (esDialect) Verb(text string) string {
	c, err := esParse(text)
	if err != nil {
		return ""
	}
	v, _ := esClassify(c)
	return v
}

// Capability:动词不含请求体与取值,推不回完整的能力;判定走 StatementCapability。这里只给保守的答案:
// 以 GET / HEAD 开头的动词按 esClassify 的读端点认,别的按写。
func (esDialect) Capability(verb string) string {
	m, p, _ := strings.Cut(verb, " ")
	c := &esCmd{Method: m}
	switch {
	case p == "/":
	case p == "索引":
		c.Index = "x"
	case p == "?" || p == "":
		return "write"
	default:
		segs := strings.Split(p, "/")
		c.API, c.Rest = segs[0], segs[1:]
	}
	_, cap := esClassify(c)
	return cap
}

// StatementCapability 实现 stmtCapabilityDialect。
func (esDialect) StatementCapability(text string) (string, string) {
	c, err := esParse(text)
	if err != nil {
		return "", "write"
	}
	return esClassify(c)
}

func (d esDialect) IsRead(text string) bool {
	c, err := esParse(text)
	if err != nil {
		return false
	}
	_, cap := esClassify(c)
	return cap == "select"
}

func (esDialect) UnscopedMutation(text string) bool {
	c, err := esParse(text)
	return err == nil && esUnscoped(c)
}
