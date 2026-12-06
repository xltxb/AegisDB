# ADR 0028:按引擎的功能矩阵

- 状态:已采纳
- 日期:2026-12-06
- 相关:#226、`backend/internal/engines/features.go`、`backend/internal/gateway/features.go`、ADR 0026(连接字段)、ADR 0027(Runner)

## 背景

网关的功能(导出、库表树、业务查询、结构对比……)是围着 MySQL / PostgreSQL / Oracle 长出来的。
"这个引擎能不能做 X"散在各功能自己的判断里:

- OSC:`service.oscEngine`
- 结构对比:`schemadiff.FamilyName`
- 语法预检:`gateway.SyntaxCheckable`

新引擎经 Runner 接进来(ADR 0027)之后,只会执行命令。其余功能对它们只能在点了之后报"暂不支持",
而且每个功能报法不一样。界面上没有一处能问"这个引擎有没有导出"。

## 决定

### 一、功能表放在引擎目录里

`engines.Engine.Features` 列出引擎支持的功能,共 12 项:

| 功能 | 标识 | 服务端入口 | 界面入口 |
|---|---|---|---|
| 执行 | `exec` | `Executor.Run`、`RealRun`、`RealRunAsyncGuarded` | — |
| 取消 | `cancel` | 无(取消落在请求的 ctx 上) | 终端 Ctrl+C |
| 元数据浏览 | `browse` | `/connections/:id/` 下的 schema、columns、objects、object-source、packages/download、objects/invalid、objects/compile、objects/recompile、metadata、metadata/sync;后台元数据同步跳过 | 库表树、终端补全与库列表、数据源页的库归属与元数据同步 |
| 执行计划 | `explain` | 执行路径上以 EXPLAIN 开头的语句 | — |
| 语法预检 | `precheck` | 发布收单的预检:记"未检查",不拦发布 | — |
| 导出 | `export` | `/export`、`/bizquery/export` | 数据导出页的实例下拉 |
| 业务查询 | `bizQuery` | 标记业务查询源、`/bizquery/*`、申请、开放接口的查询源与授权 | 数据源页的业务查询源标记;源列表由服务端过滤 |
| 结构对比 | `schemaDiff` | `/schema-diff/*` | 实例下拉由服务端过滤 |
| SQL 审核 | `review` | `/sql-review/check`、`/open/sql-review`(带实例) | SQL 审核页的实例下拉、发布单的预审按钮 |
| 执行窗口 | `execWindow` | 新建 / 修改窗口;判定时不放行 | 执行窗口页的实例下拉 |
| 只读用户可用 | `readOnly` | 只读执行(终端、后台任务) | — |
| OSC | `osc` | OSC 路由:不支持就不走在线变更 | — |

现有引擎的能力一项不少:

- MySQL 系、PostgreSQL 系、Oracle 声明全部功能,OSC 除外。
- OSC 只给 MySQL、PolarDB、Aurora MySQL,即原来 `oscEngine` 的判断。
- 经 Runner 接入的四个引擎起点是 执行 / 取消 / 审核,各引擎的工单按驱动的能力往上加。
- MongoDB 与认不出的引擎什么都不声明。

前端从生成的 `engineCatalogue.ts` 读同一张表(`engineSupports`),不另写一份。

### 二、服务端:一个闸,一个错误码

- 入口在动手前问 `gateway.RequireFeature(conn, f)`。
- 不支持时返回 `gateway.FeatureError`,它实现 `resp.Coder`。`resp.FailErr` / `FailDataErr` / `AbortErr`
  遇到它统一报 **42700**(`resp.CodeEngineUnsupported`),不管调用方传了什么码。
- 消息是每项功能一句,如"Snowflake 不支持数据导出",带 msgRef,界面按读者语言显示。
- 把错误包成别的话、或报成内部错误的入口(导出、结构对比、执行窗口、开放接口)补了一个分支,
  让 FeatureError 原样出来。
- `/connections/:id/…` 一类路由用中间件 `NeedFeature` 统一挂。连接不存在或够不到时,中间件放行,
  由接口自己报"不存在 / 无权"。闸不抢在访问校验前面,否则会把一台看不到的连接是什么引擎说出去。
- 终端执行不是接口错误,而是一次失败的执行(code 0,failed,输出里是同一句话),与驱动报错同一个
  形状。被拒的命令不下发。

### 三、矩阵只管能驱动的引擎

`SupportsFeature` 对两类连接一律放行:

- 没填引擎的老连接;
- 网关驱动不了的引擎。这类由 `UnsupportedEngineErr` 明说"不支持的数据库引擎"。

所以矩阵不改变它们今天的行为。前端对认不出的标签同样全放行。对认得出、但还没有驱动的引擎
(Snowflake 等),前端按矩阵隐藏;服务端仍报"不支持的数据库引擎"。

### 四、只读与 EXPLAIN 没有可以提前隐藏的入口

- 一条语句要不要只读执行,由网关按用户、分层能力、语句逐条判定(`readOnlyExec`)。
- EXPLAIN 是终端里敲的一条语句。

界面无从提前知道,只能由执行路径拒绝,并把原因说清。

Runner 引擎上,只读执行要两个条件同时满足:

- 矩阵声明了 `readOnly`;
- Runner 的 `Caps().ReadOnly` 为真(ADR 0027)。

前者是"我们打算让只读用户用它",后者是"驱动此刻真能保证"。

## 后果

- 新引擎接进来,在目录里写一行 Features,界面与服务端同时生效。漏写的功能默认不支持:宁可少给一个
  入口,不给一个永远失败的按钮。
- `engines.SetFeaturesForTest` 让测试临时改一个引擎的功能表。`bootstrap/engine_features_test.go`
  对每个接口入口敲一遍"矩阵说不支持 → 42700"。预检、OSC、执行窗口判定的用例在
  `service/features_test.go`。
- `errRunnerOnlyExec`(ADR 0027)留作兜底:矩阵声明了、驱动却没实现的功能,仍然说清"暂不支持"。
