// Package engines is the one catalogue of database engines the gateway knows: what
// each one is called, which wire protocol reaches it, which review dialect its SQL
// is checked against, and what an engine label stored on a connection resolves to.
//
// A connection's Engine is free text: picked from the console's dropdown (the
// label), imported from a CSV (whatever the file said), or left over from an older
// release. Every package used to read that text with its own chain of substring
// checks, and the chains disagreed: PolarDB for PostgreSQL was PostgreSQL to the
// driver but MySQL to table listing, SQL review, schema diff and the AI sanitiser;
// a bare "aurora" connected over MySQL but could not load its table tree. Resolve
// is now the only reader; everything else asks it.
//
// The console reads this catalogue from frontend/src/lib/engineCatalogue.ts, which
// TestFrontendCatalogueMatches generates (-update) and keeps in step. Each entry
// also says what a connection to it is made of (Fields, ADR 0026).
package engines

import (
	"strings"
	"sync"
)

// Family is the wire protocol an engine speaks, which decides the driver and most
// of the gateway's per-engine behaviour. "" means the gateway cannot reach it.
type Family string

const (
	FamilyNone     Family = ""
	FamilyMySQL    Family = "mysql"
	FamilyPostgres Family = "postgres"
	FamilyOracle   Family = "oracle"
	// MongoDB 的 mongosh 常用写法,由网关解析后经 mongo-driver v2 执行(Runner,ADR 0042)。
	FamilyMongo Family = "mongo"
	// SQL Server 的 TDS 协议(go-mssqldb,ADR 0034)。
	FamilyMSSQL Family = "mssql"
	// ClickHouse 的原生协议(clickhouse-go,ADR 0035)。
	FamilyClickHouse Family = "clickhouse"
	// Snowflake 的 REST 协议(gosnowflake,ADR 0036)。
	FamilySnowflake Family = "snowflake"
	// Trino 的 HTTP 协议(trino-go-client,ADR 0037)。
	FamilyTrino Family = "trino"
	// HiveServer2 的 Thrift 协议(gohive,外面包一层 database/sql,ADR 0038)。
	FamilyHive Family = "hive"
	// Cloud Spanner 的 gRPC 接口(go-sql-spanner,外面包一层取值,ADR 0039)。只接 GoogleSQL 方言的库。
	FamilySpanner Family = "spanner"
	// BigQuery 的 REST 接口(google-cloud-go/bigquery,ADR 0040)。
	FamilyBigQuery Family = "bigquery"
	// Databricks SQL 的 Thrift-over-HTTP 接口(databricks-sql-go,外面包一层,ADR 0041)。
	FamilyDatabricks Family = "databricks"
	// Redis 的 RESP 协议(go-redis v9,Runner,ADR 0043)。命令按 redis-cli 的写法,由网关解析与判定。
	FamilyRedis Family = "redis"
	// Elasticsearch 的 REST 接口(go-elasticsearch v8,Runner,ADR 0044)。命令按 Kibana Dev Tools 的写法。
	FamilyElasticsearch Family = "elasticsearch"
	// DynamoDB 的 JSON 协议(aws-sdk-go-v2 的签名,Runner,ADR 0045)。PartiQL 与「API 名 + JSON 参数」。
	FamilyDynamoDB Family = "dynamodb"
	// Cassandra 的原生协议(cassandra-gocql-driver v2,Runner,ADR 0046)。CQL 由网关解析与判定。
	FamilyCassandra Family = "cassandra"
	// Azure Cosmos DB 的 NoSQL API(azcosmos,Runner,ADR 0047)。查询与「操作名 + JSON」由网关解析与判定。
	FamilyCosmos Family = "cosmosdb"
)

// Review dialects (internal/review). They differ from families where a product
// rejects DDL its protocol family accepts: TiDB refuses some MySQL DDL, DWS is a
// distributed warehouse with its own table options.
const (
	ReviewMySQL   = "mysql"
	ReviewTiDB    = "tidb"
	ReviewDWS     = "dws"
	ReviewOracle  = "oracle"
	ReviewGeneric = "generic"
)

