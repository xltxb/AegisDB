# ADR 0043:Redis

- 状态:已采纳
- 日期:2026-12-07
- 相关:#259、ADR 0004(按引擎可插拔的判定方言)、ADR 0026(引擎专属连接参数)、ADR 0027(Runner)、ADR 0028(引擎功能矩阵)、
  ADR 0042(MongoDB)、`backend/internal/gateway/redis_*.go`、`frontend/src/lib/redisShell.ts`

## 背景

Redis 不是 SQL,命令是「命令名 + 参数」。只看命令名不够:同一个命令名下,子命令决定它做什么(`CONFIG GET` 读配置、
`CONFIG SET` 改服务器;`CLIENT LIST` 读、`CLIENT KILL` 断开别人的连接),少数参数也会改变命令的性质(`SORT … STORE`
会写键)。另外三件事要回答:

- **会话状态**:redis-cli 是一条独占的连接,`SELECT` 切库、`MULTI / EXEC` 事务、订阅都挂在这条连接上;网关的 Runner 是
  共用的连接池。
- **只读**:Redis 没有只读会话。
- **取消**:阻塞命令(`BLPOP … 0`)与脚本会一直占着服务器或连接。

## 决定

1. **归独立的 redis 系**,下拉里有它(标签里有 redis 或 valkey);经 Runner(ADR 0027)接入,驱动是 go-redis v9(RESP3)。
2. **命令语法与 redis-cli 一样**,由网关自己切参数(`redis_judge.go`):一行一条,空白分开;双引号里认 `\n \r \t \b \a \\ \" \xHH`,
   单引号里只认 `\'`;引号没合上、引号后面紧跟别的字符时解析失败。`;` 不是分隔符(值里常有)。判定与执行用同一份解析结果。
