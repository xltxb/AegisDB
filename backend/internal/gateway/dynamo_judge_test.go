package gateway

import (
	"slices"
	"strings"
	"testing"

	"aegisdb/internal/model"
)

const dynamoEngine = "DynamoDB"

// 判定(#269):PartiQL 的读写、API 的读 / 写 / 结构 / 权限、只看文本就知道的全表扫描与无条件写(严格模式)、
// 高危(删表、恢复导入导出、资源策略、认不出的命令)、解析不了的命令(最严)。有 WHERE 的 SELECT 是不是全表扫描
// 要看表结构,见集成测试里的 EvaluateConn。
func TestDynamo_Judgement(t *testing.T) {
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
		{`SELECT * FROM "orders" WHERE "pk" = 'u1'`, "select", "allow", "allow"},
		{`select name, amount from orders where pk = 'u1' and sk > 3;`, "select", "allow", "allow"},
		{`SELECT * FROM "orders"."by_status" WHERE status = 'new'`, "select", "allow", "allow"},
		{`DescribeTable {"TableName": "orders"}`, "select", "allow", "allow"},
		{`ListTables`, "select", "allow", "allow"},
		{`GetItem {"TableName": "orders", "Key": {"pk": {"S": "u1"}}}`, "select", "allow", "allow"},
		{`Query {"TableName": "orders", "KeyConditionExpression": "pk = :p", "ExpressionAttributeValues": {":p": {"S": "u1"}}}`, "select", "allow", "allow"},
		{`ExecuteStatement {"Statement": "SELECT * FROM orders WHERE pk = 'a'"}`, "select", "allow", "allow"},
		{`SELECT * FROM orders WHERE note = 'DELETE FROM orders'`, "select", "allow", "allow"},
		// 全表扫描:严格模式(读也要审批)
		{`SELECT * FROM "orders"`, "select", "approve", "approve"},
		{`Scan {"TableName": "orders"}`, "select", "approve", "approve"},
		{`ExecuteStatement {"Statement": "SELECT * FROM orders"}`, "select", "approve", "approve"},
		// 写
		{`INSERT INTO "orders" VALUE {'pk': 'u9', 'name': 'x'}`, "write", "deny", "allow"},
		{`UPDATE "orders" SET name = 'y' WHERE pk = 'u1'`, "write", "deny", "allow"},
		{`DELETE FROM "orders" WHERE pk = 'u1'`, "write", "deny", "allow"},
		{`PutItem {"TableName": "orders", "Item": {"pk": {"S": "u2"}}}`, "write", "deny", "allow"},
		{`BatchWriteItem {"RequestItems": {"orders": [{"PutRequest": {"Item": {"pk": {"S": "a"}}}}]}}`, "write", "deny", "allow"},
		{`ExecuteTransaction {"TransactStatements": [{"Statement": "SELECT * FROM orders WHERE pk = 'a'"}, {"Statement": "DELETE FROM orders WHERE pk = 'b'"}]}`, "write", "deny", "allow"},
		// 没有条件的写:严格模式(DynamoDB 本身也会拒绝)
		{`UPDATE orders SET a = 1`, "write", "deny", "approve"},
		{`DELETE FROM orders`, "write", "deny", "approve"},
		// 结构
		{`CreateTable {"TableName": "t", "KeySchema": [{"AttributeName": "pk", "KeyType": "HASH"}], "AttributeDefinitions": [{"AttributeName": "pk", "AttributeType": "S"}], "BillingMode": "PAY_PER_REQUEST"}`, "ddl", "deny", "allow"},
		{`UpdateTable {"TableName": "t", "BillingMode": "PAY_PER_REQUEST"}`, "ddl", "deny", "allow"},
		{`UpdateTimeToLive {"TableName": "t", "TimeToLiveSpecification": {"Enabled": true, "AttributeName": "exp"}}`, "ddl", "deny", "approve"}, // 开启 TTL 会批量过期删除(#353)
		// 高危:删表、恢复导入导出、资源策略
		{`DeleteTable {"TableName": "t"}`, "ddl", "deny", "approve"},
		{`ExportTableToPointInTime {"TableArn": "arn:x", "S3Bucket": "b"}`, "ddl", "deny", "approve"},
		{`RestoreTableFromBackup {"TargetTableName": "t", "BackupArn": "arn:x"}`, "ddl", "deny", "approve"},
		{`PutResourcePolicy {"ResourceArn": "arn:x", "Policy": "{}"}`, "grant", "deny", "approve"},
		// 认不出的命令、解析不了的:不当读
		{`DescribeEverything {}`, "write", "deny", "approve"},
		{`MERGE INTO orders`, "write", "deny", "allow"},
		{`REPLACE INTO orders VALUE {'pk': 'a'}`, "write", "deny", "allow"},
		{`SELECT * FROM orders WHERE pk = 'a`, "write", "deny", "allow"},
		{`SELECT * FROM orders WHERE pk = 'a'; DELETE FROM orders WHERE pk = 'b'`, "write", "deny", "allow"},
		{`GetItem {"TableName": "a", "TableName": "b"}`, "write", "deny", "allow"},
		{`GetItem ["x"]`, "write", "deny", "allow"},
		{`aws dynamodb scan --table-name t`, "write", "deny", "allow"},
	}
	for _, c := range cases {
		if got := StatementCapability(dynamoEngine, c.cmd); got != c.cap {
			t.Errorf("%s: 能力 %s,应为 %s", c.cmd, got, c.cap)
		}
		if v := prod.EvaluateFor([]int64{1}, dynamoEngine, "PROD", c.cmd); v.Action != c.prod {
			t.Errorf("生产 %s: %s(%s),应为 %s", c.cmd, v.Action, v.Rule, c.prod)
		}
		if v := dev.EvaluateFor([]int64{1}, dynamoEngine, "DEV", c.cmd); v.Action != c.dev {
			t.Errorf("开发 %s: %s(%s),应为 %s", c.cmd, v.Action, v.Rule, c.dev)
		}
	}
	// 全表扫描的规则说的是扫描,不是"无 WHERE 的 DELETE / UPDATE"
	if v := dev.EvaluateFor([]int64{1}, dynamoEngine, "DEV", `Scan {"TableName": "t"}`); v.Ref == nil || v.Ref.Code != model.RuleDynamoFullScan {
		t.Fatalf("规则: %+v", v)
	}
	if v := dev.EvaluateFor([]int64{1}, dynamoEngine, "DEV", `DELETE FROM t`); v.Ref == nil || v.Ref.Code != model.RuleStrictNoWhere {
		t.Fatalf("规则: %+v", v)
	}
}

