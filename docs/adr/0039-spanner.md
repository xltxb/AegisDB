# ADR 0039:Cloud Spanner

- 状态:已采纳
- 日期:2026-12-06
- 相关:#251、ADR 0026(引擎专属连接参数)、ADR 0028(引擎功能矩阵)、`backend/internal/gateway/spanner*.go`

## 背景

Cloud Spanner 经 gRPC 访问。驱动用 `github.com/googleapis/go-sql-spanner`,它本身就是 database/sql 驱动。
连接参数沿用 ADR 0026:项目(project)、实例(instance)、库(database),凭据是服务账号密钥(JSON)。
没有地址、端口、用户名。

和已有引擎不一样、网关要管的地方:

- **两种方言**:一个库建的时候定下 GoogleSQL 或 PostgreSQL 方言,之后不能改。
- **词法(GoogleSQL)**:
  - `'…'`、`"…"`、`'''…'''`、`"""…"""` 都是字符串,可带 `r` / `b` / `rb` / `br` 前缀;反斜杠是转义符。
  - 反引号是标识符;注释有 `--`、`#` 与 `/* */`。
  - 服务器一次只收一条语句,DDL 连结尾的分号也不收。
- **驱动会自己做的事**:
  - 一次多条语句时,驱动自己拆开逐条执行。
  - 有一组只在驱动里生效的语句:`SHOW` / `SET` / `RESET` 变量,`BEGIN` / `COMMIT` / `ROLLBACK`,
    `START BATCH` / `RUN BATCH` / `ABORT BATCH` 等。
  - DDL 由驱动转给库管理接口(长时间运行的操作)。
- **只读事务是原生的**:只读事务里 DML 与推进序列的函数都被服务器拒绝。
- **`UPDATE` / `DELETE` 必须带 `WHERE`**。
- **执行计划**:查询模式 `PLAN`(只出计划,不执行)与 `PROFILE`(执行并带统计)。
  只对查询与 DML 有意义;在 `PLAN` 模式下交给驱动的 DDL 会被执行。
- **结果集的列类型**:database/sql 的列类型里没有类型名;正常解码分不清 BYTES / ARRAY 的 NULL 与空值。
- **凭据**:Google 的 JSON 凭据有好几种(服务账号、外部账号、用户授权等),各自有不同的取 token 方式。

## 决定

1. **归独立的 spanner 系**:标签里有 spanner 就认成 Spanner,下拉里有它。
2. **只接 GoogleSQL 方言**:连上之后先看库的方言,PostgreSQL 方言的库明确拒绝。
3. **功能矩阵**:声明 执行、取消、库表浏览、执行计划、语法预检、导出、审核、只读执行。
   - 不声明业务查询、执行窗口、结构对比、在线改表,理由同 ADR 0034–0038。
4. **凭据只收服务账号密钥**(`CheckGoogleServiceAccount`),保存连接时与连接时都检查:
   - `type` 必须是 `service_account`,要有 `client_email` 与 `private_key`。
   - `token_uri`(如果写了)只能是 Google 的 token 地址;`universe_domain`(如果写了)只能是 `googleapis.com`。
   - 不收别的凭据类型才会用到的字段。报错只说哪一项不对,不带值。
5. **适配层**(`spanner_driver.go`):包一层驱动 `aegis-spanner`。
   - 连接串是网关自己的 JSON,用户填的字段不会拼进驱动的参数串。
   - 每条语句下发前:多于一条拒绝;驱动的客户端语句里除 `SHOW` 以外都拒绝
     (网关逐条执行,事务、批量、会话变量不会生效)。
   - 取值按结果集元数据的类型转换:整数、浮点、布尔、字节照原样;NUMERIC、日期时间、JSON 等是文本;
     ARRAY / STRUCT 显示成 JSON,导出时写成带类型的字面量。列类型名从元数据取。
