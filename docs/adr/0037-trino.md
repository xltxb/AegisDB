# ADR 0037:Trino

- 状态:已采纳
- 日期:2026-12-06
- 相关:#247、ADR 0026(引擎专属连接参数)、ADR 0028(引擎功能矩阵)、`backend/internal/gateway/trino*.go`

## 背景

Trino 是分布式 SQL 查询引擎,自己不存数据:每个 catalog 连着一个数据源(Hive / Iceberg 的对象存储、MySQL、
PostgreSQL …),一条查询可以跨 catalog。名字是三段:`catalog.schema.table`。
驱动用 `github.com/trinodb/trino-go-client`,走 HTTP 协议(默认端口 8080)。连接参数沿用 ADR 0026 的定义:
地址、端口、用户名、密码、库。库字段写成 `catalog` 或 `catalog.schema`。

和已有引擎不一样、网关要管的地方:

- **词法**:字符串 `'…'` 里只有 `''` 是转义,反斜杠不转义;`"…"` 是标识符;注释只有 `--` 与 `/* */`。
  SQL 函数(`CREATE FUNCTION … BEGIN … END`、查询前面的 `WITH FUNCTION … BEGIN … END`)的函数体里有分号。
- **一次一条**:服务器一次只收一条语句,结尾的分号也不收。
- **写落在哪里取决于 connector**:同一条 `INSERT` / `CREATE TABLE AS`,在 Hive catalog 上写对象存储里的文件,
  在 MySQL catalog 上写进那台库;有的 connector 不支持 `UPDATE` / `DELETE`。
- **越出这次查询的操作**:建表 / 改表时指定的外部存储位置(`s3://` 等)、透传到数据源执行的表函数
  (`TABLE(system.query(query => '…'))`,语句由数据源原样执行)、增删 catalog(连到哪个数据源、带什么凭据)。
- **会话**:`USE`、`SET SESSION`、`SET PATH`、`PREPARE` 改的是驱动随请求带的请求头。
  连接回到池里时驱动会把它们恢复成建连时的样子。
- **只读**:有只读事务,`START TRANSACTION READ ONLY` 之后任何 connector 上的写与 DDL 都被服务器拒绝。
- **取消**:驱动在 ctx 结束时向服务器发 DELETE,服务器上的查询停下。
- **密码**:驱动只在 HTTPS 上发密码。

## 决定

1. **归独立的 trino 系**:标签里有 trino 或 starburst 就认成 Trino,下拉里有它。
2. **功能矩阵**:声明 执行、取消、库表浏览、执行计划、语法预检、导出、审核、只读执行。
   - 不声明业务查询、执行窗口、结构对比、在线改表,理由同 ADR 0034–0036:扫描与改写按 MySQL / PG 的词法写的。
3. **切分**(`trino_split.go`):复用 Snowflake 的切分器,关掉它特有的三种读法(反斜杠转义、`//` 注释、`$$` 字符串)。
   - 读法只有一种,判定与下发按同一种切。
   - 带 `BEGIN` 函数体的 SQL 函数从开头合到输入结尾,当成一条;判定时函数体也逐段看。
   - `EXECUTE IMMEDIATE '…'` 里的语句也拿出来判(最多 3 层)。
   - 下发:多于一条就不执行,提示一次只能执行一条;单条去掉结尾的分号。
4. **判定方言(`trDialect`)**:
   - 按语句本身判读 / 写 / DDL / 授权,不按 connector 区分。
   - `RESET SESSION`、`DEALLOCATE PREPARE` 按读;`REFRESH MATERIALIZED VIEW`、`ANALYZE`、`START TRANSACTION` 按写;
     `COMMENT ON` 按 DDL。
   - 角色与 catalog 的 `CREATE / ALTER / DROP`、`SET ROLE`、`SET SESSION AUTHORIZATION`、`DENY`、
     改属主的 `… SET AUTHORIZATION` 按授权。
   - `EXPLAIN …` 与 `PREPARE … FROM …` 按里面的语句判;`EXPLAIN ANALYZE` 会执行,不算只出计划。
   - `WITH FUNCTION … SELECT` 按读(内联函数只能算值)。
   - `CALL`、`EXECUTE` 读不出动词,按最严的未知处理。
   - 越出这次查询的操作新规则 `trinoHighRisk`,一律高危、需审批。
   - 改数据的语句把位置指到 `file:` / `local:`(Trino 节点自己的磁盘),归"写出文件 · 禁止"。
   - 读语句里透传到数据源执行的表函数,不算只读。
