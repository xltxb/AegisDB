package gateway

// Snowflake 的判定方言(#245,ADR 0036)。拿到的是 sfPieces 规范化之后的一条语句。

import (
	"regexp"
	"strings"
)

type sfDialect struct{}

func (sfDialect) Name() string              { return "snowflake" }
func (sfDialect) Split(cmd string) []string { return sfJudgeUnits(cmd) }

// Verb:拿到的可能是原文,也可能已经规范化;一律按 Snowflake 词法拆开,取最严的。有文本却读不出动词的
// 一条(匿名块、CALL、EXECUTE IMMEDIATE),按读不出返回 "",由 statementCapability 定为 unknown。
func (d sfDialect) Verb(cmd string) string {
	best, rank := "", -1
	for _, u := range sfJudgeUnits(cmd) {
		v := sfVerb(u)
		if v == "" || !isCHWordStart(v) {
			return ""
		}
		if r := chCapRank[d.Capability(v)]; r > rank {
			best, rank = v, r
		}
	}
	return best
}

func (d sfDialect) IsRead(cmd string) bool { return d.Capability(d.Verb(cmd)) == "select" }

func (sfDialect) UnscopedMutation(cmd string) bool {
	for _, u := range sfJudgeUnits(cmd) {
		if NoWhere(u) {
			return true
		}
	}
	return false
}

// sfCapability:Snowflake 自己的语句。其余按通用映射。
var sfCapability = map[string]string{
	// 列 stage 里的文件、清会话变量、开事务:不改数据
	"LIST": "select", "UNSET": "select", "BEGIN TRANSACTION": "select",
	// 换角色:换掉的是这条连接在库里的身份,与 GRANT 同级
	"USE ROLE": "grant",
	// 删 stage 里的文件、救回删掉的对象、改注释、手动触发任务 / 告警:按 DDL 管
	"REMOVE": "ddl", "UNDROP": "ddl", "COMMENT": "ddl", "EXECUTE TASK": "ddl", "EXECUTE ALERT": "ddl",
	// 上传 / 下载文件、装载数据(写文件的那几种由 writesFile 规则禁止)
	"PUT": "write", "GET": "write", "COPY": "write",
	// 账号、角色、策略、集成、共享、复制组:管的是权限与数据的去向
	"CREATE ACCESS": "grant", "ALTER ACCESS": "grant", "DROP ACCESS": "grant", "UNDROP ACCESS": "grant",
}

func (sfDialect) Capability(verb string) string {
	if c, ok := sfCapability[verb]; ok {
		return c
	}
	return MapVerbToCapability(verb)
}

var (
	// EXPLAIN [USING TABULAR | JSON | TEXT] <语句>
	sfExplainRe = regexp.MustCompile(`(?is)^\s*EXPLAIN\s+(?:USING\s+(?:TABULAR|JSON|TEXT)\s+)?`)
	// 管权限与数据去向的对象。CREATE [OR REPLACE | OR ALTER] [修饰词…] <对象>
	sfAccessObjRe = regexp.MustCompile(`(?is)^\s*(CREATE|ALTER|DROP|UNDROP)\s+(?:OR\s+(?:REPLACE|ALTER)\s+)?(?:IF\s+(?:NOT\s+)?EXISTS\s+)?` +
		`(?:(?:SERVICE|LEGACY|ORGANIZATION|STORAGE|API|NOTIFICATION|SECURITY|EXTERNAL\s+ACCESS|CATALOG)\s+)?` +
		`(USER|ROLE|DATABASE\s+ROLE|APPLICATION\s+ROLE|ACCOUNT|ORGANIZATION\s+ACCOUNT|SHARE|INTEGRATION|SECRET|CONNECTION|` +
		`REPLICATION\s+GROUP|FAILOVER\s+GROUP|NETWORK\s+(?:POLICY|RULE)|` +
		`(?:PASSWORD|SESSION|AUTHENTICATION|PACKAGES|MASKING|ROW\s+ACCESS|AGGREGATION|PROJECTION|JOIN|PRIVACY|STORAGE\s+LIFECYCLE)\s+POLICY)\b`)
	sfStartTxnRe = regexp.MustCompile(`(?is)^\s*START\s+TRANSACTION\b`)
)

// sfVerb:一条规范化语句的动词。EXPLAIN 给出里面那条的动词(EXPLAIN 本身由 PlanOnly 认出)。
func sfVerb(stmt string) string {
	s := strings.TrimSpace(stmt)
	if loc := sfExplainRe.FindStringIndex(s); loc != nil {
		if inner := strings.TrimSpace(s[loc[1]:]); inner != "" {
			return sfVerb(inner)
		}
		return "EXPLAIN"
	}
	if m := sfAccessObjRe.FindStringSubmatch(s); m != nil {
		return strings.ToUpper(m[1]) + " ACCESS"
	}
	if sfStartTxnRe.MatchString(s) {
		return "BEGIN TRANSACTION"
	}
	lead := strings.ToUpper(firstWord(s))
	second := func() string {
		return strings.ToUpper(firstWord(strings.TrimSpace(s[len(lead):])))
	}
	switch lead {
	case "DECLARE", "CALL":
		return "" // 匿名块、存储过程:里面做什么看不见
	case "BEGIN":
		if sfBlockStart(s) {
			return ""
		}
		return "BEGIN TRANSACTION"
	case "EXECUTE":
		switch second() {
		case "TASK":
			return "EXECUTE TASK"
		case "ALERT":
			return "EXECUTE ALERT"
		}
		return "" // EXECUTE IMMEDIATE、EXECUTE NOTEBOOK / SERVICE …:要执行的东西不在这条语句里
	case "USE":
		switch second() {
		case "ROLE", "SECONDARY":
			return "USE ROLE"
		}
		return "USE"
	case "LS":
		return "LIST"
	case "RM":
		return "REMOVE"
	case "WITH", "SELECT", "(":
		return ParseVerb(s)
	}
	if strings.HasPrefix(s, "(") {
		return ParseVerb(s)
	}
	return lead
}