// Product ids. They are what the console stores for a connection picked from the
// dropdown (lower-cased label ids), and what code asks about when one product of
// a family behaves differently from the rest (TiDB's KILL syntax, MariaDB's
// timeout variable, Aurora's replica lag).
const (
	MySQL   = "mysql"
	PolarDB = "polardb"
	Aurora  = "aurora"
	TiDB    = "tidb"
	MariaDB = "mariadb"
	// OceanBase in MySQL mode. Its Oracle mode speaks a protocol neither the
	// MySQL nor the Oracle driver can, so a label naming it resolves to nothing.
	OceanBase = "oceanbase"
	// StarRocks speaks the MySQL protocol on its FE port but has no transactions:
	// a read-only session or transaction is not enforced (see gateway/olap_udf.go).
	StarRocks = "starrocks"
	// Apache Doris, and the products built on it (SelectDB, VeloDB). Same shape as
	// StarRocks: MySQL protocol on the FE port, no read-only transactions.
	Doris    = "doris"
	Postgres = "postgres"
	// CockroachDB speaks the PostgreSQL wire protocol; its catalogue and SQL differ
	// in places (ADR 0032).
	CockroachDB = "cockroachdb"
	// Amazon Redshift speaks the PostgreSQL wire protocol on an 8.0 base: no
	// default_transaction_read_only, backslash escapes in plain literals, and a
	// catalogue of its own (ADR 0033).
	Redshift  = "redshift"
	PolarDBPG = "polardb-postgres"
	DWS       = "dws"
	Oracle    = "oracle"
	// Microsoft SQL Server(含 Azure SQL):T-SQL 判定方言,只读靠库里没有带库外副作用的模块
	// (ADR 0034)。
	MSSQL = "mssql"
	// ClickHouse(原生协议,默认端口 9000;9440 是 TLS):只读靠每条语句带 readonly=1(ADR 0035)。
	ClickHouse = "clickhouse"
	MongoDB    = "mongodb"
	// Redis(go-redis v9,经 Runner):库号 0–15 作为「库」;没有数据库层面的只读,只读执行只放行读命令(ADR 0043)。
	Redis = "redis"
	// Elasticsearch(go-elasticsearch v8,经 Runner):REST 命令与 SQL 接口;只读执行只放行读命令(ADR 0044)。
	Elasticsearch = "elasticsearch"
	// Cassandra(gocql,经 Runner):库字段是默认 keyspace;一致性级别在连接上配;只读执行只放行读语句(ADR 0046)。
	Cassandra = "cassandra"
	// Azure Cosmos DB(NoSQL API,azcosmos,经 Runner):库字段是数据库;凭据是账号密钥(ADR 0047)。
	CosmosDB = "cosmosdb"
	// Snowflake(gosnowflake,按 account 连接):没有会话级只读,只读靠账号下没有能带出库外副作用的
	// 函数(ADR 0036)。
	Snowflake = "snowflake"
	// Trino(以及基于它的 Starburst):查询引擎,数据在各 catalog 背后的数据源里。只读靠只读事务
	// (START TRANSACTION READ ONLY,ADR 0037)。
	Trino = "trino"
	// Hive(HiveServer2):没有只读事务,只读靠语句里只调内置的、没有副作用的函数(ADR 0038)。
	Hive = "hive"
	// Cloud Spanner:按 project / instance / database 连,凭据是服务账号密钥。只读靠只读事务(ADR 0039)。
	Spanner = "spanner"
	// Catalogued for their connection shapes (ADR 0026); not drivable yet, so not
	// offered. Each one's own ticket adds the driver and puts it in the dropdown.
	BigQuery   = "bigquery"
	DynamoDB   = "dynamodb"
	Databricks = "databricks"
)