func TestDynamo_HighRiskAndDict(t *testing.T) {
	for cmd, op := range map[string]string{
		`DeleteTable {"TableName": "t"}`: "DeleteTable", `ImportTable {}`: "ImportTable", `Frobnicate {}`: "Frobnicate",
		`MERGE INTO t`: "", `SELECT * FROM t`: "", `CreateTable {}`: "",
	} {
		if got := DynamoHighRisk(cmd); got != op {
			t.Errorf("DynamoHighRisk(%s) = %q,应为 %q", cmd, got, op)
		}
	}
	for cmd, w := range map[string]string{
		`DeleteTable {"TableName": "t"}`: "DROP", `UpdateTable {"TableName": "t"}`: "ALTER", `DELETE FROM t WHERE pk = 'a'`: "DELETE",
		`DeleteItem {"TableName": "t"}`:                                            "DELETE",
		`BatchWriteItem {"RequestItems": {"t": [{"DeleteRequest": {"Key": {}}}]}}`: "DELETE",
		`BatchWriteItem {"RequestItems": {"t": [{"PutRequest": {"Item": {}}}]}}`:   "",
		`PutResourcePolicy {}`: "GRANT", `SELECT * FROM t WHERE pk = 'a'`: "",
	} {
		if got := dynamoDictText(cmd); got != w {
			t.Errorf("dynamoDictText(%s) = %q,应为 %q", cmd, got, w)
		}
	}
}

func TestDynamo_Parse(t *testing.T) {
	st, err := ddbParseStmt(`SELECT "name", amount FROM "my.orders"."by-status" WHERE "status" = 'it''s' AND pk IN ['a', 'b'] -- x`)
	if err != nil || st.Table != "my.orders" || st.Index != "by-status" || !st.HasWhere || !slices.Equal(st.Cols, []string{"name", "amount"}) {
		t.Fatalf("%+v %v", st, err)
	}
	for _, c := range []struct {
		where string
		key   string
		want  bool
	}{
		{`pk = 'a'`, "pk", true},
		{`"pk" = 'a' AND sk > 1`, "pk", true},
		{`pk IN ['a', 'b']`, "pk", true},
		{`sk = 1`, "pk", false},
		{`pk = 'a' OR x = 1`, "pk", false},
		{`(pk = 'a' OR pk = 'b')`, "pk", false},
		{`pk > 'a'`, "pk", false},
		{`NOT pk = 'a'`, "pk", false},
		{`x = 'pk = 1'`, "pk", false},
		// #353:嵌套路径不是顶层的分区键;属性与属性比较不算按键过滤;参数占位符算
		{`x.pk = 'a'`, "pk", false},
		{`m.pk = 'a' AND status = 'b'`, "pk", false},
		{`x[0].pk = 'a'`, "pk", false},
		{`pk = pk`, "pk", false},
		{`pk = ?`, "pk", true},
		{`pk = 1`, "pk", true},
	} {
		st, err := ddbParseStmt("SELECT * FROM t WHERE " + c.where)
		if err != nil {
			t.Fatal(err)
		}
		if got := ddbKeyed(st.Where, c.key); got != c.want {
			t.Errorf("%s: %v", c.where, got)
		}
	}
	c, err := dynamoParse(`BatchExecuteStatement {"Statements": [{"Statement": "SELECT * FROM a WHERE pk = 'x'"}, {"Statement": "UPDATE b SET v = 1 WHERE pk = 'y'"}]}`)
	if err != nil || len(c.Stmts) != 2 || !slices.Equal(dynamoTables(c), []string{"a", "b"}) {
		t.Fatalf("%+v %v", c, err)
	}
	for _, bad := range []string{"", `GetItem {"a": 1} x`, `ExecuteStatement {}`, `SELECT * FROM t /* x`, `BatchExecuteStatement {"Statements": []}`, `select 1; select 2`} {
		if _, err := dynamoParse(bad); err == nil {
			t.Errorf("%q: 应报错", bad)
		}
	}
}

