# ADR 0036:Snowflake

- 状态:已采纳
- 日期:2026-12-06
- 相关:#245、ADR 0026(引擎专属连接参数)、ADR 0028(引擎功能矩阵)、`backend/internal/gateway/snowflake*.go`

## 背景

Snowflake 是云上的数据仓库,没有地址与端口,按账号标识连接(`<account>.snowflakecomputing.com:443`,HTTPS)。
驱动用 `github.com/snowflakedb/gosnowflake`。连接参数沿用 ADR 0026 的定义:账号(必填)、用户名、密码、库、
仓库(warehouse)、角色。库字段可以写成 `库` 或 `库.schema`。

和已有引擎不一样、网关要管的地方:

- **词法**:
  - 字符串 `'…'` 里反斜杠是转义符,`''` 也是一个引号;`$$ … $$` 也是字符串,
    但 `$` 也能出现在不加引号的标识符里。
  - `"…"` 是标识符(`""` 转义,没有反斜杠转义)。
  - 注释有 `--`、`//` 与 `/* */`(不嵌套)。
  - 匿名块(`DECLARE …` / `BEGIN … END`)里有分号;`BEGIN` 后面跟 `TRANSACTION` / `WORK` / 结尾时是开事务。
- **会话级语句**:`USE DATABASE / SCHEMA / WAREHOUSE / ROLE`、`ALTER SESSION`、`SET` / `UNSET` 变量。
  `USE ROLE` 换掉的是连接在库里的身份。
- **文件**:`PUT`(把客户端主机上的文件传到 stage)、`GET`(从 stage 下载到客户端主机)、
  `COPY INTO @stage` / 外部地址(卸载数据)。对网关来说,客户端主机就是网关主机。
- **越出数据库的操作**:外部函数、带外部访问集成(能联网)的函数、各类集成、外部存储地址(`s3://` 等)、
  把数据共享或复制给别的账号、改账号。
- **有副作用的函数**:`SYSTEM$` 开头的系统函数里有取消查询、终止会话、改参数等;序列的 `.NEXTVAL`。
- **只读**:Snowflake 没有会话级的只读开关,只读靠角色的权限。
- **取消**:驱动在 ctx 结束时向服务器发 abort-request,服务器上的查询会停下来。
- **一次多条**:驱动默认一次只收一条;按请求带上语句条数参数后,服务器会核对条数。

## 决定

1. **归独立的 snowflake 系**:标签里有 snowflake 就认成 Snowflake,下拉里有它。
2. **功能矩阵**:声明 执行、取消、库表浏览、执行计划、语法预检、导出、审核、只读执行。
   - 不声明业务查询、执行窗口、结构对比、在线改表,理由同 ADR 0034 / 0035:扫描与改写按 MySQL / PG 的词法写的。
3. **切分**(`snowflake_split.go`):按 Snowflake 的词法切分、规范化。
   - 规范化:注释换成空格,字符串与 `$$` 字符串换成 `'…'`,引号标识符换成 `"…"`,内容里的引号与反斜杠替换掉。
   - 判:"反斜杠是否转义"、"`//` 是否注释"、"`$$` 是否字符串"三处各两种读法,共 8 种读法的语句都判,取最严的结论。
     `EXECUTE IMMEDIATE '…'` 里的语句也拿出来判(最多 3 层)。
   - 匿名块从开头一直合到输入结尾,当成一条读不出动词的语句(按最严的未知处理)。
   - 发:按服务器的读法切。多于一条就不执行,提示一次只能执行一条;每次请求带上语句条数 1,服务器也核对。
