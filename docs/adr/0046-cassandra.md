# ADR 0046:Cassandra

- 状态:已采纳
- 日期:2026-12-07
- 相关:#275、ADR 0004(按引擎可插拔的判定方言)、ADR 0026(引擎专属连接参数)、ADR 0027(Runner)、ADR 0028(引擎功能矩阵)、
  ADR 0045(DynamoDB)、`backend/internal/gateway/cql_*.go`、`frontend/src/lib/cqlShell.ts`

## 背景

CQL 读起来像 SQL,但规则不同:写语句必须带完整主键;读语句不限定完整分区键时,要么报错,要么加了 `ALLOW FILTERING`
去扫全表 —— 这在大表上很重,会拖慢整个集群,是 Cassandra 的"全量操作"。`BEGIN BATCH … APPLY BATCH` 把多条写包成一条,
中间带分号。一致性级别是 cqlsh 的会话命令(`CONSISTENCY QUORUM`),不是 CQL。

## 决定

1. **归独立的 cassandra 系**,下拉里有它(标签里有 cassandra 或 scylla);经 Runner(ADR 0027)接入,驱动是
   cassandra-gocql-driver v2。
2. **CQL 由网关自己解析**(`cql_judge.go`):`'字符串'`(`''` 转义)、`$$字符串$$`、`"标识符"`、`--` / `//` / `/* */` 注释;
   语句以 `;` 分开,`BEGIN [UNLOGGED | COUNTER] BATCH … APPLY BATCH` 整段一条、里面只能有 INSERT / UPDATE / DELETE。
   不带引号的名字折成小写(与服务器一致)。一次执行一条。解析不了的命令能力按写,Runner 不执行。
