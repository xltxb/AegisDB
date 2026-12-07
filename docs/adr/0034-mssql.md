# ADR 0034:SQL Server

- 状态:已采纳
- 日期:2026-12-06
- 相关:#241、ADR 0028(引擎功能矩阵)、`backend/internal/gateway/mssql*.go`

## 背景

SQL Server 说 TDS 协议(默认端口 1433),驱动用 `github.com/microsoft/go-mssqldb`。Azure SQL Database
同一套协议与方言。和已有引擎不一样、网关要管的地方:

- **批次**:脚本按单独一行的 `GO` 分成批次。`GO` 不是 T-SQL,是客户端(sqlcmd / SSMS)的分隔符,
  发给服务器会报语法错误。一个批次整个发给服务器,里面可以有好几条语句。
- **语句不靠分号分开**:分号可写可不写,`SELECT 1 DELETE FROM t` 是两条语句。
  - 词法与 MySQL / PG 不同:`[名字]` 是标识符,块注释可以嵌套,反斜杠不是转义符。
  - 共用的切分器按分号切,把这样的一个批次当成一条,只认第一条的动词。这一点必须自己做。
- **越出数据库的操作**:
  - `xp_cmdshell` 等扩展过程调操作系统。
  - `OPENROWSET` / `OPENDATASOURCE` / `BULK INSERT` 读服务器上的文件或别的服务器。
  - `OPENQUERY` / 四段名访问链接服务器。
  - `sp_configure`、`RECONFIGURE` 改实例配置。
  - `BACKUP … TO DISK / URL` 写文件。
- **没有会话级只读**:没有 `SET TRANSACTION READ ONLY`;`ApplicationIntent=ReadOnly` 只对可读副本生效。
- **EXPLAIN**:T-SQL 没有 EXPLAIN。`SET SHOWPLAN_TEXT ON` 之后,语句只编译、返回计划,不执行。
  这个设置留在连接上。

## 决定

1. **归独立的 mssql 系**:审核用通用方言,默认端口 1433。标签里有 sql server / sqlserver / mssql /
   azure sql / t-sql 就认成 SQL Server。这条放在最后判断,"MySQL Server""PostgreSQL Server"仍归原来的系。
2. **功能矩阵**:声明 执行、取消、库表浏览、执行计划、语法预检、导出、审核、只读执行。
   - 不声明业务查询、执行窗口、结构对比、在线改表:它们的扫描与改写是按 MySQL / PG 的词法写的,
     套到 T-SQL 上不可靠。宁可不给,不给错的。
3. **切分**:T-SQL 自己的词法器(`mssql_split.go`)同时决定"发什么"和"判什么"。
   - 发:按 `GO` 行切成批次,`GO` 本身不发。`GO 5` 的次数不支持,按一次执行。
   - 判:批次里每条语句单独判,取最严的结论。
     - 语句边界:分号,以及语句开头的关键字(SELECT、INSERT、EXEC……)。子查询、CTE、MERGE 分支、
       触发器定义等不算边界。
     - 宁可多切不合并:多切一条最多多判一次;合并会让第二条躲在第一条的动词后面。
     - 读语句里出现写的关键字(例如在切不开的位置),这段也按写再判一次。
   - `CREATE PROCEDURE / FUNCTION / TRIGGER / VIEW` 的整个批次是一个定义,按 DDL 判。
4. **判定方言(`tsqlDialect`)**:
   - 动词按 T-SQL 认:`BEGIN TRAN`、`EXECUTE AS`、`SELECT … INTO`(建表,按写)、`EXEC 过程名`。
   - 管权限的系统过程(sp_addrolemember、sp_addlogin……)按授权;只读的 sp_help 一类按读,
     只认不带 schema 或 sys 下的。其余 EXEC 按 unknown,最严。
   - 越出数据库的操作(xp_cmdshell 等扩展过程、OLE 自动化、OPENROWSET、OPENDATASOURCE、OPENQUERY、BULK INSERT、sp_configure、
     RECONFIGURE、SHUTDOWN、CREATE ASSEMBLY 等)新规则 `tsqlHighRisk`,一律高危、需审批。`EXEC('…')` 里的动态 SQL
     也扫一遍。
   - `BACKUP … TO DISK / URL / TAPE` 归"写出文件 · 禁止"。
   - 无 WHERE 的 UPDATE / DELETE 照常判。
5. **执行**:
   - 批次全是不返回行的语句时走 Exec,报影响行数(驱动把批次里各条的行数加起来)。
   - 否则走 Query:第一个有列的结果集给人看,其余结果集读完丢掉,后面语句的错误照样报。
   - 终端会话每次执行前重发 `USE [库]`:会话的库以连接上选的为准。
6. **EXPLAIN**:`EXPLAIN <一条语句>` 要单独成批。网关钉住一条连接,`SET SHOWPLAN_TEXT ON`,发语句,
   读回 StmtText,再 `OFF`。关不掉就把这条连接作废,不放回池里。语法预检用同一条路径。
7. **只读执行**:服务器没有只读会话,改查当前库(`mssql.go` 的 `mssqlHiddenEffectQuery`)。
   有以下任何一项就不执行,并说出是哪一个:
   - CLR 函数。
   - 定义看不到(加密或无权限)的函数 / 视图。
   - 定义里调扩展过程、OLE 自动化、OPENQUERY / OPENROWSET / OPENDATASOURCE 的函数 / 视图。
   - 引用别的库或别的服务器的对象,以及指向别的库的同义词。

   语句本身调三段名、四段名的函数(别的库里的函数)也拒绝。查不成也拒绝。
8. **库表浏览与元数据**:
   - 走 sys 目录视图:库 → schema → 表 / 视图。主键、类型、MS_Description 注释都取。
   - 函数(FN/IF/TF/FS/FT)、存储过程、触发器有列表。源码用 `OBJECT_DEFINITION`,表结构由网关拼。
   - 终端的 `\l \dn \dt \dv \df \ds \di \du \d` 与 `DESC` 翻成 sys / INFORMATION_SCHEMA 查询;
     Tab 补全不限定时落在 dbo。
9. **导出字面量**:
   - 字符串写成 `N'…'`;换行写成 `+ NCHAR(10) +`,导出文件里不会出现单独一行的 `GO`,重放时不会被切断。
   - 二进制写 `0x…`,bit 写 1 / 0;UNIQUEIDENTIFIER 按 SQL Server 的字节序还原成文本。
   - 只读导出另外检查锁提示(`WITH (UPDLOCK / XLOCK / HOLDLOCK …)`)。

## 后果

- 判定用例在 `gateway/mssql_judge_test.go`(读 / 写 / DDL / 授权 / 无 WHERE / 写文件 / 有副作用的函数 /
  会话设置,各自在生产与开发环境下的结论)。
- 集成用例在 `gateway/mssql_test.go`,设置 `AEGISDB_TEST_MSSQL=host:port/user/password/database` 后启用。
  在 SQL Server 2022 容器上跑过:连接、查询、批次、影响行数、库表树、元数据、对象源码、导出导回、
  EXPLAIN 不执行、语法预检、只读守卫、取消(WAITFOR DELAY)。
- 已知的限制:
  - 只读守卫只查当前库;语句里显式调别的库的函数会被拒绝。
  - 终端里用户自己发的 `USE` 下一条执行时被重置。
  - 审计里的数据动作分类、发布单的变更类型推断仍用通用切分,只影响分类展示,不影响判定与审批。
  - Azure SQL 未在真实云实例上验证;按本地 SQL Server 容器验收,不另做人工验收(2026-12-07 定)。
