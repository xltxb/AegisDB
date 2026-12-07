# ADR 0033:Amazon Redshift

- 状态:已采纳
- 日期:2026-12-06
- 相关:#239、ADR 0028(引擎功能矩阵)、ADR 0032(CockroachDB)、`backend/internal/gateway/redshift.go`

## 背景

Redshift 说 PostgreSQL 协议(默认端口 5439),lib/pq 能直接连。leader 节点是 PostgreSQL 8.0 的分支。
和 PostgreSQL 不一样、网关要管的地方(依据 Redshift 文档):

- **没有会话级只读**:没有 `default_transaction_read_only`。PG 系的只读守卫在它上面设不上,
  原来的代码会记一条日志、照常执行,也就是静默放开。
  - 能在一条"读"语句里带出副作用的,只有库外函数:Lambda UDF 调 AWS Lambda,Lambda 里什么都能做。
  - SQL UDF 只是一个表达式。Python UDF 跑在没有网络的沙箱里。存储过程只能 `CALL`。
- **字面量**:`standard_conforming_strings` 是关的,普通字符串里反斜杠是转义符,`'C:\' WHERE …` 的
  `WHERE` 在字符串里。不认 `E''`。二进制是 VARBYTE,没有 bytea。
- **跨库**:RA3 上 `db.schema.table` 能读同集群的别的库。外部 schema 能指向别的库或 Glue / Hive。
- **系统视图**:STL / STV / SVL / SVV / SVCS / SYS 开头的视图都在 pg_catalog 里,不加 schema 就能查。
  里面有别人的查询文本、账号信息。
- **目录**:
  - 没有 `unnest … WITH ORDINALITY`、`pg_get_functiondef`、`relpersistence`。
  - pg_proc 没有 prokind,存储过程记在 `pg_proc_info`。
  - 没有索引;主键只是声明,记在 pg_constraint。
  - `SHOW TABLE` 直接给出带 DISTSTYLE / SORTKEY / ENCODE 的建表语句。
- **自己的语句**:
  - 写到库外:`UNLOAD ('查询') TO 's3://…'`。
  - 写:`COPY … FROM 's3://…'`、`VACUUM`、`CANCEL`。
  - DDL:`ALTER TABLE … APPEND FROM`、`CREATE EXTERNAL SCHEMA / TABLE / FUNCTION`、`DATASHARE`。

## 决定

1. **归 PostgreSQL 系**:审核用通用方言,默认端口 5439,声明全部 SQL 功能。标签里有 redshift 就认成 Redshift。
2. **只读**:不设会话变量,改查当前库里的函数。语言不在白名单里的函数(白名单是 sql、plpythonu、plpgsql、
   internal、c),只要有一个,只读执行与业务查询就不执行,并说出是哪一个。
   - Lambda UDF 的语言不在白名单里;以后新加的语言也不在。认不出的,不放行。
   - 查不成也拒绝。
   - 业务查询照旧开 `BEGIN READ ONLY`。
3. **判定**:
   - `UNLOAD` 归"写出文件 · 禁止"。
   - `COPY`、`VACUUM`、`CANCEL` 落进默认的 write。
   - 无 WHERE 的判断按反斜杠转义的读法也看一遍,和 MySQL 系一样。
4. **业务查询**:
   - 做跨库检查。库名全集从 `pg_database` 取,同 CockroachDB。
   - 系统视图前缀(stl_ / stv_ / svl_ / svv_ / svcs_ / sys_)与 pg_ 一样按系统目录拒绝。
     代价是用户自己叫 sys_xxx 的表在业务查询里查不了。
5. **执行窗口**:与 CockroachDB 同一套扫描。三段名的第一段必须是窗口库,两段名只认 public 等内置 schema。
   外部 schema 可能指向别的库,自建 schema 一并送审。字符串按两种读法各切一遍词。
6. **元数据与对象**:
   - 列的主键改从 pg_constraint 取(`attnum = ANY (conkey)`),pg_ 开头的系统 schema 一律不进清单。
   - 函数源码从 pg_proc 拼,存储过程从 pg_proc_info 认。
   - 表结构先用 `SHOW TABLE` / `SHOW VIEW`,不行再走 PG 系的拼装。
   - 只用 8.0 就有的函数与语法。
7. **导出字面量**:反斜杠写成 `\\`,不用 `E''`;二进制写 `FROM_HEX('…')`。

"有自定义函数"的提示原来说"数据库没有只读事务兜底",改成"数据库的只读兜底管不到它",对 StarRocks / Doris
与 Redshift 都成立。

## 后果

- 判定用例在 `gateway/redshift_judge_test.go`。集成用例在 `gateway/redshift_test.go`,设置
  `AEGISDB_TEST_REDSHIFT` 后启用。
- Redshift 只在云上有,没有测试账号。
  - 集成用例在一台 PostgreSQL 16 上顶替跑过:库的 `standard_conforming_strings` 设为 off,
    覆盖 Redshift 分支的 SQL 与 `SHOW TABLE`、`pg_proc_info` 不在时的退化路径。
  - 8.0 兼容性逐条核对过,没在 8.0 上跑过。
  - 真实集群上的连接、查询、库表树、表结构(SHOW TABLE)、存储过程列表、取消、Lambda UDF 的拒绝没有验证过。按本地替身
    (PostgreSQL)验收,不另做人工验收(2026-12-07 定);接入真实集群时,这几项先在真实环境上确认。
- 用户自建 schema 里的写,在执行窗口里要送审。
