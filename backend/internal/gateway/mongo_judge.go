package gateway

// MongoDB 的判定(#257,ADR 0042):方法名 + 关键参数。看的是 mongo_parse.go 的解析结果 —— Runner 执行的
// 也是它,判定看到的就是要执行的。
//
//   - 解析不了的命令:读不出动词(最严)。Runner 也不执行它。
//   - 一条调用链按最严的那一环判:db.getCollection("t").drop() 是 DDL,find().limit() 仍是读。
//   - aggregate 里有 $out / $merge 阶段:写(把结果写进集合)。
//   - runCommand / adminCommand 按命令名(文档的第一个键)判;认不出的命令读不出动词(最严),并且高危。
//   - 无条件的多文档写:deleteMany({}) / updateMany({}, …) / remove({}),以及 runCommand 里 q 为空的
//     多文档 delete / update,按无 WHERE 从严。
//   - 高危(mongoHighRisk):服务器端 JavaScript($where、$function、$accumulator、mapReduce)、
//     dropDatabase、认不出的数据库命令、改服务器的管理命令。
//   - 高危字典:把操作对应成 SQL 的词(drop → DROP,deleteMany → DELETE,renameCollection → RENAME,
//     collMod → ALTER,授权 → GRANT / REVOKE)再交给字典匹配,DBA 配的字典对 MongoDB 同样生效。

import (
	"regexp"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// mongoCommandCap:runCommand 的命令名(小写)→ 动词。没有的按读不出处理。
var mongoCommandVerb = map[string]string{
	"find": "FIND", "aggregate": "AGGREGATE", "count": "COUNT", "distinct": "DISTINCT", "getmore": "GETMORE",
	"listcollections": "LISTCOLLECTIONS", "listindexes": "LISTINDEXES", "listdatabases": "LISTDATABASES",
	"dbstats": "DBSTATS", "collstats": "COLLSTATS", "buildinfo": "BUILDINFO", "ping": "PING", "hello": "HELLO",
	"ismaster": "ISMASTER", "serverstatus": "SERVERSTATUS", "connectionstatus": "CONNECTIONSTATUS",
	"explain": "EXPLAIN", "currentop": "CURRENTOP", "hostinfo": "HOSTINFO", "usersinfo": "USERSINFO", "rolesinfo": "ROLESINFO",
	"insert": "INSERT", "update": "UPDATE", "delete": "DELETE", "findandmodify": "FINDANDMODIFY",
	"killop": "KILLOP", "killcursors": "KILLCURSORS",
	"create": "CREATECOLLECTION", "drop": "DROP", "createindexes": "CREATEINDEXES", "dropindexes": "DROPINDEXES",
	"renamecollection": "RENAMECOLLECTION", "collmod": "COLLMOD", "dropdatabase": "DROPDATABASE",
	"converttocapped": "CONVERTTOCAPPED", "compact": "COMPACT",
	"createuser": "CREATEUSER", "dropuser": "DROPUSER", "updateuser": "UPDATEUSER",
	"grantrolestouser": "GRANTROLESTOUSER", "revokerolesfromuser": "REVOKEROLESFROMUSER",
	"createrole": "CREATEROLE", "droprole": "DROPROLE", "updaterole": "UPDATEROLE",
	"grantprivilegestorole": "GRANTPRIVILEGESTOROLE", "revokeprivilegesfromrole": "REVOKEPRIVILEGESFROMROLE",
	"grantrolestorole": "GRANTROLESTOROLE", "revokerolesfromrole": "REVOKEROLESFROMROLE",
	"dropallusersfromdatabase": "DROPALLUSERSFROMDATABASE", "dropallrolesfromdatabase": "DROPALLROLESFROMDATABASE",
}

// mongoDBMethodVerb:库级方法 → 动词。
var mongoDBMethodVerb = map[string]string{
	"getcollectionnames": "LISTCOLLECTIONS", "getcollectioninfos": "LISTCOLLECTIONS", "stats": "DBSTATS",
	"getname": "GETNAME", "version": "BUILDINFO", "serverstatus": "SERVERSTATUS", "hostinfo": "HOSTINFO",
	"createcollection": "CREATECOLLECTION", "createview": "CREATEVIEW", "dropdatabase": "DROPDATABASE",
	"getusers": "USERSINFO", "getroles": "ROLESINFO", "currentop": "CURRENTOP",
	"createuser": "CREATEUSER", "dropuser": "DROPUSER", "updateuser": "UPDATEUSER",
	"grantrolestouser": "GRANTROLESTOUSER", "revokerolesfromuser": "REVOKEROLESFROMUSER",
	"createrole": "CREATEROLE", "droprole": "DROPROLE",
	"killop": "KILLOP",
}

// mongoCommandName:runCommand 参数的命令名(第一个键);参数是字符串时就是命令名(db.runCommand("ping"))。
func mongoCommandName(c mongoCall) (string, bson.D) {
	if s, ok := mongoStrArg(c.Args, 0); ok {
		return s, bson.D{{Key: s, Value: int32(1)}}
	}
	d, ok := mongoDocArg(c.Args, 0)
	if !ok || len(d) == 0 {
		return "", nil
	}
	return d[0].Key, d
}

// mongoHasOut:聚合管道里有把结果写进集合的阶段。
func mongoHasOut(pipeline any) bool {
	a, _ := pipeline.(bson.A)
	for _, st := range a {
		if d, ok := st.(bson.D); ok && len(d) > 0 && (d[0].Key == "$out" || d[0].Key == "$merge") {
			return true
		}
	}
	return false
}

// mongoCallVerb:一次调用的动词。库级调用 db = true。认不出的 runCommand 返回 ""。
func mongoCallVerb(c mongoCall, db bool) string {
	name := strings.ToLower(c.Name)
	if name == "runcommand" || name == "admincommand" {
		cmd, doc := mongoCommandName(c)
		v, ok := mongoCommandVerb[strings.ToLower(cmd)]
		if !ok {
			return ""
		}
		if v == "AGGREGATE" {
			if p, _ := mongoLookup(doc, "pipeline"); mongoHasOut(p) {
				return "AGGREGATE OUT"
			}
		}
		return v
	}
	if db {
		if v, ok := mongoDBMethodVerb[name]; ok {
			return v
		}
		if name == "aggregate" { // db.aggregate([{$currentOp …}])
			if p, _ := mongoArrArg(c.Args, 0); mongoHasOut(p) {
				return "AGGREGATE OUT"
			}
		}
		return strings.ToUpper(c.Name)
	}
	if name == "aggregate" {
		if p, _ := mongoArrArg(c.Args, 0); mongoHasOut(p) {
			return "AGGREGATE OUT"
		}
	}
	return strings.ToUpper(c.Name)
}

// mongoVerbOf:整条命令的动词,按最严的一环。有一环读不出就返回 ""。
func mongoVerbOf(c *mongoCmd) string {
	if c.Shell != "" {
		return strings.ToUpper(c.Shell)
	}
	best, bestRank := "", -1
	for i, call := range c.Calls {
		v := mongoCallVerb(call, c.Coll == "" && i == 0)
		if v == "" {
			return ""
		}
		r, known := mongoRank[mongoCapability[v]]
		if !known {
			return v // 认不出的方法:不当读(按写);Runner 也不执行它
		}
		if r > bestRank {
			best, bestRank = v, r
		}
	}
	return best
}

// mongoEmptyFilter:过滤条件没写或是空对象。
func mongoEmptyFilter(v any) bool {
	if v == nil {
		return true
	}
	d, ok := v.(bson.D)
	if !ok {
		return false
	}
	for _, e := range d {
		if !mongoTrivialTerm(e) {
			return false
		}
	}
	return true
}

// mongoTrivialTerm:过滤条件里一眼看得出恒真的一项(与 SQL 侧把 WHERE 1=1、WHERE true 当无条件的口径一致):
// _id: {$exists: true}、$expr: true / 非零数、$and 里全是恒真项、$or 里有恒真项。认不出的一律不算。
func mongoTrivialTerm(e bson.E) bool {
	switch e.Key {
	case "_id":
		d, ok := e.Value.(bson.D)
		return ok && len(d) == 1 && d[0].Key == "$exists" && mongoTruthy(d[0].Value)
	case "$expr":
		return mongoTruthy(e.Value)
	case "$and", "$or":
		a, ok := e.Value.(bson.A)
		if !ok || len(a) == 0 {
			return false
		}
		hit := false
		for _, x := range a {
			t := mongoEmptyFilter(x)
			if e.Key == "$and" && !t {
				return false
			}
			hit = hit || t
		}
		return hit
	}
	return false
}

func mongoTruthy(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case int32:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	}
	return false
}

