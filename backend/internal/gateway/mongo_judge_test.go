package gateway

import (
	"slices"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"aegisdb/internal/model"
)

const mongoEngine = "MongoDB"

// 判定(#257):读 / 写 / 结构 / 权限、无条件的多文档写(严格模式)、高危(服务器端 JavaScript、删库、
// 认不出或管理用的数据库命令)、解析不了的命令(最严)。
func TestMongo_Judgement(t *testing.T) {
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
		{`db.orders.find({status: "new"}).sort({_id: -1}).limit(10)`, "select", "allow", "allow"},
		{`db.orders.find({}, {name: 1}).projection({a: 1}).hint({a: 1}).batchSize(5).maxTimeMS(100).pretty()`, "select", "allow", "allow"},
		{`db.getCollection("orders").findOne({_id: ObjectId("5f1d7f3e9b1e8a3c4d5e6f70")})`, "select", "allow", "allow"},
		{`db["order items"].countDocuments({placed: {$gte: ISODate("2026-01-01")}})`, "select", "allow", "allow"},
		{`db.getSiblingDB("other").orders.distinct("name")`, "select", "allow", "allow"},
		{`db.orders.aggregate([{$match: {a: 1}}, {$lookup: {from: "x", localField: "a", foreignField: "b", as: "y"}}])`, "select", "allow", "allow"},
		{`db.orders.find().explain("executionStats")`, "select", "allow", "allow"},
		{`db.orders.getIndexes()`, "select", "allow", "allow"},
		{`db.getCollectionNames()`, "select", "allow", "allow"},
		{`db.stats()`, "select", "allow", "allow"},
		{`db.runCommand({ping: 1})`, "select", "allow", "allow"},
		{`db.runCommand("buildInfo")`, "select", "allow", "allow"},
		{`db.adminCommand({listDatabases: 1})`, "select", "allow", "allow"},
		{`db.runCommand({find: "orders", filter: {a: 1}})`, "select", "allow", "allow"},
		{`show dbs`, "select", "allow", "allow"},
		{`show collections;`, "select", "allow", "allow"},
		{`use other`, "select", "allow", "allow"},
		// 写
		{`db.orders.insertOne({a: 1, s: "db.orders.drop()"})`, "write", "deny", "allow"},
		{`db.orders.insertMany([{a: 1}, {a: 2}])`, "write", "deny", "allow"},
		{`db.orders.updateOne({_id: 1}, {$set: {a: 2}})`, "write", "deny", "allow"},
		{`db.orders.updateMany({status: "x"}, {$set: {a: 2}})`, "write", "deny", "allow"},
		{`db.orders.replaceOne({_id: 1}, {a: 2})`, "write", "deny", "allow"},
		{`db.orders.deleteOne({_id: 1})`, "write", "deny", "allow"},
		{`db.orders.deleteMany({status: "old"})`, "write", "deny", "allow"},
		{`db.orders.findOneAndUpdate({_id: 1}, {$inc: {n: 1}})`, "write", "deny", "allow"},
		{`db.orders.aggregate([{$match: {}}, {$out: "copy"}])`, "write", "deny", "allow"},
		{`db.orders.aggregate([{$merge: {into: "copy"}}])`, "write", "deny", "allow"},
		{`db.runCommand({aggregate: "orders", pipeline: [{$out: "copy"}], cursor: {}})`, "write", "deny", "allow"},
		{`db.runCommand({insert: "orders", documents: [{a: 1}]})`, "write", "deny", "allow"},
		{`db.runCommand({delete: "orders", deletes: [{q: {a: 1}, limit: 0}]})`, "write", "deny", "allow"},
		// 无条件的多文档写:严格模式
		{`db.orders.deleteMany({})`, "write", "deny", "approve"},
		{`db.orders.deleteMany()`, "write", "deny", "approve"},
		{`db.orders.remove({})`, "write", "deny", "approve"},
		{`db.orders.updateMany({}, {$set: {a: 1}})`, "write", "deny", "approve"},
		{`db.orders.update({}, {$set: {a: 1}}, {multi: true})`, "write", "deny", "approve"},
		{`db.runCommand({delete: "orders", deletes: [{q: {}, limit: 0}]})`, "write", "deny", "approve"},
		{`db.runCommand({update: "orders", updates: [{q: {}, u: {$set: {a: 1}}, multi: true}]})`, "write", "deny", "approve"},
		{`db.orders.deleteOne({})`, "write", "deny", "allow"}, // 只删一条
		// 结构
		{`db.orders.drop()`, "ddl", "deny", "allow"},
		{`db.getCollection("orders").drop()`, "ddl", "deny", "allow"},
		{`db.orders.createIndex({a: 1}, {unique: true})`, "ddl", "deny", "allow"},
		{`db.orders.dropIndex("a_1")`, "ddl", "deny", "allow"},
		{`db.orders.renameCollection("orders2")`, "ddl", "deny", "allow"},
		{`db.createCollection("x", {capped: true, size: 1024})`, "ddl", "deny", "allow"},
		{`db.createView("v", "orders", [{$project: {a: 1}}])`, "ddl", "deny", "allow"},
		{`db.runCommand({collMod: "orders", validator: {}})`, "ddl", "deny", "allow"},
		{`db.runCommand({drop: "orders"})`, "ddl", "deny", "allow"},
		// 权限
		{`db.createUser({user: "u", pwd: "p", roles: []})`, "grant", "deny", "allow"},
		{`db.grantRolesToUser("u", ["readWrite"])`, "grant", "deny", "allow"},
		{`db.runCommand({revokeRolesFromUser: "u", roles: ["read"]})`, "grant", "deny", "allow"},
		// 高危:删库、服务器端 JavaScript、认不出或管理用的命令 —— 哪里都要审批
		{`db.dropDatabase()`, "ddl", "deny", "approve"},
		{`db.getSiblingDB("other").dropDatabase()`, "ddl", "deny", "approve"},
		{`db.runCommand({dropDatabase: 1})`, "ddl", "deny", "approve"},
		{`db.orders.find({$where: "this.a > 1"})`, "select", "approve", "approve"},
		{`db.orders.find({$expr: {$function: {body: "function(){return true}", args: [], lang: "js"}}})`, "select", "approve", "approve"},
		{`db.orders.aggregate([{$group: {_id: 1, x: {$accumulator: {init: "function(){}"}}}}])`, "select", "approve", "approve"},
		{`db.orders.mapReduce("function(){}", "function(){}", {out: "x"})`, "write", "deny", "approve"},
		{`db.runCommand({mapReduce: "orders", map: "", reduce: "", out: "x"})`, "write", "deny", "approve"},
		{`db.adminCommand({shutdown: 1})`, "write", "deny", "approve"},
		{`db.adminCommand({setParameter: 1, x: 1})`, "write", "deny", "approve"},
		{`db.killOp(123)`, "write", "deny", "approve"},
		// 认不出的方法、解析不了的命令:不当读(能力按写;认不出的方法 Runner 也不执行)
		{`db.orders.bulkWrite([{deleteMany: {filter: {}}}])`, "write", "deny", "allow"},
		{`db.orders.find().forEach(function(d){ db.x.insertOne(d) })`, "write", "deny", "allow"},
		{`db.orders.find(); db.orders.drop()`, "write", "deny", "allow"}, // 整段不是一条命令;逐条判时 drop 是结构
		{`db.orders.find({a: 1, a: 2})`, "write", "deny", "allow"},
		{`load("x.js")`, "write", "deny", "allow"},
		{`printjson(db.orders.drop())`, "write", "deny", "allow"},
		{`db.orders.find(` + "`${x}`" + `)`, "write", "deny", "allow"},
		// 字符串、注释里的不算
		{`db.orders.find({note: "deleteMany({})"}) // db.orders.drop()`, "select", "allow", "allow"},
		{`db.orders.find({note: '$where'})`, "select", "allow", "allow"},
		{"db.orders\n  .find({a: 1})\n  .limit(1)", "select", "allow", "allow"},
	}
	for _, c := range cases {
		if got := StatementCapability(mongoEngine, c.cmd); got != c.cap {
			t.Errorf("%s: 能力 %s,应为 %s", c.cmd, got, c.cap)
		}
		if v := prod.EvaluateFor([]int64{1}, mongoEngine, "PROD", c.cmd); v.Action != c.prod {
			t.Errorf("生产 %s: %s(%s),应为 %s", c.cmd, v.Action, v.Rule, c.prod)
		}
		if v := dev.EvaluateFor([]int64{1}, mongoEngine, "DEV", c.cmd); v.Action != c.dev {
			t.Errorf("开发 %s: %s(%s),应为 %s", c.cmd, v.Action, v.Rule, c.dev)
		}
	}
}

