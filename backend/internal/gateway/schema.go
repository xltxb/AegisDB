package gateway

import (
	"context"
	"database/sql"
	"sort"
	"strings"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
)

// SchemaGroup is one database and its contents, introspected from a live target.
// Engines with a schema layer (PostgreSQL/GaussDB) populate Schemas; flat engines
// (MySQL/Oracle-by-owner) populate Tables directly.
type SchemaGroup struct {
	Database string
	Schemas  []SchemaEntry // database → schema → tables (PostgreSQL)
	Tables   []string      // database → tables (flat engines)
}

// SchemaEntry is a schema within a database and its tables.
type SchemaEntry struct {
	Name   string
	Tables []string
}

// maxSchemaRows bounds a single introspection so a huge instance can't build an
// unwieldy tree (or hold the connection open indefinitely).
const maxSchemaRows = 5000

// RealSchema introspects the live target's databases/schemas and their tables.
// Engine-specific: MySQL/TiDB list every user schema via information_schema;
// PostgreSQL/GaussDB(DWS) list the schemas within the connected database; Oracle
// groups by owner via all_tables. Requires real credentials (see RealExecSupported).
func realSchemaOnce(conn *model.Connection) ([]SchemaGroup, error) {
	// PostgreSQL/GaussDB is scoped to a single database and information_schema is
	// per-database, so it can't be introspected in one pass like MySQL. Without a
	// database, list the SERVER's databases (like SHOW DATABASES); with one, list
	// that database's tables — giving the tree a database → tables shape.
	fam := engineFamily(conn.Engine)
	if fam == familyPostgres || fam == familyMSSQL || fam == familySnowflake || fam == familyTrino { // SQL Server、Snowflake、Trino 也是 库 → schema → 表
		if strings.TrimSpace(conn.Database) == "" {
			if fam == familySnowflake {
				return sfListDatabases(conn)
			}
			if fam == familyTrino {
				return trListCatalogs(conn) // Trino 的"库"是 catalog
			}
			return pgListDatabases(conn)
		}
		return pgListTables(conn)
	}

	if fam == familyCosmos {
		return cosmosSchema(conn) // 数据库 → 容器(cosmos_runner.go)
	}
	if fam == familyCassandra {
		return cassandraSchema(conn) // keyspace → 表与物化视图(cql_browse.go)
	}
	if fam == familyDynamo {
		return dynamoSchema(conn) // region → 表(dynamo_browse.go)
	}
	if fam == familyES {
		return esSchema(conn) // 集群 → 索引与数据流(es_browse.go)
	}
	if fam == familyRedis {
		return redisSchema(conn) // 库号 → 键(按前缀归组,redis_browse.go)
	}
	if fam == familyMongo {
		return mongoSchema(conn) // 库 → 集合(mongo_browse.go)
	}
	if fam == familyDatabricks {
		return dbxSchema(conn) // catalog → schema → 表(databricks.go)
	}
	if fam == familyBigQuery {
		return bqSchema(conn) // 数据集 → 表,经 API 取(bigquery.go)
	}
	if fam == familySpanner {
		return spSchema(conn) // 库 → schema → 表,默认 schema 的名字是空串(spanner.go)
	}
	if fam == familyHive {
		return hiveSchema(conn) // 没有 information_schema:SHOW DATABASES / SHOW TABLES(hive.go)
	}
	query := schemaIntrospectQuery(conn)
	if query == "" {
		return nil, apimsg.Errorf("引擎 %q 暂不支持库表加载", conn.Engine)
	}
	// For MySQL/TiDB, introspect against the server WITHOUT binding a default
	// database: information_schema is global, so a missing/empty/nonexistent
	// conn.Database must not make the connect fail with "Unknown database".
	target := conn
	if fam == familyMySQL || fam == familyClickHouse {
		c := *conn
		c.Database = ""
		target = &c
	}
	db, release, err := openConn(target)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	order := []string{}
	byDB := map[string][]string{}
	n := 0
	for rows.Next() {
		var dbName, tbl string
		if err := rows.Scan(&dbName, &tbl); err != nil {
			return nil, err
		}
		if _, seen := byDB[dbName]; !seen {
			order = append(order, dbName)
		}
		byDB[dbName] = append(byDB[dbName], tbl)
		if n++; n >= maxSchemaRows {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 上面只从表聚合库名:一张表都没有的库(新建的,或账号对库里的表没有任何权限)就不在
	// 树里,终端 `use` 拿这份列表校验时报"未知数据库",而 SHOW DATABASES 明明列着它。
	// 库名补一次与 SHOW DATABASES 同源的 schemata。查不到(权限、老版本)就照旧,不让整棵树失败。
	if target != conn { // MySQL 系(见上面去掉默认库的那一段)
		if names, err := mysqlSchemaNames(ctx, db); err == nil {
			added := false
			for _, n := range names {
				if _, seen := byDB[n]; !seen {
					byDB[n] = nil
					order = append(order, n)
					added = true
				}
			}
			if added {
				sort.Strings(order)
			}
		}
	}
	out := make([]SchemaGroup, 0, len(order))
	for _, d := range order {
		out = append(out, SchemaGroup{Database: d, Tables: byDB[d]})
	}
	return out, nil
}

// mysqlSchemaNames lists the server's databases the account can see — the same
// source as SHOW DATABASES — minus the system ones the table query also skips.
func mysqlSchemaNames(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT schema_name FROM information_schema.schemata `+
		`WHERE LOWER(schema_name) NOT IN `+mysqlSystemSchemas)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// pgListDatabases lists the connectable, non-template databases on a PostgreSQL /
// GaussDB server. The connection defaults to the "postgres" maintenance database
// (see engineDriver) just to run this catalog query; each result is returned as a
// database the user can then target (tables load once a database is configured).
func pgListDatabases(conn *model.Connection) ([]SchemaGroup, error) {
	db, release, err := openConn(conn)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	q := `SELECT datname FROM pg_database WHERE datistemplate = false AND datallowconn = true ORDER BY datname`
	if isMSSQL(conn.Engine) {
		q = mssqlDatabasesQuery
	}
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SchemaGroup{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, SchemaGroup{Database: name}) // tables load after the db is selected
		if len(out) >= maxSchemaRows {
			break
		}
	}
	return out, rows.Err()
}

// pgListTables lists the connected PostgreSQL/GaussDB database's tables grouped by
// schema, so the tree shows database → schema → tables.
func pgListTables(conn *model.Connection) ([]SchemaGroup, error) {
	db, release, err := openConn(conn) // conn.Database is set
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	q := `SELECT table_schema, table_name FROM information_schema.tables ` +
		`WHERE table_type IN ('BASE TABLE','VIEW') ` +
		`AND table_schema NOT IN ('pg_catalog','information_schema') ` +
		`ORDER BY table_schema, table_name`
	if isMSSQL(conn.Engine) {
		q = mssqlTablesQuery
	}
	if isSnowflake(conn.Engine) {
		q = sfTablesQuery
	}
	if isTrino(conn.Engine) {
		q = trTablesQuery
	}
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	order := []string{}
	bySchema := map[string][]string{}
	n := 0
	for rows.Next() {
		var schema, tbl string
		if err := rows.Scan(&schema, &tbl); err != nil {
			return nil, err
		}
		if _, seen := bySchema[schema]; !seen {
			order = append(order, schema)
		}
		bySchema[schema] = append(bySchema[schema], tbl)
		if n++; n >= maxSchemaRows {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	schemas := make([]SchemaEntry, 0, len(order))
	for _, s := range order {
		schemas = append(schemas, SchemaEntry{Name: s, Tables: bySchema[s]})
	}
	return []SchemaGroup{{Database: conn.Database, Schemas: schemas}}, nil
}

// schemaIntrospectQuery returns the engine-appropriate introspection SQL; every
// query yields (database-or-owner, table) rows.
func schemaIntrospectQuery(conn *model.Connection) string {
	switch engineFamily(conn.Engine) {
	case familyMySQL:
		return `SELECT table_schema, table_name FROM information_schema.tables ` +
			`WHERE table_type IN ('BASE TABLE','VIEW') ` +
			`AND LOWER(table_schema) NOT IN ` + mysqlSystemSchemas + ` ` +
			`ORDER BY table_schema, table_name`
	case familyPostgres:
		return `SELECT table_schema, table_name FROM information_schema.tables ` +
			`WHERE table_type IN ('BASE TABLE','VIEW') ` +
			`AND table_schema NOT IN ('pg_catalog','information_schema') ` +
			`ORDER BY table_schema, table_name`
	case familyClickHouse:
		return chSchemaQuery // 库 → 表,与 MySQL 系同一个形状
	case familyOracle:
		return `SELECT owner, table_name FROM all_tables ` +
			`WHERE owner NOT IN ('SYS','SYSTEM','OUTLN','XDB','MDSYS','CTXSYS','DBSNMP','APPQOSSYS','ORDSYS','WMSYS','LBACSYS','DVSYS','GSMADMIN_INTERNAL') ` +
			`ORDER BY owner, table_name`
	}
	return ""
}