// mongoUnscoped:无条件的多文档写。
func mongoUnscoped(c *mongoCmd) bool {
	for i, call := range c.Calls {
		switch strings.ToLower(call.Name) {
		case "deletemany", "updatemany", "remove", "delete":
			if c.Coll != "" || i > 0 {
				var f any
				if len(call.Args) > 0 {
					f = call.Args[0]
				}
				if mongoEmptyFilter(f) {
					return true
				}
			}
		case "update": // 旧写法 update(filter, doc, {multi: true})
			if opt, ok := mongoDocArg(call.Args, 2); ok && len(call.Args) > 0 && mongoEmptyFilter(call.Args[0]) {
				if m, _ := mongoLookup(opt, "multi"); m == true {
					return true
				}
			}
		case "runcommand":
			name, doc := mongoCommandName(call)
			key := "deletes"
			if strings.EqualFold(name, "update") {
				key = "updates"
			} else if !strings.EqualFold(name, "delete") {
				continue
			}
			list, _ := mongoLookup(doc, key)
			arr, _ := list.(bson.A)
			for _, st := range arr {
				d, _ := st.(bson.D)
				q, _ := mongoLookup(d, "q")
				if !mongoEmptyFilter(q) {
					continue
				}
				if key == "deletes" {
					if l, _ := mongoLookup(d, "limit"); l != int32(1) && l != int64(1) && l != float64(1) {
						return true
					}
				} else if m, _ := mongoLookup(d, "multi"); m == true {
					return true
				}
			}
		}
	}
	return false
}

