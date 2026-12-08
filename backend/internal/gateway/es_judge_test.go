package gateway

import (
	"slices"
	"strings"
	"testing"

	"aegisdb/internal/model"
)

const esEngine = "Elasticsearch"

// 判定(#263):读 / 写 / 结构 / 权限、无条件的按查询写与删多个索引(严格模式)、高危(脚本、集群 / 快照 /
// 安全配置、远端搬数据、停任务、认不出的端点)、解析不了的命令(最严)。
func TestES_Judgement(t *testing.T) {
	prod := NewRiskEngine(&fakeStore{caps: map[string]string{
		"select|prod": model.LevelAllow, "write|prod": model.LevelDeny,
		"ddl|prod": model.LevelDeny, "grant|prod": model.LevelDeny,
	}, strict: true})
	dev := NewRiskEngine(&fakeStore{strict: true})

	cases := []struct {
		cmd, cap  string
		prod, dev string
	}{
		// 读
		{`GET /orders/_search`, "select", "allow", "allow"},
		{"POST /orders/_search\n{\"query\": {\"match\": {\"name\": \"zhang\"}}, \"size\": 5}", "select", "allow", "allow"},
		{`POST orders/_search {"query": {"term": {"status": "_delete_by_query"}}}`, "select", "allow", "allow"},
		{`GET /orders/_doc/1`, "select", "allow", "allow"},
		{`GET /orders/_count`, "select", "allow", "allow"},
		{`GET /orders/_mapping`, "select", "allow", "allow"},
		{`GET /orders`, "select", "allow", "allow"},
		{`GET /`, "select", "allow", "allow"},
		{`HEAD /orders`, "select", "allow", "allow"},
		{`GET /_cat/indices?v`, "select", "allow", "allow"},
		{`GET /_cluster/health`, "select", "allow", "allow"},
		{`GET /_nodes/stats`, "select", "allow", "allow"},
		{`GET /_security/_authenticate`, "select", "allow", "allow"},
		{"GET /_msearch\n{\"index\": \"orders\"}\n{\"query\": {\"match_all\": {}}}", "select", "allow", "allow"},
		{`POST /_sql?format=txt {"query": "SELECT name FROM orders"}`, "select", "allow", "allow"},
		{`SELECT name FROM orders WHERE amount > 1`, "select", "allow", "allow"},
		{`POST /_search/scroll {"scroll": "1m", "scroll_id": "x"}`, "select", "allow", "allow"},
		{`POST /_ingest/pipeline/p/_simulate {"docs": []}`, "select", "allow", "allow"},
		{`POST /_cluster/allocation/explain`, "select", "allow", "allow"},
		// 写
		{`PUT /orders/_doc/1 {"name": "zhang"}`, "write", "deny", "allow"},
		{`POST /orders/_doc {"name": "li"}`, "write", "deny", "allow"},
		{`DELETE /orders/_doc/1`, "write", "deny", "allow"},
		{`POST /orders/_update/1 {"doc": {"name": "x"}}`, "write", "deny", "allow"},
		{"POST /_bulk\n{\"index\": {\"_index\": \"orders\"}}\n{\"name\": \"a\"}", "write", "deny", "allow"},
		{`POST /orders/_delete_by_query {"query": {"term": {"status": "old"}}}`, "write", "deny", "allow"},
		{`POST /orders/_update_by_query?q=status:old`, "write", "deny", "allow"},
		{`POST /_reindex {"source": {"index": "a"}, "dest": {"index": "b"}}`, "write", "deny", "allow"},
		// 全量写:严格模式
		{`POST /orders/_delete_by_query {"query": {"match_all": {}}}`, "write", "deny", "approve"},
		{`POST /orders/_delete_by_query`, "write", "deny", "approve"},
		{`POST /orders/_update_by_query {"conflicts": "proceed"}`, "write", "deny", "approve"},
		// 结构
		{`PUT /orders {"mappings": {"properties": {"name": {"type": "keyword"}}}}`, "ddl", "deny", "allow"},
		{`DELETE /orders`, "ddl", "deny", "allow"},
		{`PUT /orders/_mapping {"properties": {"x": {"type": "long"}}}`, "ddl", "deny", "allow"},
		{`PUT /orders/_settings {"index": {"number_of_replicas": 0}}`, "ddl", "deny", "allow"},
		{`POST /orders/_close`, "ddl", "deny", "allow"},
		{`POST /orders/_forcemerge`, "ddl", "deny", "allow"},
		{`POST /_aliases {"actions": []}`, "ddl", "deny", "allow"},
		// 删多个索引:严格模式 + 高危
		{`DELETE /orders-*`, "ddl", "deny", "approve"},
		{`DELETE /_all`, "ddl", "deny", "approve"},
		{`DELETE /a,b`, "ddl", "deny", "approve"},
		// 权限
		{`PUT /_security/user/app {"password": "x", "roles": ["r"]}`, "grant", "deny", "approve"},
		{`GET /_security/user`, "grant", "deny", "approve"},
		{`DELETE /_security/role/r`, "grant", "deny", "approve"},
		// 高危:脚本、集群设置、快照恢复、远端搬数据、停任务
		{`POST /orders/_update_by_query {"query": {"term": {"a": 1}}, "script": {"source": "ctx._source.n++"}}`, "write", "deny", "approve"},
		{`POST /orders/_search {"script_fields": {"x": {"script": "doc['a'].value * 2"}}}`, "select", "approve", "approve"},
		{`PUT /_cluster/settings {"persistent": {}}`, "ddl", "deny", "approve"},
		{`POST /_snapshot/repo/snap/_restore`, "ddl", "deny", "approve"},
		{`POST /_reindex {"source": {"remote": {"host": "http://other:9200"}, "index": "a"}, "dest": {"index": "b"}}`, "write", "deny", "approve"},
		{`POST /_tasks/n:1/_cancel`, "write", "deny", "approve"},
		// 认不出的端点、解析不了的命令:不当读
		{`GET /_newthing/x`, "write", "deny", "approve"},
		{`POST /orders/_whatever`, "write", "deny", "approve"},
		{`GET /orders/x`, "write", "deny", "approve"}, // 没有端点又多一段:认不出
		{`FETCH /orders`, "write", "deny", "allow"},
		{`POST /orders/_search {"a": 1, "a": 2}`, "write", "deny", "allow"},
		{`POST /orders/_search {"a": `, "write", "deny", "allow"},
		{`GET http://other:9200/_search`, "write", "deny", "allow"},
		{`GET /orders/../_security/user`, "write", "deny", "allow"},
	}
	for _, c := range cases {
		if got := StatementCapability(esEngine, c.cmd); got != c.cap {
			t.Errorf("%s: 能力 %s,应为 %s", c.cmd, got, c.cap)
		}
		if v := prod.EvaluateFor([]int64{1}, esEngine, "PROD", c.cmd); v.Action != c.prod {
			t.Errorf("生产 %s: %s(%s),应为 %s", c.cmd, v.Action, v.Rule, c.prod)
		}
		if v := dev.EvaluateFor([]int64{1}, esEngine, "DEV", c.cmd); v.Action != c.dev {
			t.Errorf("开发 %s: %s(%s),应为 %s", c.cmd, v.Action, v.Rule, c.dev)
		}
	}
}

