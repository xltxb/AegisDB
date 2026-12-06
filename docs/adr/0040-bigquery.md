# ADR 0040:BigQuery

- 状态:已采纳
- 日期:2026-12-06
- 相关:#253、ADR 0026(引擎专属连接参数)、ADR 0028(引擎功能矩阵)、ADR 0039(Cloud Spanner)、`backend/internal/gateway/bigquery*.go`

## 背景

BigQuery 经 REST 接口访问,一条语句(或一整段脚本)是一个查询作业。客户端用 `cloud.google.com/go/bigquery`,
它不是 database/sql 驱动。连接参数沿用 ADR 0026:项目(project)、区域(location,可选)、默认数据集(库字段,可选),
凭据是服务账号密钥(JSON)。没有地址、端口、用户名。

和已有引擎不一样、网关要管的地方:

- **库是数据集**:项目 → 数据集 → 表,与 MySQL / Hive 的"库 → 表"同形。
- **脚本**:`DECLARE`、`SET`、`BEGIN … END`、`IF`、`LOOP` / `WHILE` / `REPEAT` / `FOR`、`EXECUTE IMMEDIATE`、
  `BEGIN TRANSACTION … COMMIT` 等只能在一个作业里整段执行;拆开逐条执行,变量与事务就不存在了。
- **按扫描量计费**:一条查询扫多少字节就收多少钱,与返回多少行无关。作业可设"计费上限"(maximumBytesBilled),
  超出时服务器拒绝执行、不收费。
- **dry-run**:提交作业时声明 dryRun,服务器只做语法与语义检查,返回语句类型、预计扫描量、引用的表与函数,不执行。
- **库外的调用**:`ML.*` 里调用远程模型的函数、`AI.*`、`OBJ.*`、`EXTERNAL_QUERY`、远程函数(经连接调用库外的服务)、
  `LOAD DATA` / 外部表(读库外的存储)、`EXPORT DATA`(写库外的文件)、容量与预留(花钱)。
- **没有只读事务**。
- **执行计划**:没有 `EXPLAIN` 语句;作业完成后在统计里给出阶段(stage)计划。

## 决定

1. **归独立的 bigquery 系**:标签里有 bigquery 就认成 BigQuery,下拉里有它。
2. **功能矩阵**:声明 执行、取消、库表浏览、执行计划、语法预检、导出、审核、只读执行。
   不声明业务查询、执行窗口、结构对比、在线改表,理由同 ADR 0034–0039。
3. **凭据只收服务账号密钥**,检查同 ADR 0039(`CheckGoogleServiceAccount`)。
   project、location、maxBilledGiB 的写法在保存连接时检查(`CheckBigQueryOptions`),连接时再检查一遍。
4. **适配层**(`bigquery_driver.go`):包成 database/sql 驱动 `aegis-bigquery`。
   - 连接串是网关自己的 JSON,用户填的字段不拼进任何参数串。
   - 每个作业带网关预先定的作业 ID(`_aegis_` 开头);请求取消时调用作业取消接口。
   - 不支持查询参数、预备语句与经驱动开事务(事务写在脚本里)。
   - 取值按结果集的字段类型转换;ARRAY / STRUCT / RANGE 显示成 JSON,导出时写成带类型的字面量。
5. **切分**(`bigquery_split.go`):
   - 下发:只要有一段是脚本语句,整段文本作为一个作业;否则逐条一个作业(网关一次只收一条,多条拒绝)。
   - 判定:脚本按语句拆开逐条判。控制结构的前缀去掉,条件表达式按 `SELECT 条件` 判,`FOR … IN (查询)` 判里面的查询;
     `EXECUTE IMMEDIATE '字面量'` 把字面量当语句再判(最多三层),不是字面量的动态 SQL 判成认不出的动词。
6. **判定方言(`bqDialect`)**:
   - 脚本的变量、流程语句按读;`BEGIN` 与 `CALL`、`MERGE`、`LOAD`、`TRUNCATE` 按写;`UNDROP` 按 DDL;
     行级访问策略的建删与 `GRANT` / `REVOKE` 按授权。
   - `EXPORT DATA` / `EXPORT MODEL` 判成写文件。
   - 新规则 `bigqueryHighRisk`,一律高危、需审批:调用库外的模型或服务的函数、`LOAD DATA`、外部表与外部 schema、
     带连接(`WITH CONNECTION`)或远程(`REMOTE`)的建对象、容量 / 预留 / 分配、改项目或组织设置。
   - 读语句里调用上面这些函数,不算只读。函数清单是保守的:不确定会不会调用库外服务的也算。
