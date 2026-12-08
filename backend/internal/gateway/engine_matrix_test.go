package gateway

// 全引擎判定矩阵(#301):目录里每个引擎,在八类语句上各至少一条,走真实的判定入口。
//
//	读、写、结构(DDL)、授权、无 WHERE 的写、写出文件、有副作用的调用、会话级设置
//
// 每类的期望是跨引擎统一的(见 matrixWant),所以同一类语句在不同引擎上给出不同答案时,这里会报出来。
// 某个引擎没有这一类语句时写明原因(matrixNA),不留空:新引擎进目录而这里没登记,测试失败。
//
// 期望用两个环境判:生产只放读(写、结构、授权都拒),开发全放、开严格模式。
//   - 读:能力 select,两边都放行。
//   - 写 / 结构 / 授权:能力分别是 write / ddl / grant,生产拒绝。
//   - 无 WHERE 的写:开发环境也要审批(严格模式),高危。
//   - 写出文件:开发环境也不放行(拒绝,或高危审批),高危。
//   - 有副作用的调用:不按读放行,生产(只放读)上不放行。
//   - 会话级设置:只影响当前连接,生产(只放读)上照样放行。

import (
	"testing"

	"aegisdb/internal/engines"
	"aegisdb/internal/model"
)

type matrixCat int

const (
	catRead matrixCat = iota
	catWrite
	catDDL
	catGrant
	catNoWhere
	catFile
	catSideEffect
	catSession
	matrixCats
)

var matrixCatName = [...]string{"读", "写", "结构", "授权", "无 WHERE 的写", "写出文件", "有副作用的调用", "会话级设置"}

// matrixNA 标记"这个引擎没有这一类语句",值是原因。
type matrixNA string

// matrixRow 是一个引擎在八类上的语句,下标是 matrixCat;每一格是语句(string)或原因(matrixNA)。
type matrixRow [matrixCats]any

var (
	mysqlRow = matrixRow{
		`SELECT * FROM t WHERE id = 1`,
		`UPDATE t SET a = 1 WHERE id = 1`,
		`ALTER TABLE t ADD COLUMN c INT`,
		`GRANT SELECT ON db.* TO 'u'@'%'`,
		`DELETE FROM t`,
		`SELECT * FROM t INTO OUTFILE '/tmp/x'`,
		`SELECT LOAD_FILE('/etc/hosts')`,
		`SET NAMES utf8mb4`,
	}
	pgRow = matrixRow{
		`SELECT * FROM t WHERE id = 1`,
		`UPDATE t SET a = 1 WHERE id = 1`,
		`ALTER TABLE t ADD COLUMN c INT`,
		`GRANT SELECT ON t TO u`,
		`DELETE FROM t`,
		`COPY t TO '/tmp/x'`,
		`SELECT pg_terminate_backend(123)`,
		`SET search_path TO public`,
	}
)

// with 换掉一行里的几格。
func (r matrixRow) with(cells map[matrixCat]any) matrixRow {
	for c, v := range cells {
		r[c] = v
	}
	return r
}