3. **判定按语句动词与操作对象**:
   - 读:SELECT、DESCRIBE、LIST(角色、权限)。
   - 写:INSERT / UPDATE / DELETE;BATCH 按里面最严的一条。
   - 结构:TRUNCATE;KEYSPACE / TABLE / INDEX / MATERIALIZED VIEW / TYPE / FUNCTION / AGGREGATE / TRIGGER 的建删改。
   - 权限:ROLE / USER 的建删改、GRANT / REVOKE。
   - 认不出的语句(与认不出的建删改对象)按写,并要高危审批。
   - 能力由整条语句定(BATCH 看里面),判定通过方言的 `StatementCapability` 取。
   - 高危字典:DROP、TRUNCATE、DELETE(含 BATCH 里的)、ALTER、GRANT、REVOKE,沿用各环境的配置。
   - 新规则 `cassandraHighRisk`,各环境都要审批:删 keyspace、改 keyspace(复制策略)、建 UDF / 自定义聚合 / 触发器
     (在服务器上加载代码)、cqlsh 里读写客户端文件与换身份的命令(COPY、SOURCE、CAPTURE、LOGIN)、认不出的语句;建 / 改角色并赋超级用户(`SUPERUSER = true`,旧写法 `CREATE USER … SUPERUSER`)(#359)。
4. **全表扫描的成本护栏**(严格模式,规则 `cassandraFullScan`):
   - 只看文本就知道的:没有 WHERE 的 SELECT、带 `ALLOW FILTERING` 的 SELECT。没有 WHERE 的 UPDATE / DELETE 与 TRUNCATE
     照旧按"不带 WHERE 的写"。
   - 要看表结构的:有 WHERE 的 SELECT,WHERE 对**每一个**分区键列都写了等值或 IN 条件才不是全表扫描(`token(...)` 的范围、
     只写聚簇键或普通列都算扫描)。由 ADR 0045 的 `EvaluateConn` 按连接查 `system_schema.columns`(按表缓存 5 分钟);
     语句没写 keyspace 时用连接的默认 keyspace;查不到时按全表扫描算。
   - 执行时:按页取,读到结果上限多一行就停,不往下翻、不预取下一页。
5. **执行结果**:一行一行按列成表;null 写 null(与空串、0 分得开);blob 写 `0x` 十六进制;时间写 ISO 8601 的 UTC;
   集合、映射、UDT 写成 JSON;decimal、uuid 等照服务器的写法。写语句不报影响条数(Cassandra 不给),只报成功;
   轻量事务(`IF …`)返回 `[applied]` 那一行。不重试(计数器与非幂等的写重发一次可能写两次)。
6. **一致性级别**:连接参数 `consistency`(默认 LOCAL_QUORUM),每条语句按它执行。`CONSISTENCY`、`SERIAL CONSISTENCY`
   不执行,提示去改连接参数;`USE` 不执行,切 keyspace 用终端的 `\c`、连接上的默认 keyspace,或在语句里写 `keyspace.表`;
   其余 cqlsh 客户端命令(TRACING、PAGING、COPY、SOURCE …)不执行。
7. **取消**:请求跟着 ctx,ctx 结束时驱动放弃这次请求、立即返回。CQL 没有停掉别人查询的语句,已经发到服务器上的查询
   跑到服务器自己的超时为止。
8. **只读执行**:Cassandra 没有只读会话;网关只放行判定为读的 CQL(cqlsh 的客户端命令不算)。功能矩阵声明只读执行。
9. **连接**:地址可以是逗号分隔的多个节点(原样保存,每个是域名或 IP,可带端口);库字段是默认 keyspace;账号可以不填
   (没开认证的集群),所以"有凭据"按地址算;参数 `consistency`、`localDC`(就近的数据中心,按它选节点)、`tls`。
10. **库表浏览与元数据**(`cql_browse.go`):keyspace → 表与物化视图(不含 system 开头的系统 keyspace;连接上填了 keyspace
    就只看它)。列按分区键、聚簇键(各按位置)、其余(按名字)排,分区键与聚簇键算主键;类型是 CQL 的类型名。
    表的定义是服务器 `DESCRIBE` 给的建表语句(Cassandra 4.0 起)。
11. **敏感字段打码**:按列名的那一步之外,Runner 的打码补充(只会多打):列名是敏感字段整列打码;集合、映射、UDT 里含
    敏感字段名的单元格打码。按表限定的规则对的是语句里的表(带不带 keyspace 都算)。
    命令里的口令(`WITH PASSWORD`、`HASHED PASSWORD` 原有规则已覆盖;cqlsh 的 `LOGIN 用户 '口令'` 新增)在审计、
    审批通知与终端导出的日志里打码。
12. **功能矩阵**:执行、取消、库表浏览、只读执行。不声明执行计划、语法预检、导出、业务查询与执行窗口、结构对比、在线变更、
    SQL 审核。
13. **终端**:到 `;` 执行(字符串、`$$`、注释里的不算),BATCH 到 `APPLY BATCH;`。`\l` / `\dn` → `DESCRIBE KEYSPACES`,
    `\dt` → `DESCRIBE TABLES`,`\d 表` → `DESCRIBE TABLE`,`\du` → `LIST ROLES`,`\conninfo` → `system.local`。
    补全沿用 SQL 的(关键字、keyspace、表、列)。

## 后果

- 判定用例在 `gateway/cql_judge_test.go`:读 / 写 / 结构 / 权限 / BATCH / 只看文本的全表扫描与全量写 / 高危 / cqlsh 客户端命令 /
  认不出与解析不了的语句,各自在生产与开发环境下的结论;字典词、解析、分区键条件、切分、只读与不执行的命令、单元格。
- 集成用例在 `gateway/cql_test.go`(`AEGISDB_TEST_CASSANDRA`,对 `cassandra:5.0` 容器,开了口令认证):查询与取值(集合、
  映射、null、decimal)、轻量事务、读到上限就停、各种写与 BATCH、服务器报错与不执行的写法、打码、库表树、列、元数据、
  表定义、连通性与认证失败、按表结构判的全表扫描、只读执行、取消。
- 已知的限制:
  - 一致性级别只能按连接配,不能按语句改。
  - 取消只让网关这边立即返回;服务器上已经在跑的查询要等它自己的超时。
  - 写语句不报影响条数。
  - 没有在多节点、多数据中心的集群上跑过集成测试(容器是单节点);ScyllaDB 只按协议兼容接入,没有单独测过。
  - 只读执行靠网关只执行它判定为读的语句,不是数据库层面的保证;要数据库层面的保证,给连接配一个只有 SELECT 权限的角色。

## 修订(2026-12-08)

审批、脚本、后台执行与发布流水线对本引擎的支持边界(拆分、变更类型、规范审查跳过、备份点、执行后校验、脚本扩展名)见 ADR 0053。
