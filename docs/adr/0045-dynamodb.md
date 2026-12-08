# ADR 0045:DynamoDB

- 状态:已采纳
- 日期:2026-12-07
- 相关:#269、ADR 0004(按引擎可插拔的判定方言)、ADR 0026(引擎专属连接参数)、ADR 0027(Runner)、ADR 0028(引擎功能矩阵)、
  ADR 0044(Elasticsearch)、`backend/internal/gateway/dynamo_*.go`、`frontend/src/lib/dynamoShell.ts`

## 背景

DynamoDB 的数据读写有 PartiQL(SELECT / INSERT / UPDATE / DELETE),建删表、改表、看表结构、备份等只有 API。
它不允许没有完整主键的 UPDATE / DELETE,所以"不带 WHERE 的写"在服务器上就会失败;但 SELECT 没有按分区键过滤时
是全表扫描,按读取量计费,大表很贵 —— 这是它的"全量操作",需要一道成本护栏。一条 SELECT 是不是全表扫描,只看文本
判断不了,要看表(或索引)的分区键。

## 决定

1. **归独立的 dynamodb 系**,下拉里有它;经 Runner(ADR 0027)接入。请求直接走 DynamoDB 的 JSON 协议(POST 到端点,
   `X-Amz-Target` 写 API 名,请求体就是 AWS CLI / SDK 的那份参数),用 aws-sdk-go-v2 的 SigV4 签名;不经 SDK 的类型,
   白名单里的 API 都能原样发,PartiQL 走 `ExecuteStatement`。
2. **两种写法**,由网关自己解析(`dynamo_judge.go`):
   - PartiQL,一条到 `;`;`'字符串'`(`''` 转义)、`"标识符"`、`--` 与 `/* */` 注释。一次只执行一条。
   - 「API 名 + JSON 参数」,如 `DescribeTable {"TableName": "orders"}`;只收白名单里的 API(读、写、结构、资源策略
     与 `ExecuteStatement` / `BatchExecuteStatement` / `ExecuteTransaction`);参数必须是合法的 JSON 对象,键不能重复。
   - 解析不了的命令能力按写,Runner 不执行。
3. **判定**:
   - PartiQL:SELECT(与 EXISTS)读,INSERT / UPDATE / DELETE 写,别的动词按写并要高危审批。
   - API:Describe / List / Get / Query / Scan / TransactGetItems 读;Put / Update / Delete Item、BatchWriteItem、
     TransactWriteItems 写;建删改表、TTL、备份与恢复、全局表、导入导出、Kinesis、贡献者洞察、标签按结构;
     资源策略按权限;`ExecuteStatement` 一类按里面的语句逐条判,取最严的。白名单之外的 API 按写并要高危审批。
   - 能力由整条命令定(`ExecuteStatement` 的能力看里面的语句),判定通过方言的 `StatementCapability` 取。
   - 高危字典:删表 → `DROP`、改表 → `ALTER`、删条目(PartiQL 的 DELETE、DeleteItem、批量与事务里的删除)→ `DELETE`、
     资源策略 → `GRANT` / `REVOKE`,沿用各环境的配置。
   - 新规则 `dynamoHighRisk`,各环境都要审批:删表、删备份、从备份或时间点恢复、导入导出整表、改连续备份、全局表、
     流出到 Kinesis、资源策略、认不出的命令。
4. **全表扫描的成本护栏**(严格模式,规则 `dynamoFullScan`):
   - 只看文本就知道的:没有 WHERE 的 SELECT、`Scan`。没有 WHERE 的 UPDATE / DELETE 照旧按"不带 WHERE 的写"。
   - 要看表结构的:有 WHERE 的 SELECT,WHERE 的最外层(没有 OR、NOT)对表(或 `FROM "表"."索引"` 的索引)的分区键写了
     等值或 IN 条件,才不是全表扫描。判定入口新增 `EvaluateConn(角色, 连接, 分层, 命令)`,按连接调 `DescribeTable` 查
     分区键(按表与索引缓存 5 分钟);查不到时按全表扫描算。服务层拿得到连接的判定调用都改用它,`EvaluateFor` 留给只有
     引擎名的调用方。
   - 执行时:读按页取,读到结果上限多一条就停,不往下翻,提示还有更多;`Scan` / `Query` 没写 `Limit` 时网关补上、只取一页,
     下一页的起点(`ExclusiveStartKey`)写在提示里。
