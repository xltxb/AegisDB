# ADR 0055:数据变更回滚脚本 · 第二版

- 状态:已采纳
- 日期:2026-12-10
- 相关:ADR 0054(第一版)、issue #387、#389、#391、#393、#395、#397、#399、#401

## 背景

第一版(ADR 0054)只在审批单执行与发布执行阶段、只对 MySQL 系与 PG 系的单表 UPDATE / DELETE 做快照,一份快照一张回滚单。
第二版补上四件事:整单回滚、终端直接执行也做快照、INSERT 的回滚、Oracle 与 SQL Server。

## 决定

1. **整单回滚**。一张审批单 / 发布单 / 终端执行上的全部可回滚快照,用一张回滚单回滚:按执行的**倒序**、在**一个事务**里,
   任一份出错整体撤销。已回滚、已过期、已作废或已挂在别的回滚单上的快照不计入;快照不在同一实例 / 同一库时要求逐份回滚。
   逐份回滚保留。
2. **终端直接执行也做快照**。做不了快照时**照常执行**并在结果里写明原因,不按分层「回滚脚本可缺」拦下:终端里真正高危的
   语句本来就转审批单,那里仍按分层拦。快照挂在审计行上(来源类型 `terminal`),终端下方列出本标签最近的快照。
3. **不和用户自己的事务搅在一起**。会话已在事务里时不做快照(另开事务会把用户的事务隐式提交掉)。两层检查,任一层说"在事务里"
   或判断不了就不做:
   - 网关记下本标签执行过的 `BEGIN` / `START TRANSACTION` / `SET autocommit=0` 等,直到 `COMMIT` / `ROLLBACK`;
   - 执行前到数据库实时查:MySQL / MariaDB 发 `SET TRANSACTION ISOLATION LEVEL …`,事务中会报 1568(`innodb_trx` 是
     0.1 秒刷新的缓存,刚写的事务查不到,不用);TiDB 查 `tidb_trx`;PG 比较 `xact_start` 与 `query_start`;
     Oracle 查 `DBMS_TRANSACTION.LOCAL_TRANSACTION_ID`;SQL Server 查 `@@TRANCOUNT` 与 `IMPLICIT_TRANSACTIONS`。
4. **INSERT 只做能确切认出插入了哪几行的写法,绝不猜**。回滚 = 按主键删除,条件带上插入时的各列值,插入后被改过的行删不到、跳过。
   | 引擎 | 怎么拿到插入的行 |
   |---|---|
   | PG 系 | 原语句接 `RETURNING <主键>`;VALUES / SELECT / DEFAULT VALUES 都支持 |
   | MySQL 系 | 主键全是字面量;单行自增取 `LAST_INSERT_ID()`;多行自增仅当 `innodb_autoinc_lock_mode` ≤ 1(同一语句的自增值连续)。TiDB 多行自增、`INSERT … SELECT`、自增列写 0 不做 |
   | Oracle | 主键全是字面量;单行用 `RETURNING <主键> INTO`。`INSERT … SELECT` 不做 |
   | SQL Server | 在 VALUES / SELECT 前插入 `OUTPUT inserted.<主键>`;表上有启用的触发器时不做 |
   `ON DUPLICATE KEY`、`ON CONFLICT`、`REPLACE`、`MERGE`、`INSERT IGNORE` 都不做。
5. **Oracle**。go-ora 只接受默认隔离级别(读已提交),没有可重复读。做法是 `FOR UPDATE` 锁读 + 执行后严格核对:影响行数必须等于
   锁住的行数,DELETE 还要确认那些行都已不在,对不上整个事务回滚。空值安全比较写成 `(列 = :x OR 列 IS NULL AND :y IS NULL)`
   (`DECODE` 按文本比,`-0.5` 会变 `-.5`)。选了 schema 时同一连接上 `ALTER SESSION` 切过去、用完切回。
6. **SQL Server**。可重复读 + `WITH (UPDLOCK, HOLDLOCK)`(范围锁,锁读与执行之间插不进新行)+ 执行后核对。一批里没写分号的
   下一条语句一律认不出,否则会被拼进锁读语句真的执行。有标识列的表,DELETE 回滚插回时用 `SET IDENTITY_INSERT` 包住。

## 范围

- 引擎:第一版的 MySQL 系、PG 系,加 Oracle、SQL Server。
- Oracle 不做:带 LOB / LONG 列的表、条件里有 `ROWNUM`、`INSERT … SELECT`、有 `GENERATED ALWAYS` 标识列的表的 DELETE 回滚。
- SQL Server 不做:text / ntext / image / xml / CLR 类型的表;TOP、OUTPUT、表提示、`UPDATE … FROM`、`INSERT … EXEC`。
- 通道:后台任务、在线变更(OSC)仍不做快照;DDL 不回滚。

## 已知