5. **执行**:
   - `INSERT` / `UPDATE` / `DELETE` / `MERGE` 走 Exec,报影响行数;其余走 Query。
   - 会话语句在共享连接池上执行不留在池里:驱动在连接回池时恢复 catalog / schema / 会话属性
     (集成用例验证)。终端标签有自己的连接,`USE` 在标签里一直有效。
   - 取消靠驱动:ctx 结束时驱动向服务器发 DELETE。
   - 填了密码就走 HTTPS,否则走 HTTP。
6. **EXPLAIN 与语法预检**:语法预检用 `EXPLAIN (TYPE VALIDATE)`(只分析,不执行),查询、DML、DDL 都能预检;
   会话与事务控制、预备语句、`CALL`、已经是 `EXPLAIN` 的语句如实说没查。
7. **只读执行**:语句在只读事务里执行,写与 DDL 由服务器拒绝;透传到数据源执行的表函数由数据源执行,
   只读事务管不到,网关直接拒绝。导出与后台的只读任务同样在只读事务里执行。
8. **库表浏览与元数据**:没填 catalog 时列 catalog;填了列 schema → 表与视图,走当前 catalog 的 `information_schema`。
   - 表注释取 `system.metadata.table_comments`。Trino 没有主键。
   - 函数列表取 `SHOW FUNCTIONS FROM schema`,源码取 `SHOW CREATE TABLE / VIEW / MATERIALIZED VIEW / FUNCTION`。
   - 终端:`\l` → `SHOW CATALOGS`,`\dn` → `SHOW SCHEMAS`,`\dt \dv` 走 `information_schema`,`\df` → `SHOW FUNCTIONS`,
     `\d t` → `DESCRIBE t`,`\conninfo` 取 `current_catalog` 等;`desc t` 是 Trino 自己的语法,原样下发。
   - 补全按 catalog → schema → 表,不限定时落在库字段里的 schema。
9. **导出字面量**:Trino 不会把字符串隐式转换成时间、ARRAY 等类型,字面量按列类型写。
   - 扫描时按驱动给的类型名写好(`Cell.Lit`):`TIMESTAMP '…'`、`DATE '…'`、`X'…'`、`JSON '…'`、`DOUBLE 'NaN'`、
     `ARRAY[…]`、`MAP(ARRAY[…], ARRAY[…])`、`ROW(…)`,嵌套的值按元素类型写。
   - 打码改写过的格子是一段文本。不加引号的表名折成小写。

## 后果

- 判定用例在 `gateway/trino_judge_test.go`(读 / 写 / DDL / 授权 / 无 WHERE / 写文件 / 有副作用的函数 /
  会话设置,各自在生产与开发环境下的结论),以及切分、只读守卫的拒绝分支、连接串、导出字面量。
- 集成用例在 `gateway/trino_test.go`,设置 `AEGISDB_TEST_TRINO=host:port/user/password/catalog.schema` 后启用,
  本地用 `trinodb/trino` 容器的 memory 与 tpch catalog 跑过:
  连接、查询、写入的影响行数、一次多条被拒、内联 SQL 函数、库表树、三段名取列、元数据、建表语句、导出导回、
  语法预检(不执行)、共享池上的 `USE` 不留在池里、只读事务、取消(服务器上的查询停下)。
- 已知的限制:
  - 判定不区分 connector:同一条写在不同 catalog 上落到的地方不同,按写一律处理。
  - 存储过程的内容不看,`CALL` 按未知处理;各 connector 自带的过程能改数据源。
  - 只读执行管的是 Trino 这一层;数据源自己的触发器等不在其内。
  - 带函数体的 SQL 函数合到输入结尾。
  - HTTPS 下的证书校验沿用驱动默认;Kerberos、JWT 等认证方式未接入。