// sfText:找关键字用的文本 —— 引号标识符的引号去掉(内容照样能匹配),字面量的内容抹掉、引号留着。
func sfText(u string) string {
	return blankQuoted(strings.ReplaceAll(u, `"`, " "))
}

var (
	// 库外存储的地址:写在字面量里(规范化之后字面量的内容还在)
	sfExternalURLRe = regexp.MustCompile(`(?i)'\s*(s3|s3gov|s3china|gcs|azure)://`)
	sfHighRiskRe    = regexp.MustCompile(`(?is)\b(EXTERNAL\s+FUNCTION|EXTERNAL_ACCESS_INTEGRATIONS|ENABLE\s+(?:REPLICATION|FAILOVER)\s+TO\s+ACCOUNTS)\b` +
		`|^\s*(?:CREATE|ALTER)\s+(?:OR\s+(?:REPLACE|ALTER)\s+)?(?:IF\s+NOT\s+EXISTS\s+)?(SHARE|ACCOUNT|(?:REPLICATION|FAILOVER)\s+GROUP|(?:[A-Z]+\s+){0,2}INTEGRATION)\b` +
		`|^\s*ALTER\s+(ACCOUNT)\b`)
)

// SFHighRisk 返回 Snowflake 上越出数据库的操作(大写;"" 表示没有):库外存储的地址(s3:// …)、
// 外部函数、能联网的函数、集成、把数据共享 / 复制给别的账号、改账号。
func SFHighRisk(stmt string) string {
	for _, u := range sfJudgeUnits(stmt) {
		if m := sfExternalURLRe.FindStringSubmatch(u); m != nil {
			return strings.ToUpper(m[1]) + "://"
		}
		if m := sfHighRiskRe.FindStringSubmatch(sfText(u)); m != nil {
			for _, g := range m[1:] {
				if g != "" {
					return strings.ToUpper(strings.Join(strings.Fields(g), " "))
				}
			}
		}
	}
	return ""
}

// sfWritesFileRe:写出文件。PUT(把网关主机上的文件传上去)、GET(下载到网关主机)、COPY INTO @stage /
// '地址'(卸载数据)、COPY FILES。CREATE TASK … AS COPY INTO @s 也算,所以不锚定开头。
var sfWritesFileRe = regexp.MustCompile(`(?is)^\s*(?:PUT|GET)\b|\bCOPY\s+INTO\s+[@']|\bCOPY\s+FILES\b`)

func sfWritesFile(stmt string) bool {
	for _, u := range sfJudgeUnits(stmt) {
		if sfWritesFileRe.MatchString(sfText(u)) {
			return true
		}
	}
	return false
}

// sfReadSystemFuncs:只读的 SYSTEM$ 函数。其余 SYSTEM$ 函数(取消查询、终止会话、发邮件、改参数 …)
// 一律当成有副作用。
var sfReadSystemFuncs = map[string]bool{
	"SYSTEM$ALLOWLIST": true, "SYSTEM$ALLOWLIST_PRIVATELINK": true, "SYSTEM$WHITELIST": true,
	"SYSTEM$WHITELIST_PRIVATELINK": true, "SYSTEM$BEHAVIOR_CHANGE_BUNDLE_STATUS": true,
	"SYSTEM$CLUSTERING_DEPTH": true, "SYSTEM$CLUSTERING_INFORMATION": true, "SYSTEM$CLUSTERING_RATIO": true,
	"SYSTEM$CURRENT_USER_TASK_NAME": true, "SYSTEM$ESTIMATE_QUERY_ACCELERATION": true,
	"SYSTEM$EXPLAIN_JSON_TO_TEXT": true, "SYSTEM$EXPLAIN_PLAN_JSON": true,
	"SYSTEM$GET_PREDECESSOR_RETURN_VALUE": true, "SYSTEM$GET_TAG": true, "SYSTEM$GET_TAG_ALLOWED_VALUES": true,
	"SYSTEM$GET_TAG_ON_CURRENT_COLUMN": true, "SYSTEM$GET_TAG_ON_CURRENT_TABLE": true,
	"SYSTEM$GET_TASK_GRAPH_CONFIG": true, "SYSTEM$LAST_CHANGE_COMMIT_TIME": true, "SYSTEM$PIPE_STATUS": true,
	"SYSTEM$STREAM_GET_TABLE_TIMESTAMP": true, "SYSTEM$STREAM_HAS_DATA": true, "SYSTEM$TYPEOF": true,
}

var (
	sfSystemFuncRe = regexp.MustCompile(`(?i)(?:^|[^\pL\pN_$.])(SYSTEM\$[A-Za-z0-9_]+)\s*\(`)
	sfNextvalRe    = regexp.MustCompile(`(?i)\.\s*NEXTVAL\b`)
)

// sfEffectful:读语句里调了有副作用的函数(大写名字;"" 表示没有)。SYSTEM$ 函数除了只读的那些,
// 以及序列的 .NEXTVAL。
func sfEffectful(stmt string) string {
	for _, u := range sfJudgeUnits(stmt) {
		text := sfText(u)
		for _, m := range sfSystemFuncRe.FindAllStringSubmatch(text, -1) {
			if name := strings.ToUpper(m[1]); !sfReadSystemFuncs[name] {
				return name
			}
		}
		if sfNextvalRe.MatchString(text) {
			return "NEXTVAL"
		}
	}
	return ""
}
