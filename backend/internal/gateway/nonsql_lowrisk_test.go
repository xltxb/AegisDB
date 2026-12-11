package gateway

import "testing"

// 非 SQL 引擎的低危收紧(#434)。
func TestNonSQL_LowRiskTightening(t *testing.T) {
	// 会读出口令 / 凭据的读命令列为高危
	for _, q := range []string{"CONFIG GET requirepass", "CONFIG GET masterauth", "CONFIG GET *", "ACL LIST", "ACL GETUSER default"} {
		if RedisHighRisk(q) == "" {
			t.Errorf("Redis %s 应判为高危", q)
		}
	}
	if RedisHighRisk("CONFIG GET maxmemory") != "" || RedisHighRisk("GET k") != "" {
		t.Error("普通的 CONFIG GET / GET 不该是高危")
	}
	for _, q := range []string{`db.getUsers({showCredentials: true})`, `db.runCommand({usersInfo: 1, showCredentials: true})`} {
		if MongoHighRisk(q) == "" {
			t.Errorf("Mongo %s 应判为高危", q)
		}
	}
	if MongoHighRisk(`db.runCommand({usersInfo: 1})`) != "" {
		t.Error("不带凭据的 usersInfo 不该是高危")
	}
	// Mongo 备份点:目标与 $project
	for _, q := range []string{
		`db.orders.aggregate([{$out: "system.js"}])`,
		`db.orders.aggregate([{$out: "a$b"}])`,
		`db.orders.aggregate([{$project: {p: "$phone"}}, {$out: "orders_bak"}])`,
		`db.orders.aggregate([{$project: {phone: {$concat: ["$phone", "x"]}}}, {$out: "orders_bak"}])`,
	} {
		if _, err := NonSQLBackupCheck("MongoDB", q); err == nil {
			t.Errorf("应拒绝: %s", q)
		}
	}
	for _, q := range []string{
		`db.orders.aggregate([{$project: {phone: 1, _id: 0}}, {$out: "orders_bak"}])`,
		`db.orders.aggregate([{$match: {k: 1}}, {$project: {secret: false}}, {$out: "orders_bak"}])`,
	} {
		if _, err := NonSQLBackupCheck("MongoDB", q); err != nil {
			t.Errorf("应放行: %s: %v", q, err)
		}
	}
}
