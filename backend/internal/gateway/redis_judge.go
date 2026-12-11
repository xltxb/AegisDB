package gateway

// Redis 的命令解析与判定(#259,ADR 0043)。
//
// 命令照 redis-cli 的写法:一行一条,空白分开参数;双引号里认 \n \r \t \b \a \\ \" \xHH,单引号里只认 \'。
// 判定按「命令 + 子命令 + 关键参数」查命令表(redisCommands):
//   - CONFIG / CLIENT / SCRIPT / FUNCTION / ACL / CLUSTER … 这类容器命令按子命令分开判(CONFIG GET 读,
//     CONFIG SET 改服务器配置);
//   - 少数参数改变命令的性质:SORT … STORE、GEORADIUS … STORE 写键,ACL LOG RESET 清日志;
//   - 表里没有的命令不当读(Capability 按写),Runner 也不执行认不出的命令以外的东西 —— 认得出才判得准。
// 会话状态命令(SELECT、MULTI / EXEC、WATCH、订阅、MONITOR …)不执行:网关的 Runner 是共用的连接池,
// 不是 redis-cli 那样的独占会话(redisSessionCmds)。

import (
	"strconv"
	"strings"

	"aegisdb/internal/apimsg"
)

// redisCmd 是解析好的一条命令:Name 是大写的命令名,Sub 是大写的子命令(容器命令才有),Args 是 Name
// 之后的全部参数(含子命令)。
type redisCmd struct {
	Name string
	Sub  string
	Args []string
}

// redisTokenize 按 redis-cli 的规则切参数。引号没合上、引号后面紧跟别的字符时报错。
func redisTokenize(line string) ([]string, error) {
	var out []string
	i, n := 0, len(line)
	for {
		for i < n && (line[i] == ' ' || line[i] == '\t' || line[i] == '\r' || line[i] == '\n') {
			i++
		}
		if i >= n {
			return out, nil
		}
		var b strings.Builder
		inDQ, inSQ, done := false, false, false
		for !done {
			if i >= n {
				if inDQ || inSQ {
					return nil, apimsg.Errorf("引号没有合上")
				}
				break
			}
			c := line[i]
			switch {
			case inDQ:
				switch {
				case c == '\\' && i+3 < n && line[i+1] == 'x' && isHex(line[i+2]) && isHex(line[i+3]):
					v, _ := strconv.ParseUint(line[i+2:i+4], 16, 8)
					b.WriteByte(byte(v))
					i += 3
				case c == '\\' && i+1 < n:
					i++
					switch line[i] {
					case 'n':
						b.WriteByte('\n')
					case 'r':
						b.WriteByte('\r')
					case 't':
						b.WriteByte('\t')
					case 'b':
						b.WriteByte('\b')
					case 'a':
						b.WriteByte('\a')
					default:
						b.WriteByte(line[i])
					}
				case c == '"':
					if i+1 < n && !isRedisSpace(line[i+1]) {
						return nil, apimsg.Errorf("引号后面要有空白")
					}
					done = true
				default:
					b.WriteByte(c)
				}
			case inSQ:
				switch {
				case c == '\\' && i+1 < n && line[i+1] == '\'':
					i++
					b.WriteByte('\'')
				case c == '\'':
					if i+1 < n && !isRedisSpace(line[i+1]) {
						return nil, apimsg.Errorf("引号后面要有空白")
					}
					done = true
				default:
					b.WriteByte(c)
				}
			default:
				switch c {
				case ' ', '\t', '\r', '\n':
					done = true
				case '"':
					inDQ = true
				case '\'':
					inSQ = true
				default:
					b.WriteByte(c)
				}
			}
			i++
		}
		out = append(out, b.String())
	}
}

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isRedisSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' }

// redisContainers:按子命令判的命令。
var redisContainers = map[string]bool{
	"CONFIG": true, "CLIENT": true, "SCRIPT": true, "FUNCTION": true, "ACL": true, "CLUSTER": true,
	"OBJECT": true, "MEMORY": true, "XINFO": true, "XGROUP": true, "COMMAND": true, "LATENCY": true,
	"SLOWLOG": true, "MODULE": true, "DEBUG": true, "PUBSUB": true,
}

