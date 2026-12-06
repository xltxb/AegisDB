# ADR 0031:Apache Doris

- 状态:已采纳
- 日期:2026-12-06
- 相关:#235、ADR 0030(StarRocks)、`backend/internal/gateway/olap_udf.go`、`backend/internal/gateway/effectful.go`

## 背景

Doris 与 StarRocks 同源。它在 FE 端口(9030)上说 MySQL 协议,go-sql-driver 能直接连。
基于它的 SelectDB、VeloDB 同样处理。实测 4.1 的差别:

- **只读**:`SET SESSION transaction_read_only = 1` 设得上,照样能写;`START TRANSACTION READ ONLY`
  是语法错误。与 StarRocks 不同的是,`BEGIN … ROLLBACK` 能撤回 INSERT。
- **时限**:`max_execution_time`(毫秒)生效,与 `query_timeout`(默认 900 秒)联动。
- **自定义函数**:Java UDF 能建能调。别名函数(`CREATE ALIAS FUNCTION`)只是内置函数的表达式。
  两者都出现在 `SHOW FUNCTIONS` 里;`SHOW FULL FUNCTIONS` 的 Function Type 能区分(`ALIAS/…`)。
- **表函数**:读写库外的数据。
  - `local(…)`、`file(…)`:读 BE 本机的文件;`INSERT INTO local(…)` 能写到 BE 上任意绝对路径。
  - `s3(…)`、`hdfs(…)`:读写对象存储、HDFS。
  - `http(…)`:由 FE 向任意地址发请求。
  - `query('catalog'=…,'query'=…)`:把 SQL 原样交给外部 JDBC 库执行。
- **写出文件**:`INTO OUTFILE` 与 `EXPORT` 写本地盘默认关着,写对象存储开着。
- **catalog**:内部 catalog 叫 `internal`,用 `SWITCH` 切换。系统库是 `__internal_schema`、`mysql`。
- **主键模型**:写作 `UNIQUE KEY(…)`。
- **取消**:`KILL QUERY` 可用。

## 决定

与 StarRocks(ADR 0030)同一套做法,把当时写死在 StarRocks 上的几处推广成"没有只读事务的分析型引擎":

1. **归 MySQL 系**:审核用通用方言,默认端口 9030,声明全部 SQL 功能,不含 OSC。
   标签里有 doris / selectdb / velodb 都认成 Doris。
2. **只读**:同 StarRocks,下发前查实例上的自定义函数(`olap_udf.go`),一个都没有才执行只读语句和业务查询。
   Doris 用 `SHOW FULL FUNCTIONS`,跳过别名函数:别名里要是包了 UDF,那个 UDF 自己会被列出来。
   业务查询不开只读事务。
3. **时限**:连接带 `query_timeout=86400`。业务查询沿用 MySQL 的 `max_execution_time` 写法。
4. **库外表函数**:StarRocks 的 `FILES` 与 Doris 的 `local / file / s3 / hdfs / http / query` 合成
   一条认定(`ExternalTableFunc`)。
   - 读:按有副作用的函数归 write。业务查询拒绝,执行窗口不放行。
   - `SHOW` / `DESC`(`DESC FUNCTION s3(…)` 要去读文件推断结构)不再按"只看元数据"短路。
   - 写:`INSERT INTO / OVERWRITE [TABLE] <表函数>(…)` 归"写出文件 · 禁止"。
   - 这些名字太常见,函数名后面紧跟引号的参数才算。同名的表、列,以及 Oracle 的 `LOCAL (PARTITION …)`
     不受影响。
5. **catalog**:业务查询的三段式名字以 `internal` 为内部 catalog,按第二段的库名检查,外部 catalog
   一律拒绝。`SWITCH` 不在执行窗口的语句白名单里,判定上按写。
6. **系统库**:`__internal_schema` 进系统库名单。

"写出文件"与"有自定义函数"两句提示里原先点名 StarRocks / FILES 的说法,改成不点名引擎的说法。

## 后果

- 判定用例在 `gateway/doris_judge_test.go`。真实实例上的集成用例在 `gateway/doris_test.go`,
  设置 `AEGISDB_TEST_DORIS` 后启用。
- Doris 的元数据类表函数(`frontends()`、`backends()` 等)只读集群信息,按读放行。
  业务查询里同样能读到集群的主机清单。这一点留作已知限制,另行评估。
