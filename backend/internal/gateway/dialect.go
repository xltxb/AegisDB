package gateway

import (
	"strings"

	"aegisdb/pkg/sqlutil"
)

// A Dialect teaches the risk engine how to read one family of command language.
//
// Every layer of the gate — capability matrix, high-risk dictionary, strict-mode
// full-scope guard, read/write routing — is expressed in terms of a VERB and a
// CAPABILITY. Those concepts are universal; extracting them is not. SQL yields
// them from a leading keyword, MongoDB from a method chain, and applying the SQL
// rules to a Mongo command produces nonsense with a dangerous bias: `ParseVerb`
// finds the leading word "db", an unrecognised verb maps to the READ capability,
// and `db.orders.drop()` is judged a harmless query.
//
// So the extraction is pluggable and the policy is not: whatever the dialect,
// the verdict still comes from the same three layers.
type Dialect interface {
	// Name identifies the dialect ("sql", "mongo").
	Name() string
	// Split separates a pasted batch into individually-judged commands.
	Split(cmd string) []string
	// Verb returns the canonical operation in upper case, or "" when none can be
	// read. A command built from several operations resolves to its most
	// dangerous one.
	Verb(cmd string) string
	// Capability maps a verb onto a capability-matrix dimension
	// (select|write|ddl|grant).
	Capability(verb string) string
	// IsRead reports a non-mutating command, for execution routing and audit
	// classification.
	IsRead(cmd string) bool
	// UnscopedMutation reports a write that matches every document/row — the
	// thing strict mode exists to catch.
	UnscopedMutation(cmd string) bool
}

// DialectFor picks the dialect for an engine label. Anything that is not
// recognised as MongoDB keeps the SQL dialect, so this is purely additive.
func DialectFor(engine string) Dialect {
	switch engineFamily(engine) {
	case familyMongo:
		return mongoDialect{}
	case familyRedis:
		return redisDialect{}
	case familyES:
		return esDialect{}
	case familyDynamo:
		return dynamoDialect{}
	case familyCassandra:
		return cqlDialect{}
	case familyCosmos:
		return cosmosDialect{}
	case familyMSSQL:
		return tsqlDialect{}
	case familyClickHouse:
		return chDialect{}
	case familySnowflake:
		return sfDialect{}
	case familyTrino:
		return trDialect{}
	case familyHive:
		return hiveDialect{}
	case familySpanner:
		return spDialect{}
	case familyBigQuery:
		return bqDialect{}
	case familyDatabricks:
		return dbxDialect{}
	}
	return sqlDialect{}
}

// ---------------------------------------------------------------- SQL

// sqlDialect is the original behaviour, unchanged, expressed through the
// interface so SQL and MongoDB are judged by the same engine code.
type sqlDialect struct{}

func (sqlDialect) Name() string                   { return "sql" }
func (sqlDialect) Split(cmd string) []string      { return sqlutil.SplitStatements(cmd) }
func (sqlDialect) Verb(cmd string) string         { return ParseVerb(cmd) }
func (sqlDialect) Capability(verb string) string  { return MapVerbToCapability(verb) }
func (sqlDialect) IsRead(cmd string) bool         { return IsRead(cmd) }
func (sqlDialect) UnscopedMutation(c string) bool { return NoWhere(c) }

// ---------------------------------------------------------------- MongoDB

type mongoDialect struct{}

func (mongoDialect) Name() string { return "mongo" }

