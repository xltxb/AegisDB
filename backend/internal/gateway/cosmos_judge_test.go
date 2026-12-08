package gateway

import (
	"slices"
	"testing"

	"aegisdb/internal/model"
)

const cosmosEngine = "Azure Cosmos DB"

// 判定(#283):查询与操作的读 / 写 / 结构、只看文本就知道的跨分区查询(严格模式)、高危(删容器、改吞吐量、
// 认不出的操作)、解析不了的命令(最严)。有 WHERE 的查询是不是跨分区要看分区键,见集成测试里的 EvaluateConn。
func TestCosmos_Judgement(t *testing.T) {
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
		{`SELECT * FROM orders o WHERE o.userId = 'u1'`, "select", "allow", "allow"},
		{`select o.name from orders o where o.userId = 'u1' and o.amount > 1;`, "select", "allow", "allow"},
		{`SELECT * FROM orders o WHERE o.note = 'DeleteContainer' AND o.userId = 'u1'`, "select", "allow", "allow"},
		{`ReadItem {"container": "orders", "id": "1", "partitionKey": "u1"}`, "select", "allow", "allow"},
		{`ListContainers`, "select", "allow", "allow"},
		{`ReadContainer {"container": "orders"}`, "select", "allow", "allow"},
		// 跨分区查询:严格模式(读也要审批)
		{`SELECT * FROM orders`, "select", "approve", "approve"},
		{`SELECT VALUE COUNT(1) FROM orders o`, "select", "approve", "approve"},
		// 写
		{`CreateItem {"container": "orders", "partitionKey": "u1", "item": {"id": "9", "userId": "u1"}}`, "write", "deny", "allow"},
		{`UpsertItem {"container": "orders", "partitionKey": "u1", "item": {"id": "9", "userId": "u1"}}`, "write", "deny", "allow"},
		{`PatchItem {"container": "orders", "id": "1", "partitionKey": "u1", "operations": [{"op": "set", "path": "/a", "value": 1}]}`, "write", "deny", "allow"},
		{`DeleteItem {"container": "orders", "id": "1", "partitionKey": "u1"}`, "write", "deny", "allow"},
		// 结构
		{`CreateContainer {"container": "t", "partitionKey": "/k"}`, "ddl", "deny", "allow"},
		{`ReplaceContainer {"container": "t", "defaultTtl": 60}`, "ddl", "deny", "allow"},
		// 高危:删容器、改吞吐量
		{`DeleteContainer {"container": "orders"}`, "ddl", "deny", "approve"},
		{`ReplaceThroughput {"container": "orders", "throughput": 10000}`, "ddl", "deny", "approve"},
		// 认不出的、解析不了的:不当读
		{`ExecuteStoredProcedure {"container": "orders", "id": "sp"}`, "write", "deny", "approve"},
		{`DeleteDatabase {}`, "write", "deny", "approve"},
		{`UPDATE orders SET a = 1`, "write", "deny", "allow"},
		{`SELECT 1`, "write", "deny", "allow"},
		{`SELECT * FROM orders o WHERE o.a = 'x`, "write", "deny", "allow"},
		// 两条:按引擎拆开逐条判,都是跨分区读,严格模式下要审批(#345;整段当一条时解析失败、按写判)
		{`SELECT * FROM a; SELECT * FROM b`, "write", "approve", "approve"},
		{`ReadItem {"container": "a", "container": "b"}`, "write", "deny", "allow"},
	}
	for _, c := range cases {
		if got := StatementCapability(cosmosEngine, c.cmd); got != c.cap {
			t.Errorf("%s: 能力 %s,应为 %s", c.cmd, got, c.cap)
		}
		if v := prod.EvaluateFor([]int64{1}, cosmosEngine, "PROD", c.cmd); v.Action != c.prod {
			t.Errorf("生产 %s: %s(%s),应为 %s", c.cmd, v.Action, v.Rule, c.prod)
		}
		if v := dev.EvaluateFor([]int64{1}, cosmosEngine, "DEV", c.cmd); v.Action != c.dev {
			t.Errorf("开发 %s: %s(%s),应为 %s", c.cmd, v.Action, v.Rule, c.dev)
		}
	}
	if v := dev.EvaluateFor([]int64{1}, cosmosEngine, "DEV", `SELECT * FROM t`); v.Ref == nil || v.Ref.Code != model.RuleCosmosCrossPartition {
		t.Fatalf("跨分区的规则: %+v", v)
	}
	if v := dev.EvaluateFor([]int64{1}, cosmosEngine, "DEV", `DeleteContainer {"container": "t"}`); v.Ref == nil || v.Ref.Code != model.RuleCosmosHighRisk {
		t.Fatalf("高危规则: %+v", v)
	}
}

