package gateway

// Databricks 的判定方言(#255,ADR 0041)。拿到的是 databricks_split.go 拆开、剥掉控制结构之后的一条语句。
//
// 与通用读法不同的地方:
//
//   - FROM 开头是查询(或多路插入);VALUES、TABLE、LIST、DESCRIBE HISTORY / DETAIL / QUERY 只读。
//   - EXPLAIN [EXTENDED | CODEGEN | COST | FORMATTED] 只出计划,不执行;动词按里面那条。
//   - 脚本:DECLARE、SET VAR、END IF / END LOOP、LEAVE、ITERATE、SIGNAL、GET DIAGNOSTICS 本身不读不写,按读;
//     EXECUTE IMMEDIATE 后面紧跟字符串的另外拆开判,这一条本身按读;后面是变量的读不出要执行什么,按最严。
//   - COPY INTO、OPTIMIZE、VACUUM、RESTORE、REFRESH、MSCK、ANALYZE、FSCK、REORG 按写;UNDROP、COMMENT ON、
//     SYNC、CONVERT TO DELTA 按 DDL;GRANT / REVOKE / DENY、改属主(OWNER TO)、行过滤与列掩码按授权。
//   - 写文件,一律禁止:INSERT OVERWRITE [LOCAL] DIRECTORY;PUT / GET / REMOVE(驱动在网关主机上读写文件,
//     网关也不执行);位置指到 file: 的建表 / 改表。
//   - 越出这次查询的,一律高危、需审批(DatabricksHighRisk):调用模型服务与外部服务的函数(ai_*、
//     vector_search、http_request、remote_query)、读密钥(secret)、调 Java 方法(reflect)、外部脚本
//     (TRANSFORM … USING)、直接读文件与流(read_files、parquet.`路径` 之类、read_kafka …)、COPY INTO、LIST 路径、
//     位置指到库外存储的建表、凭据 / 外部位置 / 连接 / 共享 / 外部 catalog、Python 等语言写的函数、ADD JAR。

import (
	"regexp"
	"strings"
)

type dbxDialect struct{}

func (dbxDialect) Name() string              { return "databricks" }
func (dbxDialect) Split(cmd string) []string { return dbxJudgeUnits(cmd) }

// Verb:逐条取最严的。有文本却读不出动词的一条,按读不出返回 ""。
func (d dbxDialect) Verb(cmd string) string {
	best, rank := "", -1
	for _, u := range dbxJudgeUnits(cmd) {
		v := dbxVerb(u)
		if v == "" || !isCHWordStart(v) {
			return ""
		}
		if r := chCapRank[d.Capability(v)]; r > rank {
			best, rank = v, r
		}
	}
	return best
}

func (d dbxDialect) IsRead(cmd string) bool { return d.Capability(d.Verb(cmd)) == "select" }

func (dbxDialect) UnscopedMutation(cmd string) bool {
	for _, u := range dbxJudgeUnits(cmd) {
		if NoWhere(u) {
			return true
		}
	}
	return false
}

// dbxCapability:Databricks 自己的语句。其余按通用映射(读不出的按写)。
var dbxCapability = map[string]string{
	// 只看
	"LIST": "select", "RESET": "select",
	// 缓存:只改这个集群的内存缓存,不改数据(CACHE … AS SELECT 里的查询另判)
	"CACHE": "select", "UNCACHE": "select", "CLEAR": "select",
	// 脚本与会话变量:本身不读不写(块里的语句各自另判)
	"DECLARE": "select", "SET VAR": "select", "END": "select", "LEAVE": "select", "ITERATE": "select",
	"SIGNAL": "select", "RESIGNAL": "select", "GET": "select", "RETURN": "select",
	"EXECUTE IMMEDIATE": "select", // 只有后面紧跟字符串时才给这个动词:字符串里的语句另判
	"BEGIN":             "select", // BEGIN TRANSACTION:事务里的写各自另判
	// 改数据 / 改文件 / 改统计信息
	"COPY": "write", "OPTIMIZE": "write", "VACUUM": "write", "RESTORE": "write", "REFRESH": "write",
	"MSCK": "write", "ANALYZE": "write", "FSCK": "write", "REORG": "write", "CALL": "write",
	"PUT": "write", "GET FILE": "write", "REMOVE": "write",
	// 改结构
	"REPLACE": "ddl", // REPLACE TABLE … AS:Delta 整表换掉(结构与数据)
	"UNDROP":  "ddl", "COMMENT": "ddl", "SYNC": "ddl", "CONVERT": "ddl", "ADD": "ddl",
	// 授权、属主、行过滤与列掩码
	"DENY": "grant", "ALTER ACCESS": "grant",
}

