package gateway

// Trino 的判定方言(#247,ADR 0037)。拿到的是 trino_split.go 规范化之后的一条语句。
//
// Trino 自己不存数据:写操作落在 catalog 背后的数据源上(Hive / Iceberg 写对象存储里的文件,
// MySQL / PostgreSQL catalog 写进那台库)。所以判定按语句本身(读 / 写 / DDL / 授权),另外认出
// 越出这次查询的几种:建表时指定的存储位置、透传到数据源执行的表函数、管 catalog 的语句。

import (
	"regexp"
	"strings"
)

type trDialect struct{}

func (trDialect) Name() string              { return "trino" }
func (trDialect) Split(cmd string) []string { return trJudgeUnits(cmd) }

// Verb:一律按 Trino 词法拆开,取最严的。有文本却读不出动词的一条(CALL、EXECUTE),按读不出返回 "",
// 由 statementCapability 定为 unknown。
func (d trDialect) Verb(cmd string) string {
	best, rank := "", -1
	for _, u := range trJudgeUnits(cmd) {
		v := trVerb(u)
		if v == "" || !isCHWordStart(v) {
			return ""
		}
		if r := chCapRank[d.Capability(v)]; r > rank {
			best, rank = v, r
		}
	}
	return best
}

func (d trDialect) IsRead(cmd string) bool { return d.Capability(d.Verb(cmd)) == "select" }

func (trDialect) UnscopedMutation(cmd string) bool {
	for _, u := range trJudgeUnits(cmd) {
		if NoWhere(u) {
			return true
		}
	}
	return false
}

// trCapability:Trino 自己的语句。其余按通用映射。
var trCapability = map[string]string{
	// 清会话属性、释放预备语句、回到自己的身份:不改数据
	"RESET": "select", "DEALLOCATE": "select", "RESET AUTHORIZATION": "select",
	// 换身份 / 角色:与 GRANT 同级
	"SET ROLE": "grant", "SET AUTHORIZATION": "grant", "DENY": "grant",
	// 改注释:按 DDL 管
	"COMMENT": "ddl",
	// 刷新物化视图(重写它的数据)、收集统计信息(写进数据源的元数据)
	"REFRESH": "write", "ANALYZE": "write",
	// 角色、catalog(连到哪个数据源、带什么凭据)、对象的属主
	"CREATE ACCESS": "grant", "ALTER ACCESS": "grant", "DROP ACCESS": "grant",
}

func (trDialect) Capability(verb string) string {
	if c, ok := trCapability[verb]; ok {
		return c
	}
	return MapVerbToCapability(verb)
}

var (
	// EXPLAIN [ANALYZE] [VERBOSE] [( 选项 )] <语句>
	trExplainRe = regexp.MustCompile(`(?is)^\s*EXPLAIN\s+(?:ANALYZE\s+)?(?:VERBOSE\s+)?(?:\([^()]*\)\s*)?`)
	// PREPARE <名字> FROM <语句>
	trPrepareRe = regexp.MustCompile(`(?is)^\s*PREPARE\s+(?:"[^"]*"|[\w$]+)\s+FROM\s+`)
	// 管权限与数据源的对象:角色、catalog
	trAccessObjRe = regexp.MustCompile(`(?is)^\s*(CREATE|ALTER|DROP)\s+(?:OR\s+REPLACE\s+)?(ROLE|CATALOG)\b`)
	// ALTER SCHEMA / TABLE / VIEW / MATERIALIZED VIEW … SET AUTHORIZATION:换属主
	trSetOwnerRe   = regexp.MustCompile(`(?is)^\s*ALTER\s+.*\bSET\s+AUTHORIZATION\b`)
	trWithFuncRe   = regexp.MustCompile(`(?is)^\s*WITH\s+(?:RECURSIVE\s+)?FUNCTION\b`)
	trSetAuthRe    = regexp.MustCompile(`(?is)^\s*SET\s+SESSION\s+AUTHORIZATION\b`)
	trResetAuthRe  = regexp.MustCompile(`(?is)^\s*RESET\s+SESSION\s+AUTHORIZATION\b`)
	trSetRoleRe    = regexp.MustCompile(`(?is)^\s*SET\s+ROLE\b`)
	trStartTxnRe   = regexp.MustCompile(`(?is)^\s*START\s+TRANSACTION\b`)
	trDeallocateRe = regexp.MustCompile(`(?is)^\s*DEALLOCATE\s+PREPARE\b`)
	trDescribeIORe = regexp.MustCompile(`(?is)^\s*DESCRIBE\s+(?:INPUT|OUTPUT)\b`)
	trRefreshMatRe = regexp.MustCompile(`(?is)^\s*REFRESH\s+MATERIALIZED\s+VIEW\b`)
	trCommentOnRe  = regexp.MustCompile(`(?is)^\s*COMMENT\s+ON\b`)
)

