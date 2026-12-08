package gateway

import "testing"

// 非 SQL 引擎备份点的白名单(#327):MongoDB 只收 aggregate + $match / $project + $out 到同库的新集合。
func TestNonSQLBackupCheck_Mongo(t *testing.T) {
	for cmd, want := range map[string]string{
		`db.orders.aggregate([{$out: "orders_bak_1208"}])`:                                                         "orders_bak_1208",
		`db.orders.aggregate([{$match: {status: "new"}}, {$project: {_id: 1, amount: 1}}, {$out: "orders_bak"}]);`: "orders_bak",
	} {
		if got, err := NonSQLBackupCheck("MongoDB", cmd); err != nil || got != want {
			t.Errorf("%s:目标 %q %v,应为 %q", cmd, got, err, want)
		}
	}
	for _, cmd := range []string{
		`db.orders.find({})`,                                                           // 不是 aggregate
		`db.orders.aggregate([{$match: {a: 1}}])`,                                      // 没有 $out
		`db.orders.aggregate([{$group: {_id: "$a"}}, {$out: "x"}])`,                    // 只许 $match / $project
		`db.orders.aggregate([{$merge: {into: "x"}}])`,                                 // $merge 会写进已有集合
		`db.orders.aggregate([{$out: {db: "other", coll: "x"}}])`,                      // 写到别的库
		`db.orders.aggregate([{$out: "orders"}])`,                                      // 写回源集合
		`db.getSiblingDB("other").orders.aggregate([{$out: "x"}])`,                     // 换库
		`db.orders.aggregate([{$match: {$where: "sleep(100) || true"}}, {$out: "x"}])`, // 在服务器上执行代码
		`db.orders.aggregate([{$out: "x"}]).toArray()`,                                 // 链式调用
		`db.orders.drop()`,
	} {
		if target, err := NonSQLBackupCheck("MongoDB", cmd); err == nil {
			t.Errorf("%s 应被拒,实际目标 %q", cmd, target)
		}
	}
	if _, err := NonSQLBackupCheck("Redis", `COPY a b`); err == nil {
		t.Error("还没接的引擎应明确报暂不支持")
	}
}
