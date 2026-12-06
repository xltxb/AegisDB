# ADR 0026:连接的引擎专属参数与长凭据存两列,字段由引擎目录定义

- 状态:已采纳
- 日期:2026-12-06
- 相关:#220、`backend/internal/engines`、`backend/internal/service/connfields.go`、
  迁移 0067、`frontend/src/lib/engineCatalogue.ts`

## 背景

连接只有 host / port / username / password(255,AES 加密)/ database 五个字段。这对
MySQL、PostgreSQL、Oracle 够用,对接下来要接的引擎不够:

| 引擎 | 要的东西 |
|---|---|
| Snowflake | account、warehouse、role + 账号口令 |
| BigQuery | project + 服务账号 JSON(2–3 KB) |
| DynamoDB | region(可带 endpoint)+ Access Key ID + Secret Access Key |
| Databricks | host + HTTP path + token |

两件附带的事也只按 MySQL 想过:没填端口一律落 3306;「有没有配凭据」看 username 是否为空
(BigQuery、DynamoDB、Databricks 根本没有用户名)。

## 决定

### 一、两列,不另建凭据表

`tbl_connection` 加两列:

- `engine_options`:JSON 对象(键 → 字符串),**非机密**参数。随连接一起回传给界面,进审计。
- `engine_secret`:引擎专属的长凭据,AES-256-GCM 加密(与 `password` 同一把钥匙、同一个函数),
  **永不回传**(`json:"-"`),审计只记「已设置 / 已修改」。

没有选单独的凭据表,理由:

- 一个连接只有一份凭据,一对一的表只多出一次 JOIN 和一个"连接删了凭据没删"的机会。
- 现有的 `password` / `replica_password` 本来就在连接行上;凭据分两处存,读的人要记两套规矩。
- 轮换、多份凭据(按用户的凭据)目前没有需求;真有了再拆,迁移是加法。

每个引擎最多一个 secret 字段。同时要两份机密的引擎(没有遇到过)再说。

### 二、字段由引擎目录定义

`engines.Engine.Fields` 列出这个引擎用哪些字段,每个字段:

- `store`:`column`(host / port / username / password / database 五列之一)、`option`(进
  `engine_options`)、`secret`(进 `engine_secret`)。
- `required`:新建时必填。secret 在编辑时留空 = 沿用已存的。
- `locates`:这个字段决定凭据发往哪里(host、port、account、project、region、endpoint)。
  它变了而口令 / secret 留空沿用,就拒绝 —— 与 2026-10 安全审计 M4 对 host 的规矩相同:能改
  配置却看不到口令的人,把 account 指向自己的租户就能收到已存的口令。改引擎本身也算(secret
  是给另一种服务的)。

`Credential` 指出"配了凭据"看哪个字段:MySQL 家族、PostgreSQL、Oracle、Snowflake 看
username(与从前一致);BigQuery、DynamoDB、Databricks 看 secret。网关据此决定是真连还是模拟。

默认端口按引擎取(`DefaultPort`),不再一律 3306。没有端口字段的引擎(Snowflake、BigQuery、
DynamoDB)端口存 0,没有地址字段的地址存空串。

服务端校验:不认识的参数键、该引擎不用的字段、超长(参数 512 字节、secret 32 KB)、控制字符
一律拒绝;`kind: json` 的 secret(服务账号)必须是 JSON 对象。

### 三、前端读一份由后端生成的目录文件

`frontend/src/lib/engineCatalogue.ts` 由 `go test ./internal/engines -run TestFrontendCatalogue -update`
生成,是一个 JSON 字面量(写成 .ts 而不是 .json:单元测试跑在 Node 的 ESM 下,导入 JSON 要带 import
属性),内容是目录(含字段定义)和一组"标签 → 引擎 id"的解析样例。后端测试比对它与目录,不一致就红;
前端单元测试用那组样例核对自己的 `resolveEngine` 与后端 `Resolve` 一致。

没有改成运行时从接口拉:`engineFamily` 在终端、补全、树等十几处同步调用,改成异步得不偿失;
目录只随发版变化,构建时带上就够了。

新建、编辑、CSV 导入三处按字段定义渲染与校验。CSV 里参数用参数键做列名(`account`、`region`…,
表头不分大小写),secret 用 `secret` 列;一行里填了它的引擎用不到的列会被指出来,不会悄悄丢掉。导出连接
时参数各占一列(列名同导入),secret 前端拿不到,自然不在其中。

## 后果

- Snowflake、BigQuery、DynamoDB、Databricks 现在已进目录(不在下拉里,建不了),字段定义就位;
  它们各自的工单只需接驱动、把引擎放进下拉。
- 新建 PostgreSQL / Oracle / DWS / TiDB 连接时不写端口,得到的是该引擎的默认端口,不再是 3306。
  存量连接不受影响(端口已存)。