// trVerb:一条规范化语句的动词。EXPLAIN 给出里面那条的动词(只出计划的 EXPLAIN 由 PlanOnly 认出;
// EXPLAIN ANALYZE 会真的执行)。
func trVerb(stmt string) string {
	s := strings.TrimSpace(stmt)
	if loc := trExplainRe.FindStringIndex(s); loc != nil {
		if inner := strings.TrimSpace(s[loc[1]:]); inner != "" {
			return trVerb(inner)
		}
		return "EXPLAIN"
	}
	if loc := trPrepareRe.FindStringIndex(s); loc != nil {
		return trVerb(s[loc[1]:]) // 预备的语句以后用 EXECUTE 执行:按它本身判
	}
	switch {
	case trAccessObjRe.MatchString(s):
		return strings.ToUpper(trAccessObjRe.FindStringSubmatch(s)[1]) + " ACCESS"
	case trSetOwnerRe.MatchString(sfText(s)):
		return "ALTER ACCESS"
	case trSetAuthRe.MatchString(s):
		return "SET AUTHORIZATION"
	case trResetAuthRe.MatchString(s):
		return "RESET AUTHORIZATION"
	case trSetRoleRe.MatchString(s):
		return "SET ROLE"
	case trStartTxnRe.MatchString(s):
		return "START" // 按写:驱动管事务,手写的 START TRANSACTION 服务器也不收
	case trDeallocateRe.MatchString(s):
		return "DEALLOCATE"
	case trDescribeIORe.MatchString(s):
		return "DESCRIBE"
	case trRefreshMatRe.MatchString(s):
		return "REFRESH"
	case trCommentOnRe.MatchString(s):
		return "COMMENT"
	case trWithFuncRe.MatchString(s):
		return "SELECT" // 查询前面的内联 SQL 函数:函数里只能算值,改不了数据
	}
	lead := strings.ToUpper(firstWord(s))
	switch lead {
	case "CALL", "EXECUTE":
		return "" // 存储过程(各 connector 的过程能改数据源)、预备语句:做什么在这条语句里看不见
	case "WITH", "SELECT", "(":
		return ParseVerb(s)
	}
	if strings.HasPrefix(s, "(") {
		return ParseVerb(s)
	}
	return lead
}

// trUnitRead:一条语句按自己的动词只是读。读不出动词的(CALL、EXECUTE)不算。
func trUnitRead(u string) bool {
	v := trVerb(u)
	return v != "" && trDialect{}.Capability(v) == "select"
}

var (
	// 数据源之外的存储地址:建表 / 改表时指定的位置、过程的参数(规范化之后字面量的内容还在)
	trExternalURLRe = regexp.MustCompile(`(?i)'\s*(s3|s3a|s3n|gs|abfs|abfss|wasb|wasbs|adl|hdfs|viewfs|oss|cosn|obs)://`)
	// 透传到数据源执行的表函数:TABLE([catalog.]system.query(query => '…'))、raw_query(Elasticsearch)
	trPassthroughRe = regexp.MustCompile(`(?is)\bTABLE\s*\(\s*(?:[\w$]+\s*\.\s*){0,2}(query|raw_query)\s*\(`)
	// 本机文件:file:// 或 local:// 的位置写的是 Trino 节点自己的磁盘
	trLocalFileRe = regexp.MustCompile(`(?i)'\s*(?:file|local):`)
)

// TrinoHighRisk 返回 Trino 上越出这次查询的操作(大写;"" 表示没有):改数据时指定的外部存储地址、
// 透传到数据源执行的表函数、增删 catalog。
func TrinoHighRisk(stmt string) string {
	for _, u := range trJudgeUnits(stmt) {
		text := sfText(u)
		if m := trPassthroughRe.FindStringSubmatch(text); m != nil {
			return strings.ToUpper(m[1])
		}
		if m := trAccessObjRe.FindStringSubmatch(u); m != nil && strings.EqualFold(m[2], "CATALOG") {
			return strings.ToUpper(m[1]) + " CATALOG"
		}
		if trUnitRead(u) {
			continue
		}
		if m := trExternalURLRe.FindStringSubmatch(u); m != nil {
			return strings.ToUpper(m[1]) + "://"
		}
	}
	return ""
}

// trWritesFile:改数据的语句把位置指到 Trino 节点自己的磁盘(file: / local:)。
func trWritesFile(stmt string) bool {
	for _, u := range trJudgeUnits(stmt) {
		if !trUnitRead(u) && trLocalFileRe.MatchString(u) {
			return true
		}
	}
	return false
}

// trEffectful:读语句里透传到数据源执行的表函数(大写名字;"" 表示没有)。透传的语句由数据源自己
// 执行,Trino 的只读事务管不到它。
func trEffectful(stmt string) string {
	for _, u := range trJudgeUnits(stmt) {
		if m := trPassthroughRe.FindStringSubmatch(sfText(u)); m != nil {
			return strings.ToUpper(m[1])
		}
	}
	return ""
}