// redisParse 解析一条命令。空行、只有注释(redis-cli 不认注释,这里也不认)以外的写法都按参数切。
func redisParse(line string) (*redisCmd, error) {
	toks, err := redisTokenize(strings.TrimSpace(line))
	if err != nil {
		return nil, err
	}
	if len(toks) == 0 {
		return nil, apimsg.Errorf("没有命令")
	}
	c := &redisCmd{Name: strings.ToUpper(toks[0]), Args: toks[1:]}
	if redisContainers[c.Name] && len(c.Args) > 0 {
		c.Sub = strings.ToUpper(c.Args[0])
	}
	return c, nil
}

// hasArg:参数里(不分大小写)有 word 这个词。
func (c *redisCmd) hasArg(word string) bool {
	for _, a := range c.Args {
		if strings.EqualFold(a, word) {
			return true
		}
	}
	return false
}

// redisVerbOf 是一条命令的动词:容器命令带子命令,改变命令性质的参数也带上。
func redisVerbOf(c *redisCmd) string {
	v := c.Name
	if c.Sub != "" {
		v += " " + c.Sub
	}
	switch c.Name {
	case "SORT", "GEORADIUS", "GEORADIUSBYMEMBER":
		if c.hasArg("STORE") || c.hasArg("STOREDIST") {
			v += " STORE"
		}
	case "ACL":
		if c.Sub == "LOG" && c.hasArg("RESET") {
			v += " RESET"
		}
	}
	return v
}

// redisTableVerb:表里的写法 → 动词。容器命令写成 CONFIG_GET(下划线换成空格);带 _STORE 的是"命令 STORE";
// 其余照写(SORT_RO、EVAL_RO 本来就带下划线)。
func redisTableVerb(v string) string {
	if before, _, ok := strings.Cut(v, "_"); ok && redisContainers[before] {
		return strings.ReplaceAll(v, "_", " ")
	}
	if base, ok := strings.CutSuffix(v, "_STORE"); ok {
		return base + " STORE"
	}
	return v
}

