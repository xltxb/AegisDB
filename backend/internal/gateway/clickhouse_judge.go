package gateway

// ClickHouse 的判定方言(#243,ADR 0035)。拿到的是 chPieces 规范化之后的一条语句。

import (
	"regexp"
	"strings"
)

type chDialect struct{}

func (chDialect) Name() string              { return "clickhouse" }
func (chDialect) Split(cmd string) []string { return chJudgeUnits(cmd) }

// chCapRank:多条语句(或两种读法)里取最严的那个动词。
var chCapRank = map[string]int{"select": 0, "write": 1, "ddl": 2, "grant": 3}

// Verb:拿到的可能是原文(StatementCapability),也可能已经规范化;一律按 ClickHouse 词法拆开,取最严的。
// 有文本却读不出动词的一条,按读不出返回 "",由 statementCapability 定为 unknown。
func (d chDialect) Verb(cmd string) string {
	best, rank := "", -1
	for _, u := range chJudgeUnits(cmd) {
		v := chVerb(u)
		if v == "" || !isCHWordStart(v) {
			return ""
		}
		if r := chCapRank[d.Capability(v)]; r > rank {
			best, rank = v, r
		}
	}
	return best
}

func isCHWordStart(v string) bool {
	c := v[0]
	return c == '_' || (c|0x20 >= 'a' && c|0x20 <= 'z')
}

func (d chDialect) IsRead(cmd string) bool { return d.Capability(d.Verb(cmd)) == "select" }

func (chDialect) UnscopedMutation(cmd string) bool {
	for _, u := range chJudgeUnits(cmd) {
		if chUnscoped(u) {
			return true
		}
	}
	return false
}

// chCapability:ClickHouse 自己的语句。其余按通用映射。
var chCapability = map[string]string{
	"EXISTS": "select", "CHECK": "select", "WATCH": "select",
	// 改结构 / 运维:按 DDL 管
	"SYSTEM": "ddl", "OPTIMIZE": "ddl", "ATTACH": "ddl", "DETACH": "ddl", "EXCHANGE": "ddl",
	"UNDROP": "ddl", "RESTORE": "ddl", "MOVE": "ddl",
	// 账号、角色、配额、行策略、设置模板
	"CREATE USER": "grant", "ALTER USER": "grant", "DROP USER": "grant",
	"CREATE ROLE": "grant", "ALTER ROLE": "grant", "DROP ROLE": "grant",
	"CREATE QUOTA": "grant", "ALTER QUOTA": "grant", "DROP QUOTA": "grant",
	"CREATE ROW POLICY": "grant", "ALTER ROW POLICY": "grant", "DROP ROW POLICY": "grant",
	"CREATE SETTINGS PROFILE": "grant", "ALTER SETTINGS PROFILE": "grant", "DROP SETTINGS PROFILE": "grant",
	"SET DEFAULT ROLE": "grant", "MOVE ACCESS": "grant",
}

func (chDialect) Capability(verb string) string {
	if c, ok := chCapability[verb]; ok {
		return c
	}
	return MapVerbToCapability(verb)
}

var (
	// EXPLAIN 的种类与选项:EXPLAIN [AST|SYNTAX|QUERY TREE|PLAN|PIPELINE|ESTIMATE|TABLE OVERRIDE] [k = v, …] <语句>
	chExplainRe = regexp.MustCompile(`(?is)^\s*EXPLAIN\s+(?:(?:AST|SYNTAX|QUERY\s+TREE|PLAN|PIPELINE|ESTIMATE|TABLE\s+OVERRIDE)\b\s*)?` +
		`(?:[A-Za-z_][A-Za-z0-9_]*\s*=\s*[^,\s]+\s*,?\s*)*`)
	chAccessObjRe  = regexp.MustCompile(`(?is)^\s*(CREATE|ALTER|DROP)\s+(?:OR\s+REPLACE\s+)?(USER|ROLE|QUOTA|ROW\s+POLICY|POLICY|SETTINGS\s+PROFILE|PROFILE)\b`)
	chSetDefRoleRe = regexp.MustCompile(`(?is)^\s*SET\s+DEFAULT\s+ROLE\b`)
	chMoveAccessRe = regexp.MustCompile(`(?is)^\s*MOVE\s+(?:USER|ROLE|QUOTA|ROW\s+POLICY|POLICY|SETTINGS\s+PROFILE|PROFILE)\b`)
	chSelectIntoRe = regexp.MustCompile(`(?is)^\s*\(*\s*(?:SELECT|WITH)\b`)
)

