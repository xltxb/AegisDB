package model

import (
	"strconv"
	"strings"
)

// RuleRef 是一次裁决背后那条规则的**机器可读身份**。
//
// 裁决里的 Rule 字符串仍然是规范记录:它进审批单、进审计链,而这两样东西不该因为
// 当时是谁在看而变成另一种语言。但规则名是在 Go 里拼好的中文句子,于是英文界面上
// 一整行英文提示中间会突兀地嵌着一句中文 —— 界面的语言是读的人的事,记录的语言不是。
//
// 所以把同一句话再表示一遍:一个稳定的 code 加上它的参数。客户端按 code 用读者的
// 语言讲同一件事,碰到不认识的 code 就回落到 Rule 字符串 —— 历史记录里存的正是那个
// 字符串,而新版前端总要能读懂旧数据。
//
// Parts 是嵌套:批量语句里每条命中各是一个 part,执行窗口放宽时原判是它的 part。
type RuleRef struct {
	Code  string            `json:"code"`
	Args  map[string]string `json:"args,omitempty"`
	Parts []RuleRef         `json:"parts,omitempty"`
}

// 规则标识。改动这些常量等于改动前后端的契约:前端的文案表按同样的 code 索引,
// 而旧客户端认不出新 code 时会回落到中文原串 —— 那是降级,不是出错。
const (
	RuleCapDeny              = "capDeny"              // 能力矩阵判禁止
	RuleCapApprove           = "capApprove"           // 能力矩阵判需审批
	RuleDictDeny             = "dictDeny"             // 高危命令字典判该分层禁止直接执行(args: tier)
	RuleDictApprove          = "dictApprove"          // 高危命令字典判需审批
	RuleStrictNoWhere        = "strictNoWhere"        // 严格模式:无 WHERE 的 DELETE / UPDATE
	RuleDynamoFullScan       = "dynamoFullScan"       // 严格模式:DynamoDB 的全表扫描(没有按分区键过滤的读,按读取量计费)
	RuleWritesFile           = "writesFile"           // SELECT … INTO OUTFILE / DUMPFILE、EXPORT、UNLOAD、CHANGEFEED INTO、INSERT INTO 文件表函数、BACKUP … TO DISK、COPY INTO @stage、PUT / GET、Trino 的 file: / local: 位置、Hive 的 INSERT OVERWRITE DIRECTORY / dfs、PG 的 COPY … TO 文件 / PROGRAM、Oracle 的 UTL_FILE:写出文件
	RuleTSQLHighRisk         = "tsqlHighRisk"         // SQL Server 越出数据库的操作(xp_cmdshell、OPENROWSET、BULK INSERT …)(args: op)
	RuleCHHighRisk           = "chHighRisk"           // ClickHouse 越出数据库的操作(url / remote / executable 表函数、库外表引擎、SYSTEM SHUTDOWN …)(args: op)
	RuleSFHighRisk           = "sfHighRisk"           // Snowflake 越出数据库的操作(库外存储地址、外部函数、集成、共享 / 复制给别的账号)(args: op)
	RuleTrinoHighRisk        = "trinoHighRisk"        // Trino 越出这次查询的操作(外部存储地址、透传到数据源的表函数、增删 catalog)(args: op)
	RuleHiveHighRisk         = "hiveHighRisk"         // Hive 越出这次查询的操作(调 Java 方法、外部脚本、服务器文件、加载代码)(args: op)
	RuleMongoHighRisk        = "mongoHighRisk"        // MongoDB 的高危操作(服务器端 JavaScript、dropDatabase、认不出或管理用的数据库命令)(args: op)
	RuleCosmosHighRisk       = "cosmosHighRisk"       // Cosmos DB 的高危操作(删容器、改吞吐量、认不出的操作)(args: op)
	RuleCosmosCrossPartition = "cosmosCrossPartition" // 严格模式:Cosmos DB 的跨分区查询(没有按分区键过滤,扇出到所有分区、按 RU 计费)
	RuleCassandraHighRisk    = "cassandraHighRisk"    // Cassandra 的高危操作(删 / 改 keyspace、UDF 与触发器、读写客户端文件与换身份的 cqlsh 命令、认不出的命令)(args: op)
	RuleCassandraFullScan    = "cassandraFullScan"    // 严格模式:Cassandra 的全表扫描(没有按分区键过滤的读、ALLOW FILTERING)
	RuleDynamoHighRisk       = "dynamoHighRisk"       // DynamoDB 的高危操作(删表、恢复 / 导入导出、改备份与全局表、流出到 Kinesis、资源策略、认不出的命令)(args: op)
	RuleESHighRisk           = "esHighRisk"           // Elasticsearch 的高危操作(服务器上的脚本、删多个索引、集群 / 节点 / 快照 / 许可 / 安全配置、远端搬数据、停任务、认不出的端点)(args: op)
	RuleRedisHighRisk        = "redisHighRisk"        // Redis 的高危操作(清库、KEYS、脚本、服务器配置 / 持久化 / 复制 / 集群、模块、调试、ACL、认不出的命令)(args: op)
	RuleDatabricksHighRisk   = "databricksHighRisk"   // Databricks 越出这次查询的操作(库外的模型 / 服务、库外存储与凭据、共享、外部语言的函数)(args: op)
	RuleBigQueryHighRisk     = "bigqueryHighRisk"     // BigQuery 越出这次查询的操作(库外的模型 / 服务、库外存储、远程函数、容量、项目设置)(args: op)
	RuleSpannerHighRisk      = "spannerHighRisk"      // Spanner 越出这次查询的操作(库外的模型调用、推进序列、连外部模型端点、停别人的查询)(args: op)
	// 已不再判定(SQLite 不再是目标库),保留给历史审计行显示 —— 删掉它,旧记录就显示成原始键。
	RuleSQLiteFileOp   = "sqliteFileOp"   // SQLite 的 ATTACH / DETACH / VACUUM INTO:碰网关主机上的文件
	RuleSQLPlusRefused = "sqlplusRefused" // SQL*Plus 命令,网关不支持(CONNECT / HOST …)(args: cmd)
	RuleUnavailable    = "unavailable"    // 判定层读不到,按最严处理(ED3)
	RuleScriptHigh     = "scriptHigh"     // 脚本含高危语句
	RuleExecWindow     = "execWindow"     // 执行窗口免审批放行(args: window;part: 原判)
	RuleBatch          = "batch"          // 批量:parts 为逐条命中
	RuleBatchHit       = "batchHit"       // 批量中的一条(args: pos, command;part: 该条规则)
	RuleBatchHitBare   = "batchHitBare"   // 同上,但没解析出动词
	RuleBatchMore      = "batchMore"      // 截断提示(args: n)
	RuleAIRisk         = "aiRisk"         // AI 判定为高风险,规则放行的升为需审批(args: reason;ADR 0025)
)