func TestMongo_HighRiskRule(t *testing.T) {
	for cmd, op := range map[string]string{
		`db.dropDatabase()`:                         "dropDatabase",
		`db.orders.find({$where: "1"})`:             "$where",
		`db.adminCommand({shutdown: 1})`:            "runCommand shutdown",
		`db.runCommand({killOp: 1, op: 1})`:         "runCommand killOp",
		`db.orders.mapReduce("m", "r", {out: "x"})`: "mapReduce",
		`db.orders.find()`:                          "",
		`db.orders.drop()`:                          "",
	} {
		if got := MongoHighRisk(cmd); got != op {
			t.Errorf("MongoHighRisk(%s) = %q,应为 %q", cmd, got, op)
		}
	}
	v := NewRiskEngine(&fakeStore{strict: true}).EvaluateFor([]int64{1}, mongoEngine, "DEV", `db.orders.find({$where: "1"})`)
	if v.Ref == nil || v.Ref.Code != model.RuleMongoHighRisk {
		t.Fatalf("规则: %+v", v)
	}
}

func TestMongo_Split(t *testing.T) {
	cases := map[string][]string{
		"db.a.find()":                          {"db.a.find()"},
		"db.a.find(); db.b.find();":            {"db.a.find()", "db.b.find()"},
		"db.a.find()\ndb.b.find()":             {"db.a.find()", "db.b.find()"},
		"db.a.find({\n  x: 1\n})\n.limit(2)":   {"db.a.find({   x: 1 }) .limit(2)"},
		"db.a.find({s: \"a;b\\\"\"}) // ; c\n": {`db.a.find({s: "a;b\""})`},
		"db.a.insertOne({a: 1,\nb: 2})":        {"db.a.insertOne({a: 1, b: 2})"},
		"/* x; */ db.a.find()":                 {"db.a.find()"},
		"show dbs\nuse x":                      {"show dbs", "use x"},
	}
	for in, want := range cases {
		if got := SplitForJudge(mongoEngine, in); !slices.Equal(got, want) {
			t.Errorf("%q 拆成 %q,应为 %q", in, got, want)
		}
	}
}

