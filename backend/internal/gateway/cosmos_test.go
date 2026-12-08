package gateway

// Azure Cosmos DB 的集成测试(#283),对 Linux 模拟器(vnext,HTTP)。
//
// AEGISDB_TEST_COSMOS=host:port/数据库。密钥是模拟器公开的那个固定密钥;测试会建数据库、删掉并重建 aegis_ 开头的容器:
//
//	docker run -d --name cosmos -p 8081:8081 mcr.microsoft.com/cosmosdb/linux/azure-cosmos-emulator:vnext-preview --protocol http
//	AEGISDB_TEST_COSMOS=127.0.0.1:8081/aegis

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"

	"aegisdb/internal/model"
)

// cosmosEmulatorKey:模拟器公开的固定密钥(微软文档里写明的,不是机密)。
const cosmosEmulatorKey = "C2y6yDjf5/R+ob0N8A7Cgv30VRDJIWEHLM+4QDU5DE2nQ9nDuVTqobD4b8mGGyPMbIZnqyMsEcaGQy67XIw/Jw=="

func cosmosConnT(t *testing.T) *model.Connection {
	t.Helper()
	v := os.Getenv("AEGISDB_TEST_COSMOS")
	if v == "" {
		t.Skip("未设置 AEGISDB_TEST_COSMOS")
	}
	hp, db, ok := strings.Cut(v, "/")
	if !ok || db == "" {
		t.Fatal("AEGISDB_TEST_COSMOS 的格式是 host:port/数据库")
	}
	host, port := hp, 8081
	if i := strings.LastIndexByte(hp, ':'); i > 0 {
		n, err := strconv.Atoi(hp[i+1:])
		if err != nil {
			t.Fatal(err)
		}
		host, port = hp[:i], n
	}
	conn := &model.Connection{ID: 9283, Name: "cosmos", Engine: "Azure Cosmos DB", Host: host, Port: port, Database: db,
		EngineSecret: cosmosEmulatorKey, EngineOptions: model.ConnOptions{"tls": "false"}}
	t.Cleanup(func() { closeCachedRunners("cosmosdb") })
	ctx := context.Background()
	cr, err := cosmosRunnerFor(conn)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = cr.client.CreateDatabase(ctx, azcosmos.DatabaseProperties{ID: db}, nil)
	for _, c := range []string{"aegis_orders", "aegis_many"} {
		_, _ = RealRun(ctx, conn, `DeleteContainer {"container": "`+c+`"}`, time.Minute)
	}
	cmds := []string{
		`CreateContainer {"container": "aegis_orders", "partitionKey": "/userId"}`,
		`CreateContainer {"container": "aegis_many", "partitionKey": "/k"}`,
		`CreateItem {"container": "aegis_orders", "partitionKey": "u1", "item": {"id": "1", "userId": "u1", "name": "zhang", "phone": "13800138000", "amount": 10.5, "addr": {"city": "北京", "phone": "010-1"}, "tags": ["a", "b"]}}`,
		`CreateItem {"container": "aegis_orders", "partitionKey": "u1", "item": {"id": "2", "userId": "u1", "name": "li", "amount": 20, "note": null}}`,
		`CreateItem {"container": "aegis_orders", "partitionKey": "u2", "item": {"id": "3", "userId": "u2", "name": "wang", "amount": 5}}`,
	}
	for i := 0; i < 30; i++ {
		cmds = append(cmds, `CreateItem {"container": "aegis_many", "partitionKey": "p`+strconv.Itoa(i%3)+`", "item": {"id": "m`+strconv.Itoa(i)+`", "k": "p`+strconv.Itoa(i%3)+`", "v": `+strconv.Itoa(i)+`}}`)
	}
	for _, q := range cmds {
		if _, err := RealRun(ctx, conn, q, time.Minute); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return conn
}

func TestCosmos_ExecuteAndBrowse(t *testing.T) {
	conn := cosmosConnT(t)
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

	r := run(`SELECT o.id, o.name, o.amount, o.addr, o.note FROM aegis_orders o WHERE o.userId = 'u1' ORDER BY o.id`)
	if !slices.Equal(r.Columns, []string{"id", "name", "amount", "addr", "note"}) ||
		!slices.Equal(rows(r), []string{`1|zhang|10.5|{"city":"北京","phone":"010-1"}|`, `2|li|20||null`}) || !strings.Contains(r.Notice, "RU") {
		t.Fatalf("查询: %q %q %s", r.Columns, rows(r), r.Notice)
	}
	if r = run(`SELECT * FROM aegis_orders o WHERE o.userId = 'u2'`); len(r.Data) != 1 || slices.Contains(r.Columns, "_rid") {
		t.Fatalf("系统属性不显示: %q", r.Columns)
	}
	if r = run(`ReadItem {"container": "aegis_orders", "id": "2", "partitionKey": "u1"}`); len(r.Data) != 1 || r.Data[0][0] != "2" {
		t.Fatalf("ReadItem: %q %q", r.Columns, rows(r))
	}
	if r = run(`ReadItem {"container": "aegis_orders", "id": "404", "partitionKey": "u1"}`); len(r.Data) != 0 || !strings.Contains(r.Notice, "没有找到") {
		t.Fatalf("ReadItem 没有: %+v", r)
	}
	if r = run(`ListContainers`); !slices.Contains(rows(r), "aegis_orders") {
		t.Fatalf("ListContainers: %q", rows(r))
	}
	if r = run(`ReadContainer {"container": "aegis_orders"}`); !slices.ContainsFunc(r.Data, func(row []string) bool { return row[0] == "partitionKey" && strings.Contains(row[1], "/userId") }) ||
		slices.ContainsFunc(r.Data, func(row []string) bool { return row[0] == "_rid" }) {
		t.Fatalf("ReadContainer: %q", rows(r))
	}

	// 成本护栏:读到上限多一条就停
	cr, err := cosmosRunnerFor(conn)
	if err != nil {
		t.Fatal(err)
	}
	res, err := cr.Run(ctx, `SELECT * FROM aegis_many`, RunOptions{MaxRows: 5})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for range res.Rows {
		n++
	}
	if n != 6 {
		t.Fatalf("分页上限: %d %s", n, res.Notice)
	}

	// 写
	for q, want := range map[string]int{
		`UpsertItem {"container": "aegis_orders", "partitionKey": "u2", "item": {"id": "3", "userId": "u2", "name": "wang2", "amount": 6}}`:                                                      1,
		`PatchItem {"container": "aegis_orders", "id": "3", "partitionKey": "u2", "operations": [{"op": "incr", "path": "/amount", "value": 4}, {"op": "set", "path": "/flag", "value": true}]}`: 1,
		`ReplaceItem {"container": "aegis_many", "id": "m0", "partitionKey": "p0", "item": {"id": "m0", "k": "p0", "v": 100}}`:                                                                   1,
		`DeleteItem {"container": "aegis_many", "id": "m1", "partitionKey": "p1"}`:                                                                                                               1,
	} {
		if r := run(q); r.Rows != want {
			t.Errorf("%s: %+v", q, r)
		}
	}
	if r = run(`SELECT o.name, o.amount, o.flag FROM aegis_orders o WHERE o.userId = 'u2'`); !slices.Equal(rows(r), []string{"wang2|10|true"}) {
		t.Fatalf("改后: %q", rows(r))
	}
	// 服务器报错、不执行的
	for q, frag := range map[string]string{
		`CreateItem {"container": "aegis_orders", "partitionKey": "u1", "item": {"id": "1", "userId": "u1"}}`: "409 Conflict: The document already exists",
		`SELECT * FROM aegis_nope n WHERE n.k = 'a'`:                                                          "aegis_nope", // 真实服务回 404,模拟器回 400;说明里都有容器名
		`ExecuteStoredProcedure {"container": "aegis_orders"}`:                                                "不执行",
		`CreateItem {"container": "aegis_orders", "item": {"id": "z"}}`:                                       "partitionKey",
		`SELECT 1`: "FROM",
	} {
		if _, err := RealRun(ctx, conn, q, time.Minute); err == nil || !strings.Contains(err.Error(), frag) {
			t.Errorf("%s 应报错(含 %q): %v", q, frag, err)
		}
	}

	// 打码:列名、嵌套对象
	prev := SensitiveRulesProvider
	SensitiveRulesProvider = func() []SensitiveRule {
		return []SensitiveRule{{Table: "aegis_orders", Column: "phone", Style: MaskFull}}
	}
	r = run(`SELECT * FROM aegis_orders o WHERE o.userId = 'u1'`)
	SensitiveRulesProvider = prev
	if j := strings.Join(rows(r), ""); strings.Contains(j, "13800138000") || strings.Contains(j, "010-1") ||
		!slices.Contains(r.MaskedColumns, "phone") || !slices.Contains(r.MaskedColumns, "addr") {
		t.Errorf("打码: %q %q", rows(r), r.MaskedColumns)
	}

	// 浏览
	groups, err := RealSchema(conn)
	if err != nil || len(groups) != 1 || groups[0].Database != conn.Database || !slices.Contains(groups[0].Tables, "aegis_orders") {
		t.Fatalf("库表树: %+v %v", groups, err)
	}
	cols, err := TableColumns(conn, "aegis_orders")
	if err != nil || !slices.Equal(cols[:2], []string{"id", "userId"}) || !slices.Contains(cols, "phone") {
		t.Fatalf("字段: %v %v", cols, err)
	}
	_, mcols, err := RealMetadata(conn)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(mcols, func(c MetaColumnRow) bool {
		return c.Table == "aegis_orders" && c.Name == "userId" && c.IsPK && c.DataType == "string"
	}) ||
		!slices.ContainsFunc(mcols, func(c MetaColumnRow) bool { return c.Table == "aegis_orders" && c.Name == "phone" && c.Nullable }) {
		t.Fatalf("元数据的字段: %+v", mcols)
	}
	src, err := RealObjectSource(conn, "", "table", "aegis_orders")
	if err != nil || !strings.Contains(src, "/userId") {
		t.Fatalf("容器定义: %s %v", src, err)
	}
	if c := Check(conn); c.Kind != CheckOK {
		t.Fatalf("连通性: %+v", c)
	}
}

// 跨分区查询(成本护栏):EvaluateConn 按连接查分区键路径。
func TestCosmos_CrossPartitionGuard(t *testing.T) {
	conn := cosmosConnT(t)
	dev := NewRiskEngine(&fakeStore{strict: true})
	loose := NewRiskEngine(&fakeStore{strict: false})
	for q, want := range map[string]string{
		`SELECT * FROM aegis_orders o WHERE o.userId = 'u1'`:               "allow",
		`SELECT * FROM aegis_orders o WHERE o.userId IN ('u1', 'u2')`:      "allow",
		`SELECT * FROM aegis_orders o WHERE o.name = 'li'`:                 "approve",
		`SELECT * FROM aegis_orders o WHERE o.userId = 'u1' OR o.id = '3'`: "approve",
		`SELECT * FROM aegis_orders`:                                       "approve",
		`SELECT * FROM aegis_nope n WHERE n.userId = 'u1'`:                 "approve", // 查不到容器定义:按跨分区算
	} {
		v := dev.EvaluateConn([]int64{1}, conn, "DEV", q)
		if v.Action != want {
			t.Errorf("%s: %s(%s),应为 %s", q, v.Action, v.Rule, want)
		}
		if want == "approve" && (v.Ref == nil || v.Ref.Code != model.RuleCosmosCrossPartition) {
			t.Errorf("%s: 规则 %+v", q, v.Ref)
		}
		if v := loose.EvaluateConn([]int64{1}, conn, "DEV", q); v.Action != "allow" {
			t.Errorf("严格模式关掉时 %s: %s", q, v.Action)
		}
	}
}

func TestCosmos_ReadOnlyExec(t *testing.T) {
	conn := cosmosConnT(t)
	ro := WithReadOnlyGuard(context.Background())
	if r, err := RealRun(ro, conn, `SELECT o.name FROM aegis_orders o WHERE o.userId = 'u2'`, time.Minute); err != nil || len(r.Data) != 1 {
		t.Fatalf("只读下的查询应照常: %+v %v", r, err)
	}
	for _, q := range []string{`CreateItem {"container": "aegis_orders", "partitionKey": "x", "item": {"id": "x", "userId": "x"}}`,
		`DeleteContainer {"container": "aegis_orders"}`, `Frob {}`} {
		if _, err := RealRun(ro, conn, q, time.Minute); err == nil {
			t.Errorf("只读下应拒绝: %s", q)
		}
	}
	if n, err := RealRunAsyncGuarded(conn, `DeleteItem {"container": "aegis_orders", "id": "3", "partitionKey": "u2"}`, time.Minute, nil, true); err == nil {
		t.Fatalf("只读的后台任务应拒绝写: %d", n)
	}
	if n, err := RealRunAsyncGuarded(conn, `SELECT * FROM aegis_orders o WHERE o.userId = 'u1'`, time.Minute, nil, true); err != nil || n != 2 {
		t.Fatalf("只读的后台任务读: %d %v", n, err)
	}
	// 多条命令的后台任务逐条执行(#313)
	if n, err := RealRunAsyncGuarded(conn, "SELECT * FROM aegis_orders o WHERE o.userId = 'u1'\nSELECT * FROM aegis_orders o WHERE o.userId = 'u1'", time.Minute, nil, true); err != nil || n != 4 {
		t.Fatalf("两条读命令的后台任务: %d %v", n, err)
	}
}

// 取消:ctx 结束时请求断开、翻页停下,很快返回;之后照常。
func TestCosmos_Cancel(t *testing.T) {
	conn := cosmosConnT(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	started := time.Now()
	_, err := RealRun(ctx, conn, `SELECT * FROM aegis_many`, time.Minute)
	if err == nil || !errors.Is(err, context.Canceled) || time.Since(started) > 2*time.Second {
		t.Fatalf("取消后应很快返回: %v after %s", err, time.Since(started))
	}
	if r, err := RealRun(context.Background(), conn, `SELECT * FROM aegis_orders o WHERE o.userId = 'u1'`, time.Minute); err != nil || len(r.Data) != 2 {
		t.Fatalf("取消之后照常: %+v %v", r, err)
	}
}

// 发布备份点(#337):网关按条件读出源容器、按分区键建备份容器、逐条写入(去掉系统字段);超过上限时不建容器。
func TestCosmos_BackupCopy(t *testing.T) {
	conn := cosmosConnT(t)
	ctx := context.Background()
	drop := func() {
		_, _ = RealRun(context.Background(), conn, `DeleteContainer {"container": "aegis_orders_bak"}`, time.Minute)
	}
	drop()
	t.Cleanup(drop)

	cmd := `INSERT INTO aegis_orders_bak SELECT * FROM aegis_orders o WHERE o.userId = 'u1'`
	target, err := NonSQLBackupCheck(conn.Engine, cmd)
	if err != nil || target != "aegis_orders_bak" {
		t.Fatalf("白名单: %q %v", target, err)
	}
	if exists, err := NonSQLBackupTargetExists(conn, target); err != nil || exists {
		t.Fatalf("备份前目标不应存在: %v %v", exists, err)
	}
	if _, err := NonSQLBackupRun(ctx, conn, cmd, 1); err == nil || !strings.Contains(err.Error(), "上限") {
		t.Fatalf("超过上限应失败: %v", err)
	}
	if exists, _ := NonSQLBackupTargetExists(conn, target); exists {
		t.Fatal("超过上限时不该建备份容器")
	}
	n, err := NonSQLBackupRun(ctx, conn, cmd, 100)
	if err != nil || n != 2 {
		t.Fatalf("备份: %d %v", n, err)
	}
	q := func(c string) [][]string {
		r, err := RealRun(ctx, conn, `SELECT o.id, o.userId, o.name, o.amount, o.addr, o.tags, o.note FROM `+c+` o WHERE o.userId = 'u1' ORDER BY o.id`, time.Minute)
		if err != nil {
			t.Fatalf("%s: %v", c, err)
		}
		return r.Data
	}
	if got, want := q("aegis_orders_bak"), q("aegis_orders"); !slices.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("备份与源不一致:\n%q\n%q", got, want)
	}
	if exists, err := NonSQLBackupTargetExists(conn, target); err != nil || !exists {
		t.Fatalf("备份后目标应存在: %v %v", exists, err)
	}
}