func TestES_HighRiskAndDict(t *testing.T) {
	for cmd, op := range map[string]string{
		`DELETE /logs-*`:            "DELETE logs-*",
		`PUT /_cluster/settings {}`: "PUT _cluster/settings",
		`POST /o/_search {"aggs": {"s": {"scripted_metric": {}}}}`: "script",
		`GET /_unknown`:  "GET _unknown",
		`GET /o/_search`: "",
		`DELETE /o`:      "",
		`POST /o/_delete_by_query {"query": {"match_all": {}}}`: "",
	} {
		if got := ElasticsearchHighRisk(cmd); got != op {
			t.Errorf("ElasticsearchHighRisk(%s) = %q,应为 %q", cmd, got, op)
		}
	}
	v := NewRiskEngine(&fakeStore{strict: true}).EvaluateFor([]int64{1}, esEngine, "DEV", `GET /_unknown`)
	if v.Ref == nil || v.Ref.Code != model.RuleESHighRisk {
		t.Fatalf("规则: %+v", v)
	}
	for cmd, w := range map[string]string{
		`DELETE /o`: "DROP", `POST /o/_delete_by_query {"query": {"term": {"a": 1}}}`: "DELETE", `DELETE /o/_doc/1`: "DELETE",
		"POST /_bulk\n{\"delete\": {\"_index\": \"o\", \"_id\": \"1\"}}": "DELETE",
		`PUT /o/_mapping {}`: "ALTER", `POST /o/_close`: "ALTER", `PUT /_security/user/u {}`: "GRANT",
		`DELETE /_security/user/u`: "REVOKE", `GET /o/_search`: "",
	} {
		if got := esDictText(cmd); got != w {
			t.Errorf("esDictText(%s) = %q,应为 %q", cmd, got, w)
		}
	}
}