// chVerb:一条规范化语句的动词。EXPLAIN 给出里面那条的动词(EXPLAIN 本身由 PlanOnly 认出);
// ALTER TABLE 的动作全是 DELETE / UPDATE(异步变更)时是 DELETE / UPDATE,不然是 ALTER。
func chVerb(stmt string) string {
	s := strings.TrimSpace(stmt)
	if loc := chExplainRe.FindStringIndex(s); loc != nil {
		if inner := strings.TrimSpace(s[loc[1]:]); inner != "" {
			return chVerb(inner)
		}
		return "EXPLAIN"
	}
	if m := chAccessObjRe.FindStringSubmatch(s); m != nil {
		obj := strings.ToUpper(strings.Join(strings.Fields(m[2]), " "))
		switch obj {
		case "POLICY":
			obj = "ROW POLICY"
		case "PROFILE":
			obj = "SETTINGS PROFILE"
		}
		return strings.ToUpper(m[1]) + " " + obj
	}
	if chSetDefRoleRe.MatchString(s) {
		return "SET DEFAULT ROLE"
	}
	if chMoveAccessRe.MatchString(s) {
		return "MOVE ACCESS"
	}
	if chSelectIntoRe.MatchString(s) {
		return "SELECT" // WITH … SELECT;ClickHouse 的 WITH 后面只能是 SELECT
	}
	if strings.EqualFold(firstWord(s), "ALTER") {
		if v := chAlterVerb(s); v != "" {
			return v
		}
	}
	return strings.ToUpper(firstWord(s))
}

const chIdent = "(?:`[^`]*`|[A-Za-z0-9_$]+)"

var chAlterTableRe = regexp.MustCompile(`(?is)^\s*ALTER\s+(?:TEMPORARY\s+)?TABLE\s+(` + chIdent + `(?:\s*\.\s*` + chIdent + `)?)` +
	`(?:\s+ON\s+CLUSTER\s+(?:` + chIdent + `|'[^']*'))?\s*`)

// chAlterActions:ALTER TABLE t 后面按顶层逗号分开的各个动作(规范化文本)。
func chAlterActions(s string) (table string, actions []string) {
	m := chAlterTableRe.FindStringSubmatchIndex(s)
	if m == nil {
		return "", nil
	}
	table = strings.Join(strings.Fields(s[m[2]:m[3]]), "")
	loc := []int{m[0], m[1]}
	rest := s[loc[1]:]
	masked := blankQuoted(rest)
	depth, from := 0, 0
	for i := 0; i < len(masked); i++ {
		switch masked[i] {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				actions = append(actions, strings.TrimSpace(rest[from:i]))
				from = i + 1
			}
		}
	}
	actions = append(actions, strings.TrimSpace(rest[from:]))
	return table, actions
}

func chAlterVerb(s string) string {
	_, acts := chAlterActions(s)
	if len(acts) == 0 {
		return ""
	}
	verb := ""
	for _, a := range acts {
		switch w := strings.ToUpper(firstWord(a)); w {
		case "DELETE":
			verb = "DELETE"
		case "UPDATE":
			if verb == "" {
				verb = "UPDATE"
			}
		default:
			return "" // 有一个是改结构的动作,整条按 ALTER(DDL)
		}
	}
	return verb
}

// chUnscoped:没有限定范围的写。ALTER TABLE … DELETE / UPDATE 的每个动作改写成 DELETE FROM / UPDATE
// 交给通用的判断(WHERE 1、WHERE 1 = 1 这样的恒真条件也算没有限定)。
func chUnscoped(stmt string) bool {
	s := strings.TrimSpace(stmt)
	if v := chVerb(s); v != "DELETE" && v != "UPDATE" {
		return false
	}
	if !strings.EqualFold(firstWord(s), "ALTER") {
		return NoWhere(s) // 轻量删除 DELETE FROM t WHERE …、UPDATE t SET … WHERE …
	}
	table, acts := chAlterActions(s)
	for _, a := range acts {
		w := firstWord(a)
		body := strings.TrimSpace(a[len(w):])
		var pseudo string
		if strings.EqualFold(w, "DELETE") {
			pseudo = "DELETE FROM " + table + " " + body
		} else {
			pseudo = "UPDATE " + table + " SET " + body
		}
		if NoWhere(pseudo) {
			return true
		}
	}
	return false
}

// chExternalFuncs:读写库外的表函数与 file(…)。名字后面跟括号就算(大小写不论)。
var chExternalFuncs = []string{
	"url", "urlcluster", "file", "filecluster", "s3", "s3cluster", "gcs", "oss", "cosn",
	"hdfs", "hdfscluster", "azureblobstorage", "azureblobstoragecluster",
	"remote", "remotesecure", "mysql", "postgresql", "mongodb", "redis", "jdbc", "odbc", "sqlite",
	"executable", "deltalake", "deltalakecluster", "hudi", "hudicluster",
	"iceberg", "iceberglocal", "icebergs3", "icebergazure", "iceberghdfs", "icebergcluster",
	"icebergs3cluster", "icebergazurecluster", "iceberghdfscluster",
}

var chExternalFuncRe = regexp.MustCompile(`(?i)(?:^|[^\pL\pN_$.])(` + strings.Join(chExternalFuncs, "|") + `)\s*\(`)