- 写法认不出的原因已全部有英文(第一版只有中文);新增原因漏翻译时测试会失败。
- MySQL 8 默认 `innodb_autoinc_lock_mode = 2`,多行自增 INSERT 在默认配置下没有回滚脚本。
- 语句实际没改到任何行时不留空快照,也不算"做不了快照"。

## 验证

- 网关层,真实 MySQL 8、MariaDB 11、TiDB、PostgreSQL 16、Oracle 23ai、SQL Server 2022:UPDATE / DELETE / INSERT 快照与回滚后
  逐列一致(含各引擎特有类型:NUMBER 超长精度、RAW、GUID、datetime2、rowversion、计算列、标识列);冲突行跳过;认不出的写法
  原语句不执行。
- 整单回滚:先 UPDATE 再 DELETE、以及 INSERT / UPDATE / DELETE 交错改同一批行,倒序回滚后与执行前一致;顺序反过来时 UPDATE
  的回滚被跳过(顺序要紧)。
- 终端:四个库上 `BEGIN` 后不做快照、用户的 `ROLLBACK` 仍能撤销;收掉事务后恢复做快照。接口层走通"终端执行 → 回滚单 → 恢复"。

## 修订(2026-12-10):安全复查

对回滚脚本做了一轮对抗性复查(解析与执行一致性、权限与数据暴露、快照存储与事务检测),修复见
#403、#405、#407、#409、#411、#413、#415、#417。由此确定的口径:

- **可见范围比照来源单据**。快照的列表、预览、发起回滚,要能看到它来自的那张单据(审批单的发起人与审批链、
  发布单详情的口径、终端执行的审计本人;能看全部活动的角色都看得到),且能访问那台实例。快照记录里的原语句不下发。
- **发起时按发起人复判**生成的回滚语句,与执行时同一口径:自己不能写的,不能借回滚单送去审批。
- **结果打码**:回滚结果里列出的跳过行主键、失败报错按脱敏规则打码。
- **解析与服务器对齐**:认不出的一律不做快照。PG / SQL Server 的嵌套块注释、MariaDB 的 `/*M!`、
  MySQL 的 `--` 后跟控制字符都按服务器的理解处理或认不出;PG 普通字符串里有反斜杠时先在同一会话上核对
  `standard_conforming_strings`。
- **INSERT 从严**:MySQL 系、Oracle 表上有 INSERT 触发器时不做;主键取自字面量时执行前确认它们还不存在;
  自增列只认正整数字面量。
- **执行后核对**:PG 的 UPDATE 用 `RETURNING` 核对实际改到的主键集合;MySQL 系的影响行数必须等于值变了的行数。
- **冲突检查按精确值**:MySQL、SQL Server 的字符串列不受不区分大小写 / 重音的排序规则影响;MySQL 系按快照时的
  会话时区回滚。
- **事务检测**:审批单、发布执行的专用会话与终端标签一样先查用户事务;PG 比较事务与语句的开始时间;
  `COMMIT AND CHAIN` 视为仍在事务里。SQL Server 的独占会话不再每条语句重置连接(#415,原有问题)。
- **可用性**:存放目录留空回落到默认目录;落盘失败、容量满按"做不了快照"处理;值没变的 UPDATE 不留快照;
  单份快照的列值合计上限 64 MB。

### 已知限制(低危,暂不处理)

- ~~改了「快照存放目录」后旧快照读不出;快照存在网关本机磁盘,多副本换一台读不到。~~ 已解决(#436):快照的加密内容
  存进存储库(`tbl_rollback_snapshot_blob`,按 4 MB 分块,与快照记录同一事务写入)。存放目录只用于读取、清理升级前
  存成文件的旧快照。
- ~~总容量是全局的,一个人反复做大改动可以占满它。~~ 已解决(#438):加按人配额,默认每人不超过总容量的 20%
  (`rollback.userQuotaPct`),超了只影响他自己后续的快照。
- ~~提交结果不明时快照作废;待确认的快照可发起回滚。~~ 已解决(#440):提交时出错改为保留快照(停在待确认),报错写明
  "是否生效不确定";待确认的 INSERT 快照不许回滚(按整行删除可能删到别人后来插入的相同行),UPDATE / DELETE 照常(带冲突检查)。
- ~~Oracle、SQL Server 的 UPDATE 执行后仍按锁读行数核对。~~ 已解决(#452):SQL Server 用 `OUTPUT inserted.<主键>`、
  Oracle 用 PL/SQL 块 `RETURNING ROWID BULK COLLECT`,核对实际改到的就是锁读出的那些行(SQL Server 表上有启用的
  触发器时仍按行数核对)。
- ~~终端里 Oracle 的 PL/SQL 匿名块会被当成开了事务。~~ 已解决(#448):Oracle 上以 `BEGIN` / `DECLARE` 开头的语句不算开事务,
  事务由数据库侧检测兜住。
- ~~列快照不记审计;预览不另按读能力复判。~~ 已解决(#450):列快照记一条审计;预览前按查看人与分层对那张表的读判定,
  不是放行就不给预览。