3. **判定按「命令 + 子命令 + 关键参数」查命令表**:
   - 读:取值、看结构、`SCAN` 系列、`INFO`、`CONFIG GET`、`CLIENT LIST`、`SLOWLOG GET`、`MEMORY USAGE`、`ACL WHOAMI` 等。
   - 写:改键的命令、`PUBLISH`、脚本(`EVAL` / `EVALSHA` / `FCALL`)、`SORT`(`SORT_RO` 是读)、带 `STORE` 的 `GEORADIUS`、
     停别人的连接(`CLIENT KILL`)、清日志(`ACL LOG RESET`)。
   - 结构:服务器配置、持久化、复制、集群、模块(`CONFIG SET`、`SHUTDOWN`、`BGSAVE`、`REPLICAOF`、`MODULE LOAD` 等)。
   - 权限:`ACL SETUSER / DELUSER / LOAD / SAVE`。
   - 表里没有的命令(包括模块命令,以及容器命令的新子命令)不当读,能力按写;解析不了的命令也按写,Runner 不执行。
   - 严格模式:`FLUSHDB`、`FLUSHALL`、`SWAPDB`,以及看不清作用范围的脚本,相当于不带 WHERE 的写。
   - 高危字典:操作映射到 SQL 的词(删除类 → `DELETE`、`FLUSH*` → `TRUNCATE`、`RENAME`、`CONFIG SET` → `ALTER`、
     `ACL SETUSER / DELUSER` → `GRANT` / `REVOKE`)再交给字典,沿用各环境的配置。
   - 新规则 `redisHighRisk`,各环境都要审批:清库、`KEYS`、脚本、服务器配置 / 持久化 / 复制 / 集群、模块、`DEBUG`、
     停别人的连接、ACL 的改动、`MIGRATE`、表里没有的命令;`SCAN` 系列的 `COUNT` 超过 100000 时与 `KEYS` 一样算高危(#359)。
4. **会话状态命令不执行**:`SELECT`(切库用终端的 `\c 库号`,或在连接上填库号)、`MULTI / EXEC / DISCARD / WATCH`、订阅、
   `MONITOR`、`AUTH`、`HELLO`、`RESET`、改连接属性的 `CLIENT` 子命令。它们判成读(不碰数据),Runner 拒绝并说明原因。
5. **执行**(`redis_runner.go`):命令原样发给服务器,不重试(写命令重发一次就是写两次)。
   - 结果按回复的形状成表:单值一列 `value`;数组按序号 `#` / `value`;元素是等长数组时按位置成列(`WITHSCORES` 是
     member / score,`XRANGE` 是 id / fields);映射(`HGETALL`、`CONFIG GET`)是 field / value;`SCAN` 系列给出这一页,
     下一页的游标写在提示里;`INFO` 拆成 section / field / value。不是 UTF-8 的字符串写成带转义的引号串,不存在的键提示 `(nil)`。
   - 网关最多读结果上限多一行(用来判断截断)。
6. **取消**:每条命令借一条独占的连接执行,先取它的 `CLIENT ID`;ctx 结束时用另一条连接 `CLIENT KILL ID` 断开它,阻塞命令随之结束。
   跑脚本时先备好一条已连好的连接,取消时先 `SCRIPT KILL` / `FUNCTION KILL`。
7. **只读执行**:Redis 没有数据库层面的只读手段;网关只执行它解析过的命令,只读执行只放行判定为读的命令(`EVAL_RO` /
   `FCALL_RO` 的只读由服务器保证)。功能矩阵声明只读执行。
8. **连接**:地址是一个主机;库字段是库号(不填是 0);账号可以不填(只有口令的老版本);参数 `tls`(`true` / `false`)。
   不需要认证的实例可以不填口令,所以"有凭据"按地址算。
9. **库表浏览与元数据**(`redis_browse.go`):库号 → 键。连接上填了库号只看它,不填时看有键的库(`INFO keyspace`)。
   每个库按 `SCAN` 扫前 1 万个键,按第一个 `:` 之前的部分归组:同一前缀下有多个键显示「前缀:*」,只有一个显示键本身。
   "列"按类型:hash 是抽样到的字段,string → value,list → index / value,set → member,zset → member / score,
   stream → id / fields。键的定义是类型、编码、过期时间、长度、占用内存,写成 JSON;一组键给出抽样的几个。
10. **敏感字段打码**:Runner 实现一个可选的打码补充(`redis_mask.go`),在按列名的那一步之后做,只会多打:命令参数(或键名按 `:`
    分开的某一段)是敏感字段时,值所在的列整列打码;field / value 形状的结果按行打码;JSON 值里含敏感字段的单元格打码。
    按表限定的规则,表名对的是键名与它的前缀。命令里的口令(`AUTH`、`HELLO … AUTH`、`MIGRATE … AUTH / AUTH2`、
    `CONFIG SET requirepass / masterauth`、`ACL SETUSER` 的口令写法)在审计、审批通知与终端导出的日志里打码。
11. **功能矩阵**:执行、取消、库表浏览、只读执行。不声明执行计划、语法预检、导出、业务查询与执行窗口、结构对比、在线变更、
    SQL 审核。
12. **终端**:回车就执行,引号没合上时接着输。`\l` → `INFO keyspace`,`\dt [前缀]` → `SCAN 0 MATCH 前缀* COUNT 1000`,
    `\d 键` → `TYPE 键`,`\du` → `ACL LIST`,`\conninfo` → `CLIENT INFO`。Tab 补全命令、容器命令的子命令、键(浏览树里的,
    「前缀:*」补成「前缀:」)与 hash 的字段。

## 后果

- 判定用例在 `gateway/redis_judge_test.go`:读 / 写 / 结构 / 权限 / 清库与脚本 / 高危 / 认不出与解析不了的命令 / 会话命令,
  各自在生产与开发环境下的结论;切参数、切分、只读命令、不执行的命令、单元格与结果形状、打码。
- 集成用例在 `gateway/redis_test.go`(`AEGISDB_TEST_REDIS`,对 `redis:7.4` 容器):连接、各种回复的形状、写、不执行的写法、
  服务器报错、打码、库表树、列、元数据、键的定义、连通性与认证失败、只读执行、取消(阻塞命令与脚本)。
- 已知的限制:
  - 不支持事务、订阅、`MONITOR`、切库命令;每条命令独立执行。
  - 模块命令(RedisJSON、RediSearch 等)按认不出的命令处理:按写判、需要高危审批,只读执行不放行。
  - 浏览只扫每个库的前 1 万个键,类型与字段来自抽样;"列"按连接上的库号取。
  - 服务器在脚本跑满忙碌阈值(`busy-reply-threshold`,默认 5 秒)之前不处理别的命令,取消一个脚本最多要等到那时。
    写过数据的脚本停不下来,只能等它跑完。
  - 只读执行靠网关只执行它解析过的命令,不是数据库层面的保证;要数据库层面的保证,给连接配一个只有读权限的 ACL 用户。
  - 没有在集群与哨兵上跑过集成测试(容器是单机);集群的跨槽命令按服务器的报错原样返回。

## 修订(2026-12-08)

审批、脚本、后台执行与发布流水线对本引擎的支持边界(拆分、变更类型、规范审查跳过、备份点、执行后校验、脚本扩展名)见 ADR 0053。
