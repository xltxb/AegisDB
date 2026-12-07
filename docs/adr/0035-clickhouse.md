# ADR 0035:ClickHouse

- 状态:已采纳
- 日期:2026-12-06
- 相关:#243、ADR 0028(引擎功能矩阵)、`backend/internal/gateway/clickhouse*.go`

## 背景

ClickHouse 用原生 TCP 协议(默认端口 9000,TLS 9440),驱动用 `github.com/ClickHouse/clickhouse-go/v2`。
和已有引擎不一样、网关要管的地方:

- **词法**(在 24.8 上实测):
  - 块注释可以嵌套。`--` 总是注释;`#` 后面跟空格或 `!` 才是注释。
  - 字符串里反斜杠是转义符,`''` 也是一个引号。`"…"` 与 `` `…` `` 是标识符,同样认反斜杠转义。
  - `$tag$ … $tag$` 是字符串(heredoc),而 `$` 也能出现在不加引号的标识符里。
  - 共用的切分器按 MySQL / PG 的读法,读法不一致的地方会把字符串当代码,或者反过来。
- **改数据的语句不叫 UPDATE / DELETE**:`ALTER TABLE … DELETE WHERE …`、`ALTER TABLE … UPDATE … WHERE …`
  是变更(mutation),一条 ALTER 里可以有多个动作。`SYSTEM …`、`OPTIMIZE` 管服务器与表的存储。
- **越出数据库的操作**:表函数(url、file、s3、remote、mysql、executable……)、外部表引擎、
  外部字典源,`INTO OUTFILE`、`INSERT INTO FUNCTION file / s3 …`、`BACKUP`,以及一部分 `SYSTEM` 命令。
- **只读**:有 `readonly=1` 设置。按查询带上时服务器会拒绝写、改设置、外部表函数。
  但可执行的用户函数(配置文件里定义的)在只读下仍会运行。
- **取消**:驱动取消只关掉客户端连接,服务器上的查询还在跑。
- **一次只收一条语句**:多条语句服务器直接拒绝。

## 决定

1. **归独立的 clickhouse 系**:审核用通用方言,默认端口 9000。标签里有 clickhouse 就认成 ClickHouse。
2. **功能矩阵**:声明 执行、取消、库表浏览、执行计划、语法预检、导出、审核、只读执行。
   - 不声明业务查询、执行窗口、结构对比、在线改表,理由同 ADR 0034:扫描与改写按 MySQL / PG 的词法写的。
3. **切分**(`clickhouse_split.go`):按 ClickHouse 的词法切分、规范化。
   - 规范化:注释换成空格,字符串与 heredoc 换成 `'…'`,引号标识符换成 `` `…` ``,内容里的引号与反斜杠替换掉。
     共用的判断读到的东西因此没有歧义。
   - 判:"认 heredoc"与"不认 heredoc"两种读法的语句都判,取最严的结论。
   - 发:按服务器的读法切。多于一条就不执行,提示一次只能执行一条。
4. **判定方言(`chDialect`)**:
   - `EXISTS` / `CHECK` / `WATCH` 按读;`SYSTEM`、`OPTIMIZE`、`ATTACH`、`DETACH`、`EXCHANGE`、`UNDROP`、`RESTORE`、
     `MOVE` 按 DDL;`CREATE / ALTER / DROP USER / ROLE / QUOTA / ROW POLICY / SETTINGS PROFILE` 等按授权。
   - `EXPLAIN …` 按里面的语句判。
   - `ALTER TABLE` 的动作全是 DELETE / UPDATE 时按 DELETE / UPDATE 判,否则按 ALTER。每个动作单独按
     无 WHERE 的规则判。
   - 越出数据库的操作新规则 `chHighRisk`,一律高危、需审批。
   - `INTO OUTFILE`、写到 file / s3 / url 等表函数、`BACKUP` 归"写出文件 · 禁止"。
5. **执行**:
   - 返回行的语句(SELECT、SHOW、DESCRIBE、EXPLAIN……)走 Query,其余走 Exec。
     不返回行的语句走 Query 时驱动报连接错误,`database/sql` 会重试,同一条 INSERT 会写进去几次。
   - 驱动不报影响行数,写语句的行数显示为未知。
   - 每次执行带一个 query_id;取消时另开连接发 `KILL QUERY WHERE query_id = … ASYNC`,服务器上的查询也停下来。
6. **EXPLAIN 与语法预检**:EXPLAIN 只支持 SELECT;语法预检对 SELECT 用 `EXPLAIN`,其余语句用
   `EXPLAIN AST`(只解析,不执行),都带 `readonly=1`。
7. **只读执行**:每条语句带上 `readonly=1`,服务器负责拒绝写与改设置。另外查 `system.functions` 与
   `system.dictionaries`:有可执行的用户函数,或还没加载、来源看不出的配置字典,就不执行,并说出是哪一个。
   语句本身调外部表函数也拒绝。
8. **库表浏览与元数据**:走 `system.databases / tables / columns`,系统库不列。主键、类型、注释都取;
   SQL 定义的函数有列表。表、视图、函数的源码取服务器上的 CREATE 语句。终端的 `\l \dn \dt \dv \df \di \du \dg \d`
   翻成 system 表查询与 `DESCRIBE TABLE`,标识符用反引号。
9. **导出字面量**:字符串用反斜杠转义;Array / Map / Tuple 写成 ClickHouse 的字面量(Map 的键排序),
   DateTime64 保留精度。

## 后果

- 判定用例在 `gateway/clickhouse_judge_test.go`(读 / 写 / DDL / 授权 / 无 WHERE / 写文件 / 有副作用的函数 /
  会话设置,各自在生产与开发环境下的结论)。
- 集成用例在 `gateway/clickhouse_test.go`,设置 `AEGISDB_TEST_CLICKHOUSE=host:port/user/password/database` 后启用。
  在 ClickHouse 24.8 容器上跑过:连接、查询、写入只写一次、库表树、元数据、对象源码、导出、语法预检、
  只读守卫、取消(服务器上的查询确认被停下)。
- 已知的限制:
  - 终端里的 `SET` 留在连接上,连接回池后可能被下一次执行带上(与 MySQL 相同)。
  - 写语句不报影响行数;写语句的语法预检只到解析。
  - TLS 只在端口 9440 时启用。
  - 还没加载的配置字典会让只读执行被拒绝,加载后恢复。
  - ClickHouse Cloud 未在真实云实例上验证;按本地 ClickHouse 容器验收,不另做人工验收(2026-12-07 定)。
