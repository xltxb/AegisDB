# ADR 0045:AI 诊断闭环一期 —— 诊断单、锁阻塞树、处置链路 trace;AI 不执行,置信度只管展示

- 状态:已采纳
- 日期:2026-12-07
- 相关:`backend/internal/service/incident.go`、`backend/internal/gateway/inspect_locks.go`、`inspect_explain.go`、
  `frontend/src/views/IncidentsView.tsx`、`.scratch/ai-incident/PRD.md`、ADR 0025、ADR 0044

## 背景

用户给出《AI 诊断 Agent 闭环系统前端 UI/UX 规范》:告警 → 只读采集 → AI 推理 → 分级审批执行 → 自动复检。
与用户确认分三期:一期诊断详情页(只读),二期处置执行,三期告警接入与知识库。本 ADR 记一期的决定。

## 决定

### 一、AI 不触发执行;一期没有任何执行能力

处置台只展示 AI 的建议(SQL 只能复制)与"闭环 / 忽略"。二期的止血只开放"终止会话",目标由网关按快照拼,
动手前实时反查会话指纹,带 TTL —— 那是二期的 ADR。

### 二、置信度只决定展示

模型自报的置信度不可靠。< 0.70 显示"置信度不足,已自动降级为纯参考",≥ 0.85 绿、0.70–0.84 琥珀;
它不参与任何判定。库里存百分数(整数,两种存储库都没有浮点映射)。

### 三、诊断单异步,轮询

发起即返回(诊断中),采集与 AI 在后台跑(全进程最多 4 个并发),详情页每 2 秒轮询;SSE 在三期。
进程重启丢了的那一轮,10 分钟后由定时清扫改回"待处置"并说明。采集失败也进"待处置"并记原因。
"重新采集诊断"覆盖快照与结论,时间轴追加,只对待处置的单子。

### 四、锁等待图在采集时成形

快照新增 lockEdges(等待者 → 阻塞者、锁模式、对象)与 lockNodes(账号、客户端、事务时长、wait_event、SQL)。
MySQL 优先 sys.innodb_lock_waits,退到 performance_schema.data_lock_waits(8.0)/ INNODB_LOCK_WAITS(5.7),另读
sys.schema_table_lock_waits(元数据锁);PG 用 pg_blocking_pids,行锁冲突时从等待者持有的元组锁找出表名。
客户端地址只进快照与页面,发给模型前去掉。系统 / 复制线程标 system,二期据此挡 Kill。

锁树自绘(DOM 节点 + SVG 连线),不引图表库;超过 50 个会话默认按根阻塞源分组。

### 五、按需 EXPLAIN 回库取样本

快照只存抹过字面量的语句,不能 EXPLAIN。按摘要标识回库取样本(MySQL QUERY_SAMPLE_TEXT、PG 16+ pg_stat_statements
加 GENERIC_PLAN),只对 SELECT,包在只读事务里、不 ANALYZE;返回前样本与条件文本再抹字面量。计划归一化成同一种
节点,标出全表扫描、全索引扫描、行数放大、隐式转换(MySQL 取 SHOW WARNINGS 的 1739)、文件排序、临时表。

### 六、审计的处置链路 trace(哈希第七代)

审计行新增 trace_id(迁移 0068),进哈希载荷("trace" 键,第七代);存量行为空、不回填。诊断单的发起、采集、AI 推理、
EXPLAIN、重新采集、闭环都带同一个 trace,审计页 `?trace=` 一次查全。trace 走 User 上的请求级字段(与 ClientIP 同一路子),
不改 60 多个写审计的调用点。

### 七、权限沿用巡检

诊断单与巡检报告同一道门(巡检菜单 + 平台管理员 / DBA 负责人 / DBA L2),不新增菜单键。

## 后果

- 巡检页的「智能诊断」改为建诊断单;原 `/inspection-reports/diagnose`(只返回不入库)保留给已有调用方。
- 二期在此基础上加 L1–L4、止血单与指纹核对、自动复检;三期接告警(诊断单的 trigger 将不止 manual)。
