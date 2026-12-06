package gateway

// BigQuery 的判定方言(#253,ADR 0040),GoogleSQL。拿到的是 bigquery_split.go 拆开、剥掉控制结构之后的一条语句。
//
// 与通用读法不同的地方:
//
//   - FROM 开头(管道语法)是查询;ASSERT 只读。
//   - 脚本:DECLARE、SET(脚本变量、@@ 系统变量,只在这个作业里有效)、RAISE、RETURN、BREAK 这类控制语句
//     本身不读不写,按读;END IF / END LOOP 剥成 END,也按读。BEGIN [TRANSACTION] 开事务,COMMIT / ROLLBACK 按通用读法。
//   - EXECUTE IMMEDIATE 后面紧跟字符串的,字符串里的语句另外拆开判(bigquery_split.go),这一条本身按读;
//     后面不是字符串的(变量、拼接、FORMAT)读不出要执行什么,按读不出动词处理(最严)。
//   - CREATE TEMP FUNCTION 只在这个作业里有效(查询里常用),按读;别的 CREATE 是 DDL。
//   - 行级访问策略(CREATE / DROP ROW ACCESS POLICY)管授权。
//   - LOAD DATA、TRUNCATE、MERGE 按写;CALL 存储过程按通用读法(读不出就按写)。
//   - 写文件,一律禁止:EXPORT DATA(把查询结果写到 Cloud Storage 等)、EXPORT MODEL。
//   - 越出这次查询的,一律高危、需审批(BigQueryHighRisk):调用外部模型的 ML / AI 函数、EXTERNAL_QUERY
//     (到 Cloud SQL / Spanner 执行)、OBJ 函数(签发对象存储的访问地址、读对象元数据);LOAD DATA 与外部表
//     (读库外的存储)、WITH CONNECTION(远程函数、远程模型、BigLake 表);购买 / 改动容量与预留;
//     改项目、组织的默认设置。
//   - DELETE / UPDATE 必须带 WHERE(全表要写 WHERE TRUE),通用的无 WHERE / 恒真条件判断照常适用。

import (
	"regexp"
	"strings"
)

type bqDialect struct{}

func (bqDialect) Name() string              { return "bigquery" }
func (bqDialect) Split(cmd string) []string { return bqJudgeUnits(cmd) }

// Verb:逐条取最严的。有文本却读不出动词的一条,按读不出返回 ""。
func (d bqDialect) Verb(cmd string) string {
	best, rank := "", -1
	for _, u := range bqJudgeUnits(cmd) {
		v := bqVerb(u)
		if v == "" || !isCHWordStart(v) {
			return ""
		}
		if r := chCapRank[d.Capability(v)]; r > rank {
			best, rank = v, r
		}
	}
	return best
}

func (d bqDialect) IsRead(cmd string) bool { return d.Capability(d.Verb(cmd)) == "select" }

func (bqDialect) UnscopedMutation(cmd string) bool {
	for _, u := range bqJudgeUnits(cmd) {
		if NoWhere(u) {
			return true
		}
	}
	return false
}

// bqCapability:BigQuery 自己的语句。其余按通用映射。
var bqCapability = map[string]string{
	// 脚本:变量、控制流本身不读不写(块里的语句各自另判)
	"DECLARE": "select", "SET": "select", "END": "select", "RAISE": "select", "RETURN": "select",
	"BREAK": "select", "LEAVE": "select", "CONTINUE": "select", "ITERATE": "select", "ASSERT": "select",
	"EXECUTE IMMEDIATE":    "select", // 只有后面紧跟字符串时才给这个动词:字符串里的语句另判
	"CREATE TEMP FUNCTION": "select",
	// 改数据
	"LOAD": "write", "TRUNCATE": "write", "MERGE": "write", "CALL": "write",
	// 开事务(块里的写各自另判;单独下发服务器会拒绝)
	"BEGIN": "write",
	// 恢复删掉的数据集
	"UNDROP": "ddl",
	// 行级访问策略
	"CREATE ACCESS": "grant", "DROP ACCESS": "grant",
	// 写文件:另有规则禁止(bqWritesFile)
	"EXPORT": "write",
}

func (bqDialect) Capability(verb string) string {
	if c, ok := bqCapability[verb]; ok {
		return c
	}
	return MapVerbToCapability(verb)
}

var (
	bqRowPolicyRe   = regexp.MustCompile(`(?is)^\s*(CREATE|DROP)\s+(?:OR\s+REPLACE\s+)?(?:ALL\s+)?ROW\s+ACCESS\s+POLIC(?:Y|IES)\b`)
	bqTempFuncRe    = regexp.MustCompile(`(?is)^\s*CREATE\s+(?:OR\s+REPLACE\s+)?TEMP(?:ORARY)?\s+(?:AGGREGATE\s+|TABLE\s+)?FUNCTION\b`)
	bqImmediateLitR = regexp.MustCompile(`(?is)^\s*EXECUTE\s+IMMEDIATE\s+'[^']*'\s*(?:$|INTO\b|USING\b)`)
	bqDMLRe         = regexp.MustCompile(`(?is)^\s*(INSERT|UPDATE|DELETE|MERGE|TRUNCATE)\b`)
)

// bqExplain:EXPLAIN [ANALYZE] 后面那条语句;不是 EXPLAIN 时 ok = false。BigQuery 没有 EXPLAIN,网关自己实现。
func bqExplain(s string) (inner string, analyze, ok bool) { return spExplain(s) }