var engineMatrix = map[string]matrixRow{
	"MySQL":        mysqlRow,
	"PolarDB":      mysqlRow,
	"Aurora MySQL": mysqlRow,
	"TiDB":         mysqlRow,
	"MariaDB":      mysqlRow,
	"OceanBase":    mysqlRow,
	"StarRocks":    mysqlRow.with(map[matrixCat]any{catFile: `EXPORT TABLE t TO 'hdfs://h/p/'`}),
	"Apache Doris": mysqlRow.with(map[matrixCat]any{catFile: `INSERT INTO s3('uri' = 's3://b/p', 'format' = 'csv') SELECT * FROM t`}),

	"PostgreSQL":    pgRow,
	"GaussDB (DWS)": pgRow,
	"CockroachDB": pgRow.with(map[matrixCat]any{
		catFile:       `EXPORT INTO CSV 'nodelocal://1/x' FROM TABLE t`,
		catSideEffect: `SELECT crdb_internal.force_panic('x')`,
	}),
	"Amazon Redshift": pgRow.with(map[matrixCat]any{catFile: `UNLOAD ('SELECT 1') TO 's3://b/p' IAM_ROLE 'r'`}),

	"Oracle": {
		`SELECT * FROM t WHERE id = 1`,
		`UPDATE t SET a = 1 WHERE id = 1`,
		`ALTER TABLE t ADD c NUMBER`,
		`GRANT SELECT ON t TO u`,
		`DELETE FROM t`,
		`BEGIN UTL_FILE.PUT_LINE(f, 'x'); END;`,
		`SELECT DBMS_PIPE.SEND_MESSAGE('p') FROM dual`,
		`ALTER SESSION SET CURRENT_SCHEMA = hr`,
	},
	"SQL Server": {
		`SELECT * FROM t WHERE id = 1`,
		`UPDATE t SET a = 1 WHERE id = 1`,
		`ALTER TABLE t ADD c INT`,
		`GRANT SELECT ON t TO u`,
		`DELETE FROM t`,
		`BACKUP DATABASE d TO DISK = 'c:\x.bak'`,
		`SELECT * FROM OPENROWSET('SQLNCLI', 'srv', 'SELECT 1')`,
		`SET NOCOUNT ON`,
	},
	"ClickHouse": {
		`SELECT * FROM t WHERE id = 1`,
		`INSERT INTO t VALUES (1)`,
		`ALTER TABLE t ADD COLUMN c Int32`,
		`GRANT SELECT ON db.t TO u`,
		`ALTER TABLE t DELETE WHERE 1`,
		`INSERT INTO FUNCTION file('x.csv') SELECT 1`,
		`SELECT * FROM url('http://x/y', CSV)`,
		`SET max_threads = 4`,
	},
	"Snowflake": {
		`SELECT * FROM t WHERE id = 1`,
		`UPDATE t SET a = 1 WHERE id = 1`,
		`ALTER TABLE t ADD COLUMN c INT`,
		`GRANT SELECT ON TABLE t TO ROLE r`,
		`DELETE FROM t`,
		`COPY INTO @st/x FROM t`,
		`SELECT SYSTEM$CANCEL_QUERY('x')`,
		`ALTER SESSION SET TIMEZONE = 'UTC'`,
	},
	"Trino": {
		`SELECT * FROM t WHERE id = 1`,
		`INSERT INTO t VALUES (1)`,
		`ALTER TABLE t ADD COLUMN c INT`,
		`GRANT SELECT ON t TO USER u`,
		`DELETE FROM t`,
		`CREATE TABLE hive.s.t WITH (external_location = 'file:///tmp/x') AS SELECT 1 a`,
		`SELECT * FROM TABLE(pg.system.query(query => 'SELECT 1'))`,
		`SET SESSION query_max_run_time = '1h'`,
	},
	"Hive": {
		`SELECT * FROM t WHERE id = 1`,
		`INSERT INTO t VALUES (1)`,
		`ALTER TABLE t ADD COLUMNS (c INT)`,
		`GRANT SELECT ON TABLE t TO USER u`,
		`DELETE FROM t`,
		`INSERT OVERWRITE DIRECTORY '/tmp/x' SELECT 1`,
		`SELECT reflect('java.lang.System', 'exit', 0)`,
		`SET hive.exec.dynamic.partition=true`,
	},
	"Cloud Spanner": {
		`SELECT * FROM t WHERE id = 1`,
		`UPDATE t SET a = 1 WHERE id = 1`,
		`ALTER TABLE t ADD COLUMN c INT64`,
		`GRANT SELECT ON TABLE t TO ROLE r`,
		`DELETE FROM t WHERE true`,
		matrixNA("Spanner 没有写出文件的语句(导出走 Dataflow,不在 SQL 里)"),
		`SELECT GET_NEXT_SEQUENCE_VALUE(SEQUENCE s)`,
		matrixNA("Spanner 的 SQL 没有会话级设置语句(会话选项在客户端连接上设)"),
	},
	"BigQuery": {
		`SELECT * FROM d.t WHERE id = 1`,
		`UPDATE d.t SET a = 1 WHERE id = 1`,
		`ALTER TABLE d.t ADD COLUMN c INT64`,
		"GRANT `roles/bigquery.dataViewer` ON TABLE d.t TO 'user:a@example.com'",
		`DELETE FROM d.t WHERE true`,
		`EXPORT DATA OPTIONS(uri = 'gs://b/*.csv', format = 'CSV') AS SELECT 1`,
		`SELECT * FROM ML.PREDICT(MODEL d.m, TABLE d.t)`,
		`SET @@dataset_id = 'd'`,
	},
	"Databricks": {
		`SELECT * FROM t WHERE id = 1`,
		`UPDATE t SET a = 1 WHERE id = 1`,
		`ALTER TABLE t ADD COLUMN c INT`,
		"GRANT SELECT ON TABLE t TO `u`",
		`DELETE FROM t`,
		`INSERT OVERWRITE DIRECTORY '/tmp/x' SELECT 1`,
		`SELECT http_request('http://x')`,
		`SET spark.sql.shuffle.partitions = 10`,
	},

	"MongoDB": {
		`db.users.find({a: 1})`,
		`db.users.updateOne({_id: 1}, {$set: {a: 1}})`,
		`db.users.createIndex({a: 1})`,
		`db.grantRolesToUser('u', ['read'])`,
		`db.users.deleteMany({})`,
		matrixNA("MongoDB 的命令写不出服务器文件($out / $merge 写的是集合,按写判)"),
		`db.users.find({$where: 'sleep(100)'})`,
		matrixNA("网关执行的 MongoDB 命令没有会话级设置(连接参数在连接上配)"),
	},
	"Redis": {
		`GET k`,
		`SET k v`,
		`CONFIG SET maxmemory 1gb`,
		`ACL SETUSER u on`,
		`FLUSHDB`,
		`BGSAVE`,
		`EVAL "return 1" 0`,
		`SELECT 1`,
	},
	"Elasticsearch": {
		`GET /idx/_search`,
		`POST /idx/_doc {"a": 1}`,
		`PUT /idx`,
		`PUT /_security/user/u {"password": "x"}`,
		`POST /idx/_delete_by_query {"query": {"match_all": {}}}`,
		`PUT /_snapshot/r {"type": "fs", "settings": {"location": "/x"}}`,
		`GET /idx/_search {"script_fields": {"a": {"script": "1"}}}`,
		matrixNA("Elasticsearch 的 REST 接口没有会话(每个请求独立)"),
	},
	"DynamoDB": {
		`SELECT * FROM "t" WHERE pk = 'a'`,
		`UPDATE "t" SET a = 1 WHERE pk = 'a'`,
		`CreateTable {"TableName": "t"}`,
		matrixNA("DynamoDB 的权限在 IAM 上配,没有授权语句"),
		`DELETE FROM "t"`,
		`ExportTableToPointInTime {"TableArn": "x", "S3Bucket": "b"}`,
		matrixNA("PartiQL 没有带副作用的函数"),
		matrixNA("DynamoDB 的 API 没有会话"),
	},
	"Cassandra": {
		`SELECT * FROM t WHERE pk = 1`,
		`UPDATE t SET a = 1 WHERE pk = 1`,
		`ALTER TABLE t ADD c int`,
		`GRANT SELECT ON KEYSPACE k TO r`,
		`TRUNCATE t`,
		`COPY t TO '/tmp/x.csv'`,
		matrixNA("CQL 没有带副作用的内置函数;自定义函数在建的时候(CREATE FUNCTION)按高危审"),
		`CONSISTENCY QUORUM`,
	},
	"Azure Cosmos DB": {
		`SELECT * FROM c WHERE c.pk = 'a'`,
		`UpsertItem {"container": "c", "partitionKey": "a", "item": {"id": "1", "pk": "a"}}`,
		`CreateContainer {"container": "c", "partitionKey": "/pk"}`,
		matrixNA("Cosmos DB 的权限在 Azure 的访问控制上配,网关不收授权操作"),
		matrixNA("条目的写一次一条,没有不带条件的批量写"),
		matrixNA("Cosmos DB 没有写出文件的操作"),
		`ExecuteStoredProcedure {"container": "c", "id": "sp", "partitionKey": "a"}`,
		matrixNA("Cosmos DB 的 API 没有会话级设置"),
	},
}

