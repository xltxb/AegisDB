package engines

import "sync"

// 功能矩阵(#226,ADR 0028):每个引擎能用网关的哪些功能。
//
// 以前"这个引擎能不能做 X"散在各功能自己的判断里(OSC 的 oscEngine、结构对比的
// schemadiff.FamilyName、语法预检的 SyntaxCheckable …),新引擎接进来时没有一处能告诉界面
// "别给它亮导出按钮"。矩阵是这个问题唯一的答案:服务端各入口按它拒绝(统一错误码),
// 前端按它隐藏入口(engineCatalogue.ts 带着它)。

// Feature 是网关的一项功能。值是稳定的标识,前端按它取文案。
type Feature string

const (
	// FeatExec:执行命令(终端、审批单、脚本、后台任务;发布流水线的执行阶段)。非 SQL 引擎在这些流程里的
	// 拆分、备份点、执行后校验等边界见 ADR 0053。
	FeatExec Feature = "exec"
	// FeatCancel:执行中的命令能被叫停(终端 Ctrl+C、超时)。不支持的引擎只能等它自己跑完,
	// 界面不显示"停止"。取消没有单独的服务端入口(它落在请求的 ctx 上),只在界面上体现。
	FeatCancel Feature = "cancel"
	// FeatBrowse:浏览库表结构(库表树、列补全、对象源码、元数据同步与搜索、失效对象)。
	FeatBrowse Feature = "browse"
	// FeatExplain:EXPLAIN 只取执行计划(网关把会真实执行的 EXPLAIN ANALYZE 改写掉)。
	// 不支持的引擎上,网关无法保证 EXPLAIN 不执行语句,于是拒绝 EXPLAIN。
	FeatExplain Feature = "explain"
	// FeatPrecheck:发布收单前在目标库上做语法与对象检查。不支持时结果里记"未检查",不拦发布。
	FeatPrecheck Feature = "precheck"
	// FeatExport:数据导出(终端导出、业务查询导出)。
	FeatExport Feature = "export"
	// FeatBizQuery:业务查询(查询授权、授权库里的查询与导出)。
	FeatBizQuery Feature = "bizQuery"
	// FeatSchemaDiff:结构对比。
	FeatSchemaDiff Feature = "schemaDiff"
	// FeatReview:SQL 审核(按引擎的审核方言检查语句)。
	FeatReview Feature = "review"
	// FeatExecWindow:执行窗口(窗口内免审批执行)。窗口按"语句不出这个库"放行,判断要读懂
	// 引擎的 SQL;读不懂的引擎不能开窗口。
	FeatExecWindow Feature = "execWindow"
	// FeatReadOnly:只读用户可用 —— 网关能在数据库层保证只读用户的执行不写。
	FeatReadOnly Feature = "readOnly"
	// FeatOSC:大表 DDL 走在线变更(gh-ost)。
	FeatOSC Feature = "osc"
	// FeatInspect:网关自己的定期巡检与智能诊断(.scratch/db-inspect):读系统视图采集运行状态。
	// 各引擎的系统视图差别很大,只给写了采集器的引擎(gateway/inspect.go)。
	FeatInspect Feature = "inspect"
)

// AllFeatures 是全部功能,顺序即前端展示的顺序。
var AllFeatures = []Feature{
	FeatExec, FeatCancel, FeatBrowse, FeatExplain, FeatPrecheck, FeatExport,
	FeatBizQuery, FeatSchemaDiff, FeatReview, FeatExecWindow, FeatReadOnly, FeatOSC, FeatInspect,
}

// sqlFeatures 是 database/sql 引擎今天都有的功能(OSC 除外,它只给部分 MySQL 产品)。
var sqlFeatures = []Feature{
	FeatExec, FeatCancel, FeatBrowse, FeatExplain, FeatPrecheck, FeatExport,
	FeatBizQuery, FeatSchemaDiff, FeatReview, FeatExecWindow, FeatReadOnly,
}

