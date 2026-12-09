# ADR 0044:Elasticsearch

- 状态:已采纳
- 日期:2026-12-07
- 相关:#263、ADR 0004(按引擎可插拔的判定方言)、ADR 0026(引擎专属连接参数)、ADR 0027(Runner)、ADR 0028(引擎功能矩阵)、
  ADR 0042(MongoDB)、ADR 0043(Redis)、`backend/internal/gateway/es_*.go`、`frontend/src/lib/esShell.ts`

## 背景

Elasticsearch 的接口是 REST:一条命令是一个 HTTP 请求,读写由方法与路径一起决定(`GET _mapping` 读,`PUT _mapping`
改结构;`GET _doc` 读,`PUT _doc` 写),少数请求体决定性质(没有条件的 `_delete_by_query` 删全部文档,带 `script` 的请求在
服务器上执行代码)。它另有 SQL 接口,只能查询。

## 决定

1. **归独立的 elasticsearch 系**,下拉里有它(标签里有 elasticsearch 或 opensearch);经 Runner(ADR 0027)接入,驱动是
   go-elasticsearch v8,只用它的传输层,请求由网关自己拼。
2. **命令写法与 Kibana Dev Tools 一样**,由网关自己解析(`es_judge.go`):第一行「方法 路径[?参数]」,请求体可以接在同一行,
   也可以写在后面几行;`_bulk` / `_msearch` 的请求体一行一个 JSON。直接写 `SELECT` / `SHOW` / `DESCRIBE` 是 SQL 接口的简写。
   - 路径不能带地址(`http://…`、`//…`),不能有 `..`;请求体必须是合法的 JSON,对象里的键不能重复(服务器取哪个说不准),
     一份请求体只能有一份 JSON。解析不了的命令能力按写,Runner 不执行。
   - 一次粘贴多条时,行首是方法(或 SQL 的简写)且不在 JSON 里的行开始新的一条。
