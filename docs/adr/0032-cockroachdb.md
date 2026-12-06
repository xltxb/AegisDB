# ADR 0032:CockroachDB

- 状态:已采纳
- 日期:2026-12-06
- 相关:#237、ADR 0028(引擎功能矩阵)、`backend/internal/gateway/bizquery_readcheck.go`、`backend/internal/gateway/window_scope.go`

## 背景

CockroachDB 说 PostgreSQL 协议(默认端口 26257),lib/pq 能直接连。实测 v25.2,PG 系现有的路径大多原样可用:

- **执行与取消**:lib/pq 的 CancelRequest 能停下正在跑的语句(CockroachDB 内部按 `CANCEL QUERY` 处理)。
- **只读**:`SET SESSION default_transaction_read_only = on` 生效。写、`SET CLUSTER SETTING`、
  `crdb_internal.unsafe_*`,以及方括号语句源里的写,都报 25006。
- **业务查询**:`BEGIN READ ONLY` 加 `SET LOCAL statement_timeout` 可用。
- **元数据、结构快照、函数 / 存储过程源码、导出**:都走 PG 系的查询。缺的几个 pg_catalog 函数,现有查询碰不到。

和 PostgreSQL 不一样、判定要补的地方:

- **跨库**:一条连接能读写同集群的别的库。`other_db.public.t` 可以,`other_db.t` 在当前库没有叫
  `other_db` 的 schema 时也可以。`USE other_db` 与 `SET database = other_db` 能换库。
  `system` 是一个库,`system.users` 里存着口令哈希。
- **方括号数据源**:
  - `SELECT … FROM [SHOW USERS]`、`[DELETE FROM t … RETURNING …]` 是语句源,方括号里的写语句真的执行。
  - `[53 AS t]` 按表 ID 直接读,不经名字。
- **集群设置**:`SET CLUSTER SETTING` 改整个集群。
- **crdb_internal 函数**:`set_vmodule` 在只读事务里照样生效,`force_panic` 让节点崩溃,`unsafe_*` 改描述符。
- **写到库外**:`EXPORT INTO CSV / PARQUET '路径'`。路径可以是节点本机(`nodelocal://`)或对象存储。
  带 `INTO '地址'` 的 changefeed 把整张表持续推到库外。
- 自己的语句:`UPSERT`、`IMPORT`、`BACKUP` / `RESTORE`、`CANCEL` / `PAUSE` / `RESUME JOB`、`SHOW JOBS / RANGES`、
  `ALTER … CONFIGURE ZONE`、`ALTER TABLE … SPLIT AT`。

## 决定

1. **归 PostgreSQL 系**:审核用通用方言,默认端口 26257,声明全部 SQL 功能。
   标签里有 cockroach / crdb 都认成 CockroachDB,写了 PostgreSQL 也一样(先于 PostgreSQL 判)。
2. **判定**:
   - `SHOW …` 判读。`UPSERT` / `IMPORT` / `BACKUP` / `RESTORE` / `CANCEL` / `PAUSE` / `RESUME`
     落进默认的 write。`CONFIGURE ZONE`、`SPLIT AT` 随 `ALTER` 归 ddl。
   - `SET CLUSTER SETTING` 不算会话设置。
   - 读语句里嵌了写的语句源(`[INSERT | UPDATE | DELETE | UPSERT …]`),按那条写语句判。
     `upsert` 也算 CTE 里的写。
   - `crdb_internal.<函数>(…)` 反过来列:除了几个只算值的(`pretty_key`、`node_id` …),一律按有副作用判。
   - `EXPORT INTO`、带 `INTO '…'` 的 `CREATE CHANGEFEED` 归"写出文件 · 禁止"。
3. **业务查询**:做跨库检查。
   - 库名全集从 `pg_database` 取。
   - 限定符是别的库就拒绝;`system`、`crdb_internal` 按系统库拒绝。
   - 方括号数据源一律拒绝:语句源、按表 ID 读。
4. **执行窗口**:不再沿用 PG 系"只查 dblink"。改走和 MySQL 系同一套扫描:
   - 三段名的第一段必须是窗口库。
   - 两段名只认 `public` / `pg_catalog` / `information_schema`。自建 schema 认不出是不是别的库,照常送审。
   - `USE`、`SET database`、集群设置不放行。`UPSERT` 进语句白名单。

## 后果

- 判定用例在 `gateway/cockroach_judge_test.go`。真实实例上的集成用例在 `gateway/cockroach_test.go`,
  设置 `AEGISDB_TEST_COCKROACH` 后启用。
- 执行窗口里写 `sales.orders`(自建 schema)的批次要送审,即使它在窗口库里。