// Engine is one catalogue entry.
type Engine struct {
	// ID is the canonical product id ("" for an unrecognised label).
	ID string
	// Label is what the console's dropdown shows. Empty for entries the console
	// does not offer (they exist so stored labels still resolve).
	Label  string
	Family Family
	// Review is the SQL review dialect.
	Review string
	// DefaultPort is the port assumed when a connection gives none (0 for an
	// engine with no port field).
	DefaultPort int
	// Fields are what a connection to this engine is made of (ADR 0026). Empty
	// means StandardFields.
	Fields []Field
	// Credential is the key of the field whose presence means credentials are
	// configured: without it the gateway treats the connection as simulated.
	// Empty means "username".
	Credential string
	// Features are what the gateway can do with it (features.go, ADR 0028).
	Features []Feature
}

// Store says where a connection field is kept.
type Store string

const (
	// StoreColumn: one of the connection's own columns, named by the field key
	// (host, port, username, password, database).
	StoreColumn Store = "column"
	// StoreOption: a non-secret engine parameter in engine_options.
	StoreOption Store = "option"
	// StoreSecret: the engine's long credential, encrypted in engine_secret.
	StoreSecret Store = "secret"
)

// Field kinds, for the form and for validation.
const (
	KindText     = "text"
	KindNumber   = "number"
	KindPassword = "password"
	// KindJSON is a secret that must be a JSON object (a service-account key).
	KindJSON = "json"
)

// Column field keys.
const (
	FieldHost     = "host"
	FieldPort     = "port"
	FieldUsername = "username"
	FieldPassword = "password"
	FieldDatabase = "database"
)

// Field is one input of a connection form.
type Field struct {
	Key      string `json:"key"`
	Store    Store  `json:"store"`
	Kind     string `json:"kind"`
	Required bool   `json:"required,omitempty"`
	// Locates marks a field that says where the credentials are sent: a
	// connection whose locating fields change must have its password and secret
	// entered again, or a stored credential could be sent somewhere new
	// (security audit 2026-10 M4, for host and port).
	Locates bool `json:"locates,omitempty"`
}

// StandardFields are host / port / username / password / database, the shape of
// every engine reached over host and port with a user and password. Host is
// required; credentials may be left empty (a simulated connection).
var StandardFields = []Field{
	{Key: FieldHost, Store: StoreColumn, Kind: KindText, Required: true, Locates: true},
	{Key: FieldPort, Store: StoreColumn, Kind: KindNumber, Locates: true},
	{Key: FieldDatabase, Store: StoreColumn, Kind: KindText},
	{Key: FieldUsername, Store: StoreColumn, Kind: KindText},
	{Key: FieldPassword, Store: StoreColumn, Kind: KindPassword},
}

// FieldList returns the engine's fields (StandardFields when it defines none).
func (e Engine) FieldList() []Field {
	if len(e.Fields) == 0 {
		return StandardFields
	}
	return e.Fields
}

// Field returns the engine's field with the given key.
func (e Engine) Field(key string) (Field, bool) {
	for _, f := range e.FieldList() {
		if f.Key == key {
			return f, true
		}
	}
	return Field{}, false
}

// Has reports whether the engine uses the field.
func (e Engine) Has(key string) bool { _, ok := e.Field(key); return ok }

// SecretField returns the engine's secret field, if it has one.
func (e Engine) SecretField() (Field, bool) {
	for _, f := range e.FieldList() {
		if f.Store == StoreSecret {
			return f, true
		}
	}
	return Field{}, false
}

// CredentialKey is the key of the field that says credentials are configured.
func (e Engine) CredentialKey() string {
	if e.Credential == "" {
		return FieldUsername
	}
	return e.Credential
}

// Offered reports whether the console offers this engine for new connections.
func (e Engine) Offered() bool {
	return e.Label != "" && e.Drivable()
}

