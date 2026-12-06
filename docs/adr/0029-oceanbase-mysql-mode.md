# ADR 0029:OceanBase(MySQL 模式)

- 状态:已采纳
- 日期:2026-12-06
- 相关:#229、`backend/internal/engines/engines.go`、`backend/internal/gateway/realdb.go`、ADR 0028(功能矩阵)

## 背景

OceanBase 的 MySQL 模式说 MySQL 协议,go-sql-driver 能直接连。它在几处和 MySQL 不一样,
照搬 MySQL 的做法会出错:

- 语句时限:库端的 `ob_query_timeout` 默认 10 秒(单位微秒)。超过就被库端以超时掐掉。
- 系统库:租户里多一个 `oceanbase` 库(内部视图,含账号表 `__all_user`)和回收站 `__recyclebin`。
- 用户名是 `user@tenant`,经 OBProxy 时是 `user@tenant#cluster`。
- 回收站语句:`FLASHBACK TABLE … TO BEFORE DROP`、`PURGE RECYCLEBIN` / `PURGE TABLE`。
- Oracle 模式说的是私有协议,MySQL 与 Oracle 驱动都连不上。

## 决定

1. **归 MySQL 系**:审核方言为 MySQL,默认端口 2881,功能矩阵声明全部 SQL 功能,不含 OSC。
   gh-ost 依赖 MySQL 的 binlog 语义,OceanBase 不提供。
2. **只认 MySQL 模式**:标签里同时出现 "oceanbase" 与 "oracle" 时,识别为认不出的引擎
   (通用审核,驱动不了),不会误走 Oracle 驱动。前后端的 `Resolve` 同一判断。
3. **时限归网关管**:连接参数带 `ob_query_timeout=86400000000`(一天)。语句时限由网关的 ctx 加
   `KILL QUERY` 负责,与 MySQL 一致;业务查询照旧用 `max_execution_time`,OceanBase 支持。
4. **系统库**:`oceanbase` 与 `__recyclebin` 进 MySQL 系的系统库名单。它们不出现在库表树与元数据里,
   业务查询也不能读。代价是 MySQL 上一个真叫 `oceanbase` 的用户库会被一并隐藏,可以接受。
5. **回收站语句判为结构变更**:`FLASHBACK` 与 `PURGE` 的能力从"其他 → write"改为 ddl,与
   `sqlparse` 的归类一致。这对所有引擎生效,MySQL 的 `PURGE BINARY LOGS` 也随之归 ddl。
6. **集群与租户管理**(`ALTER SYSTEM`、`CREATE TENANT`、`CREATE RESOURCE POOL`、`CREATE OUTLINE`)
   按动词落在 ddl,不另开能力。

## 后果

- 判定用例在 `gateway/oceanbase_judge_test.go`。真实实例上的集成用例在 `gateway/oceanbase_test.go`,
  设置 `AEGISDB_TEST_OCEANBASE` 后启用,覆盖:
  - 执行、取消、只读守卫
  - 业务查询
  - 库表树、对象源码、元数据
  - 导出字面量、结构快照、语法预检
- 镜像 `oceanbase/oceanbase-ce` 的部署工具在宿主 `max user processes` 低于 120000 时拒绝启动。
  容器沙箱里改不了 ulimit,测试文件头给了把这项预检降为告警的启动命令。
