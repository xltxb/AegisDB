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
	if _, err := NonSQLBackupCheck("SomethingElse", `x`); err == nil {
		t.Error("认不出的引擎应明确报暂不支持")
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

// Elasticsearch 只收本集群单个索引到新索引的 _reindex(#331)。
func TestNonSQLBackupCheck_ES(t *testing.T) {
	ok := map[string]string{
		`POST /_reindex {"source": {"index": "orders"}, "dest": {"index": "orders_bak_1208"}}`:                                                                              "orders_bak_1208",
		"POST /_reindex\n{\"source\": {\"index\": \"orders\", \"query\": {\"term\": {\"status\": \"new\"}}, \"_source\": [\"id\"]}, \"dest\": {\"index\": \"orders.bak\"}}": "orders.bak",
	}
	for cmd, want := range ok {
		if got, err := NonSQLBackupCheck("Elasticsearch", cmd); err != nil || got != want {
			t.Errorf("%s:目标 %q %v,应为 %q", cmd, got, err, want)
		}
	}
	for _, cmd := range []string{
		`POST /_reindex {"source": {"index": "orders", "remote": {"host": "http://x:9200"}}, "dest": {"index": "b"}}`, // 别的集群
		`POST /_reindex {"source": {"index": "orders"}, "dest": {"index": "b"}, "script": {"source": "ctx._source.a = 1"}}`,
		`POST /_reindex {"source": {"index": "orders"}, "dest": {"index": "b", "pipeline": "p"}}`, // ingest 管道
		`POST /_reindex {"source": {"index": "orders"}, "dest": {"index": "orders"}}`,             // 写回源索引
		`POST /_reindex {"source": {"index": "orders-*"}, "dest": {"index": "b"}}`,                // 通配
		`POST /_reindex {"source": {"index": "a,b"}, "dest": {"index": "c"}}`,                     // 多个索引
		`POST /_reindex {"source": {"index": "orders", "query": {"script": {"script": "true"}}}, "dest": {"index": "b"}}`,
		`POST /_reindex?slices=auto {"source": {"index": "orders"}, "dest": {"index": "b"}}`,
		`POST /orders/_doc {"a": 1}`,
		`PUT /orders_bak`,
		`POST /_reindex`,
	} {
		if target, err := NonSQLBackupCheck("Elasticsearch", cmd); err == nil {
			t.Errorf("%s 应被拒,实际目标 %q", cmd, target)
		}
	}
}

// DynamoDB 只收 CreateBackup,只许 TableName 与 BackupName(#333)。
func TestNonSQLBackupCheck_Dynamo(t *testing.T) {
	if got, err := NonSQLBackupCheck("DynamoDB", `CreateBackup {"TableName": "orders", "BackupName": "orders-1208"}`); err != nil || got != "orders-1208" {
		t.Fatalf("CreateBackup: %q %v", got, err)
	}
	for _, cmd := range []string{
		`CreateBackup {"TableName": "orders"}`,
		`CreateBackup {"TableName": "orders", "BackupName": "b", "Extra": 1}`,
		`RestoreTableFromBackup {"TargetTableName": "orders", "BackupArn": "arn"}`,
		`ExportTableToPointInTime {"TableArn": "arn", "S3Bucket": "b"}`,
		`DeleteBackup {"BackupArn": "arn"}`,
		`SELECT * FROM "orders"`,
	} {
		if target, err := NonSQLBackupCheck("DynamoDB", cmd); err == nil {
			t.Errorf("%s 应被拒,实际目标 %q", cmd, target)
		}
	}
}

// Cassandra 的备份句由网关执行:INSERT INTO 备份表 SELECT * FROM 源表 [WHERE …](#335)。
func TestNonSQLBackupCheck_Cassandra(t *testing.T) {
	for cmd, want := range map[string]string{
		`INSERT INTO orders_bak SELECT * FROM orders`:                                         "orders_bak",
		`insert into ks.orders_bak select * from ks.orders where user_id = 1;`:                "ks.orders_bak",
		`INSERT INTO Orders_Bak SELECT * FROM orders WHERE user_id IN (1, 2) ALLOW FILTERING`: "orders_bak",
	} {
		if got, err := NonSQLBackupCheck("Cassandra", cmd); err != nil || got != want {
			t.Errorf("%s:目标 %q %v,应为 %q", cmd, got, err, want)
		}
	}
	for _, cmd := range []string{
		`INSERT INTO orders SELECT * FROM orders`,                                    // 写回源表
		`INSERT INTO other.orders_bak SELECT * FROM orders`,                          // 换 keyspace
		`INSERT INTO orders_bak SELECT id FROM orders`,                               // 只收 *
		`INSERT INTO orders_bak SELECT * FROM orders WHERE k = 1; DROP TABLE orders`, // 条件里藏语句
		`INSERT INTO orders_bak (k) VALUES (1)`,
		`CREATE TABLE orders_bak (k int PRIMARY KEY)`,
		`SELECT * FROM orders`,
	} {
		if target, err := NonSQLBackupCheck("Cassandra", cmd); err == nil {
			t.Errorf("%s 应被拒,实际目标 %q", cmd, target)
		}
	}
	if !NonSQLBackupByGateway("Cassandra") || NonSQLBackupByGateway("MongoDB") {
		t.Error("只有读出再写入的引擎由网关执行")
	}
}

// Cosmos DB 的备份句由网关执行:INSERT INTO 备份容器 SELECT * FROM 源容器 [别名] [WHERE …](#337)。
func TestNonSQLBackupCheck_Cosmos(t *testing.T) {
	for cmd, want := range map[string]string{
		`INSERT INTO orders_bak SELECT * FROM orders`:                          "orders_bak",
		`INSERT INTO orders-bak SELECT * FROM orders o WHERE o.status = 'new'`: "orders-bak",
	} {
		if got, err := NonSQLBackupCheck("Azure Cosmos DB", cmd); err != nil || got != want {
			t.Errorf("%s:目标 %q %v,应为 %q", cmd, got, err, want)
		}
	}
	for _, cmd := range []string{
		`INSERT INTO orders SELECT * FROM orders`, // 写回源容器
		`INSERT INTO b SELECT o.id FROM orders o`, // 只收 *
		`UpsertItem {"container": "b", "partitionKey": "a", "item": {"id": "1"}}`,
		`SELECT * FROM orders`,
	} {
		if target, err := NonSQLBackupCheck("Azure Cosmos DB", cmd); err == nil {
			t.Errorf("%s 应被拒,实际目标 %q", cmd, target)
		}
	}
	if !NonSQLBackupByGateway("Azure Cosmos DB") {
		t.Error("Cosmos DB 的备份由网关执行")
	}
}
