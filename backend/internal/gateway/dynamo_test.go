package gateway

// DynamoDB 的集成测试(#269),对 DynamoDB Local。
//
// AEGISDB_TEST_DYNAMODB=http://host:port(DynamoDB Local 不校验凭据,测试用假的访问密钥)。测试会删掉并重建
// aegis_ 开头的几张表:
//
//	docker run -d --name ddb -p 8000:8000 amazon/dynamodb-local:latest -jar DynamoDBLocal.jar -inMemory -sharedDb
//	AEGISDB_TEST_DYNAMODB=http://127.0.0.1:8000

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/model"
)

func dynamoConnT(t *testing.T) *model.Connection {
	t.Helper()
	ep := os.Getenv("AEGISDB_TEST_DYNAMODB")
	if ep == "" {
		t.Skip("未设置 AEGISDB_TEST_DYNAMODB")
	}
	conn := &model.Connection{ID: 9269, Name: "ddb", Engine: "DynamoDB", EngineSecret: "fake-secret",
		EngineOptions: model.ConnOptions{"region": "us-east-1", "endpoint": ep, "accessKeyId": "fakeid"}}
	t.Cleanup(func() { closeCachedRunners("dynamodb") })
	ctx := context.Background()
	for _, tb := range []string{"aegis_orders", "aegis_many"} {
		_, _ = RealRun(ctx, conn, `DeleteTable {"TableName": "`+tb+`"}`, time.Minute)
	}
	for _, q := range []string{
		`CreateTable {"TableName": "aegis_orders", "BillingMode": "PAY_PER_REQUEST",
			"KeySchema": [{"AttributeName": "pk", "KeyType": "HASH"}, {"AttributeName": "sk", "KeyType": "RANGE"}],
			"AttributeDefinitions": [{"AttributeName": "pk", "AttributeType": "S"}, {"AttributeName": "sk", "AttributeType": "N"},
				{"AttributeName": "status", "AttributeType": "S"}],
			"GlobalSecondaryIndexes": [{"IndexName": "by_status", "KeySchema": [{"AttributeName": "status", "KeyType": "HASH"}],
				"Projection": {"ProjectionType": "ALL"}}]}`,
		`CreateTable {"TableName": "aegis_many", "BillingMode": "PAY_PER_REQUEST",
			"KeySchema": [{"AttributeName": "id", "KeyType": "HASH"}], "AttributeDefinitions": [{"AttributeName": "id", "AttributeType": "S"}]}`,
		`PutItem {"TableName": "aegis_orders", "Item": {"pk": {"S": "u1"}, "sk": {"N": "1"}, "name": {"S": "zhang"}, "status": {"S": "new"},
			"phone": {"S": "13800138000"}, "amount": {"N": "10.5"}, "addr": {"M": {"city": {"S": "北京"}, "phone": {"S": "010-1"}}}, "tags": {"SS": ["a", "b"]}}}`,
		`INSERT INTO "aegis_orders" VALUE {'pk': 'u1', 'sk': 2, 'name': 'li', 'status': 'paid', 'amount': 20}`,
		`INSERT INTO "aegis_orders" VALUE {'pk': 'u2', 'sk': 1, 'name': 'wang', 'status': 'new', 'note': null}`,
	} {
		if _, err := RealRun(ctx, conn, q, time.Minute); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var b strings.Builder
	for i := 0; i < 30; i++ {
		if i%25 == 0 {
			if i > 0 {
				b.WriteString("]}}\n")
			}
			b.WriteString(`BatchWriteItem {"RequestItems": {"aegis_many": [`)
		} else {
			b.WriteString(",")
		}
		b.WriteString(`{"PutRequest": {"Item": {"id": {"S": "k` + strconv.Itoa(i) + `"}, "v": {"N": "` + strconv.Itoa(i) + `"}}}}`)
	}
	b.WriteString("]}}")
	for _, q := range (dynamoDialect{}).Split(b.String()) {
		if _, err := RealRun(ctx, conn, q, time.Minute); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return conn
}

func TestDynamo_ExecuteAndBrowse(t *testing.T) {
	conn := dynamoConnT(t)
	ctx := context.Background()
	run := func(q string) ExecResult {
		t.Helper()
		r, err := RealRun(ctx, conn, q, time.Minute)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}
	rows := func(r ExecResult) []string {
		var out []string
		for _, row := range r.Data {
			out = append(out, strings.Join(row, "|"))
		}
		return out
	}

	r := run(`SELECT pk, sk, name, amount FROM "aegis_orders" WHERE pk = 'u1'`)
	if !slices.Equal(r.Columns, []string{"pk", "sk", "name", "amount"}) || !slices.Equal(rows(r), []string{"u1|1|zhang|10.5", "u1|2|li|20"}) {
		t.Fatalf("PartiQL: %q %q", r.Columns, rows(r))
	}
	r = run(`SELECT * FROM "aegis_orders" WHERE pk = 'u1' AND sk = 1`)
	if r.Columns[0] != "pk" || r.Columns[1] != "sk" || !slices.Contains(r.Columns, "addr") {
		t.Fatalf("主键在前: %q", r.Columns)
	}
	if r = run(`SELECT name FROM "aegis_orders"."by_status" WHERE status = 'new'`); len(r.Data) != 2 {
		t.Fatalf("索引: %q", rows(r))
	}
	if r = run(`SELECT note FROM "aegis_orders" WHERE pk = 'u2'`); !slices.Equal(rows(r), []string{"null"}) {
		t.Fatalf("NULL: %q", rows(r))
	}
	if r = run(`GetItem {"TableName": "aegis_orders", "Key": {"pk": {"S": "u1"}, "sk": {"N": "2"}}}`); len(r.Data) != 1 || r.Data[0][2] != "20" && !slices.Contains(r.Data[0], "li") {
		t.Fatalf("GetItem: %q %q", r.Columns, rows(r))
	}
	if r = run(`GetItem {"TableName": "aegis_orders", "Key": {"pk": {"S": "nope"}, "sk": {"N": "1"}}}`); len(r.Data) != 0 || !strings.Contains(r.Notice, "没有找到") {
		t.Fatalf("GetItem 没有: %+v", r)
	}
	if r = run(`Query {"TableName": "aegis_orders", "KeyConditionExpression": "pk = :p", "ExpressionAttributeValues": {":p": {"S": "u1"}}}`); len(r.Data) != 2 {
		t.Fatalf("Query: %q", rows(r))
	}
	if r = run(`ListTables`); !slices.Contains(rows(r), "aegis_orders") {
		t.Fatalf("ListTables: %q", rows(r))
	}
	if r = run(`DescribeTable {"TableName": "aegis_orders"}`); !slices.Contains(rows(r), "TableName|aegis_orders") {
		t.Fatalf("DescribeTable: %q", rows(r))
	}

	// 成本护栏:读到上限多一条就停,不往下翻
	dr, err := dynamoRunnerFor(conn)
	if err != nil {
		t.Fatal(err)
	}
	res, err := dr.Run(ctx, `SELECT * FROM "aegis_many"`, RunOptions{MaxRows: 5})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for range res.Rows {
		n++
	}
	if n != 6 || !strings.Contains(res.Notice, "还有更多") {
		t.Fatalf("分页上限: %d %s", n, res.Notice)
	}
	res, err = dr.Run(ctx, `Scan {"TableName": "aegis_many"}`, RunOptions{MaxRows: 5})
	if err != nil {
		t.Fatal(err)
	}
	n = 0
	for range res.Rows {
		n++
	}
	if n != 6 || !strings.Contains(res.Notice, "ExclusiveStartKey") {
		t.Fatalf("Scan 只取一页: %d %s", n, res.Notice)
	}

	// 写
	for _, q := range []string{
		`UPDATE "aegis_orders" SET status = 'paid' WHERE pk = 'u2' AND sk = 1`,
		`UpdateItem {"TableName": "aegis_orders", "Key": {"pk": {"S": "u2"}, "sk": {"N": "1"}}, "UpdateExpression": "SET amount = :a", "ExpressionAttributeValues": {":a": {"N": "7"}}}`,
		`DELETE FROM "aegis_many" WHERE id = 'k0'`,
		`DeleteItem {"TableName": "aegis_many", "Key": {"id": {"S": "k1"}}}`,
	} {
		if r := run(q); !r.RowsUnknown {
			t.Errorf("%s: %+v", q, r)
		}
	}
	if r = run(`BatchWriteItem {"RequestItems": {"aegis_many": [{"DeleteRequest": {"Key": {"id": {"S": "k2"}}}}, {"DeleteRequest": {"Key": {"id": {"S": "k3"}}}}]}}`); r.Rows != 2 {
		t.Fatalf("BatchWriteItem: %+v", r)
	}
	if r = run(`SELECT status, amount FROM "aegis_orders" WHERE pk = 'u2'`); !slices.Equal(rows(r), []string{"paid|7"}) {
		t.Fatalf("改后: %q", rows(r))
	}
	// 服务器报错、不执行的
	for q, frag := range map[string]string{
		`DELETE FROM "aegis_orders"`:                   "Validation",
		`SELECT * FROM "aegis_nope" WHERE pk = 'a'`:    "ResourceNotFound",
		`Frobnicate {}`:                                "不执行",
		`GetItem {"TableName": "a", "TableName": "b"}`: "重复",
		`SELECT * FROM t WHERE a = 1; SELECT * FROM t`: "一条",
	} {
		if _, err := RealRun(ctx, conn, q, time.Minute); err == nil || !strings.Contains(err.Error(), frag) {
			t.Errorf("%s 应报错(含 %q): %v", q, frag, err)
		}
	}

	// 打码:列名、嵌套的 map
	prev := SensitiveRulesProvider
	SensitiveRulesProvider = func() []SensitiveRule {
		return []SensitiveRule{{Table: "aegis_orders", Column: "phone", Style: MaskFull}}
	}
	r = run(`SELECT * FROM "aegis_orders" WHERE pk = 'u1' AND sk = 1`)
	SensitiveRulesProvider = prev
	if j := strings.Join(rows(r), ""); strings.Contains(j, "13800138000") || strings.Contains(j, "010-1") ||
		!slices.Contains(r.MaskedColumns, "phone") || !slices.Contains(r.MaskedColumns, "addr") {
		t.Errorf("打码: %q %q", rows(r), r.MaskedColumns)
	}

	// 浏览
	groups, err := RealSchema(conn)
	if err != nil || len(groups) != 1 || groups[0].Database != "us-east-1" || !slices.Contains(groups[0].Tables, "aegis_orders") {
		t.Fatalf("库表树: %+v %v", groups, err)
	}
	cols, err := TableColumns(conn, "aegis_orders")
	if err != nil || len(cols) < 3 || cols[0] != "pk" || cols[1] != "sk" || !slices.Contains(cols, "phone") {
		t.Fatalf("字段: %v %v", cols, err)
	}
	_, mcols, err := RealMetadata(conn)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(mcols, func(c MetaColumnRow) bool {
		return c.Table == "aegis_orders" && c.Name == "sk" && c.IsPK && c.DataType == "N"
	}) ||
		!slices.ContainsFunc(mcols, func(c MetaColumnRow) bool { return c.Table == "aegis_orders" && c.Name == "phone" && c.Nullable }) {
		t.Fatalf("元数据的字段: %+v", mcols)
	}
	src, err := RealObjectSource(conn, "", "table", "aegis_orders")
	if err != nil || !strings.Contains(src, `"KeySchema"`) {
		t.Fatalf("表定义: %s %v", src, err)
	}
	if c := Check(conn); c.Kind != CheckOK {
		t.Fatalf("连通性: %+v", c)
	}
}

// 全表扫描(成本护栏):EvaluateConn 按连接查分区键。
func TestDynamo_FullScanGuard(t *testing.T) {
	conn := dynamoConnT(t)
	dev := NewRiskEngine(&fakeStore{strict: true})
	loose := NewRiskEngine(&fakeStore{strict: false})
	for q, want := range map[string]string{
		`SELECT * FROM "aegis_orders" WHERE pk = 'u1'`:                                                                               "allow",
		`SELECT * FROM "aegis_orders" WHERE pk IN ['u1', 'u2']`:                                                                      "allow",
		`SELECT * FROM "aegis_orders"."by_status" WHERE status = 'new'`:                                                              "allow",
		`SELECT * FROM "aegis_orders" WHERE name = 'li'`:                                                                             "approve",
		`SELECT * FROM "aegis_orders" WHERE sk = 1`:                                                                                  "approve",
		`SELECT * FROM "aegis_orders" WHERE pk = 'u1' OR name = 'x'`:                                                                 "approve",
		`SELECT * FROM "aegis_orders"."by_status" WHERE pk = 'u1'`:                                                                   "approve",
		`SELECT * FROM "aegis_nope" WHERE pk = 'u1'`:                                                                                 "approve", // 查不到表结构:按会扫描算
		`ExecuteStatement {"Statement": "SELECT * FROM aegis_orders WHERE amount > 1"}`:                                              "approve",
		`Query {"TableName": "aegis_orders", "KeyConditionExpression": "pk = :p", "ExpressionAttributeValues": {":p": {"S": "u1"}}}`: "allow",
	} {
		v := dev.EvaluateConn([]int64{1}, conn, "DEV", q)
		if v.Action != want {
			t.Errorf("%s: %s(%s),应为 %s", q, v.Action, v.Rule, want)
		}
		if want == "approve" && (v.Ref == nil || v.Ref.Code != model.RuleDynamoFullScan) {
			t.Errorf("%s: 规则 %+v", q, v.Ref)
		}
		if v := loose.EvaluateConn([]int64{1}, conn, "DEV", q); v.Action != "allow" {
			t.Errorf("严格模式关掉时 %s: %s", q, v.Action)
		}
	}
}

func TestDynamo_ReadOnlyExec(t *testing.T) {
	conn := dynamoConnT(t)
	ro := WithReadOnlyGuard(context.Background())
	if r, err := RealRun(ro, conn, `SELECT name FROM "aegis_orders" WHERE pk = 'u2'`, time.Minute); err != nil || len(r.Data) != 1 {
		t.Fatalf("只读下的查询应照常: %+v %v", r, err)
	}
	for _, q := range []string{`INSERT INTO "aegis_orders" VALUE {'pk': 'x', 'sk': 9}`, `DeleteTable {"TableName": "aegis_orders"}`, `Frobnicate {}`,
		`ExecuteTransaction {"TransactStatements": [{"Statement": "DELETE FROM aegis_orders WHERE pk = 'u2' AND sk = 1"}]}`} {
		if _, err := RealRun(ro, conn, q, time.Minute); err == nil {
			t.Errorf("只读下应拒绝: %s", q)
		}
	}
	if n, err := RealRunAsyncGuarded(conn, `DELETE FROM "aegis_orders" WHERE pk = 'u2' AND sk = 1`, time.Minute, nil, true); err == nil {
		t.Fatalf("只读的后台任务应拒绝写: %d", n)
	}
	if n, err := RealRunAsyncGuarded(conn, `SELECT * FROM "aegis_orders" WHERE pk = 'u1'`, time.Minute, nil, true); err != nil || n != 2 {
		t.Fatalf("只读的后台任务读: %d %v", n, err)
	}
	// 多条命令的后台任务逐条执行(#313)
	if n, err := RealRunAsyncGuarded(conn, "SELECT * FROM \"aegis_orders\" WHERE pk = 'u1'\nSELECT * FROM \"aegis_orders\" WHERE pk = 'u1'", time.Minute, nil, true); err != nil || n != 4 {
		t.Fatalf("两条读命令的后台任务: %d %v", n, err)
	}
}

// 取消:ctx 结束时请求断开、翻页停下,很快返回;之后照常。
func TestDynamo_Cancel(t *testing.T) {
	conn := dynamoConnT(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	started := time.Now()
	_, err := RealRun(ctx, conn, `SELECT * FROM "aegis_many"`, time.Minute)
	if err == nil || !errors.Is(err, context.Canceled) || time.Since(started) > 2*time.Second {
		t.Fatalf("取消后应很快返回: %v after %s", err, time.Since(started))
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel2()
	if _, err := RealRun(ctx2, conn, `Scan {"TableName": "aegis_many"}`, time.Minute); err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("超时: %v", err)
	}
	if r, err := RealRun(context.Background(), conn, `SELECT * FROM "aegis_orders" WHERE pk = 'u1'`, time.Minute); err != nil || len(r.Data) != 2 {
		t.Fatalf("取消之后照常: %+v %v", r, err)
	}
}

// 发布备份点(#333):CreateBackup 在白名单里、目标检查恒为"不存在"(备份按 ARN 区分,同名不覆盖);
// DynamoDB Local 不一定支持按需备份,不支持时跳过执行那一半,并写明。
func TestDynamo_BackupCommand(t *testing.T) {
	conn := dynamoConnT(t)
	cmd := `CreateBackup {"TableName": "aegis_orders", "BackupName": "aegis_orders_bak"}`
	target, err := NonSQLBackupCheck(conn.Engine, cmd)
	if err != nil || target != "aegis_orders_bak" {
		t.Fatalf("白名单: %q %v", target, err)
	}
	if exists, err := NonSQLBackupTargetExists(conn, target); err != nil || exists {
		t.Fatalf("目标检查: %v %v", exists, err)
	}
	r, err := RealRun(context.Background(), conn, cmd, time.Minute)
	if err != nil {
		if strings.Contains(err.Error(), "UnknownOperation") || strings.Contains(strings.ToLower(err.Error()), "not supported") {
			t.Skipf("DynamoDB Local 不支持按需备份: %v", err)
		}
		t.Fatalf("备份: %v", err)
	}
	t.Logf("备份: %+v", r)
}
