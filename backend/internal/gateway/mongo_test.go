package gateway

// MongoDB 的集成测试(#257)。
//
// AEGISDB_TEST_MONGO=host:port/用户/口令/库,用户的认证库就是这个库,要有这个库的 readWrite 与 dbAdmin:
//
//	docker run -d --name mongo -p 27017:27017 -e MONGO_INITDB_ROOT_USERNAME=root -e MONGO_INITDB_ROOT_PASSWORD=rootpw mongo:8.0
//	docker exec mongo mongosh -u root -p rootpw --eval 'db.getSiblingDB("aegis").createUser({user:"app",pwd:"apppw",roles:[{role:"readWrite",db:"aegis"},{role:"dbAdmin",db:"aegis"}]})'
//	AEGISDB_TEST_MONGO=127.0.0.1:27017/app/apppw/aegis

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"aegisdb/internal/model"
)

func mongoConnT(t *testing.T) *model.Connection {
	t.Helper()
	v := os.Getenv("AEGISDB_TEST_MONGO")
	if v == "" {
		t.Skip("未设置 AEGISDB_TEST_MONGO")
	}
	p := strings.SplitN(v, "/", 4)
	if len(p) < 4 {
		t.Fatal("AEGISDB_TEST_MONGO 的格式是 host:port/用户/口令/库")
	}
	host, port := p[0], 27017
	if i := strings.LastIndexByte(host, ':'); i > 0 {
		n, err := strconv.Atoi(host[i+1:])
		if err != nil {
			t.Fatal(err)
		}
		host, port = host[:i], n
	}
	conn := &model.Connection{ID: 9257, Name: "mongo", Engine: "MongoDB", Host: host, Port: port, Username: p[1], Password: p[2],
		Database: p[3], EngineOptions: model.ConnOptions{"authSource": p[3]}}
	t.Cleanup(func() { closeCachedRunners("mongodb") })
	ctx := context.Background()
	for _, q := range []string{
		"db.aegis_orders.drop()", "db.aegis_items.drop()", "db.aegis_slow.drop()", "db.v_orders.drop()",
		`db.aegis_orders.insertMany([
			{_id: 1, name: "zhang", phone: "13800138000", amount: NumberDecimal("10.50"), placed: ISODate("2026-12-01T08:00:00.123Z"),
			 tags: ["a", "b"], addr: {city: "北京", zip: "100000"}, ok: true, ref: ObjectId("5f1d7f3e9b1e8a3c4d5e6f70")},
			{_id: 2, name: "li", phone: "13900139000", amount: NumberDecimal("20"), placed: ISODate("2026-12-02T09:00:00Z"),
			 tags: [], ok: false, n: NumberLong("9007199254740993")},
			{_id: 3, name: "wang", amount: NumberDecimal("5"), note: null}
		])`,
		`db.aegis_items.insertOne({sku: "x", qty: 1})`,
		`db.createView("v_orders", "aegis_orders", [{$project: {name: 1}}])`,
	} {
		if _, err := RealRun(ctx, conn, q, time.Minute); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return conn
}

func TestMongo_ExecuteAndBrowse(t *testing.T) {
	conn := mongoConnT(t)
	ctx := context.Background()
	run := func(q string) ExecResult {
		t.Helper()
		r, err := RealRun(ctx, conn, q, time.Minute)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}

	r := run(`db.aegis_orders.find({}, {name: 1, amount: 1, placed: 1, tags: 1, addr: 1, ok: 1, ref: 1, n: 1, note: 1}).sort({_id: 1})`)
	wantCols := []string{"name", "amount", "placed", "tags", "addr", "ok", "ref", "n", "note", "_id"}
	if !slices.Equal(r.Columns, wantCols) {
		t.Fatalf("列序按投影:%q", r.Columns)
	}
	want := [][]string{
		{"zhang", "10.50", "2026-12-01T08:00:00.123Z", `["a","b"]`, `{"city":"北京","zip":"100000"}`, "true", "5f1d7f3e9b1e8a3c4d5e6f70", "", "", "1"},
		{"li", "20", "2026-12-02T09:00:00.000Z", "[]", "", "false", "", "9007199254740993", "", "2"},
		{"wang", "5", "", "", "", "", "", "", "null", "3"},
	}
	if !slices.EqualFunc(r.Data, want, slices.Equal) {
		t.Fatalf("查询:\n%q\n应为\n%q", r.Data, want)
	}
	if r = run(`db.getCollection("aegis_orders").find({amount: {$gte: NumberDecimal("10")}}).sort({name: -1}).limit(1).skip(0)`); len(r.Data) != 1 || r.Data[0][0] != "1" {
		t.Fatalf("sort / limit: %+v", r)
	}
	if r = run(`db.aegis_orders.findOne({name: /^w/})`); len(r.Data) != 1 || r.Data[0][1] != "wang" {
		t.Fatalf("findOne: %+v", r)
	}
	for q, n := range map[string]string{
		`db.aegis_orders.countDocuments({ok: {$exists: true}})`: "2",
		`db.aegis_orders.find({amount: {$gt: 1}}).count()`:      "3",
		`db.aegis_orders.estimatedDocumentCount()`:              "3",
		`db.aegis_orders.countDocuments({nope: 1})`:             "0",
	} {
		if r = run(q); len(r.Data) != 1 || r.Data[0][0] != n || r.Columns[0] != "count" {
			t.Errorf("%s: %+v", q, r)
		}
	}
	if r = run(`db.aegis_orders.distinct("name", {_id: {$lt: 3}})`); !slices.EqualFunc(r.Data, [][]string{{"li"}, {"zhang"}}, slices.Equal) {
		t.Fatalf("distinct: %+v", r)
	}
	if r = run(`db.aegis_orders.aggregate([{$group: {_id: null, total: {$sum: "$amount"}}}])`); len(r.Data) != 1 || r.Data[0][1] != "35.50" {
		t.Fatalf("aggregate: %+v", r)
	}
	if r = run(`db.aegis_orders.find({_id: 1}).explain()`); len(r.Data) != 1 || !slices.Contains(r.Columns, "queryPlanner") {
		t.Fatalf("explain: %+v", r)
	}

	// 写:影响行数
	// 按顺序执行(后一条依赖前一条的结果)
	for _, w := range []struct {
		q string
		n int
	}{
		{`db.aegis_items.insertMany([{sku: "y", qty: 2}, {sku: "z", qty: 3}])`, 2},
		{`db.aegis_items.updateMany({qty: {$gte: 2}}, {$inc: {qty: 10}})`, 2},
		{`db.aegis_items.updateOne({sku: "new"}, {$set: {qty: 0}}, {upsert: true})`, 1},
		{`db.aegis_items.replaceOne({sku: "x"}, {sku: "x", qty: 100})`, 1},
		{`db.aegis_items.deleteOne({sku: "z"})`, 1},
		{`db.aegis_items.deleteMany({qty: {$gt: 1000}})`, 0},
		{`db.runCommand({insert: "aegis_items", documents: [{sku: "w"}]})`, -1}, // 回复作为一行
	} {
		q, n := w.q, w.n
		r := run(q)
		if n >= 0 && (r.Rows != n || len(r.Columns) != 0) {
			t.Errorf("%s: 影响 %d 行,应为 %d(%+v)", q, r.Rows, n, r)
		}
	}
	if r = run(`db.aegis_items.findOneAndUpdate({sku: "x"}, {$set: {qty: 1}}, {returnDocument: "after", projection: {_id: 0}})`); len(r.Data) != 1 || r.Data[0][1] != "1" {
		t.Fatalf("findOneAndUpdate: %+v", r)
	}
	// DDL
	run(`db.aegis_items.createIndex({sku: 1}, {unique: true})`)
	if r = run(`db.aegis_items.getIndexes()`); len(r.Data) != 2 || !slices.ContainsFunc(r.Data, func(row []string) bool { return slices.Contains(row, "sku_1") }) {
		t.Fatalf("getIndexes: %+v", r)
	}
	if _, err := RealRun(ctx, conn, `db.aegis_items.insertOne({sku: "x"})`, time.Minute); err == nil || !strings.Contains(err.Error(), "duplicate key") {
		t.Fatalf("唯一索引冲突应报错: %v", err)
	}
	run(`db.aegis_items.dropIndex("sku_1")`)
	run(`db.aegis_items.renameCollection("aegis_items2")`)
	run(`db.aegis_items2.renameCollection("aegis_items")`)
	if r = run(`show collections`); !slices.ContainsFunc(r.Data, func(row []string) bool { return row[0] == "aegis_items" }) {
		t.Fatalf("show collections: %+v", r)
	}
	if r = run(`db.runCommand({ping: 1})`); len(r.Data) != 1 || r.Data[0][0] != "1" {
		t.Fatalf("runCommand: %+v", r)
	}
	if r = run(`db.getName()`); r.Data[0][0] != conn.Database {
		t.Fatalf("getName: %+v", r)
	}

	// 不执行的
	for q, frag := range map[string]string{
		`use other`:                                    "use",
		`db.aegis_items.bulkWrite([])`:                 "bulkWrite",
		`db.aegis_items.find().forEach(printjson)`:     "",
		`db.aegis_items.find({}, {}, {weird: 1})`:      "weird",
		`db.aegis_items.updateOne({}, {qty: 1})`:       "replaceOne",
		`db.aegis_items.find({a: 1, a: 2})`:            "重复",
		`db.aegis_items.find(); db.aegis_items.drop()`: "一条",
	} {
		if _, err := RealRun(ctx, conn, q, time.Minute); err == nil || !strings.Contains(err.Error(), frag) {
			t.Errorf("%s 应报错(含 %q): %v", q, frag, err)
		}
	}

	// 浏览
	groups, err := RealSchema(conn)
	if err != nil || len(groups) != 1 || groups[0].Database != conn.Database ||
		!slices.Contains(groups[0].Tables, "aegis_orders") || !slices.Contains(groups[0].Tables, "v_orders") {
		t.Fatalf("库表树: %+v %v", groups, err)
	}
	cols, err := TableColumns(conn, "aegis_orders")
	if err != nil || len(cols) < 5 || cols[0] != "_id" || !slices.Contains(cols, "phone") {
		t.Fatalf("字段: %v %v", cols, err)
	}
	tables, mcols, err := RealMetadata(conn)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]string{}
	for _, tb := range tables {
		kinds[tb.Table] = tb.Kind
	}
	if kinds["aegis_orders"] != "table" || kinds["v_orders"] != "view" {
		t.Fatalf("元数据的集合: %+v", tables)
	}
	found := 0
	for _, c := range mcols {
		if c.Table == "aegis_orders" {
			switch c.Name {
			case "_id":
				found++
				if !c.IsPK || c.Nullable || c.DataType != "int" {
					t.Errorf("_id: %+v", c)
				}
			case "phone":
				found++
				if !c.Nullable || c.DataType != "string" {
					t.Errorf("phone: %+v", c)
				}
			case "note":
				found++
				if c.DataType != "null" {
					t.Errorf("note: %+v", c)
				}
			}
		}
	}
	if found != 3 {
		t.Fatalf("元数据的字段: %+v", mcols)
	}
	src, err := RealObjectSource(conn, "", "view", "v_orders")
	if err != nil || !strings.Contains(src, `"viewOn": "aegis_orders"`) {
		t.Fatalf("视图定义: %s %v", src, err)
	}
	if src, err = RealObjectSource(conn, "", "table", "aegis_orders"); err != nil || !strings.Contains(src, `"indexes"`) {
		t.Fatalf("集合定义: %s %v", src, err)
	}
	if c := Check(conn); c.Kind != CheckOK {
		t.Fatalf("连通性: %+v", c)
	}
	bad := *conn
	bad.Password = "wrong"
	if c := Check(&bad); c.Kind != CheckAuthFailed {
		t.Fatalf("口令错应归为认证失败: %+v", c)
	}
}

