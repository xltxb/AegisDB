# ADR 0047:Azure Cosmos DB(NoSQL API)

- 状态:已采纳
- 日期:2026-12-07
- 相关:#283、ADR 0004(按引擎可插拔的判定方言)、ADR 0026(引擎专属连接参数)、ADR 0027(Runner)、ADR 0028(引擎功能矩阵)、
  ADR 0045(DynamoDB)、ADR 0046(Cassandra)、`backend/internal/gateway/cosmos_*.go`、`frontend/src/lib/cosmosShell.ts`

## 背景

Cosmos DB 的 NoSQL API 有一种只能查询的 SQL,FROM 后面只是别名、不指定容器 —— 查哪个容器由调用方另给。条目的写与
容器管理都是 API 调用。查询没有按分区键过滤时是跨分区查询,扇出到所有分区、按 RU 计费,这是它的"全量操作"。

## 决定

1. **归独立的 cosmosdb 系**,下拉里有它(标签里有 cosmos);经 Runner(ADR 0027)接入,驱动是 azcosmos。只接 NoSQL API。
2. **两种写法**,由网关自己解析(`cosmos_judge.go`):
   - 查询:Cosmos 的 SQL,网关约定 FROM 后面写容器名(`SELECT * FROM orders o WHERE o.userId = 'u1'`),数据库在连接上配。
     这样审批单、脚本、审计里看得出查的是哪个容器;服务器把这个名字当作别名,语义不变。一次执行一条。
   - 「操作名 + JSON」:`ReadItem`、`CreateItem`、`UpsertItem`、`ReplaceItem`、`PatchItem`、`DeleteItem`、`ListContainers`、
     `ReadContainer`、`ReadThroughput`、`CreateContainer`、`ReplaceContainer`、`DeleteContainer`、`ReplaceThroughput`。
     参数是 JSON 对象,键不能重复;`partitionKey` 是分区键的值(层级分区键写数组)。只收白名单里的操作;条目操作不带
     服务器端触发器(驱动也不支持存储过程)。
   - 解析不了的命令能力按写,Runner 不执行。
3. **判定**:查询与 Read / List 读;条目的写按写;容器的建改删与吞吐量按结构;认不出的操作按写并要高危审批。
   - 能力由整条命令定,判定通过方言的 `StatementCapability` 取。
   - 高危字典:删容器 → `DROP`、删条目 → `DELETE`、改容器与吞吐量 → `ALTER`,沿用各环境的配置。
   - 新规则 `cosmosHighRisk`,各环境都要审批:删容器、改吞吐量(按它计费)、认不出的操作。
4. **跨分区查询的成本护栏**(严格模式,规则 `cosmosCrossPartition`):
   - 只看文本就知道的:没有 WHERE 的查询。
   - 要看容器定义的:有 WHERE 的查询,最外层(没有 OR、NOT)对**每一个**分区键路径(`别名.a.b` 或 `别名["a"]`)写了
     等值或 IN 条件,才不是跨分区。由 ADR 0045 的 `EvaluateConn` 按连接读容器定义(按容器缓存 5 分钟);读不到时按
     跨分区算。
   - 执行时:按页取,读到结果上限多一条就停,不往下翻;提示里写消耗的 RU。
5. **执行结果**:条目一行一条,`id` 在最前、其余按首次出现;系统属性(`_rid`、`_self`、`_etag`、`_attachments`、`_ts`)
   不显示;嵌套对象与数组写成 JSON;`SELECT VALUE …` 的标量结果一列 value。条目的写报 1 条与消耗的 RU;容器操作只报成功;
   `ReadContainer` / `ReadThroughput` 展开成 field / value。服务器的报错保留状态码与说明。写请求不重试。
6. **取消**:请求跟着 ctx,ctx 结束时请求断开、翻页停下。Cosmos DB 的请求都是单次的,服务器上没有要另外停掉的操作。
7. **只读执行**:Cosmos DB 没有只读会话;网关只放行判定为读的命令。要数据库层面的保证,用只读密钥。
8. **连接**:地址是账号的端点主机(`xxx.documents.azure.com`),端口默认 443;库字段是数据库(必填);凭据是账号密钥
   (加密存);参数 `tls` 默认 true,只有连本机模拟器的 HTTP 端口时填 false(这时驱动才允许不加密地带凭据)。
9. **库表浏览与元数据**:数据库 → 容器。"列"是 `id`、分区键(顶层那一段)与抽样条目(取 20 条)里出现过的顶层属性,
   类型是见到的 JSON 类型;`id` 与分区键算主键。容器的定义是容器属性(分区键、索引策略、TTL、唯一键 …),写成 JSON。
10. **敏感字段打码**:按列名的那一步之外,Runner 的打码补充(只会多打):列名是敏感字段整列打码;嵌套对象 / 数组里含敏感
    字段名的单元格打码;field / value 形状按行打码。按表限定的规则对的是命令涉及的容器。
11. **功能矩阵**:执行、取消、库表浏览、只读执行。不声明执行计划、语法预检、导出、业务查询与执行窗口、结构对比、在线变更、
    SQL 审核。
12. **终端**:查询到 `;` 执行;操作的 JSON 合上就执行,光写操作名(`ListContainers`)回车就执行。`\l` / `\dt` →
    `ListContainers`,`\d 容器` → `ReadContainer`。Tab 补全操作名、参数里 `container` 的容器名;查询交给 SQL 的补全
    (FROM 之后补的表就是容器)。

## 后果

- 判定用例在 `gateway/cosmos_judge_test.go`:查询与操作的读 / 写 / 结构、只看文本的跨分区、高危、认不出与解析不了的命令,
  各自在生产与开发环境下的结论;字典词、解析、分区键条件(嵌套路径、层级分区键、OR、NOT)、切分、只读命令、结果形状。
- 集成用例在 `gateway/cosmos_test.go`(`AEGISDB_TEST_COSMOS`,对 Linux 模拟器 vnext 的 HTTP 端口):建容器、查询与取值、
  系统属性不显示、条目的读写与补丁、读到上限就停、服务器报错与不执行的写法、打码、库表树、列、元数据、容器定义、连通性、
  按容器定义判的跨分区、只读执行、取消。
- 已知的限制:
  - 网关模式只支持有限的跨分区查询(简单的投影与过滤);跨分区的 ORDER BY、聚合等由服务器报错。
  - 不支持存储过程、触发器、UDF 的管理与执行,不支持事务批量、变更源。
  - 字段来自抽样,很少出现的属性可能不在补全与元数据里。
  - 模拟器不校验密钥,认证失败没有集成测试;没有在真实的 Azure 账号上跑过集成测试。
  - 只读执行靠网关只执行它判定为读的命令,不是数据库层面的保证;要数据库层面的保证,用只读密钥。

## 修订(2026-12-08)

审批、脚本、后台执行与发布流水线对本引擎的支持边界(拆分、变更类型、规范审查跳过、备份点、执行后校验、脚本扩展名)见 ADR 0053。