func TestES_Parse(t *testing.T) {
	c, err := esParse("POST orders/_search?size=1&q=a:b\n{\"query\": {\"match_all\": {}}}")
	if err != nil || c.Method != "POST" || c.Path != "/orders/_search" || c.Index != "orders" || c.API != "_search" ||
		c.Query.Get("size") != "1" || len(c.Docs) != 1 {
		t.Fatalf("%+v %v", c, err)
	}
	if c, err = esParse(`GET /_security/user/app`); err != nil || c.API != "_security" || !slices.Equal(c.Rest, []string{"user", "app"}) {
		t.Fatalf("%+v %v", c, err)
	}
	if v := (esDialect{}).Verb(`PUT /_security/user/app {}`); v != "PUT _security/user" {
		t.Fatalf("动词不含取值: %s", v)
	}
	if c, err = esParse("select * from orders;"); err != nil || !c.SQL || c.API != "_sql" || !strings.Contains(string(c.Body), `"select * from orders"`) {
		t.Fatalf("SQL 简写: %+v %v", c, err)
	}
	if c, err = esParse("POST /_bulk\n{\"index\": {}}\n{\"a\": 1}\n\n"); err != nil || !c.NDJSON || len(c.Docs) != 2 || string(c.Body) != "{\"index\": {}}\n{\"a\": 1}\n" {
		t.Fatalf("NDJSON: %+v %v", c, err)
	}
	for _, bad := range []string{"", "GET", "orders/_search", `GET /a/../b`, "GET //evil.example/x", `POST /a/_search {"x": 1} {"y": 2}`, "POST /_bulk\n{\"a\": 1}\nnot json"} {
		if _, err := esParse(bad); err == nil {
			t.Errorf("%q: 应报错", bad)
		}
	}
}

func TestES_Split(t *testing.T) {
	in := "GET /a/_search\n{\n  \"query\": {\"match\": {\"t\": \"POST /x\"}}\n}\n\nPOST /b/_doc {\"x\": 1}\nSELECT * FROM a;\nDELETE /c"
	want := []string{
		"GET /a/_search\n{\n  \"query\": {\"match\": {\"t\": \"POST /x\"}}\n}",
		"POST /b/_doc {\"x\": 1}",
		"SELECT * FROM a;",
		"DELETE /c",
	}
	if got := (esDialect{}).Split(in); !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
	// JSON 里以方法开头的行不切
	if got := (esDialect{}).Split("POST /a/_search\n{\"q\": \"x\n\"}"); len(got) != 1 {
		t.Fatalf("%q", got)
	}
}

func TestES_ReadOnly(t *testing.T) {
	for cmd, ok := range map[string]bool{
		`GET /o/_search`: true, `SELECT 1`: true, `GET /_cat/indices`: true, `PUT /o/_doc/1 {}`: false,
		`POST /o/_delete_by_query`: false, `DELETE /o`: false, `GET /_newthing`: false, `GET /_security/user`: false,
	} {
		c, err := esParse(cmd)
		if err != nil {
			t.Fatal(err)
		}
		if got := esReadOnlyCmd(c); got != ok {
			t.Errorf("只读 %s: %v", cmd, got)
		}
	}
	if !ReadOnlyStatements(esEngine, "GET /a/_search\nGET /b/_count") || ReadOnlyStatements(esEngine, "GET /a/_search\nDELETE /a") {
		t.Error("ReadOnlyStatements")
	}
}

