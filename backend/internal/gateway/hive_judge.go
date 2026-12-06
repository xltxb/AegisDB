package gateway

// Hive 的判定方言(#249,ADR 0038)。拿到的是 hive_split.go 规范化之后的一条语句。
//
// Hive 管表的数据就是 HDFS / 对象存储上的文件:除了 INSERT / LOAD / DDL,还有几种绕过表、直接动文件
// 或在服务器上跑代码的写法,要单独认出来:
//
//   - 写文件:INSERT OVERWRITE [LOCAL] DIRECTORY、EXPORT TABLE … TO、改文件的 dfs 命令、
//     位置指到 file: 的建表 / 改表。
//   - 越出这次查询:LOAD DATA LOCAL INPATH(读 HiveServer2 主机上的文件)、看文件的 dfs 命令、
//     ADD JAR / FILE / ARCHIVE、COMPILE(服务器上编译代码)、带 USING JAR 的函数、
//     TRANSFORM / MAP / REDUCE … USING '脚本'(在集群上执行外部命令)、
//     reflect / java_method(调任意 Java 静态方法)、in_file(读服务器上的文件)。

import (
	"regexp"
	"strings"
)

type hiveDialect struct{}

func (hiveDialect) Name() string              { return "hive" }
func (hiveDialect) Split(cmd string) []string { return hiveJudgeUnits(cmd) }

// Verb:逐条取最严的。有文本却读不出动词的一条,按读不出返回 "",由 statementCapability 定为 unknown。
func (d hiveDialect) Verb(cmd string) string {
	best, rank := "", -1
	for _, u := range hiveJudgeUnits(cmd) {
		v := hiveVerb(u)
		if v == "" || !isCHWordStart(v) {
			return ""
		}
		if r := chCapRank[d.Capability(v)]; r > rank {
			best, rank = v, r
		}
	}
	return best
}

func (d hiveDialect) IsRead(cmd string) bool { return d.Capability(d.Verb(cmd)) == "select" }

func (hiveDialect) UnscopedMutation(cmd string) bool {
	for _, u := range hiveJudgeUnits(cmd) {
		if NoWhere(u) {
			return true
		}
	}
	return false
}

// hiveCapability:Hive 自己的语句。其余按通用映射。
var hiveCapability = map[string]string{
	// 只看、或只改这个会话的资源清单
	"LIST": "select", "RELOAD": "select", "RESET": "select", "DELETE RESOURCE": "select",
	// 往会话里加 jar / 文件、在服务器上编译代码:按 DDL 管(另有高危)
	"ADD": "ddl", "COMPILE": "ddl", "IMPORT": "ddl",
	// 改数据 / 改分区元数据 / 写统计信息 / 管别人的查询与事务
	"LOAD": "write", "MSCK": "write", "ANALYZE": "write", "EXPORT": "write", "DFS": "write",
	"KILL": "write", "ABORT": "write", "REPL": "write", "LOCK": "write", "UNLOCK": "write",
	// 角色、属主
	"SET ROLE": "grant", "CREATE ACCESS": "grant", "DROP ACCESS": "grant", "ALTER ACCESS": "grant",
}

func (hiveDialect) Capability(verb string) string {
	if c, ok := hiveCapability[verb]; ok {
		return c
	}
	return MapVerbToCapability(verb)
}

var (
	// EXPLAIN 后面的选项词
	hiveExplainRe   = regexp.MustCompile(`(?is)^\s*EXPLAIN\b`)
	hiveExplainOpts = map[string]bool{"EXTENDED": true, "CBO": true, "COST": true, "JOINCOST": true, "AST": true,
		"DEPENDENCY": true, "AUTHORIZATION": true, "LOCKS": true, "VECTORIZATION": true, "ONLY": true, "SUMMARY": true,
		"OPERATOR": true, "EXPRESSION": true, "DETAIL": true, "ANALYZE": true, "FORMATTED": true, "DDL": true,
		"REOPTIMIZATION": true}
	hiveRoleRe       = regexp.MustCompile(`(?is)^\s*(CREATE|DROP)\s+ROLE\b`)
	hiveSetRoleRe    = regexp.MustCompile(`(?is)^\s*SET\s+ROLE\b`)
	hiveSetOwnerRe   = regexp.MustCompile(`(?is)^\s*ALTER\s+.*\bSET\s+OWNER\b`)
	hiveDelResRe     = regexp.MustCompile(`(?is)^\s*DELETE\s+(?:JARS?|FILES?|ARCHIVES?)\b`)
	hiveFromInsertRe = regexp.MustCompile(`(?is)\bINSERT\s+(?:INTO|OVERWRITE)\b`)
)

// hiveVerb:一条规范化语句的动词。EXPLAIN 给出里面那条的动词(只出计划的 EXPLAIN 由 PlanOnly 认出;
// EXPLAIN ANALYZE 会真的执行)。
func hiveVerb(stmt string) string {
	s := strings.TrimSpace(stmt)
	if hiveExplainRe.MatchString(s) {
		rest := strings.TrimSpace(s[len("EXPLAIN"):])
		for {
			w := strings.ToUpper(firstWord(rest))
			if !hiveExplainOpts[w] {
				break
			}
			rest = strings.TrimSpace(rest[len(w):])
		}
		if rest == "" {
			return "EXPLAIN"
		}
		return hiveVerb(rest)
	}
	switch {
	case hiveRoleRe.MatchString(s):
		return strings.ToUpper(hiveRoleRe.FindStringSubmatch(s)[1]) + " ACCESS"
	case hiveSetRoleRe.MatchString(s):
		return "SET ROLE"
	case hiveSetOwnerRe.MatchString(s):
		return "ALTER ACCESS"
	case hiveDelResRe.MatchString(s):
		return "DELETE RESOURCE"
	}
	lead := strings.ToUpper(firstWord(s))
	switch lead {
	case "FROM":
		// FROM src INSERT INTO a SELECT … INSERT OVERWRITE TABLE b SELECT …(多路插入)
		if hiveFromInsertRe.MatchString(s) {
			return "INSERT"
		}
		return "SELECT"
	case "WITH", "SELECT", "(":
		if hiveFromInsertRe.MatchString(s) {
			return "INSERT" // WITH … INSERT INTO / FROM 之后的插入
		}
		return ParseVerb(s)
	case "!":
		return "" // 客户端的 shell 命令:读不出
	}
	if strings.HasPrefix(s, "(") {
		return ParseVerb(s)
	}
	return lead
}

