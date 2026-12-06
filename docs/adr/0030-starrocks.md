# ADR 0030:StarRocks

- 状态:已采纳
- 日期:2026-12-06
- 相关:#233、`backend/internal/gateway/starrocks_udf.go`、ADR 0028(功能矩阵)、ADR 0029(OceanBase)

## 背景

StarRocks 在 FE 端口(9030)上说 MySQL 协议,go-sql-driver 能直接连。实测 3.3 与 MySQL 的差别:

- **没有事务**:
  - `SET SESSION transaction_read_only = 1` 设得上,之后照样能写。
  - `START TRANSACTION READ ONLY` 是语法错误。
  - `ROLLBACK` 撤不回已经执行的写。
- **自定义函数**:默认开着(`enable_udf=true`,改要重启 FE)。Java UDF 能做任何事,包括连回库里写。
  `information_schema.routines` 不列 UDF。
- **库端时限**:`query_timeout` 默认 300 秒;没有 `max_execution_time`。
- **系统库**:`_statistics_`。`information_schema.statistics` 没有 `expression` 列。
- **库外文件**:
  - `FILES('path'=…)` 表函数能读 BE 本机(`file:///`)或对象存储上的文件。
  - `INSERT INTO FILES(…)`、`SELECT … INTO OUTFILE`、`EXPORT TABLE` 能把数据写出去。
- **catalog**:名字可以带 catalog(`default_catalog.库.表`、`hive_cat.库.表`),`SET CATALOG` 切换解析的去处。
- **语法**:建表写 `DISTRIBUTED BY`、`PROPERTIES`,主键模型写在列定义之后(`PRIMARY KEY(id)`)。
- **取消**:`KILL QUERY` 可用,`CONNECTION_ID()` 与 processlist 的编号一致。

## 决定

### 一、归 MySQL 系,审核用通用方言

默认端口 9030,功能矩阵声明全部 SQL 功能,不含 OSC。

MySQL 审核方言的 `ENGINE=InnoDB`、`utf8mb4` 建议对它是错的,所以用通用方言。主键规则认列定义之后的
`PRIMARY KEY(…)`。明细模型(`DUPLICATE KEY`)没有主键,照常提示。

### 二、只读靠"实例上没有自定义函数"

只读守卫原本把会话设成数据库层只读,这在 StarRocks 上不生效;照常设它,守卫会以为自己守住了。

不声明"只读用户可用"也不行:终端对**不能直接写**的人都加守卫,生产环境写要审批,这几乎是所有人。
那样一来,生产上的 StarRocks 绝大多数人连 SELECT 都跑不了。

StarRocks 没有存储过程,能在"读"语句里夹带写的只有自定义函数。所以只读执行和业务查询在下发前查一遍
实例上的自定义函数(`SHOW GLOBAL FUNCTIONS` 加逐库 `SHOW FUNCTIONS`):

- **一个都没有**:语句里只有内置函数,判定说是读就是读。照常执行。
- **有**:不执行,说出是哪一个。只看语句里调了哪些函数不够,视图里也能调。
- **查不成**:同样不执行。

业务查询不开只读事务(会报语法错误)。库端时限用 `query_timeout`(整秒),执行完恢复。

### 三、时限归网关管

连接参数带 `query_timeout=86400`。与 OceanBase(ADR 0029)同理。

### 四、库外文件与 catalog

- 写出文件归"写出文件 · 禁止",哪个环境都不放:
  - `EXPORT TABLE`;
  - `INSERT INTO / OVERWRITE FILES(…)`;
  - `INTO OUTFILE` 原本就在里面。
- `FILES(…)` 读文件,与 `LOAD_FILE` 一样按"有副作用的函数"归 write。业务查询拒绝,执行窗口不放行。
- 只有 FILES 后面紧跟引号才算表函数:MySQL 上 `INSERT INTO files (id)` 是一张叫 files 的表。
- 业务查询的三段式名字:
  - 外部 catalog 一律拒绝;
  - `default_catalog` 按第二段的库名检查。
  原先的两段式检查只看第一段,`default_catalog.other.t` 会绕过"只能查授权的库"。
- 执行窗口里 `SET CATALOG` 与 `USE` 一样不放行。

### 五、判定

- `RECOVER`(回收站救表)归 ddl,与 `FLASHBACK` / `PURGE` 一致(ADR 0029)。对所有引擎生效。
- 其余语句按已有规则就落在对的地方:
  - `INSERT OVERWRITE`、`SUBMIT TASK`、`LOAD LABEL` 判写;
  - 建表、物化视图、catalog、Routine Load 判 ddl。

## 后果

- 判定用例在 `gateway/starrocks_judge_test.go`。真实实例上的集成用例在 `gateway/starrocks_test.go`,
  设置 `AEGISDB_TEST_STARROCKS` 后启用。
- `TestStarRocks_SessionReadOnlyIsNotEnforced` 钉住"只读会话不生效"这个事实。哪天 StarRocks 守住了只读,
  这条用例会跳过并提示,可以回头改用会话级只读。
- 实例上建了任何一个 UDF,只读用户与业务查询在这台实例上都停用,报错里说出是哪个函数。
  这是有意的:宁可停用,不给一个看着只读、其实能写的入口。
- 镜像的 BE 要求 open files 不低于 60000。测试文件头给了在改不了 ulimit 的沙箱里启动的办法。
