# ADR 0051:巡检、诊断与止血扩展到更多引擎

- 状态:已采纳(分四批落地:TiDB + OceanBase → SQL Server → Oracle → MongoDB + Redis,均已完成)
- 日期:2026-12-07
- 相关:`backend/internal/gateway/inspect_dialect.go`、`inspect_tidb.go`、`inspect_oceanbase.go`、ADR 0044 / 0045 / 0046、issue #281

## 背景

巡检采集器只覆盖 MySQL 系(MySQL、PolarDB、Aurora、MariaDB)与 PostgreSQL 系(PostgreSQL、PolarDB-PG)。用户确认这一轮
做 TiDB、OceanBase、SQL Server、Oracle、MongoDB、Redis,并且**连止血一起做**(不只出巡检报告、只读诊断)。

## 决定

### 一、按引擎分派,不按协议家族

TiDB、OceanBase 说 MySQL 协议,但会话、事务、锁、语句统计各在自己的视图里。采集、锁图、会话指纹、止血语句、执行计划
一律按 `inspectDialect(engine)` 分派;快照多一个 `dialect` 字段,`family` 保持协议家族不变(报告模板与已有规则按它)。

### 二、引擎特有的结论走 `health`

各引擎独有的健康信号(TiKV 节点不在线、OceanBase MemStore 水位 …)由采集器按事实给出 `InspectHealth`,规则层原样
列进问题清单并参与打分,不为每个引擎在规则层再写一遍分支。

### 三、等锁会话以锁图为准

TiDB 自动提交的语句走乐观提交,在 prewrite 阶段等锁时事务状态是 `Committing`;OceanBase 等锁的语句进了等待队列,
会话显示 `Sleep`。所以"等锁会话"在两者上都从锁图补全(`blockedFromGraph`),并填上阻塞者。

### 四、各引擎的来源

