package gateway

// T-SQL 的判定方言(#241,ADR 0034)。拆分见 mssql_split.go:到这里的是一条语句、规范化之后的文本
// (没有注释,方括号换成了双引号或裸名)。整段脚本、一个批次也可能被传进来(导出、发布单逐条判的
// 是批次),Verb 取其中最危险的一条。

import (
	"regexp"
	"strings"
)

type tsqlDialect struct{}

func (tsqlDialect) Name() string                   { return "tsql" }
func (tsqlDialect) Split(cmd string) []string      { return mssqlJudgeUnits(cmd) }
func (tsqlDialect) UnscopedMutation(c string) bool { return NoWhere(c) }

// Verb:一条语句的动词(T-SQL 里要连着第二个词才看得出是哪一件事的,返回两个词)。多条语句时取能力
// 最严的那条。
func (d tsqlDialect) Verb(cmd string) string {
	units := mssqlJudgeUnits(cmd)
	if len(units) == 0 {
		return ""
	}
	best, bestRank := "", -1
	for _, u := range units {
		v := tsqlVerb(u)
		r := tsqlRank[d.Capability(v)]
		if v == "" && hasCommandText(u) {
			r = tsqlRank["unknown"]
		}
		if r > bestRank {
			best, bestRank = v, r
		}
	}
	return best
}

var tsqlRank = map[string]int{"select": 0, "write": 1, "ddl": 2, "grant": 3, "unknown": 4}

func (tsqlDialect) Capability(verb string) string {
	v := strings.ToUpper(strings.TrimSpace(verb))
	if c, ok := tsqlCapability[v]; ok {
		return c
	}
	switch p := strings.ToLower(v); { // EXEC 系统存储过程(见 tsqlVerb)
	case tsqlSecurityProcs[p]:
		return "grant"
	case tsqlReadProcs[p]:
		return "select"
	}
	return MapVerbToCapability(v)
}

func (d tsqlDialect) IsRead(cmd string) bool {
	units := mssqlJudgeUnits(cmd)
	if len(units) == 0 {
		return false
	}
	for _, u := range units {
		v := tsqlVerb(u)
		if v == "" || d.Capability(v) != "select" {
			return false
		}
	}
	return true
}

// tsqlCapability:T-SQL 自己的语句。其余照共用的 MapVerbToCapability(EXEC、BULK、DBCC、KILL、
// BACKUP 这些认不出的按 write)。
var tsqlCapability = map[string]string{
	// 流程控制、变量、游标、输出:自己不读也不写,里面的语句各自判
	"BEGIN": "select", "END": "select", "IF": "select", "ELSE": "select", "WHILE": "select",
	"BREAK": "select", "CONTINUE": "select", "RETURN": "select", "GOTO": "select", "PRINT": "select",
	"DECLARE": "select", "THROW": "select", "RAISERROR": "select", "OPEN": "select", "CLOSE": "select",
	"DEALLOCATE": "select", "WAITFOR": "select", "REVERT": "select", "SAVE": "select",
	"READTEXT": "select",
	// 显式事务:只读用户开不了(与别的引擎的 BEGIN / START 一致,见 readonly_guard.go 文件头)
	"BEGIN TRAN": "write", "BEGIN DIALOG": "write", "END CONVERSATION": "write",
	"WAITFOR RECEIVE": "write", "SEND": "write", "RECEIVE": "write",
	"WRITETEXT": "write", "UPDATETEXT": "write", "CHECKPOINT": "write",
	// SELECT … INTO 新表:建表
	"SELECT INTO": "ddl", "RESTORE": "ddl", "ENABLE": "ddl", "DISABLE": "ddl", "SHUTDOWN": "ddl",
	// 授权与换身份
	"DENY": "grant", "EXECUTE AS": "grant", "SETUSER": "grant", "ALTER ROLE": "grant",
	"ALTER AUTHORIZATION": "grant",
}

// tsqlSecurityProcs:改权限、加成员、建登录的系统存储过程。EXEC 它们与 GRANT 同级。
var tsqlSecurityProcs = map[string]bool{
	"sp_addrolemember": true, "sp_droprolemember": true, "sp_addsrvrolemember": true,
	"sp_dropsrvrolemember": true, "sp_addlogin": true, "sp_droplogin": true, "sp_adduser": true,
	"sp_dropuser": true, "sp_grantdbaccess": true, "sp_revokedbaccess": true, "sp_grantlogin": true,
	"sp_revokelogin": true, "sp_denylogin": true, "sp_password": true, "sp_addrole": true,
	"sp_droprole": true, "sp_change_users_login": true, "sp_changedbowner": true,
	"sp_addapprole": true, "sp_setapprole": true,
}

// tsqlReadProcs:只查看目录与会话的系统存储过程(查表结构、看源码、看会话)。EXEC 它们与 SELECT 同级。
// 带参数就会改东西的(sp_spaceused @updateusage)不在里面。
var tsqlReadProcs = map[string]bool{
	"sp_help": true, "sp_helptext": true, "sp_helpindex": true, "sp_helpconstraint": true,
	"sp_columns": true, "sp_tables": true, "sp_pkeys": true, "sp_fkeys": true, "sp_who": true,
	"sp_who2": true, "sp_helpdb": true, "sp_stored_procedures": true, "sp_databases": true,
	"sp_helpuser": true, "sp_helprole": true, "sp_helprotect": true, "sp_server_info": true,
	"sp_describe_first_result_set": true, "sp_sproc_columns": true, "sp_statistics": true,
}