func TestES_Results(t *testing.T) {
	run := func(cmd, body string) RunResult {
		t.Helper()
		c, err := esParse(cmd)
		if err != nil {
			t.Fatal(err)
		}
		v, err := esDecodeOrdered([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		return esResult(c, v, 100)
	}
	rows := func(r RunResult) []string {
		var out []string
		for row := range r.Rows {
			out = append(out, strings.Join(row, "|"))
		}
		return out
	}
	r := run(`GET /o/_search`, `{"took": 3, "hits": {"total": {"value": 2, "relation": "eq"}, "hits": [
		{"_index": "o", "_id": "1", "_score": 1.0, "_source": {"name": "a", "addr": {"city": "bj"}}},
		{"_index": "o", "_id": "2", "_score": 1.0, "_source": {"name": "b", "n": 5}}]}}`)
	if !slices.Equal(r.Columns, []string{"_index", "_id", "_score", "name", "addr", "n"}) ||
		!slices.Equal(rows(r), []string{`o|1|1.0|a|{"city":"bj"}|`, `o|2|1.0|b||5`}) || !strings.Contains(r.Notice, "命中 2 条") {
		t.Fatalf("搜索: %q %q %s", r.Columns, rows(r), r.Notice)
	}
	r = run(`POST /o/_search {"size": 0}`, `{"hits": {"total": {"value": 9, "relation": "eq"}, "hits": []},
		"aggregations": {"by": {"buckets": [{"key": "x", "doc_count": 3, "s": {"value": 7.5}}]}, "avg": {"value": 2}}}`)
	if !slices.Equal(r.Columns, []string{"aggregation", "key", "doc_count", "s", "value"}) ||
		!slices.Equal(rows(r), []string{"by|x|3|7.5|", "avg|||" + "|2"}) {
		t.Fatalf("聚合: %q %q", r.Columns, rows(r))
	}
	r = run(`SELECT a, b FROM o`, `{"columns": [{"name": "a", "type": "text"}, {"name": "b", "type": "long"}], "rows": [["x", 1], [null, 2]], "cursor": "c1"}`)
	if !slices.Equal(r.Columns, []string{"a", "b"}) || !slices.Equal(rows(r), []string{"x|1", "null|2"}) || !strings.Contains(r.Notice, "c1") {
		t.Fatalf("SQL: %q %q %s", r.Columns, rows(r), r.Notice)
	}
	r = run(`PUT /o/_doc/1 {}`, `{"_index": "o", "_id": "1", "result": "created"}`)
	if r.Affected != 1 || len(r.Columns) != 0 {
		t.Fatalf("写: %+v", r)
	}
	r = run(`POST /o/_delete_by_query {"query": {"term": {"a": 1}}}`, `{"total": 4, "deleted": 4, "version_conflicts": 0, "failures": []}`)
	if r.Affected != 4 {
		t.Fatalf("按查询删: %+v", r)
	}
	r = run("POST /_bulk\n{\"index\": {\"_index\": \"o\"}}\n{\"a\": 1}", `{"errors": true, "items": [{"index": {"result": "created"}}, {"index": {"error": {"type": "x"}}}]}`)
	if r.Affected != 1 || !strings.Contains(r.Notice, "1 条失败") {
		t.Fatalf("bulk: %+v", r)
	}
	r = run(`GET /_cat/indices`, `[{"index": "o", "docs.count": "2"}, {"index": "p", "docs.count": "0"}]`)
	if !slices.Equal(r.Columns, []string{"index", "docs.count"}) || len(rows(r)) != 2 {
		t.Fatalf("cat: %+v", r)
	}
	r = run(`GET /_cluster/health`, `{"cluster_name": "c", "status": "green", "nodes": {"a": 1}}`)
	if !slices.Equal(r.Columns, []string{"field", "value"}) || !slices.Equal(rows(r), []string{"cluster_name|c", "status|green", `nodes|{"a":1}`}) {
		t.Fatalf("对象: %q", rows(r))
	}
}

// 打码补充:嵌套字段、带点号的列、field / value、聚合与脚本字段里引用的敏感字段;按索引限定。
func TestES_Mask(t *testing.T) {
	rules := []SensitiveRule{{Table: "users", Column: "phone", Style: MaskFull}}
	full := func(s string) string { return MaskValue(s, MaskFull) }
	type tc struct {
		cmd   string
		cols  []string
		data  [][]string
		want  [][]string
		names []string
	}
	for _, c := range []tc{
		{`GET /users/_search`, []string{"_index", "_id", "name", "contact"}, [][]string{{"users", "1", "a", `{"phone":"138"}`}, {"users", "2", "b", `{"email":"x"}`}},
			[][]string{{"users", "1", "a", full(`{"phone":"138"}`)}, {"users", "2", "b", `{"email":"x"}`}}, []string{"contact"}},
		{`POST /users/_search {"size": 0, "aggs": {"p": {"terms": {"field": "phone.keyword"}}}}`, []string{"aggregation", "key", "doc_count"},
			[][]string{{"p", "138", "1"}}, [][]string{{"p", full("138"), "1"}}, []string{"key"}},
		{`POST /users/_search {"script_fields": {"tel": {"script": "doc['phone'].value"}}}`, []string{"_index", "_id", "tel"},
			[][]string{{"users", "1", "138"}}, [][]string{{"users", "1", full("138")}}, []string{"tel"}},
		{`GET /users/_search`, []string{"_index", "contact.phone"}, [][]string{{"users", "138"}}, [][]string{{"users", full("138")}}, []string{"contact.phone"}},
		{`GET /orders/_search`, []string{"_index", "contact"}, [][]string{{"orders", `{"phone":"1"}`}}, [][]string{{"orders", `{"phone":"1"}`}}, nil},
	} {
		names := esMask(c.cmd, c.cols, c.data, rules, nil)
		if !slices.EqualFunc(c.data, c.want, slices.Equal) || !slices.Equal(names, c.names) {
			t.Errorf("%s: %q %q,应为 %q %q", c.cmd, c.data, names, c.want, c.names)
		}
	}
}

// 安全接口只认确切的只读路由与方法(#347):同名的段出现在别的位置时是用户 / 角色名之类的路径参数,按授权判。
func TestES_SecurityReadRoutesAreExact(t *testing.T) {
	for cmd, want := range map[string]string{
		`GET /_security/_authenticate`:                                  "select",
		`GET /_security/user/_has_privileges {"cluster": ["monitor"]}`:  "select",
		`POST /_security/user/_has_privileges {"cluster": ["monitor"]}`: "select",
		`POST /_security/user/app/_has_privileges {"cluster": ["all"]}`: "select",
		`GET /_security/user/_privileges`:                               "select",
		`POST /_security/_authenticate`:                                 "grant",
		`POST /_security/user/_privileges {"password": "x123456"}`:      "grant",
		`POST /_security/user/_authenticate {"password": "x123456"}`:    "grant",
		`PUT /_security/user/_privileges {"password": "x123456"}`:       "grant",
		`POST /_security/role/_privileges {"cluster": ["all"]}`:         "grant",
		`POST /_security/role_mapping/_has_privileges {"roles": ["x"]}`: "grant",
		`DELETE /_security/user/app/_has_privileges`:                    "grant",
		`POST /_security/user/a/b/_has_privileges {}`:                   "grant",
	} {
		if got := StatementCapability("Elasticsearch", cmd); got != want {
			t.Errorf("%s:能力 %s,应为 %s", cmd, got, want)
		}
	}
}

// 判定按方法与参数收紧(#351)。
func TestES_MethodAndParamTightening(t *testing.T) {
	for cmd, want := range map[string]string{
		`DELETE /_search/scroll/_all`:                        "write",
		`DELETE /_async_search/abc`:                          "write",
		`DELETE /_pit {"id": "x"}`:                           "write",
		`PUT /_query/async/abc`:                              "write",
		`GET /o/_search`:                                     "select",
		`POST /o/_search {}`:                                 "select",
		`POST /_ingest/pipeline/_simulate {"docs": []}`:      "select",
		`POST /_ingest/pipeline/p/_simulate {"docs": []}`:    "select",
		`GET /_ingest/_simulate`:                             "select",
		`PUT /_ingest/pipeline/_simulate {"processors": []}`: "ddl",
		`DELETE /_ingest/pipeline/_simulate`:                 "ddl",
		`POST /_ingest/pipeline/a/b/_simulate {}`:            "ddl",
	} {
		if got := StatementCapability("Elasticsearch", cmd); got != want {
			t.Errorf("%s:能力 %s,应为 %s", cmd, got, want)
		}
	}
	if _, err := esParse(`POST /o/_delete_by_query?q=id:1&q=*`); err == nil {
		t.Error("重复的参数应被拒")
	}
	strict := NewRiskEngine(&fakeStore{strict: true})
	for cmd, unscoped := range map[string]bool{
		`POST /o/_delete_by_query?q=*`:                           true,
		`POST /o/_delete_by_query?q=*:*`:                         true,
		`POST /o/_delete_by_query {"query": {"bool": {}}}`:       true,
		`POST /o/_delete_by_query?q=status:old`:                  false,
		`POST /o/_delete_by_query {"query": {"term": {"a": 1}}}`: false,
	} {
		v := strict.EvaluateFor([]int64{1}, "Elasticsearch", "DEV", cmd)
		if got := v.Action == ActionApprove; got != unscoped {
			t.Errorf("%s:严格模式 %s(%s),不带条件应为 %v", cmd, v.Action, v.Rule, unscoped)
		}
	}
}