// withOSC 是 sqlFeatures 加上 OSC:在线变更只用于 MySQL、PolarDB(MySQL 版)与 Aurora MySQL。
// TiDB、MariaDB 协议相同,但 binlog / 在线 DDL 的语义不同(原 service.oscEngine 的判断)。
var withOSC = append(append([]Feature(nil), sqlFeatures...), FeatOSC)

// 巡检(FeatInspect)只给写了采集器的引擎:MySQL、PolarDB、Aurora MySQL、MariaDB(information_schema /
// performance_schema / InnoDB 视图)、PostgreSQL、PolarDB-PG(pg_stat_*),以及 TiDB、OceanBase(#281:
// 说 MySQL 协议但系统视图另成一套,各有采集器,见 gateway/inspect_tidb.go、inspect_oceanbase.go)。
// Doris、StarRocks 等仍认不得。
var (
	withOSCInspect = append(append([]Feature(nil), withOSC...), FeatInspect)
	sqlInspect     = append(append([]Feature(nil), sqlFeatures...), FeatInspect)
)

// mssqlFeatures:SQL Server(ADR 0034)。暂不声明的:业务查询与执行窗口(都要按 T-SQL 读懂"语句
// 出没出这个库":三段 / 四段名、链接服务器、OPENQUERY)、结构对比(快照只认 MySQL / PG / Oracle 的
// 目录)、在线变更。
var mssqlFeatures = []Feature{
	FeatExec, FeatCancel, FeatBrowse, FeatExplain, FeatPrecheck, FeatExport, FeatReview, FeatReadOnly,
	FeatInspect, // #281:DMV 采集器,见 gateway/inspect_mssql.go
}

// clickhouseFeatures:ClickHouse(ADR 0035)。暂不声明的:业务查询与执行窗口(要按 ClickHouse 的
// 词法读懂"语句出没出这个库":remote / cluster 表函数、Distributed 表、字典)、结构对比、在线变更。
var clickhouseFeatures = []Feature{
	FeatExec, FeatCancel, FeatBrowse, FeatExplain, FeatPrecheck, FeatExport, FeatReview, FeatReadOnly,
}

// snowflakeFeatures:Snowflake(ADR 0036)。暂不声明的:业务查询与执行窗口(要按 Snowflake 的
// 词法读懂"语句出没出这个库":三段名、stage、共享库)、结构对比、在线变更。
var snowflakeFeatures = []Feature{
	FeatExec, FeatCancel, FeatBrowse, FeatExplain, FeatPrecheck, FeatExport, FeatReview, FeatReadOnly,
}

// trinoFeatures:Trino(ADR 0037)。暂不声明的:业务查询与执行窗口(要按 Trino 的词法读懂"语句出没出
// 这个 catalog":三段名、透传到数据源的表函数)、结构对比、在线变更。
var trinoFeatures = []Feature{
	FeatExec, FeatCancel, FeatBrowse, FeatExplain, FeatPrecheck, FeatExport, FeatReview, FeatReadOnly,
}

// hiveFeatures:Hive(ADR 0038)。暂不声明的:业务查询与执行窗口(扫描与改写按 MySQL / PG 的词法写的)、
// 结构对比、在线变更。
var hiveFeatures = []Feature{
	FeatExec, FeatCancel, FeatBrowse, FeatExplain, FeatPrecheck, FeatExport, FeatReview, FeatReadOnly,
}

// spannerFeatures:Cloud Spanner(ADR 0039)。暂不声明的:业务查询与执行窗口(扫描与改写按 MySQL / PG 的
// 词法写的)、结构对比、在线变更。
var spannerFeatures = []Feature{
	FeatExec, FeatCancel, FeatBrowse, FeatExplain, FeatPrecheck, FeatExport, FeatReview, FeatReadOnly,
}

// bigqueryFeatures:BigQuery(ADR 0040)。暂不声明的:业务查询与执行窗口、结构对比、在线变更(理由同上)。
var bigqueryFeatures = []Feature{
	FeatExec, FeatCancel, FeatBrowse, FeatExplain, FeatPrecheck, FeatExport, FeatReview, FeatReadOnly,
}

