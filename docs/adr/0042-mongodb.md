# ADR 0042:MongoDB

- 状态:已采纳
- 日期:2026-12-06
- 相关:#257、ADR 0004(按引擎可插拔的判定方言)、ADR 0026(引擎专属连接参数)、ADR 0027(Runner)、ADR 0028(引擎功能矩阵)、
  `backend/internal/gateway/mongo_*.go`、`frontend/src/lib/mongoShell.ts`

## 背景

MongoDB 不是 SQL。ADR 0004 已经给它一个判定方言(按方法链读动词),但那时只用正则认方法名,没有驱动,网关拒绝执行。
接入执行要回答三件事:

- **终端里写什么**:用户习惯 mongosh,而 mongosh 是一个完整的 JavaScript 解释器 —— `forEach`、变量、函数、`load()`
  都能写。网关不能在服务端执行任意 JavaScript,判定也读不懂任意 JavaScript。
- **判定看多细**:同一个方法,参数决定了它有多危险:`deleteMany({})` 删全部、`aggregate` 带 `$out` / `$merge` 会写集合、
  `$where` / `$function` / `$accumulator` 在服务器上执行 JavaScript、`runCommand` 什么命令都能发。
- **只读**:MongoDB 没有只读会话或只读事务。

## 决定

1. **归独立的 mongo 系**,下拉里有它;经 Runner(ADR 0027)接入,驱动是 mongo-driver v2。
2. **命令语法是 mongosh 的常用子集,由网关自己解析**(`mongo_parse.go`),判定与执行用同一份解析结果:判定看到的就是要执行的。
   - `show dbs | databases | collections | tables`、`use 库`、`db.集合.方法(…)[.游标方法(…)…]`、
     `db["集合"]` / `db.getCollection("集合")` / `db.getSiblingDB("库")…`、库级方法 `db.方法(…)`。
   - 参数是 JavaScript 字面量的子集(扩展 JSON 的写法):对象(键可以不加引号)、数组、字符串、数字、`true / false / null`、
     正则,以及 `ObjectId`、`ISODate / Date`、`NumberLong`、`NumberInt`、`NumberDecimal`、`UUID`、`BinData`、`Timestamp`、
     `MinKey / MaxKey`、`RegExp`。
   - 函数、变量、模板字符串、`load()`、`print()` 之类一律解析失败;同一个对象里键重复也不收(JavaScript 取后一个,
     服务器有的取前一个)。解析失败的命令判定读不出动词,能力按写,Runner 也不执行。
   - 一次一条命令;多条按顶层的 `;` 与换行分开判定(下一行以 `.` 开头、或这一行以 `.` / `,` 结尾时是同一条)。