7. **成本护栏**:连接参数 maxBilledGiB(默认 100 GiB)。
   - 每个作业都带计费上限 = 这个值,超出时由服务器拒绝。
   - 单条语句先 dry-run,预计扫描量超出就不提交,报出估算与上限。脚本的扫描量估不准,只靠作业的计费上限。
8. **执行**:DDL、授权与 DML 走 Exec,DML 报影响行数;其余走 Query。
9. **EXPLAIN 与语法预检**:由网关实现,不把 `EXPLAIN` 交给服务器。
   - `EXPLAIN` 是 dry-run 的结论(语句类型、预计扫描量、计费上限、引用的表与函数),不执行。
   - `EXPLAIN ANALYZE` 只对单条纯查询执行,给出各阶段的计划与统计;别的语句只给 dry-run 的结论并如实说明。
   - 语法预检用 dry-run,脚本也查。
10. **只读执行**:
    - 脚本一律拒绝。
    - 语句先按判定确认是读,调用库外服务的函数拒绝。
    - 下发前再 dry-run:服务器认定的语句类型必须是 `SELECT`;引用的函数逐个取定义,远程函数与 SQL / JavaScript 以外的语言拒绝。
11. **库表浏览与元数据**:数据集 → 表(与 MySQL 同形),经 API 取,`_` 开头的数据集(作业的临时结果)不列。
    - 取列、元数据(是否可空、视图、注释)取表的元数据;建表 / 视图语句由元数据拼出(带分区、聚簇与选项),
      函数与存储过程给定义。
    - 终端:`\dt \dv \di \df` → 当前数据集的表 / 视图 / 搜索索引 / 函数,`\d t` 与 `desc t` → 列(`\d ds.t` 查那个数据集),
      `\conninfo` → 项目与数据集;`\l \dn` 列浏览取到的数据集(按 INFORMATION_SCHEMA 列数据集要写区域)。
      补全按数据集 → 表,标识符用反引号。
12. **导出字面量**:字符串按反斜杠转义;字节写成 `b'…'`;NUMERIC / BIGNUMERIC / DATE / DATETIME / TIME / TIMESTAMP / JSON
    写成带类型的字面量;GEOGRAPHY 写成 `ST_GEOGFROMTEXT('…')`;NaN / Infinity 写成 `CAST('…' AS FLOAT64)`。

## 后果

- 判定用例在 `gateway/bigquery_judge_test.go`:
  - 读 / 写 / DDL / 授权 / 无 WHERE / 写文件 / 有副作用的函数 / 会话设置,各自在生产与开发环境下的结论。
  - 下发与判定的切分、`EXECUTE IMMEDIATE` 展开、只读语句。
- `gateway/bigquery_unit_test.go` 对着假的服务器测 dry-run 的用法:成本护栏、只读守卫(语句类型、函数)、
  连接参数、取值与导出字面量、计划展开。
- 集成用例在 `gateway/bigquery_test.go`,设置 `AEGISDB_TEST_BIGQUERY=host:port/project/dataset` 后
  对 bigquery-emulator 启用:连接、查询、脚本、DDL、一次多条被拒、执行计划、库表树、取列、元数据、建表语句、
  导出导回、只读守卫、取消。
- 已知的限制:
  - 模拟器的 dry-run 不检查语法、不报语句类型与引用的函数,也不给执行计划和 DML 影响行数:
    这几处只有单元测试,还没有在真实服务上跑过。
  - 脚本没有扫描量预估,只受作业计费上限约束;只读执行不接受脚本。
  - 建表语句由元数据拼出,不是服务器保存的原文。
  - 凭据只收服务账号密钥;工作负载身份、用户授权等没有接入。
  - 调用库外模型 / 服务的函数清单按名字匹配,较保守,可能把只在库内计算的 `ML.*` 函数也算成高危。
  - 列数据集不按区域查;`\du`、`\ds` 不提供。
