# ADR 0041:Databricks

- 状态:已采纳
- 日期:2026-12-06
- 相关:#255、ADR 0026(引擎专属连接参数)、ADR 0028(引擎功能矩阵)、ADR 0038(Hive)、ADR 0040(BigQuery)、`backend/internal/gateway/databricks*.go`

## 背景

Databricks SQL(SQL warehouse,或通用集群)经 HTTPS 上的 Thrift 接口访问,语言是 Databricks SQL(Spark SQL 的扩展)。
客户端用官方的 `databricks-sql-go`,它本身就是 database/sql 驱动。连接参数沿用 ADR 0026:地址、端口(默认 443)、
HTTP 路径(httpPath)、库字段(catalog,或 catalog.schema,可选),凭据是个人访问令牌(token)。

和已有引擎不一样、网关要管的地方:

- **三段名**:Unity Catalog 是 catalog → schema → 表,与 Trino 同形。
- **一次一条语句**;`BEGIN … END` 复合语句(SQL scripting)算一条,里面有变量、`IF` / `CASE` / `LOOP` / `WHILE` /
  `REPEAT` / `FOR`、`DECLARE … HANDLER`、`EXECUTE IMMEDIATE`。
- **词法**:`'…'` 与 `"…"` 都是字符串、反斜杠转义,`r'…'` 是原样字符串,反引号是标识符,`/* */` 可以嵌套,
  `$$…$$` 是函数体(LANGUAGE PYTHON)。
- **绕过表直接读写文件**:`INSERT OVERWRITE [LOCAL] DIRECTORY`、`PUT` / `GET` / `REMOVE`(驱动在客户端主机上读写文件)、
  `parquet.\`路径\`` 这类按路径查询、`read_files`、`COPY INTO`、`LOCATION`。
- **库外的调用**:`ai_*` 函数、`http_request`、`remote_query`、`secret`、`reflect`、读流的表函数;凭据、外部位置、
  连接、共享(Delta Sharing)、外部 catalog;用 Python 等语言写的函数。
- **没有只读事务,也没有会话级只读。**
- 改数据的语句返回一行 `num_affected_rows`。

## 决定

1. **归独立的 databricks 系**,下拉里有它。
2. **功能矩阵**:声明 执行、取消、库表浏览、执行计划、语法预检、导出、审核、只读执行。
   不声明业务查询、执行窗口、结构对比、在线改表,理由同 ADR 0034–0040。
3. **凭据只收个人访问令牌**;HTTP 路径的写法(`/` 开头,只有字母数字与 `_ . / -`,不能有 `..`)与库字段的写法
   在保存连接时检查,连接时再检查一遍。
4. **适配层**(`databricks_driver.go`):包成 database/sql 驱动 `aegis-databricks`。
   - 连接串是网关自己的 JSON;驱动的连接串由网关拼,只有地址、路径、令牌、catalog / schema 与固定的几个参数
     (驱动把认不出的参数当会话配置,用户填的字段不会变成参数)。驱动的使用统计关掉,驱动自己的日志关掉。
   - `PUT` / `GET` / `REMOVE` 一律不执行(它们让驱动在网关主机上读写文件)。
   - 改会话的语句(`USE`、`SET`、会话变量、临时视图 / 函数、缓存、事务)执行过的连接不回池。
   - 不支持查询参数、预备语句与经驱动开事务。
5. **切分**(`databricks_split.go`):下发时复合语句从开头到结尾整段一个单元,别的逐条(网关一次只收一条,多条拒绝)。
   判定时复合语句按分号拆开逐条判:控制结构的前缀去掉,条件按 `SELECT 条件` 判,`FOR … AS 查询` 判里面的查询,
   `DECLARE … HANDLER FOR` 判处理语句;`EXECUTE IMMEDIATE '字面量'` 把字面量当语句再判(最多三层),
   不是字面量的动态 SQL 判成认不出的动词(最严)。
6. **判定方言(`dbxDialect`)**:
   - 读:`SHOW` / `DESCRIBE` / `LIST`、`FROM … SELECT`、`VALUES`、`TABLE`;会话变量、流程语句、缓存按读。
   - 写:`INSERT`(含 `FROM … INSERT`、`WITH … INSERT`)、`UPDATE`、`DELETE`、`MERGE`、`COPY`、`OPTIMIZE`、`VACUUM`、
     `RESTORE`、`REFRESH`、`MSCK`、`ANALYZE`、`CALL` 等。
   - DDL:`CREATE` / `ALTER` / `DROP` / `REPLACE TABLE` / `UNDROP` / `COMMENT ON` / `SYNC` / `CONVERT TO DELTA` / `TRUNCATE`、`ADD JAR`。
   - 授权:`GRANT` / `REVOKE` / `DENY`、改属主、行过滤与列掩码。
   - 写文件,一律禁止:`INSERT OVERWRITE [LOCAL] DIRECTORY`、`PUT` / `GET` / `REMOVE`、位置指到本机磁盘(`file:`)的表。
   - 新规则 `databricksHighRisk`,一律高危、需审批:库外的模型 / 服务 / 密钥函数、按路径读文件与读流、`TRANSFORM … USING`、
     `COPY INTO`、按路径 `LIST`、`ADD JAR / FILE`、凭据 / 外部位置 / 连接 / 共享 / 接收方 / 提供方 / 外部 catalog 的建改删、
     从共享或连接建 catalog、共享的授权、`USING JAR` 的函数、SQL 以外语言的函数、带 `LOCATION` 的建改。
   - 读语句里调用上面这些函数,不算只读。