5. **执行结果**:条目一行一条,列序是投影里写明的属性、表的主键、其余属性;值从 DynamoDB JSON 转成普通的值
   (S 原样、N 照写、B 是 base64、NULL 写 null、M / L 与集合写成 JSON)。写命令不报影响条数(DynamoDB 不给),只报成功;
   `BatchWriteItem` 报处理了的条数并提示没处理的;`ListTables` 一列表名;其余回复展开成 field / value。不重试
   (写请求重发一次就是写两次),不走进程的代理设置,一次回复最多读 32 MB。
6. **取消**:请求跟着 ctx,ctx 结束时连接断开、翻页停下。DynamoDB 的请求都是单次的,服务器上没有要另外停掉的操作。
7. **只读执行**:DynamoDB 没有只读会话;网关只放行判定为读的命令。功能矩阵声明只读执行。
8. **连接**:`region` 必填(写法校验);`endpoint` 只在连 DynamoDB Local 或私有端点时填,必须是 `http(s)://主机[:端口]`,
   不能带账号、路径与参数;凭据是访问密钥(Access Key ID 与 Secret Access Key,后者加密存)。
9. **库表浏览与元数据**(`dynamo_browse.go`):region → 表。"列"是主键属性(类型取自 AttributeDefinitions)加上抽样条目
   (Scan 取 20 条)里出现过的属性;不是每条都有的属性算可空。表的定义是 `DescribeTable` 的回复,写成 JSON。
10. **敏感字段打码**:Runner 的打码补充(只会多打):列名是敏感字段整列打码;map / list 属性里含敏感字段的单元格打码;
    field / value 形状按行打码。按表限定的规则对的是命令涉及的表(PartiQL 的表、参数里的 `TableName` 与 `RequestItems`)。
11. **功能矩阵**:执行、取消、库表浏览、只读执行。不声明执行计划、语法预检、导出、业务查询与执行窗口、结构对比、在线变更、
    SQL 审核。
12. **终端**:PartiQL 到 `;` 执行;API 调用的 JSON 合上就执行,光写 API 名(`ListTables`)回车就执行。`\l` / `\dt` →
    `ListTables`,`\d 表` → `DescribeTable`,`\conninfo` → `DescribeEndpoints`。Tab 补全 API 名、PartiQL(交给 SQL 的补全)、
    参数里 `TableName` 的表名。

## 后果

- 判定用例在 `gateway/dynamo_judge_test.go`:PartiQL 与 API 的读 / 写 / 结构 / 权限、只看文本的全表扫描与无条件写、高危、
  认不出与解析不了的命令,各自在生产与开发环境下的结论;解析、分区键条件、切分、只读命令、值的转换。
- 集成用例在 `gateway/dynamo_test.go`(`AEGISDB_TEST_DYNAMODB`,对 DynamoDB Local):建表、PartiQL 与 API 的读写、索引、
  NULL、读到上限就停、Scan 只取一页、服务器报错与不执行的写法、打码、库表树、列、元数据、表定义、连通性、按表结构判的
  全表扫描、只读执行、取消。
- 已知的限制:
  - PartiQL 的参数(`?` 与 Parameters)只能经 `ExecuteStatement` 的 JSON 写;终端里直接写的 PartiQL 不带参数。
  - 写命令不报影响条数。
  - 浏览的属性来自抽样,很少出现的属性可能不在补全与元数据里;抽样按读取量计费(量很小)。
  - DynamoDB Local 不校验凭据,认证失败只有单元测试层面的映射;没有在真实的 AWS 账号上跑过集成测试。
  - 只读执行靠网关只执行它判定为读的命令,不是数据库层面的保证;要数据库层面的保证,给访问密钥配只读的 IAM 策略。

## 修订(2026-12-08)

审批、脚本、后台执行与发布流水线对本引擎的支持边界(拆分、变更类型、规范审查跳过、备份点、执行后校验、脚本扩展名)见 ADR 0053。