func TestDynamo_Split(t *testing.T) {
	in := "SELECT * FROM t\n  WHERE pk = 'a;b';\nINSERT INTO t VALUE {\n  'pk': 'x'\n}\nDescribeTable {\n  \"TableName\": \"t\"\n}\nScan {\"TableName\": \"t\"}\nListTables"
	want := []string{
		"SELECT * FROM t\n  WHERE pk = 'a;b'",
		"INSERT INTO t VALUE {\n  'pk': 'x'\n}",
		"DescribeTable {\n  \"TableName\": \"t\"\n}",
		"Scan {\"TableName\": \"t\"}",
		"ListTables",
	}
	if got := (dynamoDialect{}).Split(in); !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
	// 投影里换行写 FROM 不切
	if got := (dynamoDialect{}).Split("SELECT a\nFROM t\nWHERE pk = 'x'"); len(got) != 1 {
		t.Fatalf("%q", got)
	}
}

func TestDynamo_ReadOnlyAndValues(t *testing.T) {
	for cmd, ok := range map[string]bool{
		`SELECT * FROM t WHERE pk = 'a'`: true, `DescribeTable {"TableName": "t"}`: true, `Scan {"TableName": "t"}`: true,
		`INSERT INTO t VALUE {'pk': 'a'}`: false, `DeleteTable {"TableName": "t"}`: false, `Frob {}`: false,
		`ExecuteTransaction {"TransactStatements": [{"Statement": "DELETE FROM t WHERE pk = 'a'"}]}`: false,
	} {
		c, err := dynamoParse(cmd)
		if err != nil {
			t.Fatal(err)
		}
		if got := dynamoReadOnlyCmd(c); got != ok {
			t.Errorf("只读 %s: %v", cmd, got)
		}
	}
	v, err := esDecodeOrdered([]byte(`{"s": {"S": "x"}, "n": {"N": "1.50"}, "b": {"BOOL": true}, "z": {"NULL": true},
		"m": {"M": {"phone": {"S": "138"}}}, "l": {"L": [{"N": "1"}, {"S": "a"}]}, "ss": {"SS": ["a", "b"]}, "ns": {"NS": ["1", "2"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	res := DocumentsResult([]map[string]any{ddbItem(v.(esObj))})
	var row []string
	for r := range res.Rows {
		row = r
	}
	got := map[string]string{}
	for i, c := range res.Columns {
		got[c] = row[i]
	}
	want := map[string]string{"s": "x", "n": "1.50", "b": "true", "z": "null", "m": `{"phone":"138"}`, "l": `[1,"a"]`, "ss": `["a","b"]`, "ns": "[1,2]"}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s = %q,应为 %q", k, got[k], w)
		}
	}
	if !strings.Contains(strings.Join(res.Columns, ","), "s") {
		t.Fatal(res.Columns)
	}
}

// 只差大小写的参数键拒绝;发送的是判定解析出的参数;开启 TTL、停止流出算高危(#353)。
func TestDynamo_ParamTightening(t *testing.T) {
	for _, cmd := range []string{
		`BatchExecuteStatement {"Statements": [{"Statement": "SELECT * FROM t WHERE pk = 'a'"}], "statements": [{"Statement": "DELETE FROM t WHERE pk = 'a'"}]}`,
		`PutItem {"TableName": "t", "Item": {"pk": {"S": "a"}}, "tablename": "u"}`,
		`UpdateItem {"TableName": "t", "Key": {"pk": {"S": "a"}, "PK": {"S": "b"}}}`,
	} {
		if _, err := dynamoParse(cmd); err == nil {
			t.Errorf("只差大小写的键应被拒: %s", cmd)
		}
	}
	for cmd, op := range map[string]string{
		`UpdateTimeToLive {"TableName": "t", "TimeToLiveSpecification": {"Enabled": true, "AttributeName": "exp"}}`: "UpdateTimeToLive",
		`DisableKinesisStreamingDestination {"TableName": "t", "StreamArn": "arn"}`:                                 "DisableKinesisStreamingDestination",
	} {
		if got := DynamoHighRisk(cmd); got != op {
			t.Errorf("%s:高危 %q,应为 %q", cmd, got, op)
		}
	}
}