// chExternalEngineRe:建表时库外的表引擎(读写都落到库外)与库外数据源的字典。
var chExternalEngineRe = regexp.MustCompile(`(?is)\bENGINE\s*=\s*(URL|File|S3|S3Queue|HDFS|AzureBlobStorage|AzureQueue|MySQL|PostgreSQL|MaterializedPostgreSQL|MongoDB|Redis|JDBC|ODBC|SQLite|Executable|ExecutablePool|Kafka|RabbitMQ|NATS|DeltaLake|Hudi|Iceberg|IcebergS3|IcebergLocal)\b` +
	`|\bSOURCE\s*\(\s*(HTTP|MYSQL|POSTGRESQL|MONGODB|REDIS|ODBC|CASSANDRA|EXECUTABLE|EXECUTABLE_POOL|FILE|YAMLREGEXPTREE)\b` +
	`|\bSOURCE\s*\(\s*CLICKHOUSE\s*\([^)]*\b(?:HOST|PORT)\b`)

// chExternal 返回语句(规范化文本)里库外的表函数、表引擎或字典数据源("" 表示没有)。
func chExternal(stmt string) string {
	text := blankQuoted(strings.ReplaceAll(stmt, "`", " "))
	if m := chExternalFuncRe.FindStringSubmatch(text); m != nil {
		return strings.ToUpper(m[1])
	}
	if m := chExternalEngineRe.FindStringSubmatch(text); m != nil {
		for _, g := range m[1:] {
			if g != "" {
				return strings.ToUpper(g)
			}
		}
		return "CLICKHOUSE"
	}
	return ""
}

// chSystemRiskRe:停服务器、改配置、动副本 / 集群的 SYSTEM 命令。
var chSystemRiskRe = regexp.MustCompile(`(?is)^\s*SYSTEM\s+(SHUTDOWN|KILL|DROP\s+REPLICA|RESTART\s+REPLICAS?|RESTORE\s+REPLICA|SYNC\s+REPLICA|RELOAD\s+CONFIG|ENABLE\s+FAILPOINT|STOP\s+\w+|START\s+\w+)\b`)

// CHHighRisk 返回 ClickHouse 上越出数据库的操作(大写;"" 表示没有):库外表函数 / 表引擎 / 字典源,
// 以及停服务器、停合并、停复制一类 SYSTEM 命令。
func CHHighRisk(stmt string) string {
	for _, u := range chJudgeUnits(stmt) {
		if op := chExternal(u); op != "" {
			return op
		}
		if m := chSystemRiskRe.FindStringSubmatch(u); m != nil {
			return "SYSTEM " + strings.ToUpper(strings.Join(strings.Fields(m[1]), " "))
		}
	}
	return ""
}

// chWritesFileRe:写到服务器文件或对象存储。INSERT INTO FUNCTION file / s3 / url / hdfs …(…),
// BACKUP … TO Disk / File / S3。SELECT … INTO OUTFILE 由通用规则管。
var chWritesFileRe = regexp.MustCompile(`(?is)^\s*INSERT\s+INTO\s+(?:TABLE\s+)?FUNCTION\s+(file|filecluster|s3|s3cluster|gcs|oss|cosn|url|urlcluster|hdfs|hdfscluster|azureblobstorage|azureblobstoragecluster|deltalake|iceberg\w*|hudi)\s*\(` +
	`|^\s*BACKUP\b`)

// chWritesFile:按服务器读法规范化之后看。
func chWritesFile(stmt string) bool {
	for _, u := range chJudgeUnits(stmt) {
		if chWritesFileRe.MatchString(blankQuoted(strings.ReplaceAll(u, "`", " "))) {
			return true
		}
	}
	return false
}

// chEffectful:读语句里调了库外的表函数,读就不只是读(外发请求、读服务器文件、连别的库)。
func chEffectful(stmt string) string {
	for _, u := range chJudgeUnits(stmt) {
		if m := chExternalFuncRe.FindStringSubmatch(blankQuoted(strings.ReplaceAll(u, "`", " "))); m != nil {
			return strings.ToUpper(m[1])
		}
	}
	return ""
}

// EffectfulCallFor 是带引擎的 EffectfulCall:ClickHouse 另外认库外表函数,Snowflake 另外认
// SYSTEM$ 函数与序列的 .NEXTVAL。
func EffectfulCallFor(engine, sql string) string {
	if isClickHouse(engine) {
		if fn := chEffectful(sql); fn != "" {
			return fn
		}
	}
	if isSnowflake(engine) {
		if fn := sfEffectful(sql); fn != "" {
			return fn
		}
	}
	if isTrino(engine) {
		if fn := trEffectful(sql); fn != "" {
			return fn
		}
	}
	if isHive(engine) {
		if fn := hiveEffectful(sql); fn != "" {
			return fn
		}
	}
	if isSpanner(engine) {
		if fn := spEffectful(sql); fn != "" {
			return fn
		}
	}
	if isBigQuery(engine) {
		if fn := bqEffectful(sql); fn != "" {
			return fn
		}
	}
	if isDatabricks(engine) {
		if fn := dbxEffectful(sql); fn != "" {
			return fn
		}
	}
	return EffectfulCall(sql)
}