// Drivable reports whether the gateway can execute against this engine.
func (e Engine) Drivable() bool {
	if testDrivable.has(e.ID) {
		return true
	}
	switch e.Family {
	case FamilyMySQL, FamilyPostgres, FamilyOracle, FamilyMSSQL, FamilyClickHouse, FamilySnowflake, FamilyTrino, FamilyHive, FamilySpanner, FamilyBigQuery, FamilyDatabricks, FamilyMongo, FamilyRedis, FamilyElasticsearch, FamilyDynamoDB, FamilyCassandra, FamilyCosmos:
		return true
	}
	return false
}

// catalogue lists every known engine, offered ones in dropdown order first.
var catalogue = []Engine{
	{ID: MySQL, Label: "MySQL", Family: FamilyMySQL, Review: ReviewMySQL, DefaultPort: 3306, Features: withOSCInspect},
	{ID: PolarDB, Label: "PolarDB", Family: FamilyMySQL, Review: ReviewMySQL, DefaultPort: 3306, Features: withOSCInspect},
	{ID: Aurora, Label: "Aurora MySQL", Family: FamilyMySQL, Review: ReviewMySQL, DefaultPort: 3306, Features: withOSCInspect},
	{ID: TiDB, Label: "TiDB", Family: FamilyMySQL, Review: ReviewTiDB, DefaultPort: 4000, Features: sqlInspect},
	{ID: MariaDB, Label: "MariaDB", Family: FamilyMySQL, Review: ReviewMySQL, DefaultPort: 3306, Features: sqlInspect},
	{ID: OceanBase, Label: "OceanBase", Family: FamilyMySQL, Review: ReviewMySQL, DefaultPort: 2881, Features: sqlInspect},
	// StarRocks:审核用通用方言 —— MySQL 方言的建议(ENGINE=InnoDB、utf8mb4)在它上面是错的。
	// 没有事务,只读执行靠"实例上没有自定义函数"保证(gateway/olap_udf.go,ADR 0030)。
	{ID: StarRocks, Label: "StarRocks", Family: FamilyMySQL, Review: ReviewGeneric, DefaultPort: 9030, Features: sqlFeatures},
	// Doris 与 StarRocks 同理(ADR 0031)。
	{ID: Doris, Label: "Apache Doris", Family: FamilyMySQL, Review: ReviewGeneric, DefaultPort: 9030, Features: sqlFeatures},
	{ID: Postgres, Label: "PostgreSQL", Family: FamilyPostgres, Review: ReviewGeneric, DefaultPort: 5432, Features: sqlInspect},
	{ID: CockroachDB, Label: "CockroachDB", Family: FamilyPostgres, Review: ReviewGeneric, DefaultPort: 26257, Features: sqlFeatures},
	// Redshift:只读执行靠"库里没有库外副作用的函数"(gateway/redshift.go,ADR 0033)。
	{ID: Redshift, Label: "Amazon Redshift", Family: FamilyPostgres, Review: ReviewGeneric, DefaultPort: 5439, Features: sqlFeatures},
	{ID: DWS, Label: "GaussDB (DWS)", Family: FamilyPostgres, Review: ReviewDWS, DefaultPort: 8000, Features: sqlFeatures},
	{ID: Oracle, Label: "Oracle", Family: FamilyOracle, Review: ReviewOracle, DefaultPort: 1521, Features: sqlFeatures},
	{ID: MSSQL, Label: "SQL Server", Family: FamilyMSSQL, Review: ReviewGeneric, DefaultPort: 1433, Features: mssqlFeatures},
	{ID: ClickHouse, Label: "ClickHouse", Family: FamilyClickHouse, Review: ReviewGeneric, DefaultPort: 9000, Features: clickhouseFeatures},
	// Snowflake 没有地址与端口:按 account 连(<account>.snowflakecomputing.com:443)。
	{ID: Snowflake, Label: "Snowflake", Family: FamilySnowflake, Features: snowflakeFeatures, Review: ReviewGeneric, Fields: []Field{
		{Key: "account", Store: StoreOption, Kind: KindText, Required: true, Locates: true},
		{Key: FieldUsername, Store: StoreColumn, Kind: KindText, Required: true},
		{Key: FieldPassword, Store: StoreColumn, Kind: KindPassword},
		{Key: "warehouse", Store: StoreOption, Kind: KindText},
		{Key: "role", Store: StoreOption, Kind: KindText},
		{Key: FieldDatabase, Store: StoreColumn, Kind: KindText},
	}},
	// Trino:库字段写 catalog 或 catalog.schema。有密码时走 HTTPS(驱动不在明文 HTTP 上发密码)。
	{ID: Trino, Label: "Trino", Family: FamilyTrino, Review: ReviewGeneric, DefaultPort: 8080, Features: trinoFeatures, Fields: []Field{
		{Key: FieldHost, Store: StoreColumn, Kind: KindText, Required: true, Locates: true},
		{Key: FieldPort, Store: StoreColumn, Kind: KindNumber, Locates: true},
		{Key: FieldUsername, Store: StoreColumn, Kind: KindText, Required: true},
		{Key: FieldPassword, Store: StoreColumn, Kind: KindPassword},
		{Key: FieldDatabase, Store: StoreColumn, Kind: KindText},
	}},
	// Hive:库字段写库名(不填是 default)。认证走 SASL PLAIN:服务器不认证时口令随意,LDAP 时校验口令。
	{ID: Hive, Label: "Hive", Family: FamilyHive, Review: ReviewGeneric, DefaultPort: 10000, Features: hiveFeatures, Fields: []Field{
		{Key: FieldHost, Store: StoreColumn, Kind: KindText, Required: true, Locates: true},
		{Key: FieldPort, Store: StoreColumn, Kind: KindNumber, Locates: true},
		{Key: FieldUsername, Store: StoreColumn, Kind: KindText, Required: true},
		{Key: FieldPassword, Store: StoreColumn, Kind: KindPassword},
		{Key: FieldDatabase, Store: StoreColumn, Kind: KindText},
	}},
	// Spanner 没有地址与端口:按 project / instance / database 连 spanner.googleapis.com,凭据是服务账号的
	// JSON 密钥(只认 service_account 类型)。
	{ID: Spanner, Label: "Cloud Spanner", Family: FamilySpanner, Review: ReviewGeneric, Features: spannerFeatures, Credential: "credentials", Fields: []Field{
		{Key: "project", Store: StoreOption, Kind: KindText, Required: true, Locates: true},
		{Key: "instance", Store: StoreOption, Kind: KindText, Required: true, Locates: true},
		{Key: FieldDatabase, Store: StoreColumn, Kind: KindText, Required: true},
		{Key: "credentials", Store: StoreSecret, Kind: KindJSON, Required: true},
	}},
	// BigQuery(ADR 0040):库字段是默认数据集;location 是作业运行的区域;maxBilledGiB 是单个查询作业的扫描上限
	{ID: BigQuery, Label: "BigQuery", Family: FamilyBigQuery, Features: bigqueryFeatures, Review: ReviewGeneric, Credential: "credentials", Fields: []Field{
		{Key: "project", Store: StoreOption, Kind: KindText, Required: true, Locates: true},
		{Key: "location", Store: StoreOption, Kind: KindText},
		{Key: FieldDatabase, Store: StoreColumn, Kind: KindText},
		{Key: "maxBilledGiB", Store: StoreOption, Kind: KindText},
		{Key: "credentials", Store: StoreSecret, Kind: KindJSON, Required: true},
	}},
	// MongoDB(ADR 0042):地址可以是逗号分隔的副本集成员;不需要认证的实例可以不填账号,所以凭据按地址算;
	// 库字段是默认库;authSource 是认证库(默认 admin),tls 填 true 走 TLS,replicaSet 是副本集名
	{ID: MongoDB, Label: "MongoDB", Family: FamilyMongo, Features: mongoFeatures, Review: ReviewGeneric, DefaultPort: 27017, Credential: FieldHost, Fields: []Field{
		{Key: FieldHost, Store: StoreColumn, Kind: KindText, Required: true, Locates: true},
		{Key: FieldPort, Store: StoreColumn, Kind: KindNumber, Locates: true},
		{Key: FieldDatabase, Store: StoreColumn, Kind: KindText},
		{Key: FieldUsername, Store: StoreColumn, Kind: KindText},
		{Key: FieldPassword, Store: StoreColumn, Kind: KindPassword},
		{Key: "authSource", Store: StoreOption, Kind: KindText},
		{Key: "tls", Store: StoreOption, Kind: KindText, Locates: true},
		{Key: "replicaSet", Store: StoreOption, Kind: KindText},
	}},
	// Redis(ADR 0043):库字段是库号 0–15(不填是 0);账号可以不填(Redis 6 以前只有口令);tls 填 true 走 TLS
	{ID: Redis, Label: "Redis", Family: FamilyRedis, Features: redisFeatures, Review: ReviewGeneric, DefaultPort: 6379, Credential: FieldHost, Fields: []Field{
		{Key: FieldHost, Store: StoreColumn, Kind: KindText, Required: true, Locates: true},
		{Key: FieldPort, Store: StoreColumn, Kind: KindNumber, Locates: true},
		{Key: FieldDatabase, Store: StoreColumn, Kind: KindText},
		{Key: FieldUsername, Store: StoreColumn, Kind: KindText},
		{Key: FieldPassword, Store: StoreColumn, Kind: KindPassword},
		{Key: "tls", Store: StoreOption, Kind: KindText, Locates: true},
	}},
	// Elasticsearch(ADR 0044):账号可以不填(没开安全的集群);tls 填 true 走 HTTPS
	{ID: Elasticsearch, Label: "Elasticsearch", Family: FamilyElasticsearch, Features: esFeatures, Review: ReviewGeneric, DefaultPort: 9200, Credential: FieldHost, Fields: []Field{
		{Key: FieldHost, Store: StoreColumn, Kind: KindText, Required: true, Locates: true},
		{Key: FieldPort, Store: StoreColumn, Kind: KindNumber, Locates: true},
		{Key: FieldUsername, Store: StoreColumn, Kind: KindText},
		{Key: FieldPassword, Store: StoreColumn, Kind: KindPassword},
		{Key: "tls", Store: StoreOption, Kind: KindText, Locates: true},
	}},
	// Cassandra(ADR 0046):地址可以是逗号分隔的多个节点;库字段是默认 keyspace;consistency 是一致性级别(默认
	// LOCAL_QUORUM),localDC 是就近的数据中心;账号可以不填(没开认证的集群);tls 填 true 走 TLS
	{ID: Cassandra, Label: "Cassandra", Family: FamilyCassandra, Features: cassandraFeatures, Review: ReviewGeneric, DefaultPort: 9042, Credential: FieldHost, Fields: []Field{
		{Key: FieldHost, Store: StoreColumn, Kind: KindText, Required: true, Locates: true},
		{Key: FieldPort, Store: StoreColumn, Kind: KindNumber, Locates: true},
		{Key: FieldDatabase, Store: StoreColumn, Kind: KindText},
		{Key: FieldUsername, Store: StoreColumn, Kind: KindText},
		{Key: FieldPassword, Store: StoreColumn, Kind: KindPassword},
		{Key: "consistency", Store: StoreOption, Kind: KindText},
		{Key: "localDC", Store: StoreOption, Kind: KindText},
		{Key: "tls", Store: StoreOption, Kind: KindText, Locates: true},
	}},
	// Cosmos DB(ADR 0047):地址是账号的端点主机(xxx.documents.azure.com),端口默认 443;库字段是数据库(必填);
	// 凭据是账号密钥;tls 默认 true,只有连本机模拟器的 HTTP 端口时填 false
	{ID: CosmosDB, Label: "Azure Cosmos DB", Family: FamilyCosmos, Features: cosmosFeatures, Review: ReviewGeneric, DefaultPort: 443, Credential: "accountKey", Fields: []Field{
		{Key: FieldHost, Store: StoreColumn, Kind: KindText, Required: true, Locates: true},
		{Key: FieldPort, Store: StoreColumn, Kind: KindNumber, Locates: true},
		{Key: FieldDatabase, Store: StoreColumn, Kind: KindText, Required: true},
		{Key: "accountKey", Store: StoreSecret, Kind: KindPassword, Required: true},
		{Key: "tls", Store: StoreOption, Kind: KindText, Locates: true},
	}},
	// Not offered in the dropdown, but stored labels must still resolve.
	{ID: PolarDBPG, Family: FamilyPostgres, Review: ReviewGeneric, DefaultPort: 5432, Features: sqlInspect},
	// DynamoDB(ADR 0045):region 必填;endpoint 只在连 DynamoDB Local 或私有端点时填;凭据是访问密钥
	{ID: DynamoDB, Label: "DynamoDB", Family: FamilyDynamoDB, Features: dynamoFeatures, Review: ReviewGeneric, Credential: "secretAccessKey", Fields: []Field{
		{Key: "region", Store: StoreOption, Kind: KindText, Required: true, Locates: true},
		{Key: "endpoint", Store: StoreOption, Kind: KindText, Locates: true},
		{Key: "accessKeyId", Store: StoreOption, Kind: KindText, Required: true},
		{Key: "secretAccessKey", Store: StoreSecret, Kind: KindPassword, Required: true},
	}},
	// Databricks(ADR 0041):库字段是 catalog 或 catalog.schema;httpPath 是 SQL 仓库的 HTTP 路径;只认个人访问令牌
	{ID: Databricks, Label: "Databricks", Family: FamilyDatabricks, Features: databricksFeatures, Review: ReviewGeneric, DefaultPort: 443, Credential: "token", Fields: []Field{
		{Key: FieldHost, Store: StoreColumn, Kind: KindText, Required: true, Locates: true},
		{Key: FieldPort, Store: StoreColumn, Kind: KindNumber, Locates: true},
		{Key: "httpPath", Store: StoreOption, Kind: KindText, Required: true},
		{Key: FieldDatabase, Store: StoreColumn, Kind: KindText},
		{Key: "token", Store: StoreSecret, Kind: KindPassword, Required: true},
	}},
}