// mongoCapability maps a method to a capability dimension. Anything absent is
// deliberately NOT a read — see Capability.
var mongoCapability = map[string]string{
	// reads
	"FIND": "select", "FINDONE": "select", "AGGREGATE": "select", "COUNT": "select",
	"COUNTDOCUMENTS": "select", "ESTIMATEDDOCUMENTCOUNT": "select", "DISTINCT": "select",
	"EXPLAIN": "select", "STATS": "select", "GETINDEXES": "select", "LISTINDEXES": "select",
	"LISTCOLLECTIONS": "select", "GETCOLLECTIONNAMES": "select", "SHOW": "select", "USE": "select",
	// 游标续取与只读诊断。getMore 尤其要紧:它是翻页取下一批,判成写就意味着
	// 一个只读用户翻不动自己查询的结果。
	"GETMORE": "select", "LISTDATABASES": "select", "DBSTATS": "select",
	"COLLSTATS": "select", "CURRENTOP": "select", "WATCH": "select",
	// writes
	"INSERT": "write", "INSERTONE": "write", "INSERTMANY": "write",
	"UPDATE": "write", "UPDATEONE": "write", "UPDATEMANY": "write", "REPLACEONE": "write",
	"DELETE": "write", "DELETEONE": "write", "DELETEMANY": "write", "REMOVE": "write",
	"SAVE": "write", "BULKWRITE": "write", "FINDANDMODIFY": "write",
	"FINDONEANDUPDATE": "write", "FINDONEANDDELETE": "write", "FINDONEANDREPLACE": "write",
	// structure
	"DROP": "ddl", "DROPDATABASE": "ddl", "CREATECOLLECTION": "ddl", "CREATEVIEW": "ddl",
	"CREATEINDEX": "ddl", "CREATEINDEXES": "ddl", "DROPINDEX": "ddl", "DROPINDEXES": "ddl",
	"RENAMECOLLECTION": "ddl", "CONVERTTOCAPPED": "ddl", "REINDEX": "ddl", "COMPACT": "ddl",
	"SHARDCOLLECTION": "ddl", "DROPINDEXNAME": "ddl",
	// privileges
	"CREATEUSER": "grant", "DROPUSER": "grant", "UPDATEUSER": "grant",
	"GRANTROLESTOUSER": "grant", "REVOKEROLESFROMUSER": "grant",
	"CREATEROLE": "grant", "DROPROLE": "grant", "GRANTPRIVILEGESTOROLE": "grant",
	// navigation helpers — they perform nothing on their own, so they must not
	// raise the verdict of the chain they appear in
	"GETCOLLECTION": "select", "GETSIBLINGDB": "select", "GETDB": "select",
	"LIMIT": "select", "SKIP": "select", "SORT": "select", "PRETTY": "select",
	"TOARRAY": "select", "HINT": "select", "PROJECT": "select",
	"PROJECTION": "select", "BATCHSIZE": "select", "MAXTIMEMS": "select", "COMMENT": "select",
	"ALLOWDISKUSE": "select", "COLLATION": "select", "GETNAME": "select",
	// 数据库命令里的只读诊断(runCommand,#257)
	"BUILDINFO": "select", "PING": "select", "HELLO": "select", "ISMASTER": "select", "SERVERSTATUS": "select",
	"CONNECTIONSTATUS": "select", "HOSTINFO": "select", "USERSINFO": "select", "ROLESINFO": "select",
	// 把聚合结果写进集合($out / $merge)、停别人的操作、服务器端 JavaScript 的 mapReduce
	"AGGREGATE OUT": "write", "KILLOP": "write", "KILLCURSORS": "write", "MAPREDUCE": "write",
	"COLLMOD":    "ddl",
	"UPDATEROLE": "grant", "REVOKEPRIVILEGESFROMROLE": "grant", "GRANTROLESTOROLE": "grant", "REVOKEROLESFROMROLE": "grant",
	"DROPALLUSERSFROMDATABASE": "grant", "DROPALLROLESFROMDATABASE": "grant",
}

// mongoRank orders capabilities by how much gating they demand, so a chain is
// judged by its most dangerous link rather than by whichever method came first:
// `db.getCollection("orders").drop()` opens with a lookup helper.
var mongoRank = map[string]int{"select": 0, "write": 1, "grant": 2, "ddl": 3}

// Verb 看解析结果(mongo_parse.go):解析不了的命令读不出动词(最严)。一条调用链按最严的一环。
func (m mongoDialect) Verb(cmd string) string {
	c, err := mongoParse(cmd)
	if err != nil {
		return ""
	}
	return mongoVerbOf(c)
}

func (mongoDialect) Capability(verb string) string {
	if c, ok := mongoCapability[strings.ToUpper(strings.TrimSpace(verb))]; ok {
		return c
	}
	// Unknown method: gate it as a write at least. Mapping it to the read
	// dimension is the exact failure this dialect prevents.
	return "write"
}

