# ADR 0027:非 database/sql 的引擎经 Runner 接入执行层

- 状态:已采纳
- 日期:2026-12-06
- 相关:#224、`backend/internal/gateway/runner.go`、ADR 0026(连接字段)

## 背景

网关的执行层是围着 `database/sql` 长出来的:

- 连接池按 (driver, dsn) 缓存 `*sql.DB`。
- 一次执行的专用连接(`ExecSession`)、终端标签的独占连接(`term_session.go`)都是 `*sql.DB` / `*sql.Conn`。
- MySQL 系取消要钉住线程号另开连接发 KILL,Oracle 切 schema 要钉住会话。
- 只读守卫在会话上 `SET … read_only`。

接下来要接的 Redis、MongoDB、Elasticsearch、DynamoDB、Cassandra、CosmosDB、BigQuery 都没有
`database/sql` 驱动,有的连"连接"的概念都不一样(REST、按请求签名)。

## 决定

### 一、一个最小的 Runner 接口

```go
type Runner interface {
    Run(ctx context.Context, cmd string, opts RunOptions) (RunResult, error)
    Ping(ctx context.Context) error
    Close() error
    Caps() RunnerCaps
}
```

- **Run**:执行一条**已经判定过**的命令,返回结果集(列 + 逐行迭代)或影响行数。
- **取消就是 ctx**:Run 必须在 ctx 结束时尽快返回,并尽其所能让服务端停下(驱动的取消请求、断开连接)。
  不再另设 Cancel 方法 —— 现有的终端 Ctrl+C、执行超时、审批单超时都已经落在 ctx 上。
- **只读是能力**:`Caps().ReadOnly` 为真,表示 Runner 在 `opts.ReadOnly` 时能在**数据库层**保证不写
  (只读事务、只读端点、只读凭据)。为假时,网关对只读执行(只读用户的终端、后台任务)一律拒绝,
  不静默放开 —— 与 PRD 设计前提 5 一致。
- 按引擎 id 注册工厂:`RegisterRunner(id, func(*model.Connection) (Runner, error))`,由各引擎的驱动包
  在 init 里注册。网关按 (引擎 id, 连接的拨号要素) 缓存 Runner 实例,与 `*sql.DB` 的缓存同一个思路。

### 二、database/sql 路径保持原样,不包进 Runner

工单原稿要"现有 database/sql 路径成为 Runner 的一个实现"。没有这样做:

- 那条路径上的连接池、ExecSession、终端独占连接、KILL、Oracle schema 还原、只读守卫、结果分页暂存
  互相咬合,并且各自有过线上事故换来的细节(见各文件头)。为了"接口统一"把它们搬进一个适配层,
  回归面很大,而收益只是形式上的。
- 两条路在**入口**分岔:`RealRun`、`RealRunAsyncGuarded`、`Check`、`OpenExecSession`、
  `RealExecSupported` 先问"这个引擎有没有注册 Runner",有就走 Runner,没有照旧。
- 两条路**共用**结果的收尾:行数上限、终端分页暂存、敏感字段打码、超时只返回已读到的行。这部分从
  `runStatement` 里抽成 `collectRows`,两条路调同一个函数 —— "忘了打码"这类问题不会只出在新路上。

### 三、Runner 引擎在这一步支持的范围

| 路径 | Runner 引擎 |
|---|---|
| 终端执行、审批单执行、脚本(`Executor.Run` → `RealRun`) | 支持 |
| 后台任务(`RealRunAsyncGuarded`) | 支持 |
| 连通性检查(`Check`) | 支持(`Ping`) |
| 一次执行的专用会话(`ExecSession`) | 支持:专为这次执行开一个 Runner,用完关掉 |
| 终端标签的独占连接 | 不支持:共用缓存的 Runner。有会话状态的引擎(Redis 的 `SELECT n`、`MULTI`)在各自的工单里补 |
| 导出、业务查询、库表树、对比、在线变更等 | 不支持:明确报"该引擎不支持此功能",由功能矩阵(ADR 0028)在界面上隐藏,服务端统一报 42700 |

### 四、文档型结果:顶层字段展平成列

Mongo、Elasticsearch、DynamoDB、CosmosDB 返回文档。网关把每个文档的**顶层字段**展成列,嵌套的
对象 / 数组整体编码成 JSON 放进单元格;某文档没有的字段留空。工具函数是 `gateway.DocumentsResult`。

列序:调用方给出的列(查询的投影)排在最前,其余按首次出现(同一文档内按字段名)接在后面。投影要尽量
传进来 —— 打码把结果列**按位置**对到 SELECT 列表里的表达式上,列序与投影不一致时,非敏感列会被
连带打码。敏感列不会漏,只是多打;但界面上一列莫名其妙全是星号,同样是错。

不选"整份文档 JSON 一列",原因是**敏感字段打码按列名**(`maskResultSet`):一列 JSON 会让
`phone`、`id_card` 这些字段整体绕过打码。展平之后,顶层敏感字段和 SQL 引擎一样被打码。嵌套在
子文档里的敏感字段目前不打码,留给 C 档各引擎的工单按需处理(例如把打码规则扩到 JSON 路径)。

## 后果

- 新引擎接执行层只需写一个 Runner 并注册,判定、审批、审计、打码、分页全部沿用。
- `gateway.RegisterRunnerForTest` 让测试挂一个假 Runner;`bootstrap` 里用它走通了执行、取消(超时)、
  审计、只读拒绝。
- 一个引擎要变成"可驱动",除了注册 Runner,还要在引擎目录里放开(各引擎工单里做)。