// All returns the catalogue, offered engines first in dropdown order.
func All() []Engine { return append([]Engine(nil), catalogue...) }

// ByID returns the entry for a product id.
func ByID(id string) (Engine, bool) {
	for _, e := range catalogue {
		if e.ID == id {
			return e, true
		}
	}
	return Engine{}, false
}

// Resolve maps an engine label, as stored on a connection, to its catalogue
// entry. An unrecognised label resolves to an Engine with no ID and FamilyNone,
// whose Review is generic.
//
// Labels are free text and can carry more than one product word, so the order of
// the checks is the contract:
//   - OceanBase first: its Oracle mode mentions "oracle" but is not Oracle.
//   - Oracle and MongoDB next: nothing else mentions them.
//   - PostgreSQL markers before MySQL ones: PolarDB and Aurora ship both a MySQL
//     and a PostgreSQL edition, and "PolarDB for PostgreSQL" must not reach the
//     MySQL driver, where it cannot even connect.
//   - Within the MySQL family the specific products before plain "mysql":
//     "Aurora MySQL" and "PolarDB MySQL" are Aurora and PolarDB, not MySQL.
//   - ClickHouse before the MySQL and PostgreSQL markers: it serves both
//     compatibility protocols, and a label may name them.
//   - SQL Server last: "MySQL Server" and "PostgreSQL Server" contain "sql server".
func Resolve(label string) Engine {
	e := strings.ToLower(strings.TrimSpace(label))
	pick := func(id string) Engine {
		en, _ := ByID(id)
		return en
	}
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(e, w) {
				return true
			}
		}
		return false
	}
	switch {
	case e == "":
		return Engine{Review: ReviewGeneric}
	case has("oceanbase"):
		// OceanBase 的 Oracle 模式:MySQL 驱动连不上,Oracle 驱动也不行(私有协议)。认不出,
		// 好过落到一个连不上、却让人以为挂上了的驱动。
		if has("oracle") {
			return Engine{Review: ReviewGeneric}
		}
		return pick(OceanBase)
	case has("oracle"):
		return pick(Oracle)
	case has("mongo"):
		return pick(MongoDB)
	case has("clickhouse"):
		// ClickHouse 也开 MySQL / PostgreSQL 兼容端口,标签里可能带着这两个词:先认它
		return pick(ClickHouse)
	case has("snowflake"):
		return pick(Snowflake)
	case has("trino", "starburst"):
		// 标签里可能带着它背后数据源的名字(Trino (PostgreSQL)):先认 Trino
		return pick(Trino)
	case has("hive"):
		return pick(Hive)
	case has("spanner"):
		return pick(Spanner)
	case has("bigquery"):
		return pick(BigQuery)
	case has("dynamo"):
		return pick(DynamoDB)
	case has("redis", "valkey"):
		return pick(Redis)
	case has("cosmos"):
		return pick(CosmosDB)
	case has("cassandra", "scylla"):
		return pick(Cassandra)
	case has("elasticsearch", "elastic search", "opensearch"):
		return pick(Elasticsearch)
	case has("databricks"):
		return pick(Databricks)
	case has("cockroach", "crdb"):
		return pick(CockroachDB)
	case has("redshift"):
		return pick(Redshift)
	case has("postgre", "dws", "gauss"):
		switch {
		case has("dws", "gauss"):
			return pick(DWS)
		case has("polardb"):
			return pick(PolarDBPG)
		}
		return pick(Postgres)
	case has("tidb"):
		return pick(TiDB)
	case has("mariadb"):
		return pick(MariaDB)
	case has("starrocks"):
		return pick(StarRocks)
	case has("doris", "selectdb", "velodb"):
		return pick(Doris)
	case has("aurora"):
		return pick(Aurora)
	case has("polardb"):
		return pick(PolarDB)
	case has("mysql"):
		return pick(MySQL)
	case has("sql server", "sqlserver", "mssql", "azure sql", "t-sql", "tsql"):
		// 放在最后:"MySQL Server"、"PostgreSQL Server" 里也有 "sql server"。
		return pick(MSSQL)
	}
	return Engine{Review: ReviewGeneric}
}

// FamilyOf is Resolve(label).Family.
func FamilyOf(label string) Family { return Resolve(label).Family }

// Is reports whether a label resolves to the given product id.
func Is(label, id string) bool { return Resolve(label).ID == id }

// testDrivable lets a test treat a not-yet-drivable engine as drivable, so the
// connection paths can be exercised for shapes whose driver has not landed.
var testDrivable = &idSet{}

type idSet struct {
	mu  sync.RWMutex
	ids map[string]int
}

func (s *idSet) has(id string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ids[id] > 0
}

func (s *idSet) add(id string, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ids == nil {
		s.ids = map[string]int{}
	}
	s.ids[id] += n
}

// Cleanuper is the part of testing.TB that MarkDrivableForTest needs.
type Cleanuper interface{ Cleanup(func()) }

// MarkDrivableForTest makes the engines with these ids count as drivable (and,
// having labels, offered) until the test ends. Only tests call it.
func MarkDrivableForTest(t Cleanuper, ids ...string) {
	for _, id := range ids {
		testDrivable.add(id, 1)
	}
	t.Cleanup(func() {
		for _, id := range ids {
			testDrivable.add(id, -1)
		}
	})
}