// redisCommands:动词 → 能力(select / write / ddl / grant)。表里没有的不当读。
var redisCommands = func() map[string]string {
	m := map[string]string{}
	add := func(cap string, verbs string) {
		for _, v := range strings.Fields(verbs) {
			m[redisTableVerb(v)] = cap
		}
	}
	// 读:键的值与结构、服务器的状态。读命令里会话类的(SELECT …)也放这里 —— 它们不碰数据,Runner 不执行。
	add("select", `GET MGET GETRANGE SUBSTR STRLEN LCS EXISTS TYPE TTL PTTL EXPIRETIME PEXPIRETIME DBSIZE SCAN KEYS
		RANDOMKEY DUMP SORT_RO
		HGET HMGET HGETALL HKEYS HVALS HLEN HEXISTS HSTRLEN HSCAN HRANDFIELD HTTL HPTTL HEXPIRETIME HPEXPIRETIME
		LRANGE LINDEX LLEN LPOS
		SMEMBERS SISMEMBER SMISMEMBER SCARD SSCAN SRANDMEMBER SINTER SUNION SDIFF SINTERCARD
		ZRANGE ZREVRANGE ZRANGEBYSCORE ZREVRANGEBYSCORE ZRANGEBYLEX ZREVRANGEBYLEX ZSCORE ZMSCORE ZRANK ZREVRANK
		ZCARD ZCOUNT ZLEXCOUNT ZSCAN ZRANDMEMBER ZINTER ZUNION ZDIFF ZINTERCARD
		XRANGE XREVRANGE XLEN XREAD XPENDING XINFO_STREAM XINFO_GROUPS XINFO_CONSUMERS XINFO_HELP
		GETBIT BITCOUNT BITPOS BITFIELD_RO PFCOUNT
		GEOPOS GEODIST GEOHASH GEORADIUS GEORADIUSBYMEMBER GEORADIUS_RO GEORADIUSBYMEMBER_RO GEOSEARCH
		OBJECT_ENCODING OBJECT_FREQ OBJECT_IDLETIME OBJECT_REFCOUNT OBJECT_HELP
		MEMORY_USAGE MEMORY_STATS MEMORY_DOCTOR MEMORY_MALLOC-STATS MEMORY_HELP
		INFO PING ECHO TIME LASTSAVE ROLE LOLWUT WAIT WAITAOF
		CONFIG_GET CONFIG_HELP
		CLIENT_LIST CLIENT_INFO CLIENT_ID CLIENT_GETNAME CLIENT_GETREDIR CLIENT_TRACKINGINFO CLIENT_HELP
		SLOWLOG_GET SLOWLOG_LEN SLOWLOG_HELP
		LATENCY_LATEST LATENCY_HISTORY LATENCY_DOCTOR LATENCY_GRAPH LATENCY_HISTOGRAM LATENCY_HELP
		COMMAND COMMAND_COUNT COMMAND_DOCS COMMAND_INFO COMMAND_LIST COMMAND_GETKEYS COMMAND_GETKEYSANDFLAGS COMMAND_HELP
		MODULE_LIST MODULE_HELP
		ACL_WHOAMI ACL_LIST ACL_USERS ACL_GETUSER ACL_CAT ACL_LOG ACL_HELP ACL_GENPASS ACL_DRYRUN
		CLUSTER_INFO CLUSTER_NODES CLUSTER_SLOTS CLUSTER_SHARDS CLUSTER_KEYSLOT CLUSTER_COUNTKEYSINSLOT
		CLUSTER_GETKEYSINSLOT CLUSTER_MYID CLUSTER_MYSHARDID CLUSTER_LINKS CLUSTER_HELP CLUSTER_REPLICAS
		CLUSTER_SLAVES CLUSTER_COUNT-FAILURE-REPORTS
		PUBSUB_CHANNELS PUBSUB_NUMSUB PUBSUB_NUMPAT PUBSUB_SHARDCHANNELS PUBSUB_SHARDNUMSUB PUBSUB_HELP
		SCRIPT_EXISTS SCRIPT_HELP FUNCTION_LIST FUNCTION_DUMP FUNCTION_STATS FUNCTION_HELP
		EVAL_RO EVALSHA_RO FCALL_RO
		SELECT MULTI EXEC DISCARD WATCH UNWATCH SUBSCRIBE PSUBSCRIBE SSUBSCRIBE UNSUBSCRIBE PUNSUBSCRIBE
		SUNSUBSCRIBE RESET AUTH HELLO QUIT READONLY READWRITE ASKING`)
	// 写:改键。
	add("write", `SET SETNX SETEX PSETEX MSET MSETNX GETSET GETDEL GETEX APPEND INCR INCRBY INCRBYFLOAT DECR DECRBY
		SETRANGE SETBIT BITOP BITFIELD DEL UNLINK EXPIRE PEXPIRE EXPIREAT PEXPIREAT PERSIST RENAME RENAMENX MOVE
		COPY RESTORE TOUCH SORT SORT_STORE
		HSET HSETNX HMSET HDEL HINCRBY HINCRBYFLOAT HEXPIRE HPEXPIRE HEXPIREAT HPEXPIREAT HPERSIST HGETDEL HGETEX HSETEX
		LPUSH RPUSH LPUSHX RPUSHX LPOP RPOP LSET LINSERT LREM LTRIM RPOPLPUSH LMOVE BLPOP BRPOP BRPOPLPUSH
		BLMOVE LMPOP BLMPOP
		SADD SREM SPOP SMOVE SINTERSTORE SUNIONSTORE SDIFFSTORE
		ZADD ZREM ZINCRBY ZPOPMIN ZPOPMAX BZPOPMIN BZPOPMAX ZMPOP BZMPOP ZREMRANGEBYSCORE ZREMRANGEBYRANK
		ZREMRANGEBYLEX ZRANGESTORE ZINTERSTORE ZUNIONSTORE ZDIFFSTORE
		XADD XDEL XTRIM XACK XCLAIM XAUTOCLAIM XSETID XREADGROUP
		XGROUP_CREATE XGROUP_CREATECONSUMER XGROUP_DELCONSUMER XGROUP_DESTROY XGROUP_SETID XGROUP_HELP
		PFADD PFMERGE GEOADD GEORADIUS_STORE GEORADIUSBYMEMBER_STORE GEOSEARCHSTORE
		PUBLISH SPUBLISH FLUSHDB FLUSHALL SWAPDB EVAL EVALSHA FCALL MIGRATE
		SCRIPT_LOAD SCRIPT_FLUSH SCRIPT_KILL FUNCTION_LOAD FUNCTION_DELETE FUNCTION_FLUSH FUNCTION_RESTORE FUNCTION_KILL
		CLIENT_KILL CLIENT_PAUSE CLIENT_UNPAUSE CLIENT_UNBLOCK CLIENT_NO-EVICT CLIENT_NO-TOUCH CLIENT_SETNAME
		CLIENT_SETINFO CLIENT_REPLY CLIENT_TRACKING CLIENT_CACHING
		MEMORY_PURGE SLOWLOG_RESET LATENCY_RESET CONFIG_RESETSTAT ACL_LOG_RESET
		MONITOR SYNC PSYNC`)
	// 结构:服务器的配置、持久化、复制、集群、模块、调试。
	add("ddl", `CONFIG_SET CONFIG_REWRITE SHUTDOWN SAVE BGSAVE BGREWRITEAOF REPLICAOF SLAVEOF FAILOVER
		MODULE_LOAD MODULE_LOADEX MODULE_UNLOAD
		CLUSTER_ADDSLOTS CLUSTER_ADDSLOTSRANGE CLUSTER_DELSLOTS CLUSTER_DELSLOTSRANGE CLUSTER_FAILOVER
		CLUSTER_FORGET CLUSTER_MEET CLUSTER_RESET CLUSTER_SETSLOT CLUSTER_REPLICATE CLUSTER_FLUSHSLOTS
		CLUSTER_SAVECONFIG CLUSTER_SET-CONFIG-EPOCH CLUSTER_BUMPEPOCH`)
	// 权限:ACL 用户。
	add("grant", `ACL_SETUSER ACL_DELUSER ACL_LOAD ACL_SAVE`)
	return m
}()