7. **执行**:DML 从结果的 `num_affected_rows` 取影响行数(取不到时如实说未知);DDL 与授权只报成功;其余按查询取结果。
8. **EXPLAIN 与语法预检**:`EXPLAIN` 只出计划、不执行,原样交给服务器;语法预检用 `EXPLAIN`,
   计划文本里的分析 / 解析错误当错误报。会话命令、文件命令、复合语句不预检,如实说没查。
9. **只读执行**:
   - 复合语句与 `EXECUTE IMMEDIATE` 拒绝。
   - 语句先按判定确认是读,调用库外服务的函数拒绝。
   - 语句里调用的函数必须都在 `SHOW SYSTEM FUNCTIONS` 里;Unity Catalog 里建的函数一律拒绝,并说出是哪一个。
10. **库表浏览与元数据**:`SHOW CATALOGS / SCHEMAS / TABLES / VIEWS`、`DESCRIBE TABLE EXTENDED`(Unity Catalog 与 Spark 都认)。
    - 库字段没填时库表树列 catalog;填了时 catalog → schema → 表与视图(不含 `information_schema`)。
    - 元数据按库字段的 catalog(或 catalog.schema)逐表 `DESCRIBE`;建表 / 视图语句取 `SHOW CREATE TABLE`,函数取 `DESCRIBE FUNCTION EXTENDED`。
    - 终端:`\l` → catalog,`\dn [catalog]` → schema,`\dt \dv \df [schema]` → 表 / 视图 / 建的函数,`\d t` → `DESCRIBE TABLE`,
      `\conninfo` → 当前 catalog、schema 与用户;`desc t` 原样交给服务器。补全按 catalog → schema → 表,标识符用反引号。
11. **取值与导出**:DATE 只写日期,TIMESTAMP 写到微秒;ARRAY / MAP / STRUCT 显示成 JSON。导出字面量:字符串按反斜杠转义;
    二进制写成 `X'…'`;DATE / TIMESTAMP / TIMESTAMP_NTZ 带类型;NaN / Infinity 写成 `CAST('…' AS DOUBLE)`。

## 后果

- 判定用例在 `gateway/databricks_judge_test.go`:读 / 写 / DDL / 授权 / 无 WHERE / 写文件 / 有副作用的函数 / 会话设置,
  各自在生产与开发环境下的结论;下发与判定的切分、`EXECUTE IMMEDIATE` 展开、只读语句、会话标记、导出字面量。
- 集成用例在 `gateway/databricks_test.go`,`AEGISDB_TEST_DATABRICKS` 可以指向真的 Databricks,也可以指向本地的替身
  (Spark Thrift Server 的 HTTP 模式,带 Delta;测试里的代理把令牌换成 Basic 认证、把协议版本改成 Spark 认的那一版):
  连接、查询、DML 影响行数、一次多条被拒、`PUT` 被拒、执行计划、库表树、取列、元数据、建表语句、导出导回、语法预检、
  改会话的连接不回池、只读守卫、取消。
- 已知的限制:
  - **没有在真实的 Databricks 上跑过**:本地的替身是 Spark,不是 Databricks。Unity Catalog 的行为、`ai_*` 等函数、
    复合语句、`num_affected_rows` 之外的结果形状,只有判定层面的单元测试。
  - 替身上服务器报错没有文本(驱动只读 Databricks 的错误字段),认不出"表不存在";替身不认初始 catalog / schema;
    替身的 `INSERT` 不报影响行数。
  - ARRAY / MAP / STRUCT 导出成 JSON 字符串,导回时不能原样插入复杂类型的列。
  - `DESCRIBE` 不说列是否可空,元数据里一律按可空;主键是信息性约束,不标。
  - 只读执行不接受复合语句与 Unity Catalog 里建的函数(哪怕是纯 SQL 函数)。
  - 凭据只收个人访问令牌;OAuth(机器对机器、用户授权)没有接入。
  - 库外调用的函数清单按名字匹配,较保守。
  - 驱动要求 Go 1.27.3,`go.mod` 的 go 版本随之提高。
