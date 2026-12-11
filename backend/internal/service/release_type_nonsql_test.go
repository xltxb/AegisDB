package service

import (
	"testing"

	"aegisdb/internal/model"
)

// 非 SQL 引擎的发布按判定能力归变更类型:读写归 DML,结构与权限归 DDL(#323)。
func TestReleaseChangeType_NonSQLByCapability(t *testing.T) {
	for _, c := range []struct {
		engine string
		stmts  []string
		want   string // "" = 应被拒
	}{
		{"Redis", []string{"GET user:1", "SET user:1 x", "DEL user:2"}, model.ChangeDML},
		{"Redis", []string{"CONFIG SET maxmemory 1gb"}, model.ChangeDDL},
		{"Redis", []string{"SET a 1", "CONFIG SET maxmemory 1gb"}, ""}, // DML 与 DDL 同单
		{"MongoDB", []string{"db.users.insertOne({a: 1})", "db.users.updateMany({a: 1}, {$set: {b: 2}})"}, model.ChangeDML},
		{"MongoDB", []string{"db.users.createIndex({a: 1})"}, model.ChangeDDL},
		{"Elasticsearch", []string{"PUT /idx"}, model.ChangeDDL},
		{"Elasticsearch", []string{"POST /idx/_doc {\"a\": 1}"}, model.ChangeDML},
		{"DynamoDB", []string{`UPDATE "t" SET a = 1 WHERE pk = 'a'`}, model.ChangeDML},
		{"DynamoDB", []string{`CreateTable {"TableName": "t"}`}, model.ChangeDDL},
		{"Cassandra", []string{"CREATE TABLE t (k int PRIMARY KEY)", "GRANT SELECT ON KEYSPACE ks TO r"}, model.ChangeDDL},
		{"Azure Cosmos DB", []string{`UpsertItem {"container": "c", "partitionKey": "a", "item": {"id": "1"}}`}, model.ChangeDML},
		// 清库、删对象与 SQL 的 TRUNCATE / DROP 一样归 DDL(#361)
		{"Redis", []string{"FLUSHDB"}, model.ChangeDDL},
		{"Redis", []string{"FLUSHDB", "SET a 1"}, ""},
		{"Cassandra", []string{"TRUNCATE ks.t"}, model.ChangeDDL},
		{"MongoDB", []string{"db.users.drop()"}, model.ChangeDDL},
		{"MongoDB", []string{"db.users.deleteMany({a: 1})"}, model.ChangeDML},
		// 认不出的命令(命令表里没有、解析不了)不能当 DML 混进单里(#446)
		{"Redis", []string{"FT.DROPINDEX idx DD"}, ""},
		{"Redis", []string{"SET a 1", "FT.DROPINDEX idx DD"}, ""},
		{"MongoDB", []string{"db.users.fooBar({a: 1})"}, ""},
		{"DynamoDB", []string{`NoSuchApi {"TableName": "t"}`}, ""},
		{"Azure Cosmos DB", []string{`NoSuchOp {"container": "c"}`}, ""},
		// SQL 引擎照旧按动词
		{"MySQL", []string{"UPDATE t SET a = 1 WHERE id = 1"}, model.ChangeDML},
		{"MySQL", []string{"DEL user:2"}, ""},
	} {
		got, err := releaseChangeType("", c.engine, c.stmts)
		if c.want == "" {
			if err == nil {
				t.Errorf("%s %q 应被拒,实际 %s", c.engine, c.stmts, got)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s %q:%s %v,应为 %s", c.engine, c.stmts, got, err, c.want)
		}
	}
	// 声明的类型与内容不符照样拒
	if _, err := releaseChangeType(model.ChangeDDL, "Redis", []string{"SET a 1"}); err == nil {
		t.Error("声明 DDL 的单里有写命令应被拒")
	}
}
