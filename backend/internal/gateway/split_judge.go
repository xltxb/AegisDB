package gateway

import (
	"strings"

	"aegisdb/pkg/sqlutil"
)

// SplitForJudge splits a command into the statements to judge, reading `--` the
// way the TARGET engine does.
//
// The shared splitter follows standard SQL, where `--` always starts a comment.
// MySQL (and everything speaking its protocol) only does so when whitespace or a
// control character follows: `SELECT 1--1 INTO OUTFILE '/tmp/p'` is "1 minus -1"
// to the server. The splitter drops `--1 INTO OUTFILE …` as a comment, the judge
// sees `SELECT 1`, and a single statement is sent to the server as the ORIGINAL
// text — so whatever hides after `--x` (INTO OUTFILE, load_file(…)) runs unjudged.
//
// On MySQL-family engines every `--` not followed by whitespace is therefore
// rewritten to `- -` before splitting: the server reads both spellings as two
// minus signs, so the meaning is unchanged, but the splitter no longer sees a
// comment. Only the judged text changes; what is executed and audited is still
// the caller's original.
//
// Other engines are left alone ON PURPOSE. On PostgreSQL `--` is always a
// comment, and treating `--'` as code there would let that quote open a literal
// that swallows the next separator — merging a stacked statement into this one,
// the one direction the splitter must never err in (see SplitStatements).
//
// `#` 行注释(MySQL 系)拆分器同样不认,开头的 `#` 注释由 ParseVerb 跳过(见 skipLeadingHash)。
//
// SQL Server 按 T-SQL 词法拆(GO 批次、方括号、嵌套注释、不带分号的语句),给出规范化之后的语句,
// 见 mssql_split.go。
func SplitForJudge(engine, sql string) []string {
	if isMSSQL(engine) {
		return mssqlJudgeUnits(sql)
	}
	if isClickHouse(engine) { // 嵌套注释、heredoc、反斜杠转义(clickhouse_split.go)
		return chJudgeUnits(sql)
	}
	if isSnowflake(engine) { // $$ 字符串、// 注释、匿名块(snowflake_split.go)
		return sfJudgeUnits(sql)
	}
	if isTrino(engine) { // 反斜杠不转义、SQL 函数体整块(trino_split.go)
		return trJudgeUnits(sql)
	}
	if isHive(engine) { // 反斜杠转义、双引号字符串、反引号标识符(hive_split.go)
		return hiveJudgeUnits(sql)
	}
	if isSpanner(engine) { // GoogleSQL:三引号串、r / b 前缀、# 注释、语句提示(spanner_split.go)
		return spJudgeUnits(sql)
	}
	if isBigQuery(engine) { // GoogleSQL 词法;脚本按控制结构剥开逐条判(bigquery_split.go)
		return bqJudgeUnits(sql)
	}
	if isDatabricks(engine) { // Spark SQL 词法;复合语句按控制结构剥开逐条判(databricks_split.go)
		return dbxJudgeUnits(sql)
	}
	if engineFamily(engine) == familyMongo { // 顶层的 ; 与换行;字符串、注释、括号里的不算(dialect.go)
		return mongoDialect{}.Split(sql)
	}
	if engineFamily(engine) == familyRedis { // 一行一条(redis_judge.go)
		return redisDialect{}.Split(sql)
	}
	if engineFamily(engine) == familyES { // 行首是方法的开始新的一条(es_judge.go)
		return esDialect{}.Split(sql)
	}
	if engineFamily(engine) == familyCosmos { // SELECT 到 ;,操作一个调用一条(cosmos_judge.go)
		return cosmosDialect{}.Split(sql)
	}
	if engineFamily(engine) == familyCassandra { // ; 分开,BATCH 整段(cql_judge.go)
		return cqlDialect{}.Split(sql)
	}
	if engineFamily(engine) == familyDynamo { // PartiQL 到 ;,API 一个调用一条(dynamo_judge.go)
		return dynamoDialect{}.Split(sql)
	}
	if engineFamily(engine) == familyMySQL {
		sql = mysqlDashDash(sql)
	}
	return sqlutil.SplitStatements(sql)
}

// mysqlDashDash rewrites every `--` that MySQL does NOT treat as a comment opener
// into `- -`. It runs over the whole text, literals and comments included: inside
// a literal it only alters data the judge never interprets, and inside a comment
// it changes nothing that matters.
func mysqlDashDash(sql string) string {
	if !strings.Contains(sql, "--") {
		return sql
	}
	var b strings.Builder
	b.Grow(len(sql) + 8)
	for i := 0; i < len(sql); i++ {
		if sql[i] == '-' && i+1 < len(sql) && sql[i+1] == '-' && i+2 < len(sql) && sql[i+2] > ' ' {
			b.WriteString("- ") // the second '-' is handled by the next iteration
			continue
		}
		b.WriteByte(sql[i])
	}
	return b.String()
}