| 引擎 | 会话 / 事务 | 锁等待 | 语句统计 / 执行计划 | 止血 |
|---|---|---|---|---|
| TiDB | `CLUSTER_PROCESSLIST`、`CLUSTER_TIDB_TRX` | `DATA_LOCK_WAITS`(事务号经 `CLUSTER_TIDB_TRX` 换会话号) | `CLUSTER_STATEMENTS_SUMMARY`;`EXPLAIN FORMAT='brief'` 按缩进还原成树 | `KILL <id>`(6.1 起连接号全局唯一) |
| OceanBase 4.x | `GV$OB_PROCESSLIST`、`GV$OB_TRANSACTION_PARTICIPANTS` | `__all_virtual_lock_wait_stat`(等待方会话号 + 持锁方事务号,经 `PROCESSLIST.TRANS_ID` 换会话号) | `GV$OB_PLAN_CACHE_PLAN_STAT`;`EXPLAIN FORMAT=JSON` | `KILL <id>` |
| SQL Server | `dm_exec_sessions` / `dm_exec_requests`、`dm_tran_session_transactions` + `dm_tran_active_transactions` | `dm_exec_requests.blocking_session_id`,锁对象由 `dm_tran_locks` + 本库 `sys.partitions` 还原 | `dm_exec_query_stats` 按 query_hash;执行计划**直接取计划缓存里已有的估算计划**(`dm_exec_text_query_plan`,不编译、不执行) | `KILL <spid>`;`is_user_process = 0` 的系统会话不能作为目标 |
| Oracle | `V$SESSION`(TYPE = 'USER')、`V$TRANSACTION` | `V$SESSION.BLOCKING_SESSION`(关联出阻塞者的 serial#),被锁对象取 `ROW_WAIT_OBJ#` | `V$SQLAREA` 按 SQL_ID;执行计划**读 `V$SQL_PLAN` 里已缓存的计划**,不跑 EXPLAIN PLAN(它会写 PLAN_TABLE) | `ALTER SYSTEM KILL SESSION 'sid,serial#' IMMEDIATE`;BACKGROUND 进程不能作为目标 |
| MongoDB | `serverStatus`、`replSetGetStatus`、`$currentOp`(allUsers、含空闲会话) | 无锁图(按"失控操作",见下) | 连接库的 `system.profile`(打开 profiler 才有),按命名空间 + 操作聚合;不提供执行计划 | `killOp`(会话号是 opid;分片集群形如 `shard:123`,不支持) |
| Redis | `INFO`、`CLIENT LIST` | 无锁图(按"失控连接",见下) | `SLOWLOG GET`,**只按命令名聚合**,参数(键和值)一个字也不带出去;不提供执行计划 | `CLIENT KILL ID <id>`;复制连接(flags 含 S / M)不能作为目标 |

SQL Server 的自动参数化 / `sp_executesql` 语句文本以参数声明开头(`(@1 varchar(8000))SELECT …`),判断"是不是单条 SELECT"
前先去掉。缓冲池命中率取 `Buffer cache hit ratio / base`;事务日志水位、非 ONLINE 的库记为健康结论;可用性组只记组名与副本角色,
不记副本服务器名(快照会发给模型)。

Oracle 的会话号是 `sid,serial#`(serial# 防 sid 复用后误杀),所以会话号的校验、止血语句、从模型给的目标文本里取会话号
(`NormalizeSessionTarget`)都按方言处理;服务层止血语句白名单加上 `ALTER SYSTEM KILL SESSION '<数字>,<数字>' IMMEDIATE`。
巡检账号需要 SELECT_CATALOG_ROLE(或 SELECT ANY DICTIONARY),止血要 ALTER SYSTEM;只看当前实例(V$),RAC 按实例分别巡检。
表空间使用率(`DBA_TABLESPACE_USAGE_METRICS`,按可自动扩展的上限算)记为健康结论;Data Guard 备库读 `V$DATAGUARD_STATS` 的传输 / 应用延迟。

### 五、没有锁图的引擎:按"失控操作"止血

MongoDB、Redis 不给出"谁挡着谁"。快照标 `killScope = runaway`,`lockNodes` 放的是止血候选:MongoDB 是运行过久的业务操作
(排除复制、TTL、checkpoint 等内部操作与驱动的 hello 长轮询),Redis 是阻塞很久的客户端(BLPOP 这类)与输出缓冲区超过 32 MB
的慢消费者。方案与护栏相应调整:

- 第一项护栏从"目标是锁图上的根阻塞源"换成"目标是快照里仍在运行的业务操作 / 连接"(`runaway`);
- 规则不替人判断"运行久的操作该不该杀":AI 没参与时只给 L1 观察,AI 点名了快照里的候选才给 L2;
- 指纹核对不要求"此刻还挡着人",只要求还在、还是同一个(Mongo 按操作已运行时长,Redis 按连接年龄);
- 复检看"被终止的操作 / 连接不在了,且结论不变差"。

健康结论:MongoDB 的 WiredTiger 脏页比例;Redis 的内存接近 maxmemory、发生过淘汰、有连接被拒、碎片率高、RDB / AOF 写入失败、
大输出缓冲区的客户端。

TiDB 的 `READ ONLY` 事务是空实现(默认报错),取执行计划不包只读事务:不带 ANALYZE 的 EXPLAIN 本来就不执行语句,样本也已确认
是单条 SELECT。OceanBase 4.2 的 `block_session_id` 填的是等待方自己,不可用。

## 后果

- TiDB、OceanBase、SQL Server、Oracle 实例可以出每日巡检报告、发起诊断单、走 L2 止血(四项护栏与指纹核对不变);
  MongoDB、Redis 同样可以,止血对象按"失控操作 / 连接"确定。
- 在真实实例上验证过(TiDB v7.5 单机、OceanBase CE 4.2.1 mini、SQL Server 2022 Developer、Oracle 23ai Free、MongoDB 7.0 副本集、Redis 7):采集、锁图、阻塞源指纹、终止会话、执行计划。
  没有 PD 的单机 TiDB 读不到 `TIKV_STORE_STATUS`,该项记为"未采集"。