6. **切分**(`spanner_split.go`):按 GoogleSQL 的词法切分、规范化(字符串换成 `'…'`,反引号标识符换成 `"…"`,
   开头的语句提示 `@{…}` 去掉)。判定与下发按同一种切。
7. **判定方言(`spDialect`)**:
   - `GRAPH …`、`FROM …`(管道语法)按读;`ANALYZE` 按 DDL。
   - 角色的建删、`GRANT` / `REVOKE` 按授权。
   - `EXPLAIN …` 按里面的语句判;`EXPLAIN ANALYZE` 会执行。
   - 新规则 `spannerHighRisk`,一律高危、需审批:
     - `ML.PREDICT`(调用库外的模型)、`GET_NEXT_SEQUENCE_VALUE`(推进序列)
     - `CREATE MODEL … REMOTE`(连接外部模型端点)、`CALL CANCEL_QUERY`(停掉别人的查询)
   - 读语句里调用上面这些函数,不算只读。
8. **执行**:DDL 走 Exec,结果标成"行数未知";不带 `THEN RETURN` 的 DML 走 Exec,报影响行数;其余走 Query。
9. **EXPLAIN 与语法预检**:由网关用查询模式实现,不把 `EXPLAIN` 文本交给服务器。
   - `EXPLAIN` 用 `PLAN`;`EXPLAIN ANALYZE` 对不调用上述函数的查询用 `PROFILE`,DML 只出计划并如实说明。
   - 计划按算子树展开成 id / 算子 / 详情三列,有统计时带行数与耗时。
   - 语法预检只对查询与 DML(`PLAN` 模式,不执行);DDL 不取计划,如实说没查。
10. **只读执行**:语句先按判定确认是读,调用上述函数的拒绝,再放进只读事务执行。
11. **库表浏览与元数据**:库 → schema → 表(与 PostgreSQL 一样的形状),只列连接配置的那一个库。
    - 默认 schema 的名字是空串,库表树里显示成「(默认)」。
    - 取列、元数据(主键、类型)查 `INFORMATION_SCHEMA`;建表语句取库管理接口的 DDL,带上这张表的索引。
    - 终端:`\l \dn` → schema 清单,`\dt \dv \di \ds` → 表 / 视图 / 索引 / 序列,`\d t` 与 `desc t` → 列,
      `\conninfo` → 库选项(方言等)。补全按 schema → 表,标识符用反引号。
12. **导出字面量**:字符串按反斜杠转义;字节写成 `b'…'`;NUMERIC / DATE / TIMESTAMP / JSON 写成带类型的字面量;
    NaN / Infinity 写成 `CAST('…' AS FLOAT64)`;ARRAY / STRUCT 写成带类型的字面量。

## 后果

- 判定用例在 `gateway/spanner_judge_test.go`:
  - 读 / 写 / DDL / 授权 / 无 WHERE / 写文件 / 有副作用的函数 / 会话设置,各自在生产与开发环境下的结论。
  - 切分、凭据检查、计划展开、取值与导出字面量。
- 集成用例在 `gateway/spanner_test.go`,设置 `AEGISDB_TEST_SPANNER=host:port/project/instance/database` 后
  对 Spanner 模拟器启用(`gcr.io/cloud-spanner-emulator/emulator`):
  - 连接、查询、写入、DDL、一次多条与会话语句被拒
  - 库表树、取列、元数据、建表语句、导出导回
  - 只读守卫(只读事务拒绝 DML,推进序列的函数拒绝)
  - 取消
- 已知的限制:
  - 只接 GoogleSQL 方言的库。
  - 凭据只收服务账号密钥;工作负载身份、用户授权等没有接入。
  - 模拟器不返回计划节点:计划展开只有单元测试,没有在真实服务上跑过。
  - DDL 没有语法预检。
  - 取消 DDL 时网关先返回,库管理接口上的长时间运行操作不会因此停下。
  - PROTO / ENUM 列导出按尽力而为,导回要求库里有同名的类型定义。
  - 没有函数、存储过程的清单;`\du` / `\df` 不提供。