// tsqlVerb:一条规范化后的语句的动词。
func tsqlVerb(unit string) string {
	v := ParseVerb(unit)
	_, toks := tsqlNormalize(unit)
	var words []string
	for _, t := range toks {
		if t.word == "" {
			break
		}
		words = append(words, t.word)
		if len(words) == 4 {
			break
		}
	}
	w := func(i int) string {
		if i < len(words) {
			return words[i]
		}
		return ""
	}
	lead := w(0)
	switch {
	case lead == "BEGIN" && (w(1) == "TRAN" || w(1) == "TRANSACTION" || w(1) == "DISTRIBUTED"):
		return "BEGIN TRAN"
	case lead == "BEGIN" && (w(1) == "DIALOG" || w(1) == "CONVERSATION"):
		return "BEGIN DIALOG"
	case lead == "END" && w(1) == "CONVERSATION":
		return "END CONVERSATION"
	case lead == "WAITFOR" && len(toks) > 1 && toks[1].punct == '(':
		return "WAITFOR RECEIVE"
	case (lead == "EXEC" || lead == "EXECUTE") && w(1) == "AS":
		return "EXECUTE AS"
	case lead == "EXEC" || lead == "EXECUTE":
		// 只看目录的系统过程要么不写 schema,要么写 sys:dbo.sp_help 是别人建的同名过程,里面什么都能做
		p, schema := tsqlProcName(toks)
		if tsqlSecurityProcs[p] || (tsqlReadProcs[p] && (schema == "" || schema == "sys")) {
			return strings.ToUpper(p)
		}
	case lead == "ALTER" && (w(1) == "ROLE" || w(1) == "AUTHORIZATION" || (w(1) == "SERVER" && w(2) == "ROLE")):
		if w(1) == "AUTHORIZATION" {
			return "ALTER AUTHORIZATION"
		}
		return "ALTER ROLE"
	}
	if v == "SELECT" && selectIntoTable(toks) {
		return "SELECT INTO"
	}
	return v
}

// tsqlProcName:EXEC 后面的过程名(小写),以及它前面的 schema(小写;没写为空)。EXEC @rc = p 与
// master..p 也认。
func tsqlProcName(toks []tsqlTok) (name, schema string) {
	i := 1
	if i+1 < len(toks) && strings.HasPrefix(toks[i].word, "@") && toks[i+1].punct == '=' {
		i += 2
	}
	var parts []string
	dots := 0
	for ; i < len(toks); i++ {
		t := toks[i]
		if t.punct == '.' {
			dots++
			if dots > len(parts) {
				parts = append(parts, "") // master..p:schema 没写
			}
			continue
		}
		if t.word == "" || len(parts) > dots {
			break
		}
		parts = append(parts, strings.ToLower(t.word))
	}
	if len(parts) == 0 {
		return "", ""
	}
	name = parts[len(parts)-1]
	if len(parts) >= 2 {
		schema = parts[len(parts)-2]
	}
	return name, schema
}

// selectIntoTable:SELECT 列 INTO 表 FROM …(括号外的 INTO)。
func selectIntoTable(toks []tsqlTok) bool {
	depth := 0
	for _, t := range toks {
		switch {
		case t.punct == '(':
			depth++
		case t.punct == ')':
			if depth > 0 {
				depth--
			}
		case t.word == "INTO" && depth == 0:
			return true
		}
	}
	return false
}

// tsqlHighRiskRe:SQL Server 上一调用就越出数据库的东西 —— 执行操作系统命令、OLE 自动化、改注册表、
// 改实例配置、读写服务器文件(OPENROWSET(BULK …)、BULK INSERT)、经链接服务器把语句交给别的库、
// 装 CLR 程序集、停实例、发邮件、起作业。判高危:至少要审批,不管字典怎么配。
var tsqlHighRiskRe = regexp.MustCompile(`(?i)(?:^|[^\pL\pN_@#$])(` +
	`xp_cmdshell|xp_regwrite|xp_regdeletekey|xp_regdeletevalue|xp_instance_regwrite|xp_dirtree|xp_fileexist|` +
	`sp_oacreate|sp_oamethod|sp_oasetproperty|sp_configure|sp_addextendedproc|sp_addlinkedserver|` +
	`sp_send_dbmail|sp_start_job|sp_add_job|openrowset|opendatasource|openquery|` +
	`bulk\s+insert|reconfigure|shutdown|create\s+assembly|alter\s+assembly)(?:[^\pL\pN_@#$]|$)`)

// TSQLHighRisk 返回语句里的 SQL Server 高危操作(大写;"" 表示没有)。字符串里的不算。
func TSQLHighRisk(unit string) string {
	texts := []string{strings.ReplaceAll(blankStringLiterals(unit), `"`, " ")}
	// EXEC('…')、sp_executesql N'…':字符串就是要执行的语句
	if dynamicExecRe.MatchString(blankQuoted(unit)) {
		texts = append(texts, quotedContents(unit))
	}
	for _, text := range texts {
		if m := tsqlHighRiskRe.FindStringSubmatch(text); m != nil {
			return strings.ToUpper(strings.Join(strings.Fields(m[1]), " "))
		}
	}
	return ""
}

// mssqlWritesFileRe:BACKUP … TO DISK / URL / TAPE / FILE 在服务器上写文件(路径由语句指定,以 SQL Server
// 服务账号的身份写)。与 INTO OUTFILE 同样禁止。
var mssqlWritesFileRe = regexp.MustCompile(`(?is)^\s*backup\b.*\bto\s+(disk|url|tape|file)\b`)

// tsqlLockHintRe:加锁的表提示。导出是一条长时间的读,带着它们就是在生产库上长时间持锁。
var tsqlLockHintRe = regexp.MustCompile(`(?i)\b(UPDLOCK|XLOCK|TABLOCKX|TABLOCK|HOLDLOCK|SERIALIZABLE|REPEATABLEREAD|PAGLOCK)\b`)
