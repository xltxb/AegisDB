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