// 终端输出文本的标识 —— 同一套机制的第二处应用。
//
// 上面那组说的是"为什么拦下来",这组说的是"跑完之后终端上打的那句话"。成因完全
// 一样:`执行成功 · N 行受影响` 是在 Go 里拼的中文,而它会原样打进一个英文会话的
// 终端里。规范串仍然照旧下发并进记录(审计、工单的 Result),code 只是让界面用读者
// 的语言把同一件事再讲一遍。
//
// **以 `·` 开头的是提示,不是执行结果** —— 终端据此决定用黄色显示、并且不追加耗时
// (什么都没跑,没有可计时的东西)。两种语言的文案都必须保留这个前缀,否则一条提示
// 会被显示成一次成功的执行。
const (
	OutExecAffected       = "execAffected"       // 执行成功(args: n = 受影响行数)
	OutNothingToRun       = "nothingToRun"       // · 只有注释或空白,没有下发
	OutExecFailed         = "execFailed"         // · 数据库执行失败(args: err = 驱动原文,不翻译)
	OutExecCancelled      = "execCancelled"      // · 操作员取消(注意:不等于没执行)
	OutSQLPlusSetIgnored  = "sqlplusSetIgnored"  // · SQL*Plus 的 SET 命令,网关不下发(args: option)
	OutSQLPlusRefused     = "sqlplusRefused"     // · SQL*Plus 命令,网关不支持(args: cmd, reason = 规范中文串)
	OutSQLPlusIgnored     = "sqlplusIgnored"     // · SQL*Plus 客户端命令,这条通道不处理(args: cmd)
	OutSQLPlusExit        = "sqlplusExit"        // · EXIT / QUIT:脚本在此结束(args: cmd)
	OutSQLPlusWhenever    = "sqlplusWhenever"    // · WHENEVER …:对脚本后面的语句生效(args: text)
	OutSQLPlusVarDeclared = "sqlplusVarDeclared" // · VARIABLE 已声明(args: name, type)
	OutSQLPlusVarBad      = "sqlplusVarBad"      // · VARIABLE 类型不支持(args: text)
	OutSQLPlusPrintBad    = "sqlplusPrintBad"    // · PRINT 的变量没有声明(args: name)
	OutSQLPlusPrintNone   = "sqlplusPrintNone"   // · PRINT:还没有声明任何绑定变量
	// 批量 / 脚本执行完成,但流程被 WHENEVER / EXIT 改过(args: n, rows;part: 下面三种说明之一)
	OutBatchDoneFlow       = "batchDoneFlow"
	OutFlowExited          = "flowExited"          // 在第几条 EXIT 处结束(args: pos)
	OutFlowContinued       = "flowContinued"       // WHENEVER SQLERROR CONTINUE:k 条失败(args: f, failed)
	OutFlowExitedContinued = "flowExitedContinued" // 两者都有(args: pos, f, failed)
	OutExecTimeout         = "execTimeout"         // · 超过执行时限,已要求目标库终止(args: sec)
	OutBatchDone           = "batchDone"           // 批量执行完成(args: n = 语句数, rows)
	// 批量执行完成,但其中有写语句影响了 0 行(args: n, rows, z = 条数, zero = 第几条,逗号分隔,
	// 超过 10 条只列前 10 条并以 … 结尾)。
	OutBatchDoneZero = "batchDoneZero"
	// 批量执行完成,其中有写语句数据库没有报告影响行数(args: n, rows, u = 条数,#317)
	OutBatchDoneUnknown = "batchDoneUnknown"
	OutBatchFailed      = "batchFailed"    // · 批量停在第几条(args: done, total, pos, err)
	OutMaintenance      = "maintenance"    // · 目标实例处于维护态,操作受限
	OutApWindowLive     = "apWindowLive"   // · 已批准,执行窗口已生效
	OutApExportQueued   = "apExportQueued" // · 已批准,导出任务已进入队列
	OutApGrantLive      = "apGrantLive"    // · 已批准,查询授权已生效
	OutApTempRoleLive   = "apTempRoleLive" // · 已批准,临时角色已生效(#473)
	OutApPipeline       = "apPipeline"     // · 已批准,由发布流水线继续执行
	OutApAwaitingExec   = "apAwaitingExec" // · 已批准,等待发起人执行
)