// bqVerb:一条判定单元的动词。EXPLAIN 给出里面那条的动词。
func bqVerb(stmt string) string {
	s := strings.TrimSpace(stmt)
	if inner, _, ok := bqExplain(s); ok {
		if inner == "" {
			return "EXPLAIN"
		}
		return bqVerb(inner)
	}
	if m := bqRowPolicyRe.FindStringSubmatch(s); m != nil {
		return strings.ToUpper(m[1]) + " ACCESS"
	}
	if bqTempFuncRe.MatchString(s) && !strings.Contains(strings.ToUpper(s), "REMOTE") {
		return "CREATE TEMP FUNCTION"
	}
	lead := strings.ToUpper(firstWord(s))
	switch lead {
	case "FROM":
		return "SELECT"
	case "SELECT", "WITH":
		return ParseVerb(s)
	case "EXECUTE":
		if bqImmediateLitR.MatchString(s) {
			return "EXECUTE IMMEDIATE"
		}
		return "" // 动态语句:读不出要执行什么
	}
	if strings.HasPrefix(s, "(") {
		return ParseVerb(s)
	}
	return lead
}

// bqUnitRead:一条判定单元按自己的动词只是读。读不出动词的不算。
func bqUnitRead(u string) bool {
	v := bqVerb(u)
	return v != "" && bqDialect{}.Capability(v) == "select"
}

var (
	// 调用库外的模型 / 服务:ML 里调用(或可能调用)远程模型的函数、AI 函数、EXTERNAL_QUERY、OBJ 函数
	bqEffectfulFnRe = regexp.MustCompile(`(?i)(?:^|[^\w.])((?:SAFE\s*\.\s*)?(?:ML\s*\.\s*(?:PREDICT|GENERATE_\w+|TRANSLATE|UNDERSTAND_TEXT|PROCESS_DOCUMENT|TRANSCRIBE|ANNOTATE_IMAGE)|AI\s*\.\s*\w+|OBJ\s*\.\s*\w+|EXTERNAL_QUERY))\s*\(`)

	bqLoadDataRe      = regexp.MustCompile(`(?is)^\s*LOAD\s+DATA\b`)
	bqExternalRe      = regexp.MustCompile(`(?is)^\s*CREATE\s+(?:OR\s+REPLACE\s+)?(?:TEMP(?:ORARY)?\s+)?EXTERNAL\s+(TABLE|SCHEMA)\b`)
	bqConnectionRe    = regexp.MustCompile(`(?is)^\s*(?:CREATE|ALTER)\b.*\bWITH\s+CONNECTION\b`)
	bqRemoteRe        = regexp.MustCompile(`(?is)^\s*CREATE\b.*\bREMOTE\b`)
	bqCapacityRe      = regexp.MustCompile(`(?is)^\s*(?:CREATE|ALTER|DROP)\s+(?:OR\s+REPLACE\s+)?(CAPACITY|RESERVATION|ASSIGNMENT)\b`)
	bqProjectOptionRe = regexp.MustCompile(`(?is)^\s*ALTER\s+(PROJECT|ORGANIZATION)\b`)
	bqWritesFileRe    = regexp.MustCompile(`(?is)^\s*EXPORT\s+(DATA|MODEL)\b`)
)

// bqEffectful:语句里调用库外的模型 / 服务(大写名字;"" 表示没有)。
func bqEffectful(stmt string) string {
	for _, u := range bqJudgeUnits(stmt) {
		if m := bqEffectfulFnRe.FindStringSubmatch(sfText(u)); m != nil {
			return strings.ToUpper(strings.Join(strings.Fields(strings.ReplaceAll(m[1], ".", " . ")), ""))
		}
	}
	return ""
}

// bqWritesFile:把数据或模型写到库外(EXPORT DATA、EXPORT MODEL)。
func bqWritesFile(stmt string) bool {
	for _, u := range bqJudgeUnits(stmt) {
		if bqWritesFileRe.MatchString(u) {
			return true
		}
	}
	return false
}

// BigQueryHighRisk 返回 BigQuery 上越出这次查询的操作(大写;"" 表示没有)。
func BigQueryHighRisk(stmt string) string {
	if fn := bqEffectful(stmt); fn != "" {
		return fn
	}
	for _, u := range bqJudgeUnits(stmt) {
		switch {
		case bqLoadDataRe.MatchString(u):
			return "LOAD DATA"
		case bqExternalRe.MatchString(u):
			return "CREATE EXTERNAL " + strings.ToUpper(bqExternalRe.FindStringSubmatch(u)[1])
		case bqConnectionRe.MatchString(u):
			return "WITH CONNECTION"
		case bqRemoteRe.MatchString(u) && !bqTempFuncRe.MatchString(u):
			return "CREATE … REMOTE"
		case bqCapacityRe.MatchString(u):
			return strings.ToUpper(bqCapacityRe.FindStringSubmatch(u)[1])
		case bqProjectOptionRe.MatchString(u):
			return "ALTER " + strings.ToUpper(bqProjectOptionRe.FindStringSubmatch(u)[1])
		}
	}
	return ""
}

// bqIsDML:改数据的语句。
func bqIsDML(norm string) bool { return bqDMLRe.MatchString(norm) }