func TestMongo_Parse(t *testing.T) {
	c, err := mongoParse(`db.getSiblingDB("d").getCollection("a.b").find({n: NumberLong("9007199254740993"), i: 5, f: 1.5, big: 3000000000,
		d: ISODate("2026-01-02T03:04:05Z"), r: /ab+c/i, u: UUID("0123456789abcdef0123456789abcdef"), x: 0x1F, s: 'it\'s', k: [1, "2", null, true],
		"q k": {$in: [MinKey(), MaxKey()]}, dec: NumberDecimal("1.10"), oid: new ObjectId("5f1d7f3e9b1e8a3c4d5e6f70"), ts: Timestamp(1, 2)})`)
	if err != nil {
		t.Fatal(err)
	}
	if c.DB != "d" || c.Coll != "a.b" || c.Method() != "find" {
		t.Fatalf("%+v", c)
	}
	f := c.Calls[0].Args[0].(bson.D)
	get := func(k string) any { v, _ := mongoLookup(f, k); return v }
	if get("n") != int64(9007199254740993) || get("i") != int32(5) || get("f") != 1.5 || get("big") != int64(3000000000) || get("x") != int32(31) ||
		get("s") != "it's" {
		t.Fatalf("数字 / 字符串: %+v", f)
	}
	if r, ok := get("r").(bson.Regex); !ok || r.Pattern != "ab+c" || r.Options != "i" {
		t.Fatalf("正则: %#v", get("r"))
	}
	if d, ok := get("d").(bson.DateTime); !ok || d.Time().UTC().Format("2006-01-02T15:04:05Z") != "2026-01-02T03:04:05Z" {
		t.Fatalf("时间: %#v", get("d"))
	}
	if b, ok := get("u").(bson.Binary); !ok || b.Subtype != 4 || len(b.Data) != 16 {
		t.Fatalf("UUID: %#v", get("u"))
	}
	if _, ok := get("oid").(bson.ObjectID); !ok {
		t.Fatalf("ObjectId: %#v", get("oid"))
	}
	if ts, ok := get("ts").(bson.Timestamp); !ok || ts.T != 1 || ts.I != 2 {
		t.Fatalf("Timestamp: %#v", get("ts"))
	}
	for _, bad := range []string{
		`db.a.find(`, `db.a.find({a: })`, `db.a.find(x)`, `db.a.find({a: 1}) db.b.find()`, `db.a.find({a: 1, a: 2})`,
		`db.a.find(function(){})`, `db.a.find({a: ObjectId("zz")})`, `db`, `db.a`, `print(1)`, `db.a.find().b`,
	} {
		if _, err := mongoParse(bad); err == nil {
			t.Errorf("%s 应解析失败", bad)
		}
	}
}