// hiveUnitRead:一条语句按自己的动词只是读。读不出动词的不算。
func hiveUnitRead(u string) bool {
	v := hiveVerb(u)
	return v != "" && hiveDialect{}.Capability(v) == "select"
}

var (
	hiveDirOutRe   = regexp.MustCompile(`(?is)\bINSERT\s+OVERWRITE\s+(?:LOCAL\s+)?DIRECTORY\b`)
	hiveExportRe   = regexp.MustCompile(`(?is)^\s*EXPORT\s+TABLE\b`)
	hiveLocalFSRe  = regexp.MustCompile(`(?is)\b(?:LOCATION|INPATH|DIRECTORY|TO)\s+'\s*file:`)
	hiveDfsRe      = regexp.MustCompile(`(?is)^\s*DFS\s+-?([A-Za-z]+)`)
	hiveLoadLocal  = regexp.MustCompile(`(?is)^\s*LOAD\s+DATA\s+LOCAL\b`)
	hiveAddRe      = regexp.MustCompile(`(?is)^\s*ADD\s+(JARS?|FILES?|ARCHIVES?)\b`)
	hiveUsingJarRe = regexp.MustCompile(`(?is)^\s*CREATE\s+(?:OR\s+REPLACE\s+)?(?:TEMPORARY\s+)?FUNCTION\b.*\bUSING\s+(?:JAR|FILE|ARCHIVE)\b`)
	// TRANSFORM(…) USING '脚本'、MAP … USING、REDUCE … USING
	hiveScriptRe = regexp.MustCompile(`(?is)\b(TRANSFORM|MAP|REDUCE)\b.*\bUSING\s+'`)
	// 调任意 Java 方法、读服务器上的文件
	hiveEffectfulFnRe = regexp.MustCompile(`(?i)\b(reflect2?|java_method|in_file)\s*\(`)
)

// hiveDfsRead:只看不改的 dfs 子命令。
var hiveDfsRead = map[string]bool{"LS": true, "LSR": true, "CAT": true, "TEXT": true, "DU": true, "DUS": true,
	"COUNT": true, "STAT": true, "TEST": true, "TAIL": true, "HEAD": true, "CHECKSUM": true, "DF": true,
	"FIND": true, "GETFACL": true, "GETFATTR": true, "HELP": true, "USAGE": true}

// HiveHighRisk 返回 Hive 上越出这次查询的操作(大写;"" 表示没有)。
func HiveHighRisk(stmt string) string {
	for _, u := range hiveJudgeUnits(stmt) {
		text := sfText(u)
		switch {
		case hiveEffectfulFnRe.MatchString(text):
			return strings.ToUpper(hiveEffectfulFnRe.FindStringSubmatch(text)[1])
		case hiveScriptRe.MatchString(u):
			return strings.ToUpper(hiveScriptRe.FindStringSubmatch(u)[1]) + " … USING"
		case hiveLoadLocal.MatchString(u):
			return "LOAD DATA LOCAL"
		case hiveAddRe.MatchString(u):
			return "ADD " + strings.ToUpper(strings.TrimSuffix(strings.ToUpper(hiveAddRe.FindStringSubmatch(u)[1]), "S"))
		case strings.EqualFold(firstWord(u), "COMPILE"):
			return "COMPILE"
		case hiveUsingJarRe.MatchString(u):
			return "CREATE FUNCTION … USING"
		}
		if m := hiveDfsRe.FindStringSubmatch(u); m != nil && hiveDfsRead[strings.ToUpper(m[1])] {
			return "DFS -" + strings.ToLower(m[1])
		}
	}
	return ""
}

// hiveWritesFile:语句绕过表直接写文件(写目录、导出、改文件的 dfs、位置指到本机磁盘)。
func hiveWritesFile(stmt string) bool {
	for _, u := range hiveJudgeUnits(stmt) {
		if hiveDirOutRe.MatchString(u) || hiveExportRe.MatchString(u) {
			return true
		}
		if m := hiveDfsRe.FindStringSubmatch(u); m != nil && !hiveDfsRead[strings.ToUpper(m[1])] {
			return true
		}
		if strings.EqualFold(firstWord(u), "DFS") && hiveDfsRe.FindStringSubmatch(u) == nil {
			return true // 读不出子命令
		}
		if !hiveUnitRead(u) && hiveLocalFSRe.MatchString(u) {
			return true
		}
	}
	return false
}

// hiveEffectful:读语句里有副作用的调用(大写名字;"" 表示没有):调 Java 方法、读服务器文件、执行外部脚本。
func hiveEffectful(stmt string) string {
	for _, u := range hiveJudgeUnits(stmt) {
		if m := hiveEffectfulFnRe.FindStringSubmatch(sfText(u)); m != nil {
			return strings.ToUpper(m[1])
		}
		if m := hiveScriptRe.FindStringSubmatch(u); m != nil {
			return strings.ToUpper(m[1])
		}
	}
	return ""
}