// 业务方数据查询的拒绝原因 —— 同一套机制的第三处应用(前端命名空间 bizText.)。
//
// 业务方看到的是"为什么这条查询不能执行"。规范中文串照旧进 msg 和审计(RenderBizReason),
// code 让界面用读者的语言讲同一件事;前端还按 code 决定要不要刷新左侧的授权列表(授权被撤销、
// 到期、实例取消标记时),而不是去匹配中文原话 —— 原话改一个字,那种匹配就悄悄失效。
const (
	BizNoSQL          = "bizNoSQL"          // 请输入查询语句
	BizNoSource       = "bizNoSource"       // 实例不存在
	BizNotSource      = "bizNotSource"      // 实例已不是业务查询源(args: source)
	BizMaintenance    = "bizMaintenance"    // 实例处于维护态(args: source)
	BizNoGrant        = "bizNoGrant"        // 没有此刻生效的授权(args: source, db)
	BizExportOff      = "bizExportOff"      // 导出功能未开启
	BizExportDenied   = "bizExportDenied"   // 授权不含导出(args: source, db)
	BizDBListFailed   = "bizDBListFailed"   // 取不到实例的库列表(args: source, err)
	BizSimulationOff  = "bizSimulationOff"  // 没有凭据的连接在生产上不模拟(args: err)
	BizBusyUser       = "bizBusyUser"       // 本人并发已满(args: n)
	BizBusySource     = "bizBusySource"     // 实例并发已满
	BizDailyLimit     = "bizDailyLimit"     // 本人今天的查询次数已到上限(args: n)
	BizEmpty          = "bizEmpty"          // 语句为空
	BizMulti          = "bizMulti"          // 多条语句(args: n)
	BizNotSelect      = "bizNotSelect"      // 不是 SELECT(args: verb)
	BizBackslash      = "bizBackslash"      // 反斜杠转义的引号,理解有歧义
	BizLock           = "bizLock"           // 加锁(args: clause)
	BizInto           = "bizInto"           // INTO
	BizFunc           = "bizFunc"           // 不允许的函数 / 包(args: name)
	BizSystemDB       = "bizSystemDB"       // 系统库(args: name, db)
	BizOtherDB        = "bizOtherDB"        // 未授权的库(args: name, db)
	BizLimitNotNumber = "bizLimitNotNumber" // 最外层 LIMIT / FETCH 不是数字
	// 敏感字段经子查询 / UNION / CTE 改名,打码可能兜不住(args: column)。终端遇到它是"顺手
	// 看到"、导出要审批;业务查询没有审批这条路,直接拒绝。
	BizSensitiveEvasion = "bizSensitiveEvasion"
	// Oracle 的 EXPLAIN 只支持 EXPLAIN PLAN FOR <只读查询>(不带 SET STATEMENT_ID / INTO)。
	BizExplainForm = "bizExplainForm"
	// 2026-10-29:SHOW 白名单之外的写法;DESC 后面不是一个表名。
	BizShowForm = "bizShowForm"
	BizDescForm = "bizDescForm"
	// EXPLAIN / DESC FOR CONNECTION:看别人会话的语句。
	BizOtherSession = "bizOtherSession"
	// Oracle 数据库链接(args: name)。
	BizDBLink = "bizDBLink"
	// Oracle:语句经自定义函数 / 视图用到了带自治事务的对象(args: name)。
	BizAutonomous = "bizAutonomous"
	// Oracle:执行前查数据字典确认没成(args: err)。
	BizHiddenCheckFailed = "bizHiddenCheckFailed"
	// StarRocks / Doris / Redshift:实例上有只读兜底管不到的自定义函数(args: name)。
	BizUDF = "bizUdf"

	// 以下三个不是"拒绝",是执行了但没做成(data.error / data.errorRef,code 为 0)。
	BizExecTimeout   = "bizExecTimeout"   // 超过时限,已自动取消(args: sec)
	BizExecCancelled = "bizExecCancelled" // 已取消(浏览器关闭、网络断开)
	BizExecFailed    = "bizExecFailed"    // 库报错(args: err = 驱动原文,不翻译)
)