func TestMongo_ReadOnly(t *testing.T) {
	conn := mongoConnT(t)
	ro := WithReadOnlyGuard(context.Background())
	if r, err := RealRun(ro, conn, `db.aegis_orders.find({_id: 1}, {name: 1})`, time.Minute); err != nil || len(r.Data) != 1 {
		t.Fatalf("只读下的查询应照常: %+v %v", r, err)
	}
	for _, q := range []string{
		`db.aegis_orders.insertOne({_id: 9})`,
		`db.aegis_orders.find({$where: "true"})`,
		`db.aegis_orders.aggregate([{$out: "x"}])`,
		`db.runCommand({unknownCmd: 1})`,
		`db.aegis_orders.drop()`,
	} {
		if _, err := RealRun(ro, conn, q, time.Minute); err == nil {
			t.Errorf("只读下应拒绝: %s", q)
		}
	}
	if n, err := RealRunAsyncGuarded(conn, `db.aegis_orders.deleteOne({_id: 3})`, time.Minute, nil, true); err == nil {
		t.Fatalf("只读的后台任务应拒绝写: %d", n)
	}
	if n, err := RealRunAsyncGuarded(conn, `db.aegis_orders.find()`, time.Minute, nil, true); err != nil || n != 3 {
		t.Fatalf("只读的后台任务读: %d %v", n, err)
	}
	// 多条命令的后台任务逐条执行(#313)
	if n, err := RealRunAsyncGuarded(conn, "db.aegis_orders.find()\ndb.aegis_orders.find()", time.Minute, nil, true); err != nil || n != 6 {
		t.Fatalf("两条读命令的后台任务: %d %v", n, err)
	}
}

