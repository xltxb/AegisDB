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
	if _, err := NonSQLBackupCheck("Elasticsearch", `POST /_reindex`); err == nil {
		t.Error("还没接的引擎应明确报暂不支持")
	}
}

// Redis 只收 COPY 源键 目标键,不带 REPLACE / DB(#329)。
func TestNonSQLBackupCheck_Redis(t *testing.T) {
	if got, err := NonSQLBackupCheck("Redis", `COPY cfg:limits cfg:limits:bak`); err != nil || got != "cfg:limits:bak" {
		t.Fatalf("COPY: %q %v", got, err)
	}
	if got, err := NonSQLBackupCheck("Redis", `copy "user:1" "user:1:bak"`); err != nil || got != "user:1:bak" {
		t.Fatalf("小写与引号: %q %v", got, err)
	}
	for _, cmd := range []string{
		`COPY a b REPLACE`, // 会覆盖已有的键
		`COPY a b DB 2`,    // 复制到别的库
		`COPY a a`,         // 写回源键
		`COPY a`,
		`SET a:bak x`,
		`DUMP a`,
		`RENAME a a:bak`,
		`COPY "a b`, // 引号没合上
	} {
		if target, err := NonSQLBackupCheck("Redis", cmd); err == nil {
			t.Errorf("%s 应被拒,实际目标 %q", cmd, target)
		}
	}
}