// redisSessionCmds:改这条连接的会话状态、或把连接一直占着的命令 → 不执行的缘由(redisRefusal)。
var redisSessionCmds = map[string]string{
	"SELECT": "db",
	"MULTI":  "tx", "EXEC": "tx", "DISCARD": "tx", "WATCH": "tx", "UNWATCH": "tx",
	"SUBSCRIBE": "sub", "PSUBSCRIBE": "sub", "SSUBSCRIBE": "sub", "UNSUBSCRIBE": "sub", "PUNSUBSCRIBE": "sub", "SUNSUBSCRIBE": "sub",
	"MONITOR": "hold", "SYNC": "hold", "PSYNC": "hold",
	"AUTH":  "auth",
	"RESET": "conn", "HELLO": "conn", "QUIT": "conn", "READONLY": "conn", "READWRITE": "conn", "ASKING": "conn",
	"CLIENT REPLY": "conn", "CLIENT TRACKING": "conn", "CLIENT CACHING": "conn", "CLIENT SETNAME": "conn",
	"CLIENT SETINFO": "conn", "CLIENT NO-EVICT": "conn", "CLIENT NO-TOUCH": "conn",
}

// redisHighRisk:动词 → 写进规则的操作名。各环境都要审批。
var redisHighRiskVerbs = map[string]bool{}