// BizReasonCodes 是全部业务查询拒绝原因。加 code 时同时加在这里:测试据此检查每个 code 都有
// 规范中文串、前端都有词条 —— 漏了的话,界面上那一种拒绝就只能回落到中文原话。
var BizReasonCodes = []string{
	BizNoSQL, BizNoSource, BizNotSource, BizMaintenance, BizNoGrant, BizExportOff, BizExportDenied,
	BizDBListFailed, BizSimulationOff, BizBusyUser, BizBusySource, BizDailyLimit, BizEmpty, BizMulti,
	BizNotSelect, BizBackslash, BizLock, BizInto, BizFunc, BizSystemDB, BizOtherDB, BizLimitNotNumber, BizSensitiveEvasion, BizExplainForm,
	BizShowForm, BizDescForm, BizOtherSession, BizDBLink, BizAutonomous, BizHiddenCheckFailed,
	BizUDF, BizExecTimeout, BizExecCancelled, BizExecFailed,
}

// RenderBizReason 把业务查询的拒绝原因渲染成规范中文串(msg 与审计里的那句话)。
func RenderBizReason(r *RuleRef) string {
	if r == nil {
		return ""
	}
	a := r.Args
	switch r.Code {
	case BizNoSQL:
		return "请输入查询语句"
	case BizNoSource:
		return "实例不存在"
	case BizNotSource:
		return "实例 " + a["source"] + " 已不是业务查询源,查询授权不再生效"
	case BizMaintenance:
		return "实例 " + a["source"] + " 处于维护态,暂不能查询"
	case BizNoGrant:
		return "你没有 " + a["source"] + " / " + a["db"] + " 的有效查询授权(可能已到期或被撤销)"
	case BizExportOff:
		return "数据查询的导出功能未开启"
	case BizExportDenied:
		return "你对 " + a["source"] + " / " + a["db"] + " 的授权不包含导出"
	case BizDBListFailed:
		return "无法确认实例 " + a["source"] + " 上的库列表,暂不能查询:" + a["err"]
	case BizSimulationOff:
		return a["err"]
	case BizBusyUser:
		return "你已有 " + a["n"] + " 条查询在执行,请等它们结束再试"
	case BizBusySource:
		return "这台实例上的业务查询已满,请稍后再试"
	case BizDailyLimit:
		return "你今天已执行 " + a["n"] + " 次查询,达到每日上限,明天再试"
	case BizEmpty:
		return "语句为空"
	case BizMulti:
		return "一次只能执行一条语句,这里有 " + a["n"] + " 条"
	case BizNotSelect:
		return "数据查询只允许只读查询(SELECT、WITH … SELECT、EXPLAIN、DESC 表、SHOW 表结构),不能执行 " + a["verb"]
	case BizShowForm:
		return "数据查询里的 SHOW 只能看本库的表结构:SHOW CREATE TABLE / VIEW、SHOW COLUMNS、SHOW INDEX、SHOW TABLES、SHOW TABLE STATUS"
	case BizDescForm:
		return "DESC 后面只能写一个表或视图名(可带本库前缀)"
	case BizOtherSession:
		return "数据查询不能查看别的会话正在执行的语句(FOR CONNECTION)"
	case BizDBLink:
		return "数据查询不能经数据库链接 " + a["name"] + " 访问别的库"
	case BizAutonomous:
		return "语句用到的 " + a["name"] + " 带自治事务(PRAGMA AUTONOMOUS_TRANSACTION),在查询里调用也会真的改数据,数据查询不能执行"
	case BizHiddenCheckFailed:
		return "无法确认语句用到的函数是否会改数据,暂不能查询:" + a["err"]
	case BizUDF:
		return "实例上有自定义函数 " + a["name"] + ";数据库的只读兜底管不到它,网关无法保证查询不改数据,暂不能查询"
	case BizBackslash:
		return `语句里有用反斜杠转义的引号(\' 或 \"),不同数据库设置下对它的理解不同,网关无法可靠判定;请改用两个连写的引号表示引号,例如 'O''Brien'`
	case BizLock:
		return "数据查询不能加锁(" + a["clause"] + ")"
	case BizInto:
		return "数据查询不能使用 INTO(写文件、写变量或建表)"
	case BizFunc:
		return "数据查询不能调用 " + a["name"]
	case BizSystemDB:
		return "不能查询系统库 " + a["name"] + " 的数据:你的授权只覆盖库 " + a["db"]
	case BizOtherDB:
		return "不能查询未授权的库 " + a["name"] + " 的数据:你的授权只覆盖库 " + a["db"]
	case BizExecTimeout:
		return "查询超过 " + a["sec"] + " 秒,已自动取消"
	case BizExecCancelled:
		return "查询已取消"
	case BizExecFailed:
		return "查询失败: " + a["err"]
	case BizExplainForm:
		return "Oracle 上请写成 EXPLAIN PLAN FOR 加一条只读查询(不带 SET STATEMENT_ID、INTO),网关会直接返回执行计划"
	case BizSensitiveEvasion:
		return "查询经子查询、UNION 或 WITH 给敏感字段 " + a["column"] + " 改了名,网关无法确认结果已脱敏;请直接查询该字段(结果会自动脱敏),或去掉它"
	case BizLimitNotNumber:
		return "查询末尾的 LIMIT / FETCH 只能写数字(例如 LIMIT 100),网关需要确认返回的行数不超过授权上限"
	}
	return ""
}