func TestCosmos_DictAndParse(t *testing.T) {
	for cmd, w := range map[string]string{
		`DeleteContainer {"container": "t"}`: "DROP", `DeleteItem {"container": "t", "id": "1", "partitionKey": "a"}`: "DELETE",
		`ReplaceContainer {"container": "t"}`: "ALTER", `SELECT * FROM t t WHERE t.k = 1`: "",
	} {
		if got := cosmosDictText(cmd); got != w {
			t.Errorf("cosmosDictText(%s) = %q,应为 %q", cmd, got, w)
		}
	}
	q, err := cosmosParseQuery(`SELECT o.name FROM orders AS o JOIN t IN o.tags WHERE o.userId = 'u1'`)
	if err != nil || q.Container != "orders" || q.Alias != "o" || !q.HasWhere {
		t.Fatalf("%+v %v", q, err)
	}
	if q, err = cosmosParseQuery(`SELECT * FROM orders WHERE orders.userId = 'a'`); err != nil || q.Alias != "orders" {
		t.Fatalf("没有别名时别名就是容器名: %+v %v", q, err)
	}
	for _, c := range []struct {
		q     string
		paths []string
		want  bool
	}{
		{`SELECT * FROM c x WHERE x.userId = 'u1'`, []string{"/userId"}, true},
		{`SELECT * FROM c x WHERE x["userId"] = 'u1' AND x.a > 1`, []string{"/userId"}, true},
		{`SELECT * FROM c x WHERE x.userId IN ('a', 'b')`, []string{"/userId"}, true},
		{`SELECT * FROM c x WHERE x.addr.city = 'bj'`, []string{"/addr/city"}, true},
		{`SELECT * FROM c x WHERE x.a = 1 AND x.b = 2`, []string{"/a", "/b"}, true},
		{`SELECT * FROM c x WHERE x.a = 1`, []string{"/a", "/b"}, false},
		{`SELECT * FROM c x WHERE x.userId = 'u1' OR x.b = 1`, []string{"/userId"}, false},
		{`SELECT * FROM c x WHERE NOT x.userId = 'u1'`, []string{"/userId"}, false},
		{`SELECT * FROM c x WHERE x.userId > 'u1'`, []string{"/userId"}, false},
		{`SELECT * FROM c x WHERE y.userId = 'u1'`, []string{"/userId"}, false},
		{`SELECT * FROM c x WHERE x.note = 'x.userId = 1'`, []string{"/userId"}, false},
	} {
		q, err := cosmosParseQuery(c.q)
		if err != nil {
			t.Fatal(err)
		}
		if got := cosmosKeyed(q, c.paths); got != c.want {
			t.Errorf("%s %v: %v", c.q, c.paths, got)
		}
	}
}

func TestCosmos_Split(t *testing.T) {
	in := "SELECT * FROM orders o\n  WHERE o.k = 'a;b';\nCreateItem {\n  \"container\": \"orders\",\n  \"partitionKey\": \"u1\",\n  \"item\": {\"id\": \"9\"}\n}\nListContainers\nSELECT * FROM t"
	want := []string{
		"SELECT * FROM orders o\n  WHERE o.k = 'a;b'",
		"CreateItem {\n  \"container\": \"orders\",\n  \"partitionKey\": \"u1\",\n  \"item\": {\"id\": \"9\"}\n}",
		"ListContainers",
		"SELECT * FROM t",
	}
	if got := (cosmosDialect{}).Split(in); !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
}

func TestCosmos_ReadOnlyAndItems(t *testing.T) {
	for cmd, ok := range map[string]bool{
		`SELECT * FROM t t WHERE t.k = 1`: true, `ReadItem {"container": "t", "id": "1", "partitionKey": "a"}`: true,
		`CreateItem {"container": "t"}`: false, `DeleteContainer {"container": "t"}`: false, `Frob {}`: false,
	} {
		c, err := cosmosParse(cmd)
		if err != nil {
			t.Fatal(err)
		}
		if got := cosmosReadOnlyCmd(c); got != ok {
			t.Errorf("只读 %s: %v", cmd, got)
		}
	}
	res := cosmosItems([][]byte{
		[]byte(`{"userId": "u1", "id": "1", "name": "a", "addr": {"city": "bj"}, "_rid": "x", "_ts": 1}`),
		[]byte(`{"id": "2", "n": 5}`),
	}, 10, "")
	var rows [][]string
	for r := range res.Rows {
		rows = append(rows, r)
	}
	if !slices.Equal(res.Columns, []string{"id", "userId", "name", "addr", "n"}) || rows[0][3] != `{"city":"bj"}` || rows[1][4] != "5" {
		t.Fatalf("%q %q", res.Columns, rows)
	}
	res = cosmosItems([][]byte{[]byte(`3`)}, 10, "")
	if !slices.Equal(res.Columns, []string{"value"}) {
		t.Fatalf("标量: %q", res.Columns)
	}
}
