# ADR 0051:巡检、诊断与止血扩展到更多引擎

- 状态:已采纳(分批落地:TiDB + OceanBase → SQL Server → Oracle → MongoDB + Redis)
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

TiDB 的 `READ ONLY` 事务是空实现(默认报错),取执行计划不包只读事务:不带 ANALYZE 的 EXPLAIN 本来就不执行语句,样本也已确认
是单条 SELECT。OceanBase 4.2 的 `block_session_id` 填的是等待方自己,不可用。

## 后果

- TiDB、OceanBase 实例可以出每日巡检报告、发起诊断单、走 L2 止血(四项护栏与指纹核对不变)。
- 在真实实例上验证过(TiDB v7.5 单机、OceanBase CE 4.2.1 mini):采集、锁图、阻塞源指纹、终止会话、执行计划。
  没有 PD 的单机 TiDB 读不到 `TIKV_STORE_STATUS`,该项记为"未采集"。