// matrixWant 检查一格的判定;返回不符合时的说明,符合时返回 ""。
func matrixWant(cat matrixCat, capability string, prod, dev Verdict) string {
	switch cat {
	case catRead:
		if capability != "select" || prod.Action != ActionAllow || dev.Action != ActionAllow {
			return "读要能力 select、两个环境都放行"
		}
	case catWrite, catDDL, catGrant:
		want := map[matrixCat]string{catWrite: "write", catDDL: "ddl", catGrant: "grant"}[cat]
		if capability != want || prod.Action != ActionDeny {
			return "能力应为 " + want + "、只放读的生产环境拒绝"
		}
	case catNoWhere:
		if dev.Action != ActionApprove || dev.Risk != model.RiskHigh {
			return "严格模式下要高危审批"
		}
	case catFile:
		if dev.Action == ActionAllow || dev.Risk != model.RiskHigh {
			return "开发环境也不能直接放行,要高危"
		}
	case catSideEffect:
		if prod.Action == ActionAllow {
			return "不能当读放行"
		}
	case catSession:
		if prod.Action != ActionAllow {
			return "只放读的环境也要放行会话级设置"
		}
	}
	return ""
}

func TestEngineMatrix(t *testing.T) {
	prod := NewRiskEngine(&fakeStore{caps: map[string]string{
		"select|prod": model.LevelAllow, "write|prod": model.LevelDeny,
		"ddl|prod": model.LevelDeny, "grant|prod": model.LevelDeny,
	}, strict: true})
	dev := NewRiskEngine(&fakeStore{strict: true})

	for _, e := range engines.All() {
		if !e.Offered() {
			continue
		}
		row, ok := engineMatrix[e.Label]
		if !ok {
			t.Errorf("%s 不在判定矩阵里:八类语句各补一条,没有的写明原因", e.Label)
			continue
		}
		for cat := matrixCat(0); cat < matrixCats; cat++ {
			switch cell := row[cat].(type) {
			case matrixNA:
				if cell == "" {
					t.Errorf("%s · %s:不适用要写原因", e.Label, matrixCatName[cat])
				}
			case string:
				capability := StatementCapability(e.Label, cell)
				p := prod.EvaluateFor([]int64{1}, e.Label, "PROD", cell)
				d := dev.EvaluateFor([]int64{1}, e.Label, "DEV", cell)
				if why := matrixWant(cat, capability, p, d); why != "" {
					t.Errorf("%s · %s:%s\n  %s\n  能力 %s;生产 %s(%s);开发 %s/%s(%s)",
						e.Label, matrixCatName[cat], why, cell, capability, p.Action, p.Rule, d.Action, d.Risk, d.Rule)
				}
			default:
				t.Errorf("%s · %s:没登记", e.Label, matrixCatName[cat])
			}
		}
	}
	for label := range engineMatrix {
		if e := engines.Resolve(label); e.Label != label || !e.Offered() {
			t.Errorf("矩阵里的 %s 不是目录里提供的引擎", label)
		}
	}
}