// databricksFeatures:Databricks(ADR 0041)。暂不声明的:业务查询与执行窗口、结构对比、在线变更(理由同上)。
var databricksFeatures = []Feature{
	FeatExec, FeatCancel, FeatBrowse, FeatExplain, FeatPrecheck, FeatExport, FeatReview, FeatReadOnly,
}

// mongoFeatures:MongoDB(ADR 0042)。不声明的:执行计划与语法预检(它们按 SQL 的 EXPLAIN 走;Mongo 的
// .explain() 是一条普通的读命令)、导出、业务查询与执行窗口、结构对比、在线变更、SQL 审核(审核规则是 SQL 的)。
var mongoFeatures = []Feature{FeatExec, FeatCancel, FeatBrowse, FeatReadOnly, FeatInspect} // 巡检:#281

// redisFeatures:Redis(ADR 0043),同 MongoDB:执行、取消、库表浏览、只读执行。
var redisFeatures = []Feature{FeatExec, FeatCancel, FeatBrowse, FeatReadOnly, FeatInspect} // 巡检:#281

// esFeatures:Elasticsearch(ADR 0044),同 MongoDB:执行、取消、库表浏览、只读执行。
var esFeatures = []Feature{FeatExec, FeatCancel, FeatBrowse, FeatReadOnly}

// dynamoFeatures:DynamoDB(ADR 0045),同 MongoDB:执行、取消、库表浏览、只读执行。
var dynamoFeatures = []Feature{FeatExec, FeatCancel, FeatBrowse, FeatReadOnly}

// cassandraFeatures:Cassandra(ADR 0046),同 MongoDB:执行、取消、库表浏览、只读执行。
var cassandraFeatures = []Feature{FeatExec, FeatCancel, FeatBrowse, FeatReadOnly}

// cosmosFeatures:Cosmos DB(ADR 0047),同 MongoDB:执行、取消、库表浏览、只读执行。
var cosmosFeatures = []Feature{FeatExec, FeatCancel, FeatBrowse, FeatReadOnly}

// runnerFeatures 是经 Runner 接入、只会执行命令的 SQL 引擎(ADR 0027)的起点:执行、取消
// (落在 ctx 上)、按通用方言审核。各引擎的工单按驱动的能力往上加。
var runnerFeatures = []Feature{FeatExec, FeatCancel, FeatReview}

// Supports reports whether the engine declares the feature. An engine the gateway
// cannot drive supports nothing that needs a connection; the matrix still says
// what it will do once its driver lands, which is what the console shows.
func (e Engine) Supports(f Feature) bool {
	fs := e.Features
	if o, ok := featureOverride.get(e.ID); ok {
		fs = o
	}
	for _, g := range fs {
		if g == f {
			return true
		}
	}
	return false
}

// Supports is Resolve(label).Supports(f).
func Supports(label string, f Feature) bool { return Resolve(label).Supports(f) }

// featureOverride 让测试临时换掉一个引擎的功能表(见 SetFeaturesForTest)。
var featureOverride = &overrides{}

type overrides struct {
	mu sync.RWMutex
	m  map[string][]Feature
}

func (o *overrides) get(id string) ([]Feature, bool) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	fs, ok := o.m[id]
	return fs, ok
}

// SetFeaturesForTest 让 id 引擎在测试结束前只声明 fs。只有测试调用;同一引擎不要在并行的测试里换。
func SetFeaturesForTest(t Cleanuper, id string, fs ...Feature) {
	if _, ok := ByID(id); !ok {
		panic("SetFeaturesForTest: unknown engine " + id)
	}
	featureOverride.mu.Lock()
	if featureOverride.m == nil {
		featureOverride.m = map[string][]Feature{}
	}
	featureOverride.m[id] = append([]Feature{}, fs...)
	featureOverride.mu.Unlock()
	t.Cleanup(func() {
		featureOverride.mu.Lock()
		delete(featureOverride.m, id)
		featureOverride.mu.Unlock()
	})
}