// NewRuleRef 按 key/value 交替的参数建一个规则标识,省掉每处都写 map 字面量。
// 参数个数为奇数时丢掉最后一个 —— 这只可能是写错了,而规则标识不值得为此 panic。
func NewRuleRef(code string, kv ...string) *RuleRef {
	r := &RuleRef{Code: code}
	if len(kv) >= 2 {
		r.Args = map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			r.Args[kv[i]] = kv[i+1]
		}
	}
	return r
}

// RenderRule 把规则标识渲染成规范中文串 —— 也就是历来存进审批单和审计链的那句话。
//
// 裁决的 Rule 字段现在一律由它生成,而不是各处各自拼一遍:两份写法迟早分叉,而分叉
// 的表现是"审计里记的规则"和"界面上显示的规则"不是同一条,那正是事后追责时唯一能
// 抓的凭据。
func RenderRule(r *RuleRef) string {
	if r == nil {
		return ""
	}
	inner := ""
	if len(r.Parts) > 0 {
		inner = RenderRule(&r.Parts[0])
	}
	switch r.Code {
	case RuleCapDeny:
		return "能力矩阵 · 该环境禁止此操作"
	case RuleCapApprove:
		return "能力矩阵 · 需审批"
	case RuleDictDeny:
		return "高危命令字典 · " + r.Args["tier"] + " 禁止直接执行"
	case RuleDictApprove:
		return "高危命令字典 · 需审批"
	case RuleStrictNoWhere:
		return "严格模式 · 无 WHERE 的 DELETE / UPDATE"
	case RuleDynamoFullScan:
		return "严格模式 · DynamoDB 全表扫描(没有按分区键过滤,按读取量计费)"
	case RuleSQLiteFileOp:
		return "SQLite 的 ATTACH / DETACH / VACUUM INTO 会碰网关主机上的文件 · 禁止"
	case RuleWritesFile:
		return "写出文件(INTO OUTFILE / DUMPFILE、EXPORT、UNLOAD、CHANGEFEED INTO、INSERT INTO 文件表函数、BACKUP … TO DISK / S3、COPY INTO @stage、PUT / GET、file: / local: 位置、INSERT OVERWRITE DIRECTORY、改文件的 dfs 命令、COPY … TO 文件 / PROGRAM、UTL_FILE 写文件)· 禁止"
	case RuleTSQLHighRisk:
		return "SQL Server 高危操作 " + r.Args["op"] + "(越出数据库:操作系统命令、服务器文件、链接服务器、实例配置)· 需审批"
	case RuleCHHighRisk:
		return "ClickHouse 高危操作 " + r.Args["op"] + "(越出数据库:外部地址、服务器文件、别的数据库、服务器脚本、停服务器)· 需审批"
	case RuleSFHighRisk:
		return "Snowflake 高危操作 " + r.Args["op"] + "(越出数据库:库外存储地址、外部函数、联网的函数、集成、共享或复制给别的账号、改账号)· 需审批"
	case RuleTrinoHighRisk:
		return "Trino 高危操作 " + r.Args["op"] + "(越出这次查询:外部存储地址、透传到数据源执行的语句、增删 catalog)· 需审批"
	case RuleHiveHighRisk:
		return "Hive 高危操作 " + r.Args["op"] + "(越出这次查询:调 Java 方法、执行外部脚本、读服务器上的文件、往服务器加载代码)· 需审批"
	case RuleCosmosHighRisk:
		return "Cosmos DB 高危操作 " + r.Args["op"] + "(删除容器、改吞吐量(按它计费)、认不出的操作)· 需审批"
	case RuleCosmosCrossPartition:
		return "严格模式 · Cosmos DB 跨分区查询(没有按分区键过滤,扇出到所有分区、按 RU 计费)"
	case RuleCassandraHighRisk:
		return "Cassandra 高危操作 " + r.Args["op"] + "(删除或改 keyspace、在服务器上加载代码的 UDF 与触发器、读写客户端文件与换身份的 cqlsh 命令、认不出的命令)· 需审批"
	case RuleCassandraFullScan:
		return "严格模式 · Cassandra 全表扫描(没有按分区键过滤或用了 ALLOW FILTERING,会拖慢集群)"
	case RuleDynamoHighRisk:
		return "DynamoDB 高危操作 " + r.Args["op"] + "(删除表、从备份恢复或导入导出整表、改备份与全局表、把数据流出到 Kinesis、开启 TTL、停止流出到 Kinesis、改资源策略、认不出的命令)· 需审批"
	case RuleESHighRisk:
		return "Elasticsearch 高危操作 " + r.Args["op"] + "(在服务器上跑脚本、删除多个索引、改集群 / 节点 / 快照 / 许可 / 安全配置、从远端集群搬数据、停别的任务、认不出的端点)· 需审批"
	case RuleRedisHighRisk:
		return "Redis 高危操作 " + r.Args["op"] + "(清空库、遍历全部键、在服务器上跑脚本、改服务器配置与持久化 / 复制 / 集群、加载模块、调试、改 ACL、认不出的命令)· 需审批"
	case RuleMongoHighRisk:
		return "MongoDB 高危操作 " + r.Args["op"] + "(在服务器上执行 JavaScript、删除整个库、认不出或管理用的数据库命令)· 需审批"
	case RuleDatabricksHighRisk:
		return "Databricks 高危操作 " + r.Args["op"] + "(越出这次查询:调用库外的模型或服务、读写库外的存储、管理凭据与外部连接、共享数据给别的账号、用其他语言写函数)· 需审批"
	case RuleBigQueryHighRisk:
		return "BigQuery 高危操作 " + r.Args["op"] + "(越出这次查询:调用库外的模型或服务、读库外的存储、连接远程函数或模型、购买容量、改项目设置)· 需审批"
	case RuleSpannerHighRisk:
		return "Spanner 高危操作 " + r.Args["op"] + "(越出这次查询:调用库外的模型、推进序列、连接外部模型端点、停掉别人的查询)· 需审批"
	case RuleSQLPlusRefused:
		return "SQL*Plus 命令 " + r.Args["cmd"] + " · 网关不支持"
	case RuleUnavailable:
		return "风险控制暂时不可用 · 已按最严处理"
	case RuleScriptHigh:
		return "脚本含高危语句 · 需审批"
	case RuleExecWindow:
		return "执行窗口「" + r.Args["window"] + "」· 免审批放行(原判:" + inner + ")"
	case RuleBatch:
		parts := make([]string, 0, len(r.Parts))
		for i := range r.Parts {
			parts = append(parts, RenderRule(&r.Parts[i]))
		}
		return strings.Join(parts, " + ")
	case RuleBatchHit:
		return "第" + r.Args["pos"] + "条 " + r.Args["command"] + " · " + inner
	case RuleBatchHitBare:
		return "第" + r.Args["pos"] + "条 · " + inner
	case RuleBatchMore:
		return "…另有 " + r.Args["n"] + " 条命中"
	case RuleAIRisk:
		return "AI 风险判定 · 需审批:" + r.Args["reason"]
	}
	return ""
}

// Itoa 让判定层拼参数时不必各自 import strconv。
func Itoa(n int) string { return strconv.Itoa(n) }