4. **判定方言(`sfDialect`)**:
   - `LIST`、`UNSET`、开事务按读;`REMOVE`、`UNDROP`、`COMMENT`、`EXECUTE TASK / ALERT` 按 DDL;
     `PUT` / `GET` / `COPY` 按写;用户、角色、策略、集成、共享、复制组等对象的 `CREATE / ALTER / DROP / UNDROP`
     与 `USE ROLE` 按授权。
   - `EXPLAIN …` 按里面的语句判。`CALL`、匿名块、`EXECUTE IMMEDIATE` 读不出动词,按最严的未知处理。
   - 越出数据库的操作新规则 `sfHighRisk`,一律高危、需审批。
   - `PUT`、`GET`、`COPY INTO @stage / '地址'`、`COPY FILES` 归"写出文件 · 禁止"。`PUT` / `GET` 在执行层也拒绝。
   - 读语句里调了有副作用的 `SYSTEM$` 函数(只读的那些除外)或 `.NEXTVAL`,不算只读。
5. **执行**:
   - 改数据的语句(INSERT / UPDATE / DELETE / MERGE / COPY)走 Exec,报影响行数;其余走 Query。
   - 单条语句在共享连接池上执行时,改会话的语句(`USE`、`SET`、`UNSET`、`BEGIN`、`ALTER SESSION`)
     执行完就把那条连接丢掉,不带着换过的库 / 角色回到池里。终端标签有自己的连接,`USE` 在标签里一直有效。
   - 取消靠驱动:ctx 结束时驱动向服务器发 abort-request。
6. **EXPLAIN 与语法预检**:语法预检用 `EXPLAIN USING TEXT`(只编译,不执行);只能编译的语句(查询与 DML)才预检,
   其余如实说没查。
7. **只读执行**:语句先按判定确认是读;再查 `SHOW USER FUNCTIONS IN ACCOUNT`,账号下有外部函数、
   或带外部访问集成的函数,就不执行,并说出是哪一个。查不到(权限)时也不执行。
8. **库表浏览与元数据**:没填库时列库;填了库时列 schema → 表与视图,走 `information_schema`。
   主键取 `SHOW PRIMARY KEYS IN DATABASE`,查不到就不标。函数与存储过程有列表,源码取 `GET_DDL`。
   终端的 `\l \dn \dt \dv \df \du \dg \d \conninfo` 翻成 `SHOW …`、`DESCRIBE TABLE` 与 `CURRENT_*()` 函数;
   `desc t` 翻成 `DESCRIBE TABLE t`。
9. **导出字面量**:`VALUES` 里不能有函数调用,导出写成 `INSERT … SELECT … UNION ALL SELECT …`。
   字符串用反斜杠转义;二进制写成 `TO_BINARY('…', 'HEX')`,VARIANT / OBJECT / ARRAY 写成 `PARSE_JSON('…')`;
   不加引号的表名折成大写。

## 后果

- 判定用例在 `gateway/snowflake_judge_test.go`(读 / 写 / DDL / 授权 / 无 WHERE / 写文件 / 有副作用的函数 /
  会话设置,各自在生产与开发环境下的结论),以及切分、只读守卫的拒绝分支、导出字面量。
- 集成用例在 `gateway/snowflake_test.go`,设置 `AEGISDB_TEST_SNOWFLAKE=account/user/password/database` 后启用。
  - **未经真实 Snowflake 账号验证**。本地用模拟服务 fakesnow(设置 `AEGISDB_TEST_SNOWFLAKE_URL`)跑过:
    连接、查询、写入的影响行数、一次多条被拒、库表树、元数据、导出导回、共享池上的 `USE` 不留在池里、
    只读守卫、取消(驱动发出 abort-request)。
  - fakesnow 不支持的几项只有单元测试,没有在真实账号上验证过:`GET_DDL`、函数列表、主键、`EXPLAIN USING TEXT`、
    视图出现在库表树里。
  - 真实账号上的连接、查询、取消没有验证过。按 fakesnow 验收,不另做人工验收(2026-12-07 定);接入真实账号时,
    上面几项先在真实环境上确认。
- 已知的限制:
  - 匿名块合到输入结尾、按未知处理;存储过程的内容不看,`CALL` 按未知处理。
  - `CREATE TASK` 里的语句在之后定时执行,只按 DDL 管(写文件的那几种仍能认出)。
  - 只读执行依赖角色能看到的 `SHOW USER FUNCTIONS` 结果。
  - VECTOR、GEOGRAPHY 等类型导出时没有专门的字面量写法。