// mongoAdminCmds:改服务器本身、要求审批的管理命令(runCommand 认得,但高危)。
var mongoAdminCmds = map[string]bool{"dropdatabase": true, "killop": true, "dropallusersfromdatabase": true, "dropallrolesfromdatabase": true}

// MongoHighRisk 返回 MongoDB 上的高危操作(""= 没有)。解析不了的命令不在这里管(读不出动词,本来就最严)。
var mongoShowCredRe = regexp.MustCompile(`(?i)["']?showCredentials["']?\s*:\s*(true|1)\b`)

func MongoHighRisk(cmd string) string {
	c, err := mongoParse(cmd)
	if err != nil {
		return ""
	}
	// 带凭据的用户查询(usersInfo / getUsers 的 showCredentials: true)读出 SCRAM 凭据(#434)
	if mongoShowCredRe.MatchString(cmd) {
		return "showCredentials"
	}
	op := ""
	for _, call := range c.Calls {
		name := strings.ToLower(call.Name)
		switch {
		case name == "mapreduce":
			return "mapReduce"
		case name == "dropdatabase" && c.Coll == "":
			return "dropDatabase"
		case name == "killop" && c.Coll == "": // 停掉服务器上的操作(可能是别人的)
			return "killOp"
		case name == "runcommand" || name == "admincommand":
			cn, doc := mongoCommandName(call)
			lc := strings.ToLower(cn)
			// explain 包着的命令(verbosity 为 executionStats 时真的会跑)按里面那条看
			for lc == "explain" && len(doc) > 0 {
				inner, ok := doc[0].Value.(bson.D)
				if !ok || len(inner) == 0 {
					break
				}
				cn, doc, lc = inner[0].Key, inner, strings.ToLower(inner[0].Key)
			}
			if _, known := mongoCommandVerb[lc]; !known || mongoAdminCmds[lc] || lc == "mapreduce" {
				return "runCommand " + cn
			}
		}
		for _, a := range call.Args {
			mongoWalk(a, func(k string, _ any) bool {
				switch k {
				case "$where", "$function", "$accumulator":
					op = k
					return false
				}
				return true
			})
			if op != "" {
				return op
			}
		}
	}
	return ""
}

// mongoDictWord:操作对应的 SQL 词,交给高危字典匹配。
func mongoDictWord(verb string) string {
	switch verb {
	case "DROP", "DROPDATABASE", "DROPINDEX", "DROPINDEXES", "DROPUSER", "DROPROLE", "DROPALLUSERSFROMDATABASE", "DROPALLROLESFROMDATABASE":
		return "DROP"
	case "DELETE", "DELETEONE", "DELETEMANY", "REMOVE", "FINDONEANDDELETE":
		return "DELETE"
	case "RENAMECOLLECTION":
		return "RENAME"
	case "COLLMOD", "CONVERTTOCAPPED":
		return "ALTER"
	case "GRANTROLESTOUSER", "GRANTPRIVILEGESTOROLE", "GRANTROLESTOROLE":
		return "GRANT"
	case "REVOKEROLESFROMUSER", "REVOKEPRIVILEGESFROMROLE", "REVOKEROLESFROMROLE":
		return "REVOKE"
	}
	return ""
}

// mongoDictText:给高危字典扫的文本:每一环操作对应的 SQL 词。
func mongoDictText(cmd string) string {
	c, err := mongoParse(cmd)
	if err != nil {
		return ""
	}
	var words []string
	for i, call := range c.Calls {
		if w := mongoDictWord(mongoCallVerb(call, c.Coll == "" && i == 0)); w != "" {
			words = append(words, w)
		}
	}
	return strings.Join(words, " ")
}

// mongoReadOnlyCmd:只读执行能放行的命令:整条按读,且没有服务器端 JavaScript。
func mongoReadOnlyCmd(c *mongoCmd) bool {
	v := mongoVerbOf(c)
	if v == "" || mongoCapability[v] != "select" {
		return false
	}
	for _, call := range c.Calls {
		bad := false
		for _, a := range call.Args {
			mongoWalk(a, func(k string, _ any) bool {
				if k == "$where" || k == "$function" || k == "$accumulator" {
					bad = true
					return false
				}
				return true
			})
		}
		if bad {
			return false
		}
	}
	return true
}

// mongoReferencedNames:一条 MongoDB 命令可能涉及的集合名(小写):集合本身,以及参数里出现的每个字符串
// ($lookup / $unionWith / $graphLookup 的 from、$out / $merge 的目标……)。不是 MongoDB 命令时为空。
func mongoReferencedNames(cmd string) map[string]bool {
	c, err := mongoParse(cmd)
	if err != nil {
		return nil
	}
	out := map[string]bool{}
	if c.Coll != "" {
		out[strings.ToLower(c.Coll)] = true
	}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			out[strings.ToLower(x)] = true
		case bson.D:
			for _, e := range x {
				walk(e.Value)
			}
		case bson.A:
			for _, e := range x {
				walk(e)
			}
		}
	}
	for _, call := range c.Calls {
		for _, a := range call.Args {
			walk(a)
		}
	}
	return out
}