// 取消:ctx 结束后 Runner 按 comment 找到服务器上的操作并 killOp。
func TestMongo_Cancel(t *testing.T) {
	conn := mongoConnT(t)
	docs := make([]string, 60)
	for i := range docs {
		docs[i] = "{i: " + strconv.Itoa(i) + "}"
	}
	if _, err := RealRun(context.Background(), conn, "db.aegis_slow.insertMany(["+strings.Join(docs, ",")+"])", time.Minute); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := RealRun(ctx, conn, `db.aegis_slow.find({$where: "sleep(200) || true"})`, time.Minute)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 5*time.Second {
		t.Fatalf("取消后应很快返回: %v after %s", err, time.Since(started))
	}
	mr, err := mongoRunnerFor(conn)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		cur, err := mr.client.Database("admin").Aggregate(context.Background(), bson.A{
			bson.D{{Key: "$currentOp", Value: bson.D{}}},
			bson.D{{Key: "$match", Value: bson.D{{Key: "command.comment", Value: bson.D{{Key: "$regex", Value: "^aegisdb:"}}}}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		var ops []bson.M
		if err := cur.All(context.Background(), &ops); err != nil {
			t.Fatal(err)
		}
		if len(ops) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("取消后服务器上的操作还在: %v", ops)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if r, err := RealRun(context.Background(), conn, "db.aegis_orders.countDocuments({})", time.Minute); err != nil || r.Data[0][0] != "3" {
		t.Fatalf("取消之后照常: %+v %v", r, err)
	}
}

// 发布备份点(#327):目标集合不存在时 aggregate + $out 复制出一份;复制后目标就存在了,再备份会被拒。
func TestMongo_BackupCommand(t *testing.T) {
	conn := mongoConnT(t)
	ctx := context.Background()
	_, _ = RealRun(ctx, conn, `db.aegis_orders_bak.drop()`, time.Minute)
	t.Cleanup(func() { _, _ = RealRun(context.Background(), conn, `db.aegis_orders_bak.drop()`, time.Minute) })

	cmd := `db.aegis_orders.aggregate([{$match: {amount: {$gte: NumberDecimal("10")}}}, {$out: "aegis_orders_bak"}])`
	target, err := NonSQLBackupCheck(conn.Engine, cmd)
	if err != nil || target != "aegis_orders_bak" {
		t.Fatalf("白名单: %q %v", target, err)
	}
	if exists, err := NonSQLBackupTargetExists(conn, target); err != nil || exists {
		t.Fatalf("备份前目标不应存在: %v %v", exists, err)
	}
	// 先占住目标(#442):检查之后有人抢先建了同名集合时占位失败;没人抢时占住、照常复制
	if _, err := RealRun(ctx, conn, `db.createCollection("aegis_orders_bak")`, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := NonSQLBackupClaim(conn, target); err == nil || !strings.Contains(err.Error(), "已经存在") {
		t.Fatalf("别人先建了同名集合时占位应失败: %v", err)
	}
	_, _ = RealRun(ctx, conn, `db.aegis_orders_bak.drop()`, time.Minute)
	if err := NonSQLBackupClaim(conn, target); err != nil {
		t.Fatalf("占住目标: %v", err)
	}
	if _, err := RealRun(ctx, conn, cmd, time.Minute); err != nil {
		t.Fatalf("备份: %v", err)
	}
	if r, err := RealRun(ctx, conn, `db.aegis_orders_bak.countDocuments({})`, time.Minute); err != nil || r.Data[0][0] != "2" {
		t.Fatalf("备份的文档数: %+v %v", r, err)
	}
	if exists, err := NonSQLBackupTargetExists(conn, target); err != nil || !exists {
		t.Fatalf("备份后目标应存在: %v %v", exists, err)
	}
}