func init() {
	for _, v := range strings.Fields(`FLUSHALL FLUSHDB KEYS SWAPDB MIGRATE SHUTDOWN SAVE BGSAVE BGREWRITEAOF
		REPLICAOF SLAVEOF FAILOVER EVAL EVALSHA EVAL_RO EVALSHA_RO FCALL FCALL_RO
		CONFIG_SET CONFIG_REWRITE CONFIG_RESETSTAT SCRIPT_LOAD SCRIPT_FLUSH SCRIPT_KILL
		FUNCTION_LOAD FUNCTION_DELETE FUNCTION_FLUSH FUNCTION_RESTORE FUNCTION_KILL
		MODULE_LOAD MODULE_LOADEX MODULE_UNLOAD CLIENT_KILL CLIENT_PAUSE CLIENT_UNBLOCK
		ACL_SETUSER ACL_DELUSER ACL_LOAD ACL_SAVE ACL_LOG_RESET
		CLUSTER_ADDSLOTS CLUSTER_ADDSLOTSRANGE CLUSTER_DELSLOTS CLUSTER_DELSLOTSRANGE CLUSTER_FAILOVER
		CLUSTER_FORGET CLUSTER_MEET CLUSTER_RESET CLUSTER_SETSLOT CLUSTER_REPLICATE CLUSTER_FLUSHSLOTS
		CLUSTER_SAVECONFIG CLUSTER_SET-CONFIG-EPOCH CLUSTER_BUMPEPOCH`) {
		redisHighRiskVerbs[redisTableVerb(v)] = true
	}
}

// RedisHighRisk 给出一条 Redis 命令里需要高危审批的操作:清库、阻塞整个服务器的 KEYS、在服务器上跑脚本、
// 改服务器配置与持久化 / 复制 / 集群、加载模块、调试命令、停别的连接、改 ACL、把键搬到别的实例、认不出的命令。
// 不需要时返回 ""。解析不了的命令也返回 "":它判不出动词,能力按写,Runner 也不执行。
func RedisHighRisk(line string) string {
	c, err := redisParse(line)
	if err != nil {
		return ""
	}
	v := redisVerbOf(c)
	if c.Name == "DEBUG" || redisHighRiskVerbs[v] {
		return v
	}
	// 会读出口令或凭据的读(#434):ACL 的用户清单带口令哈希;CONFIG GET 读口令类配置(通配也算)
	if v == "ACL LIST" || v == "ACL GETUSER" {
		return v
	}
	if v == "CONFIG GET" {
		for _, a := range c.Args {
			l := strings.ToLower(a)
			if strings.ContainsAny(l, "*?[") || strings.Contains(l, "pass") || strings.Contains(l, "auth") {
				return v + " " + a
			}
		}
	}
	if n := redisScanCount(c); n > redisScanCountMax {
		return v + " COUNT " + strconv.FormatInt(n, 10)
	}
	if _, known := redisCommands[v]; !known {
		return v
	}
	return ""
}

// redisScanCountMax:SCAN 系列一次迭代的 COUNT 超过它时,一次调用就可能扫遍整个库、长时间占住服务器,
// 和 KEYS 一样算高危。
const redisScanCountMax = 100000

// redisScanCount:SCAN / SSCAN / HSCAN / ZSCAN 的 COUNT 参数(没写或写错时为 0)。
func redisScanCount(c *redisCmd) int64 {
	switch c.Name {
	case "SCAN", "SSCAN", "HSCAN", "ZSCAN":
	default:
		return 0
	}
	var n int64
	for i := 0; i+1 < len(c.Args); i++ {
		if strings.EqualFold(c.Args[i], "COUNT") {
			if v, err := strconv.ParseInt(c.Args[i+1], 10, 64); err == nil && v > n {
				n = v
			}
		}
	}
	return n
}

// redisLookup 查动词的能力。容器命令的子命令不在表里时不退回到命令名(CONFIG 的新子命令不当读)。
func redisLookup(verb string) (string, bool) {
	cap, ok := redisCommands[verb]
	return cap, ok
}