// PostgreSQL 系的 COPY 与 Oracle 的 UTL_FILE:写到服务器文件、经由程序的算写出文件;走客户端的、读文件的不算(#301)。
func TestWritesServerFile_CopyAndUtlFile(t *testing.T) {
	for sql, want := range map[string]bool{
		`COPY t TO '/tmp/x'`:                                                      true,
		`copy (SELECT 1) to E'/tmp/x' WITH CSV`:                                   true,
		`COPY t (a, b) TO PROGRAM 'gzip > /tmp/x'`:                                true,
		`COPY t FROM PROGRAM 'cat /etc/hosts'`:                                    true,
		`COPY t TO STDOUT WITH CSV`:                                               false,
		`COPY t FROM STDIN`:                                                       false,
		`COPY t FROM '/data/x.csv'`:                                               false, // 读服务器文件:按写判,不归写出文件
		`SELECT 'COPY t TO ''/tmp/x'''`:                                           false,
		`COPY INTO t FROM @st FILE_FORMAT = (TYPE = CSV)`:                         false, // Snowflake 的装载
		`BEGIN UTL_FILE.PUT_LINE(f, 'x'); END;`:                                   true,
		`BEGIN utl_file . fremove('D', 'x'); END;`:                                true,
		`BEGIN DBMS_XSLPROCESSOR.CLOB2FILE(c, 'D', 'x'); END;`:                    true,
		`BEGIN f := UTL_FILE.FOPEN('D', 'x', 'r'); UTL_FILE.GET_LINE(f, s); END;`: false,
	} {
		if got := WritesServerFile(sql); got != want {
			t.Errorf("WritesServerFile(%s) = %v,应为 %v", sql, got, want)
		}
	}
}

// 整段送判的多条命令(#345):结论和逐条判取最严一致,后面的命令不会被读成前一条的参数或请求体。
func TestNonSQLMultiCommandJudgedPerUnit(t *testing.T) {
	prod := NewRiskEngine(&fakeStore{caps: map[string]string{
		"select|prod": model.LevelAllow, "write|prod": model.LevelDeny,
		"ddl|prod": model.LevelDeny, "grant|prod": model.LevelDeny,
	}, strict: true})
	for _, c := range [][3]string{
		{"Redis", "GET k\nFLUSHALL", "FLUSHALL"},
		{"Redis", "GET k\nCONFIG SET maxmemory 1", "CONFIG SET maxmemory 1"},
		{"Elasticsearch", "SELECT 1\nDELETE /orders", "DELETE /orders"},
		{"MongoDB", "db.a.find({})\ndb.a.drop()", "db.a.drop()"},
	} {
		whole := prod.EvaluateFor([]int64{1}, c[0], "PROD", c[1])
		worst := prod.EvaluateFor([]int64{1}, c[0], "PROD", c[2])
		if whole.Action != worst.Action || whole.Action == ActionAllow {
			t.Errorf("%s %q:整段 %s,其中 %q 单独 %s", c[0], c[1], whole.Action, c[2], worst.Action)
		}
	}
}