// 只读执行能放行的命令。
func TestMongo_ReadOnlyCommands(t *testing.T) {
	for cmd, ok := range map[string]bool{
		`db.a.find({x: 1}).limit(5)`:              true,
		`db.a.aggregate([{$group: {_id: "$x"}}])`: true,
		`show dbs`:                      true,
		`db.runCommand({ping: 1})`:      true,
		`db.a.find({$where: "true"})`:   false,
		`db.a.aggregate([{$out: "b"}])`: false,
		`db.a.insertOne({})`:            false,
		`db.runCommand({shutdown: 1})`:  false,
		`db.a.find().forEach(x)`:        false,
		`db.a.find().map(x => x)`:       false,
	} {
		c, err := mongoParse(cmd)
		if got := err == nil && mongoReadOnlyCmd(c); got != ok {
			t.Errorf("%s: 只读 %v,应为 %v", cmd, got, ok)
		}
	}
	if !ReadOnlyStatements(mongoEngine, `db.a.find()`) || ReadOnlyStatements(mongoEngine, `db.a.drop()`) {
		t.Error("ReadOnlyStatements")
	}
}

// 结果的单元格。
func TestMongo_Cells(t *testing.T) {
	oid, _ := bson.ObjectIDFromHex("5f1d7f3e9b1e8a3c4d5e6f70")
	dec, _ := bson.ParseDecimal128("1.10")
	r := mongoDocsResult([]bson.D{
		{{Key: "_id", Value: oid}, {Key: "n", Value: int64(1) << 60}, {Key: "f", Value: 0.1}, {Key: "dec", Value: dec},
			{Key: "nested", Value: bson.D{{Key: "b", Value: int32(1)}, {Key: "a", Value: bson.A{"x", nil}}}}, {Key: "null", Value: nil}},
		{{Key: "extra", Value: true}, {Key: "_id", Value: int32(2)}},
	}, "f")
	if !slices.Equal(r.Columns, []string{"f", "_id", "n", "dec", "nested", "null", "extra"}) {
		t.Fatalf("列: %q", r.Columns)
	}
	var rows [][]string
	for row, err := range r.Rows {
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	want := [][]string{
		{"0.1", "5f1d7f3e9b1e8a3c4d5e6f70", "1152921504606846976", "1.10", `{"b":1,"a":["x",null]}`, "null", ""},
		{"", "2", "", "", "", "", "true"},
	}
	if !slices.EqualFunc(rows, want, slices.Equal) {
		t.Fatalf("单元格:\n%q\n应为\n%q", rows, want)
	}
	if mongoIndexName(bson.D{{Key: "a", Value: int32(1)}, {Key: "b", Value: int32(-1)}, {Key: "t", Value: "text"}}) != "a_1_b_-1_t_text" {
		t.Error("索引名")
	}
}

func TestMongo_Hosts(t *testing.T) {
	for in, want := range map[string]string{
		"h":           "h:27017",
		"h:1":         "h:1",
		"a:1, b ,c:3": "a:1,b:27017,c:3",
		"[::1]:5":     "[::1]:5",
		"::1":         "[::1]:27017",
		"h;x":         "",
		"h:0":         "",
		"":            "",
	} {
		hs, err := mongoHosts(in, 27017)
		got := ""
		if err == nil {
			got = joinComma(hs)
		}
		if got != want {
			t.Errorf("mongoHosts(%q) = %q %v,应为 %q", in, got, err, want)
		}
	}
}

func joinComma(s []string) string {
	out := ""
	for i, x := range s {
		if i > 0 {
			out += ","
		}
		out += x
	}
	return out
}

// 按集合限定的敏感字段:集合名写在字符串里(getCollection('t')、$lookup 的 from)也要认得。
func TestMongo_SensitiveCollections(t *testing.T) {
	rules := []SensitiveRule{{Table: "t_person", Column: "phone"}}
	for _, cmd := range []string{
		`db.t_person.find()`,
		`db.getCollection('t_person').find()`,
		`db['t_person'].find()`,
		`db.orders.aggregate([{$lookup: {from: 't_person', localField: 'p', foreignField: '_id', as: 'x'}}])`,
	} {
		if plan := sensitiveMaskPlan(cmd, []string{"_id", "phone"}, rules); plan[1] == "" {
			t.Errorf("%s: phone 没有打码", cmd)
		}
	}
	if plan := sensitiveMaskPlan(`db.orders.find()`, []string{"_id", "phone"}, rules); len(plan) != 0 {
		t.Errorf("别的集合不该打码: %v", plan)
	}
}

// 文档型结果的打码补充:字段路径引用了敏感字段、引用整份文档、嵌套在文档里的敏感字段。
func TestMongo_MaskPlan(t *testing.T) {
	rules := []SensitiveRule{{Table: "t_person", Column: "phone", Style: MaskFull}}
	cols := []string{"_id", "x", "addr"}
	data := [][]string{{"1", "a", `{"city":"bj","phone":"138"}`}}
	for cmd, want := range map[string][]int{
		`db.t_person.aggregate([{$project: {x: "$phone"}}])`:      {0, 1, 2},
		`db.t_person.aggregate([{$group: {_id: "$addr.phone"}}])`: {0, 1, 2},
		`db.t_person.find({}, {x: "$$ROOT"})`:                     {0, 1, 2},
		`db.t_person.find({}, {addr: 1})`:                         {2},
		`db.t_person.distinct("addr.phone")`:                      {2}, // 嵌套的那一列
		`db.orders.aggregate([{$project: {x: "$phone"}}])`:        nil, // 规则限定在 t_person
		`db.t_person.aggregate([{$project: {x: "$city"}}])`:       {2},
	} {
		plan := mongoMaskPlan(cmd, cols, data, rules)
		var got []int
		for i := range cols {
			if _, ok := plan[i]; ok {
				got = append(got, i)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: 打码 %v,应为 %v", cmd, got, want)
		}
	}
	kv := mongoMaskPlan(`db.t_person.aggregate([{$project: {x: {$objectToArray: "$addr"}}}])`, []string{"_id", "x"},
		[][]string{{"1", `[{"k":"city","v":"bj"},{"k":"phone","v":"138"}]`}}, rules)
	if _, ok := kv[1]; !ok {
		t.Errorf("k / v 形式: %v", kv)
	}
	if plan := mongoMaskPlan(`db.t_person.distinct("phone")`, []string{"addr.phone"}, nil, rules); plan[0] != MaskFull {
		t.Errorf("带点的列名: %v", plan)
	}
}