// redisDictWord:给高危字典扫的 SQL 词(沿用各环境的字典配置)。
func redisDictWord(verb string) string {
	switch verb {
	case "DEL", "UNLINK", "GETDEL", "HDEL", "HGETDEL", "LREM", "LTRIM", "SREM", "ZREM", "ZREMRANGEBYSCORE",
		"ZREMRANGEBYRANK", "ZREMRANGEBYLEX", "XDEL", "XTRIM":
		return "DELETE"
	case "FLUSHDB", "FLUSHALL":
		return "TRUNCATE"
	case "RENAME", "RENAMENX":
		return "RENAME"
	case "CONFIG SET", "CONFIG REWRITE":
		return "ALTER"
	case "SHUTDOWN":
		return "SHUTDOWN"
	case "ACL SETUSER":
		return "GRANT"
	case "ACL DELUSER":
		return "REVOKE"
	}
	if strings.HasPrefix(verb, "XGROUP DESTROY") || verb == "SCRIPT FLUSH" || verb == "FUNCTION FLUSH" || verb == "FUNCTION DELETE" {
		return "DROP"
	}
	return ""
}

// redisDictText:给高危字典扫的文本。
func redisDictText(line string) string {
	c, err := redisParse(line)
	if err != nil {
		return ""
	}
	return redisDictWord(redisVerbOf(c))
}

// redisUnscoped:整个库(或所有库)的写 —— 相当于不带 WHERE 的 DELETE:FLUSHDB / FLUSHALL / SWAPDB,以及
// 看不清作用范围的脚本(EVAL 的脚本里按模式找键再改,EVALSHA / FCALL 看不到脚本)。
func redisUnscoped(c *redisCmd) bool {
	switch c.Name {
	case "FLUSHDB", "FLUSHALL", "SWAPDB", "EVALSHA", "FCALL":
		return true
	case "EVAL":
		if len(c.Args) == 0 {
			return false
		}
		s := strings.ToLower(c.Args[0])
		return (strings.Contains(s, "'keys'") || strings.Contains(s, `"keys"`) || strings.Contains(s, "'scan'") || strings.Contains(s, `"scan"`))
	}
	return false
}

// redisReadOnlyCmd:只读执行能放行的命令:判定为读、不是会话命令。脚本里只有 *_RO 的能放行(服务器保证
// 脚本不写)。
func redisReadOnlyCmd(c *redisCmd) bool {
	v := redisVerbOf(c)
	if _, refused := redisSessionCmds[v]; refused {
		return false
	}
	if _, refused := redisSessionCmds[c.Name]; refused {
		return false
	}
	cap, ok := redisLookup(v)
	return ok && cap == "select"
}

// ---------------------------------------------------------------- 方言

type redisDialect struct{}

func (redisDialect) Name() string { return "redis" }

// Split:一行一条命令;引号里的换行不算(redis-cli 也不允许跨行,但粘贴的文本可能有)。
func (redisDialect) Split(cmd string) []string {
	var out []string
	var b strings.Builder
	var quote byte
	flush := func() {
		if s := strings.TrimSpace(b.String()); s != "" {
			out = append(out, s)
		}
		b.Reset()
	}
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		switch {
		case quote != 0:
			b.WriteByte(c)
			if c == '\\' && i+1 < len(cmd) {
				i++
				b.WriteByte(cmd[i])
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
			b.WriteByte(c)
		case c == '\n':
			flush()
		default:
			b.WriteByte(c)
		}
	}
	flush()
	return out
}

// Verb:解析不了的命令读不出动词(""),能力按写。
func (redisDialect) Verb(cmd string) string {
	c, err := redisParse(cmd)
	if err != nil {
		return ""
	}
	return redisVerbOf(c)
}

// Capability:表里没有的(包括 ""、容器命令的新子命令)按写。
func (redisDialect) Capability(verb string) string {
	if cap, ok := redisLookup(verb); ok {
		return cap
	}
	return "write"
}

// KnownVerb:命令表里有这个动词(#446)。
func (redisDialect) KnownVerb(verb string) bool {
	_, ok := redisLookup(verb)
	return ok
}

func (d redisDialect) IsRead(cmd string) bool {
	v := d.Verb(cmd)
	return v != "" && d.Capability(v) == "select"
}

func (redisDialect) UnscopedMutation(cmd string) bool {
	c, err := redisParse(cmd)
	return err == nil && redisUnscoped(c)
}