3. **判定按「方法 + 路径端点 + 关键参数」**:端点是路径里第一个以 `_` 开头的段,之前的段是索引(`_all` 也是索引)。
   - 读:`_search`、`_msearch`、`_count`、`_mget`、`_explain`、`_field_caps`、`_sql`、`_eql`、`_query`(ES|QL)、`_async_search`、
     `_pit`、`_analyze` 等(不管 GET 还是 POST);`GET _doc` / `_source`;`GET` 索引、`_mapping`、`_settings`、`_alias`、
     `_cat`、`_cluster`、`_nodes` 等;`HEAD` 一律是读;看自己身份与权限的 `_security/_authenticate`、`_has_privileges`。
   - 写:`_doc` / `_create` / `_update` 的写方法、`_bulk`、`_update_by_query`、`_delete_by_query`、`_reindex`、停任务。
   - 结构:建删索引、改 mapping / settings / 别名 / 模板 / 数据流 / 管道 / 生命周期 / 快照、关闭与合并等运维、改集群与节点设置。
   - 权限:`_security` 下除上面那几个读以外的一切(包括列用户与角色)。
   - 表里没有的端点不当读,能力按写,并要高危审批。
   - 严格模式:没有条件的 `_delete_by_query` / `_update_by_query`(没写 `query`、`match_all`,路径上也没有 `q`),删多个索引
     (通配、`_all`、逗号分隔),相当于不带 WHERE。
   - 高危字典:删索引 → `DROP`,按查询删 / 删文档 / `_bulk` 里的删除 → `DELETE`,改 mapping / settings、关闭索引、改集群设置 →
     `ALTER`,`_security` 的写 → `GRANT` / `REVOKE`,沿用各环境的配置。
   - 新规则 `esHighRisk`,各环境都要审批:请求体里有脚本(`script`、`scripted_metric` 等)、删多个索引、改集群 / 节点 /
     快照 / 许可 / 存储的脚本、改安全配置、停任务、从远端集群搬数据(`_reindex` 的 `source.remote`)、认不出的端点;用通配或逗号删多个数据流(#359)。
   - 能力由整条命令定(同一个端点,方法与路径一起决定),判定通过方言的 `StatementCapability` 取,不由动词反推。
4. **执行**(`es_runner.go`):请求原样发给服务器,不重试(写请求重发一次就是写两次),不走进程的代理设置,一次回复最多读 64 MB。
   - 结果按回复的形状成表:搜索的命中一行一份文档(`_index`、`_id`、有分数时 `_score`,然后是 `_source` 的顶层字段,嵌套的
     对象与数组写成 JSON),总数、耗时与滚动查询的下一页写在提示里;只有聚合时一行一个桶(aggregation、key、doc_count 与
     子聚合的值),指标聚合一行一个值;SQL 接口按列成表,还有下一页时把游标写在提示里;`_cat` 系列按列成表(网关补
     `format=json`);写请求报影响条数(`_doc` 按 result,按查询改按 deleted / updated / created,`_bulk` 数成功的条目并提示
     第一条失败);其余对象两列 field / value。
5. **取消**:每个请求带网关生成的 `X-Opaque-Id`。ctx 结束时断开 HTTP 连接,搜索随之停下;还在后台跑的任务(按查询改、`_reindex`)
   按 `X-Opaque-Id` 在 `_tasks` 里找到并取消。
6. **只读执行**:Elasticsearch 没有只读会话;网关只放行判定为读的命令。功能矩阵声明只读执行。
7. **连接**:一个地址(默认端口 9200);账号可以不填(没开安全的集群),所以"有凭据"按地址算;参数 `tls`(`true` 走 HTTPS)。
   没有库字段。
8. **库表浏览与元数据**(`es_browse.go`):集群 → 索引与数据流(以 `.` 开头的系统索引不列)。"列"是 mapping 里的字段,
   object 字段按点号展开,multi-field 不单列。索引的定义是 `GET /索引` 的 mappings、settings、aliases,写成 JSON。
9. **敏感字段打码**:按列名的那一步之外,Runner 的打码补充(`es_mask.go`)只会多打:带点号的列名任一段是敏感字段整列打码;
   嵌套对象里含敏感字段的单元格打码;field / value 形状按行打码;请求体在聚合、脚本字段、运行时字段、`fields` / `sort`
   等处引用了敏感字段(包括脚本里写到的字段名)时,除 `_index` / `_id` / `_score` / aggregation / doc_count 以外的列整列打码。
   按表限定的规则,表名对的是路径里的索引与 SQL 接口里 FROM 的名字,以及它们(别名、通配)解析出来的实际索引与那些索引上的别名;
   解析不了时按所有规则都生效处理。
   请求体里 JSON 写法的凭据键(`"password"`、`"secret_key"`、`"access_key"`、`"api_key"`、`"token"` 等)在审计、审批通知与
   终端导出的日志里打码;原有按 `password '…'` 写的规则遇到 JSON 字符串的结尾时跳过,不再把 `": "` 当成口令。
10. **功能矩阵**:执行、取消、库表浏览、只读执行。不声明执行计划、语法预检、导出、业务查询与执行窗口、结构对比、在线变更、
    SQL 审核。
11. **终端**:请求行单独一行回车就执行;请求体从请求行开头(`POST /orders/_search {`),括号与字符串都合上了才执行;
    SQL 的简写到 `;`;`_bulk` / `_msearch` 到空行。`\l` / `\dt [前缀]` → `_cat/indices`,`\dv` → `_cat/aliases`,
    `\di 索引` → `_cat/shards`,`\d 索引` → `GET /索引/_mapping`,`\du` → `_security/user`,`\conninfo` → `_security/_authenticate`。
    Tab 补全方法、索引、端点与子端点,以及请求体里的字段名(按路径里的索引)。
12. 顺带:保存连接时,地址里带协议(`https://…`)一律拒绝。以前按冒号拆会拆出主机 `https`、端口取默认值,存下一个连不上的地址。

## 后果

- 判定用例在 `gateway/es_judge_test.go`:读 / 写 / 结构 / 权限 / 全量写 / 删多个索引 / 高危 / 认不出与解析不了的命令,
  各自在生产与开发环境下的结论;解析、切分、只读命令、结果形状、打码。
- 集成用例在 `gateway/es_test.go`(`AEGISDB_TEST_ES`,对 `elasticsearch:8.15` 容器):连接、搜索、聚合、取文档、计数、SQL 接口、
  `_cat`、HEAD、各种写与影响条数、服务器报错与不执行的写法、打码、库表树、字段、元数据、索引定义、认证失败、只读执行、
  取消(后台任务被停掉);打码覆盖嵌套字段、聚合,以及经别名、通配与 SQL 接口的查询。
- 已知的限制:
  - 只收「方法 路径 请求体」与 SQL 的简写;Kibana 的变量、多行字符串(`"""`)、注释不支持。
  - 只收账号口令,不收 API key 与客户端证书。
  - 带脚本的搜索(`script_fields` 等)也要高危审批;脚本是否只读看不出来。
  - 浏览不列系统索引;字段来自 mapping,没有 mapping 的动态字段(`enabled: false`)不在列里。
  - 只读执行靠网关只执行它判定为读的命令,不是数据库层面的保证;要数据库层面的保证,给连接配一个只有读权限的角色。
  - 没有在多节点集群与 OpenSearch 上跑过集成测试(容器是单节点的 Elasticsearch)。

## 修订(2026-12-08)

审批、脚本、后台执行与发布流水线对本引擎的支持边界(拆分、变更类型、规范审查跳过、备份点、执行后校验、脚本扩展名)见 ADR 0053。