// KnownVerb:方法表里有这个动词(#446)。
func (mongoDialect) KnownVerb(verb string) bool {
	_, ok := mongoCapability[strings.ToUpper(strings.TrimSpace(verb))]
	return ok
}

func (m mongoDialect) IsRead(cmd string) bool {
	v := m.Verb(cmd)
	if v == "" {
		return false
	}
	return m.Capability(v) == "select"
}

// UnscopedMutation:无条件的多文档写(deleteMany({})、updateMany({}, …)、runCommand 里 q 为空的多文档写),
// 相当于不带 WHERE 的 DELETE / UPDATE(mongo_judge.go)。
func (mongoDialect) UnscopedMutation(cmd string) bool {
	c, err := mongoParse(cmd)
	return err == nil && mongoUnscoped(c)
}

// mongoDialect.Split 把粘贴的多条命令按顶层的 `;` 与换行分开;字符串、注释、括号里的不算。下一行以 `.`
// 开头(mongosh 常见的链式换行写法)时接着上一条。
// mongoRegexStart:已写出的内容停在"值"的位置上(冒号、逗号、左括号之后),这里出现的 / 是正则字面量的开头。
func mongoRegexStart(written string) bool {
	t := strings.TrimRight(written, " \t\r\n")
	if t == "" {
		return false
	}
	return strings.IndexByte(":,([{=!&|?", t[len(t)-1]) >= 0
}

func (mongoDialect) Split(cmd string) []string {
	var out []string
	var b strings.Builder
	depth := 0
	flush := func() {
		if s := strings.TrimSpace(b.String()); s != "" {
			out = append(out, s)
		}
		b.Reset()
	}
	// continues:换行之后下一个有效字符是 `.`,或这一行以 `.` / `,` 结尾
	continues := func(i int) bool {
		if t := strings.TrimRight(b.String(), " \t\r"); strings.HasSuffix(t, ".") || strings.HasSuffix(t, ",") {
			return true
		}
		rest := strings.TrimLeft(cmd[i+1:], " \t\r\n")
		return strings.HasPrefix(rest, ".")
	}
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			j := i + 1
			for j < len(cmd) && cmd[j] != c && cmd[j] != '\n' {
				if cmd[j] == '\\' {
					j++
				}
				j++
			}
			j = min(j+1, len(cmd))
			b.WriteString(cmd[i:j])
			i = j - 1
		case c == '/' && mongoRegexStart(b.String()) && i+1 < len(cmd) && cmd[i+1] != '/' && cmd[i+1] != '*':
			// 正则字面量(值的位置上以 / 开头,与 mongoParse 一致):原样照抄到结束的 /,里面的 // 不是注释(#426)
			j, inClass := i+1, false
			for j < len(cmd) && cmd[j] != '\n' {
				if cmd[j] == '\\' {
					j += 2
					continue
				}
				if cmd[j] == '[' {
					inClass = true
				} else if cmd[j] == ']' {
					inClass = false
				} else if cmd[j] == '/' && !inClass {
					break
				}
				j++
			}
			j = min(j+1, len(cmd))
			b.WriteString(cmd[i:j])
			i = j - 1
		case c == '/' && i+1 < len(cmd) && cmd[i+1] == '/':
			j := strings.IndexByte(cmd[i:], '\n')
			if j < 0 {
				j = len(cmd) - i
			}
			i += j - 1 // 换行留给下一轮
		case c == '/' && i+1 < len(cmd) && cmd[i+1] == '*':
			j := strings.Index(cmd[i+2:], "*/")
			if j < 0 {
				i = len(cmd)
			} else {
				i += j + 3
			}
			b.WriteByte(' ')
		case c == '{' || c == '[' || c == '(':
			depth++
			b.WriteByte(c)
		case c == '}' || c == ']' || c == ')':
			if depth > 0 {
				depth--
			}
			b.WriteByte(c)
		case c == ';' && depth == 0:
			flush()
		case c == '\n':
			if depth == 0 && !continues(i) {
				flush()
			} else {
				b.WriteByte(' ')
			}
		default:
			b.WriteByte(c)
		}
	}
	flush()
	return out
}