func (dbxDialect) Capability(verb string) string {
	if c, ok := dbxCapability[verb]; ok {
		return c
	}
	return MapVerbToCapability(verb)
}

var (
	dbxExplainOpts = map[string]bool{"EXTENDED": true, "CODEGEN": true, "COST": true, "FORMATTED": true}
	dbxOwnerRe     = regexp.MustCompile(`(?is)^\s*ALTER\s+.*\b(?:OWNER\s+TO|SET\s+OWNER)\b`)
	dbxMaskRe      = regexp.MustCompile(`(?is)^\s*ALTER\s+.*\b(?:SET|DROP)\s+(?:ROW\s+FILTER|MASK)\b`)
	dbxSetVarRe    = regexp.MustCompile(`(?is)^\s*SET\s+VAR(?:IABLE)?\b`)
	dbxStagingGet  = regexp.MustCompile(`(?is)^\s*GET\s+'`)
	dbxImmediateR  = regexp.MustCompile(`(?is)^\s*EXECUTE\s+IMMEDIATE\s+'[^']*'\s*(?:$|INTO\b|USING\b)`)
	dbxInsertRe    = regexp.MustCompile(`(?is)\bINSERT\s+(?:INTO|OVERWRITE)\b`)
)

// dbxVerb:一条判定单元的动词。EXPLAIN 给出里面那条的动词(只出计划)。
func dbxVerb(stmt string) string {
	s := strings.TrimSpace(stmt)
	if strings.EqualFold(firstWord(s), "EXPLAIN") {
		rest := strings.TrimSpace(s[len("EXPLAIN"):])
		for w := strings.ToUpper(firstWord(rest)); dbxExplainOpts[w]; w = strings.ToUpper(firstWord(rest)) {
			rest = strings.TrimSpace(rest[len(w):])
		}
		if rest == "" {
			return "EXPLAIN"
		}
		return dbxVerb(rest)
	}
	switch {
	case dbxOwnerRe.MatchString(s), dbxMaskRe.MatchString(s):
		return "ALTER ACCESS"
	case dbxSetVarRe.MatchString(s):
		return "SET VAR"
	case dbxStagingGet.MatchString(s):
		return "GET FILE"
	}
	lead := strings.ToUpper(firstWord(s))
	switch lead {
	case "FROM":
		if dbxInsertRe.MatchString(s) {
			return "INSERT" // FROM s INSERT INTO a SELECT … INSERT OVERWRITE TABLE b SELECT …
		}
		return "SELECT"
	case "WITH", "SELECT":
		if dbxInsertRe.MatchString(s) {
			return "INSERT"
		}
		return ParseVerb(s)
	case "EXECUTE":
		if dbxImmediateR.MatchString(s) {
			return "EXECUTE IMMEDIATE"
		}
		return "" // 动态语句:读不出要执行什么
	}
	if strings.HasPrefix(s, "(") {
		return ParseVerb(s)
	}
	return lead
}

// dbxUnitRead:一条语句按自己的动词只是读。读不出动词的不算。
func dbxUnitRead(u string) bool {
	v := dbxVerb(u)
	return v != "" && dbxDialect{}.Capability(v) == "select"
}

