# 集成测试环境(compose.yml)对应的 AEGISDB_TEST_* 变量。用法:
#
#   source test/integration/env.sh            # 默认那一组
#   AEGIS_IT_HEAVY=1 source test/integration/env.sh   # 连同 profile heavy 的引擎
#
# 每个变量的写法见对应测试文件开头的说明。

# 存储库
export AEGISDB_TEST_STORE_PG='host=127.0.0.1 port=55432 user=aegis sslmode=disable'
export AEGISDB_TEST_STORE_MYSQL='root:aegis@tcp(127.0.0.1:3306)/'

# 目标库:关系型
export AEGISDB_TEST_PG='127.0.0.1:55432/it/it'
export AEGISDB_TEST_MYSQL='127.0.0.1:3306/it/it'
export AEGISDB_TEST_MYSQL_REPLICA='127.0.0.1:3307/it/it'
export AEGISDB_TEST_MARIADB='127.0.0.1:3308/root/aegis'
export AEGISDB_TEST_TIDB='127.0.0.1:4000/root/'
export AEGISDB_TEST_COCKROACH='127.0.0.1:26257/root/'
export AEGISDB_TEST_REDSHIFT='127.0.0.1:55432/aegis//rs_standin'
export AEGISDB_TEST_MSSQL='127.0.0.1:1433/sa/Aegis_Test1/aegis_test'
export AEGISDB_TEST_MSSQL_INSPECT='127.0.0.1:1433/sa/Aegis_Test1'

# 目标库:分析型与云上引擎的本地替身
export AEGISDB_TEST_CLICKHOUSE='127.0.0.1:9000/aegis/aegis/aegis_test'
export AEGISDB_TEST_TRINO='127.0.0.1:8080/aegis//memory.aegis'
export AEGISDB_TEST_HIVE='127.0.0.1:10000/aegis//aegis_test'
export AEGISDB_TEST_HIVE_WEB='http://127.0.0.1:10002'
export AEGISDB_TEST_SPANNER='127.0.0.1:9010/aegis-test/aegis/aegis_test'
export AEGISDB_TEST_BIGQUERY='127.0.0.1:9050/aegis-test/aegis'
export AEGISDB_TEST_SNOWFLAKE='test/u/p/AEGIS_TEST'
export AEGISDB_TEST_SNOWFLAKE_URL='http://127.0.0.1:8085'
export AEGISDB_TEST_DATABRICKS='spark://127.0.0.1:10011/cliservice'

# 目标库:非关系型
export AEGISDB_TEST_MONGO='127.0.0.1:27017/app/apppw/aegis'
export AEGISDB_TEST_MONGO_INSPECT='127.0.0.1:27018'
export AEGISDB_TEST_REDIS='127.0.0.1:6379/default/apppw/9'
export AEGISDB_TEST_REDIS_INSPECT='127.0.0.1:6380'
export AEGISDB_TEST_ES='127.0.0.1:9200/elastic/espw123'
export AEGISDB_TEST_DYNAMODB='http://127.0.0.1:8000'
export AEGISDB_TEST_CASSANDRA='127.0.0.1:9042/cassandra/cassandra/aegis'
export AEGISDB_TEST_COSMOS='127.0.0.1:8081/aegis'

if [ "${AEGIS_IT_HEAVY:-}" = 1 ]; then
  export AEGISDB_TEST_OCEANBASE='127.0.0.1:2881/root@test/aegis'
  export AEGISDB_TEST_STARROCKS='127.0.0.1:9030/root/'
  export AEGISDB_TEST_DORIS='127.0.0.1:9031/root/'
  # 自定义函数用的 jar 由 scripts/test-integration.sh --heavy 放好
  export AEGISDB_TEST_STARROCKS_UDF_JAR='http://127.0.0.1:18080/u.jar'
  export AEGISDB_TEST_DORIS_UDF_JAR='file:///tmp/u.jar'
  # 用例要建用户、公共同义词,并按 SYSTEM 查自己建的表,所以用 SYSTEM 而不是普通应用账号
  export AEGISDB_TEST_ORACLE='127.0.0.1:1521/system/aegis/FREEPDB1'
  export AEGISDB_TEST_ORACLE_INSPECT='127.0.0.1:1521/system/aegis'
fi