3. **判定按方法名加关键参数**(`mongo_judge.go`):
   - 读:`find`、`findOne`、`countDocuments`、`distinct`、`aggregate`、`getIndexes`、`show`、只读的数据库命令等;游标方法
     (`sort`、`limit`、`explain` …)不抬高一条命令的结论。一条调用链按最严的一环。
   - 写:增删改与 `findOneAnd…`;`aggregate` 带 `$out` / `$merge` 按写;`killOp` 按写。
   - 结构:`drop`、`createIndex`、`renameCollection`、`createCollection`、`createView`、`collMod`、`dropDatabase` 等。
   - 权限:用户与角色的建删改、授予与收回。
   - 认不出的方法不当读(按写),Runner 不执行;`runCommand` / `adminCommand` 按命令名(参数文档的第一个键)判,认不出的按写。
   - 严格模式:过滤条件为空的多文档写(`deleteMany({})`、`updateMany({}, …)`、`remove({})`、`update` 带 `multi: true`、
     `runCommand` 里 `q` 为空的多文档 `delete` / `update`)相当于不带 WHERE。
   - 高危字典:操作映射到 SQL 的词(删除类 → `DELETE`、`drop…` → `DROP`、`renameCollection` → `RENAME`、`collMod` → `ALTER`、
     授予 / 收回 → `GRANT` / `REVOKE`)再交给字典,沿用各环境的配置。
   - 新规则 `mongoHighRisk`,各环境都要审批:`$where` / `$function` / `$accumulator`(在服务器上执行 JavaScript)、`mapReduce`、
     `dropDatabase`、`killOp`、认不出或管理用的数据库命令(`runCommand` 里的 `dropDatabase`、`killOp`、`shutdown` 等;`explain` 包着的命令按里面那条看)。
     多文档写的过滤条件是一眼看得出的恒真写法(`_id: {$exists: true}`、`$expr: true`、`$or` 里有空条件等)时,与空条件一样按无条件处理(#359)。
4. **执行**(`mongo_runner.go`):每条命令翻译成一份数据库命令文档(`find` / `aggregate` / `insert` / `update` / `delete` /
   `findAndModify` / `createIndexes` …)交给服务器。
   - 选项按方法列白名单,写进命令文档的固定位置;白名单之外的选项报错 —— 原样拼进去的键可能盖掉网关放的过滤条件。
   - 结果:文档的顶层字段一列(有投影时列序按投影),嵌套的文档与数组显示成 relaxed 扩展 JSON;`ObjectId` 写十六进制,
     时间写 ISO 8601 的 UTC。写命令报影响条数(更新报改动了的条数加新插入的,另附匹配条数);结构与权限命令只报成功。
   - `use` 不执行:终端的会话不是 mongosh 的会话。切库用终端的 `\c`,或写 `db.getSiblingDB("库")`。
   - 网关最多读结果上限多一份(用来判断截断),`find` 与 `aggregate` 把上限下推给服务器。
5. **取消**:每条命令带一个网关生成的 `comment`。ctx 结束(终端 Ctrl+C、超时)时,驱动断开连接,Runner 再按 `comment`
   在 `$currentOp` 里找到这条操作并 `killOp`(只看自己的操作,不需要额外权限)。用户写的 `comment` 不下发。
6. **只读执行**:MongoDB 没有数据库层面的只读手段;网关只执行它解析过的命令,所以只读执行就是"只放行判定为读、且不带
   `$where` / `$function` / `$accumulator` 的命令"。功能矩阵声明只读执行。
7. **连接**:地址可以是逗号分隔的副本集成员(原样保存,每个成员是域名或 IP,可带端口);库字段是默认库(不填是 `test`,
   与 mongosh 一样);参数 `authSource`(认证库,默认 `admin`)、`tls`(`true` / `false`)、`replicaSet`。不收连接串:连接串的
   参数能改认证机制、读本机文件。不需要认证的实例可以不填账号,所以"有凭据"按地址算。只有一个地址又没写副本集名时直连那一台。
8. **库表浏览与元数据**:库 → 集合(不含 `admin`、`local`、`config` 与 `system.*`;库字段填了就只看那个库)。
   "列"是抽样(`$sample` 100 份)里出现过的顶层字段,`_id` 在最前;类型是见到的 BSON 类型,多种时用 `|` 连起来;
   不是每份都有的字段算可空。集合与视图的定义是 `listCollections` 的那份信息加上索引,写成 JSON。
9. **敏感字段打码**按列名(顶层字段);按集合限定的规则,集合名从解析结果取(包括写在字符串里的集合名与 `$lookup` 的 `from`)。
   文档型结果另按"宁可多打"补一步(`mongo_mask.go`):命令里按字段路径引用了敏感字段、或引用了整份文档时整张结果打码;
   值是文档或数组、里面含敏感字段的列打码。
   命令里的 `pwd: "…"` 在审计、审批通知与终端导出的日志里打码。
10. **功能矩阵**:执行、取消、库表浏览、只读执行。不声明执行计划与语法预检(它们按 SQL 的 `EXPLAIN` 走;`.explain()` 是一条
    普通的读命令)、导出、业务查询与执行窗口、结构对比、在线变更、SQL 审核(审核规则是 SQL 的)。
11. **终端**:括号都合上了回车就执行,不用分号。`\l` → `show dbs`,`\dt` → `show collections`,`\dv` → 视图,`\di 集合` → 索引,
    `\d 集合` → 集合信息与索引,`\du` / `\dg` → 用户 / 角色,`\conninfo` → `connectionStatus`。Tab 补全集合名、库级与集合级方法、
    游标方法、`show` / `use` 的参数,以及过滤文档里的字段名(抽样得来)。

## 后果

- 判定用例在 `gateway/mongo_judge_test.go`:读 / 写 / 结构 / 权限 / 无条件的多文档写 / 高危 / 认不出与解析不了的命令 /
  字符串与注释里的字样,各自在生产与开发环境下的结论;切分、解析、只读命令、单元格、地址、按集合限定的打码。
- 集成用例在 `gateway/mongo_test.go`(`AEGISDB_TEST_MONGO`,对 `mongo:8.0` 容器):连接、查询与取值、各种写与影响条数、
  索引与改名、不执行的写法、库表树、字段、元数据、集合与视图的定义、连通性与认证失败、只读执行、取消(服务器上的操作被停掉)。
- 已知的限制:
  - 只认 mongosh 的常用子集;脚本(变量、循环、函数)、`bulkWrite`、`watch`、事务、会话不支持。
  - 字段是抽样得来的:很少出现的字段可能不在补全与元数据里。
  - `explain("executionStats")` 会真的执行查询(只读);写命令的 `explain` 不改数据。
  - 只读执行靠网关只执行它解析过的命令,不是数据库层面的保证;要数据库层面的保证,给连接配一个只有 `read` 角色的账号。
  - 没有在副本集与分片集群上跑过集成测试(容器是单机)。

## 修订(2026-12-08)

审批、脚本、后台执行与发布流水线对本引擎的支持边界(拆分、变更类型、规范审查跳过、备份点、执行后校验、脚本扩展名)见 ADR 0053。