var (
	// 调用模型服务 / 外部服务、读密钥、调 Java 方法、直接读文件与流的函数
	dbxEffectfulFnRe = regexp.MustCompile(`(?i)(?:^|[^\w.])((?:try_)?(?:ai_\w+|vector_search|http_request|remote_query|secret|try_secret|reflect|java_method|read_files|read_kafka|read_kinesis|read_pubsub|read_pulsar|read_eventhubs?|read_statestore|read_state_metadata|cloud_files_state))\s*\(`)
	// 直接按路径读文件:parquet.`s3://…`(规范化之后反引号是 "…",再规范化一次是 '…')
	dbxFileQueryRe = regexp.MustCompile(`(?i)(?:^|[^\w."'])(parquet|delta|csv|json|orc|avro|text|binaryfile|xml)\s*\.\s*["']`)
	// TRANSFORM(…) USING '脚本'、MAP / REDUCE … USING
	dbxScriptRe = regexp.MustCompile(`(?is)\b(TRANSFORM|MAP|REDUCE)\b.*\bUSING\s+'`)

	dbxDirOutRe     = regexp.MustCompile(`(?is)\bINSERT\s+OVERWRITE\s+(?:LOCAL\s+)?DIRECTORY\b`)
	dbxStagingRe    = regexp.MustCompile(`(?is)^\s*(PUT|GET|REMOVE)\s+'`)
	dbxLocalFSRe    = regexp.MustCompile(`(?is)\b(?:LOCATION|PATH)\s+'\s*file:`)
	dbxLocationRe   = regexp.MustCompile(`(?is)^\s*(?:CREATE|ALTER|REPLACE)\b.*\bLOCATION\s+'`)
	dbxCopyIntoRe   = regexp.MustCompile(`(?is)^\s*COPY\s+INTO\b`)
	dbxListPathRe   = regexp.MustCompile(`(?is)^\s*LIST\s+'`)
	dbxAddResRe     = regexp.MustCompile(`(?is)^\s*ADD\s+(JARS?|FILES?|ARCHIVES?)\b`)
	dbxIntegrationR = regexp.MustCompile(`(?is)^\s*(?:CREATE|ALTER|DROP)\s+(?:OR\s+REPLACE\s+)?(STORAGE\s+CREDENTIAL|SERVICE\s+CREDENTIAL|CREDENTIAL|EXTERNAL\s+LOCATION|CONNECTION|SHARE|RECIPIENT|PROVIDER|FOREIGN\s+(?:CATALOG|SCHEMA|TABLE))\b`)
	dbxShareCatRe   = regexp.MustCompile(`(?is)^\s*CREATE\s+CATALOG\b.*\b(?:USING\s+SHARE|USING\s+CONNECTION|CONNECTION)\b`)
	dbxGrantShareRe = regexp.MustCompile(`(?is)^\s*(?:GRANT|REVOKE)\b.*\bON\s+SHARE\b`)
	dbxLangFuncRe   = regexp.MustCompile(`(?is)^\s*CREATE\s+(?:OR\s+REPLACE\s+)?(?:TEMP(?:ORARY)?\s+)?(?:FUNCTION|PROCEDURE)\b.*\bLANGUAGE\s+(\w+)`)
	dbxUsingJarRe   = regexp.MustCompile(`(?is)^\s*CREATE\s+(?:OR\s+REPLACE\s+)?(?:TEMP(?:ORARY)?\s+)?FUNCTION\b.*\bUSING\s+(?:JAR|FILE|ARCHIVE)\b`)
)

// dbxEffectful:读语句里越出这次查询的调用(大写名字;"" 表示没有)。
func dbxEffectful(stmt string) string {
	for _, u := range dbxJudgeUnits(stmt) {
		text := sfText(u)
		if m := dbxEffectfulFnRe.FindStringSubmatch(text); m != nil {
			return strings.ToUpper(m[1])
		}
		if m := dbxFileQueryRe.FindStringSubmatch(u); m != nil {
			return strings.ToUpper(m[1]) + ".`…`"
		}
		if m := dbxScriptRe.FindStringSubmatch(u); m != nil {
			return strings.ToUpper(m[1]) + " … USING"
		}
	}
	return ""
}

// dbxWritesFile:绕过表直接写文件(写目录、在网关主机或卷上读写文件、位置指到本机磁盘)。
func dbxWritesFile(stmt string) bool {
	for _, u := range dbxJudgeUnits(stmt) {
		if dbxDirOutRe.MatchString(u) || dbxStagingRe.MatchString(u) {
			return true
		}
		if !dbxUnitRead(u) && dbxLocalFSRe.MatchString(u) {
			return true
		}
	}
	return false
}

// DatabricksHighRisk 返回 Databricks 上越出这次查询的操作(大写;"" 表示没有)。
func DatabricksHighRisk(stmt string) string {
	if fn := dbxEffectful(stmt); fn != "" {
		return fn
	}
	for _, u := range dbxJudgeUnits(stmt) {
		switch {
		case dbxCopyIntoRe.MatchString(u):
			return "COPY INTO"
		case dbxListPathRe.MatchString(u):
			return "LIST"
		case dbxAddResRe.MatchString(u):
			return "ADD " + strings.TrimSuffix(strings.ToUpper(dbxAddResRe.FindStringSubmatch(u)[1]), "S")
		case dbxIntegrationR.MatchString(u):
			return strings.Join(strings.Fields(strings.ToUpper(dbxIntegrationR.FindStringSubmatch(u)[1])), " ")
		case dbxShareCatRe.MatchString(u):
			return "CREATE CATALOG … USING"
		case dbxGrantShareRe.MatchString(u):
			return "GRANT … ON SHARE"
		case dbxUsingJarRe.MatchString(u):
			return "CREATE FUNCTION … USING"
		case dbxLocationRe.MatchString(u):
			return "LOCATION"
		}
		if m := dbxLangFuncRe.FindStringSubmatch(u); m != nil && !strings.EqualFold(m[1], "SQL") {
			return "LANGUAGE " + strings.ToUpper(m[1])
		}
	}
	return ""
}
