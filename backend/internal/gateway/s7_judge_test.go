package gateway

import (
	"strings"
	"testing"
)

// 非 SQL 引擎判定的几处低风险收紧(#359)。
func TestNonSQL_S7HighRisk(t *testing.T) {
	high := map[string]func(string) string{
		"mongo": MongoHighRisk, "redis": RedisHighRisk, "es": ElasticsearchHighRisk, "cql": CassandraHighRisk,
	}
	for _, c := range []struct {
		eng, cmd string
		want     bool
	}{
		{"mongo", `db.runCommand({explain: {mapReduce: "c", map: "function(){emit(1,1)}", reduce: "function(k,v){return 1}", out: {inline: 1}}, verbosity: "executionStats"})`, true},
		{"mongo", `db.runCommand({explain: {explain: {mapReduce: "c", map: "f", reduce: "g", out: {inline: 1}}}})`, true},
		{"mongo", `db.runCommand({explain: {find: "c", filter: {a: 1}}})`, false},
		{"cql", `CREATE ROLE r WITH PASSWORD = 'x' AND SUPERUSER = true AND LOGIN = true`, true},
		{"cql", `ALTER ROLE r WITH SUPERUSER = TRUE`, true},
		{"cql", `CREATE USER u WITH PASSWORD 'x' SUPERUSER`, true},
		{"cql", `CREATE ROLE r WITH SUPERUSER = false AND LOGIN = true`, false},
		{"cql", `CREATE USER u WITH PASSWORD 'x' NOSUPERUSER`, false},
		{"cql", `CREATE ROLE r WITH LOGIN = true`, false},
		{"redis", `SCAN 0 MATCH * COUNT 100000000`, true},
		{"redis", `HSCAN h 0 COUNT 500000`, true},
		{"redis", `SCAN 0 COUNT 1000`, false},
		{"es", `DELETE /_data_stream/logs-*`, true},
		{"es", `DELETE /_data_stream/a,b`, true},
		{"es", `DELETE /_data_stream/logs-app`, false},
	} {
		if got := high[c.eng](c.cmd) != ""; got != c.want {
			t.Errorf("%s %s: 高危应为 %v,实际 %v", c.eng, c.cmd, c.want, got)
		}
	}
}

func TestMongo_TrivialFilterIsUnscoped(t *testing.T) {
	for cmd, want := range map[string]bool{
		`db.c.deleteMany({_id: {$exists: true}})`:              true,
		`db.c.deleteMany({$expr: true})`:                       true,
		`db.c.updateMany({$or: [{a: 1}, {}]}, {$set: {b: 1}})`: true,
		`db.c.deleteMany({$and: [{}, {$expr: 1}]})`:            true,
		`db.c.deleteMany({_id: {$exists: false}})`:             false,
		`db.c.deleteMany({$and: [{}, {a: 1}]})`:                false,
		`db.c.deleteMany({a: 1})`:                              false,
	} {
		if got := (mongoDialect{}).UnscopedMutation(cmd); got != want {
			t.Errorf("%s: 无条件应为 %v,实际 %v", cmd, want, got)
		}
	}
}

func TestCQL_QuoteIdent(t *testing.T) {
	if got := cqlQuoteIdent(`a"b`); got != `"a""b"` {
		t.Fatal(got)
	}
	if strings.Count(cqlQuoteIdent(`x`), `"`) != 2 {
		t.Fatal("普通名字只加一对引号")
	}
}
