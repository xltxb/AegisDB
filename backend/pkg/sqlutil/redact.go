package sqlutil

import (
	"regexp"
	"strings"
)

// Credential masking for command text that is stored, displayed, or sent
// somewhere. See RedactSecrets.
//
// The gateway drives three engine families (see internal/gateway/realdb.go:
// mysql, postgres, oracle), and each spells "here is the password"
// differently. Every form below is one of them; the tests name the engine each
// belongs to, because a rule with no engine behind it is a rule nobody can check.

// quotedVal matches a single- or double-quoted SQL string literal (with backslash
// escapes) — the form a password/secret literal takes on most engines.
const quotedVal = `(?:'(?:[^'\\]|\\.)*'|"(?:[^"\\]|\\.)*")`

// bareVal matches an UNQUOTED credential. Oracle takes the password as a bare
// token — `ALTER USER u IDENTIFIED BY NewPass1` is ordinary, not a corner case —
// so a rule that only understands quoted literals misses Oracle almost entirely.
//
// It runs to the next separator rather than to a legal-identifier character
// class: a password that is illegal unquoted still has to be masked if someone
// types it, and masking a character too many costs nothing while masking one too
// few is the whole problem.
const bareVal = `[^\s;'"()]+`

// redisVal:Redis 的口令,带引号的或一直到空白的裸值。
const redisVal = `(?:` + quotedVal + `|\S+)`

// secretVal is either form.
const secretVal = `(?:` + quotedVal + `|` + bareVal + `)`

// authPlugin matches the plugin in IDENTIFIED WITH/VIA <plugin>. MySQL accepts it
// bare or quoted and its documentation shows the quoted form, so both appear in
// pasted SQL; matching only the bare one let the password through in the clear.
const authPlugin = `(?:` + quotedVal + `|[^\s'"]+)`

var (
	// The IDENTIFIED clause, in every shape the supported engines use:
	//
	//   MySQL/TiDB/PolarDB  IDENTIFIED BY '<pw>'
	//                       IDENTIFIED WITH <plugin> BY '<pw>' | AS '<hash>'
	//                       IDENTIFIED BY PASSWORD '<hash>'
	//   MariaDB             IDENTIFIED VIA <plugin> USING '<pw>'
	//   Oracle              IDENTIFIED BY <pw>                    (unquoted)
	//                       IDENTIFIED BY <new> REPLACE <old>     (both secrets)
	//                       IDENTIFIED BY VALUES '<hash>'
	//   GaussDB/openGauss   IDENTIFIED BY '<new>' REPLACE '<old>'
	//
	// REPLACE carries the CURRENT password — the one already in use everywhere
	// else. It is handled inside this clause rather than as its own rule because
	// REPLACE is also an ordinary function and statement (REPLACE INTO,
	// REPLACE(col,…)); only its position after IDENTIFIED BY makes it a secret.
	//
	// Group 2 is the value, groups 3+4 the REPLACE separator and old value.
	reIdentifiedClause = regexp.MustCompile(`(?i)\bidentified\s+(?:(?:with|via)\s+` + authPlugin + `\s+)?(?:by|as|using)\s+(?:(values|password)\s+)?(` + secretVal + `)(?:(\s+replace\s+)(` + secretVal + `))?`)

	// PASSWORD('<secret>') — MySQL's PASSWORD() function, also MariaDB's
	// IDENTIFIED VIA <plugin> USING PASSWORD('<pw>').
	rePasswordFn = regexp.MustCompile(`(?i)(\bpassword\s*\(\s*)` + quotedVal + `(\s*\))`)

	// SET PASSWORD [FOR '<user>'@'<host>'] = '<secret>' — the target user carries
	// its own quotes, so match up to the LAST '=' before the value.
	reSetPassword = regexp.MustCompile(`(?i)(set\s+password\b.*=\s*)` + quotedVal)

	// [UN|ENCRYPTED] PASSWORD [=] '<secret>' — PostgreSQL/GaussDB CREATE|ALTER
	// ROLE/USER, and the WITH PASSWORD = '<pw>' spelling.
	//
	// \b matters more than it looks. Without it `password` also matched the TAIL of
	// `mysql_native_password`, so on IDENTIFIED WITH 'mysql_native_password' BY
	// '<pw>' this rule fired on `password' BY '` and produced `password'***'` —
	// output that CONTAINED a mask and read as redacted while the real password sat
	// untouched beside it. A mask in the wrong place is worse than no mask: it is
	// what stops anyone looking twice.
	rePasswordKV = regexp.MustCompile(`(?i)((?:(?:un)?encrypted\s+)?\bpassword\s*=?\s*)` + quotedVal)

	// MASTER_PASSWORD / SOURCE_PASSWORD —— 复制配置里的口令。
	//
	// rePasswordKV 认不出它们:它要求 password 前有词边界,而 `_password` 里下划线
	// 和字母都是词字符,\b 不成立。于是
	// `CHANGE MASTER TO MASTER_PASSWORD='x'` 的口令明文进了审计链。
	reReplicaPassword = regexp.MustCompile(`(?i)((?:master|source)_password\s*=?\s*)` + secretVal)

	// conninfo 串里的 password=xxx。
	//
	// PostgreSQL 的 `CREATE SUBSCRIPTION … CONNECTION 'host=h password=secret'`
	// 里,口令**没有自己的引号** —— 它躺在外层那对引号里面,所以所有"找引号包着的
	// 值"的规则都够不着它。这一条按裸值匹配。
	//
	// 它会顺带把 `WHERE password = somecol` 这种比较也打上码。多打一处的代价是
	// 审计里少看到一个列名;少打一处的代价是一个真口令永久留在不可篡改的链上。
	reConninfoPassword = regexp.MustCompile(`(?i)(\bpassword\s*=\s*)([^\s'";)]+)`)

	// MongoDB 命令文档里的口令:db.createUser({user: "u", pwd: "<secret>"})、updateUser、runCommand 里的
	// createUser / updateUser。键可以不加引号,也可以加单 / 双引号。
	reMongoPwd = regexp.MustCompile(`(?i)((?:\bpwd|["']pwd["'])\s*:\s*)` + quotedVal)

	// Redis(redis-cli 的写法,一行一条):AUTH [用户] <口令>、HELLO … AUTH 用户 <口令>、MIGRATE … AUTH <口令>
	// / AUTH2 用户 <口令>、CONFIG SET requirepass | masterauth <口令>。Redis 的口令可以带 ; 与括号,裸值
	// 一直取到空白。ACL SETUSER 里 >口令、<口令、#散列 的写法见 redactRedisACL。
	reRedisAuth        = regexp.MustCompile(`(?im)^(\s*auth\s+(?:` + redisVal + `\s+)?)` + redisVal + `[ \t]*$`)
	reRedisHelloAuth   = regexp.MustCompile(`(?i)(\bhello\b[^\n]*?\bauth\s+` + redisVal + `\s+)` + redisVal)
	reRedisMigrateAuth = regexp.MustCompile(`(?i)(\bmigrate\b[^\n]*?\b(?:auth|auth2\s+` + redisVal + `)\s+)` + redisVal)
	reRedisConfigPass  = regexp.MustCompile(`(?i)(\bconfig\s+set\b[^\n]*?\b(?:requirepass|masterauth)\s+)` + redisVal)
	// cqlsh 的 LOGIN 用户 '口令':整行就是这条命令、口令带引号(cqlsh 的写法)。不碰 CQL 里的 LOGIN = true,
	// 也不碰审计里 "login via sso" 这类说明文字。
	reCQLLogin       = regexp.MustCompile(`(?im)^(\s*login\s+` + redisVal + `\s+)` + quotedVal + `[ \t]*;?[ \t]*$`)
	reRedisACLLine   = regexp.MustCompile(`(?im)^\s*acl\s+setuser\b[^\n]*`)
	reRedisACLSecret = regexp.MustCompile(`(\s)(?:"[><#](?:[^"\\]|\\.)*"|'[><#](?:[^'\\]|\\.)*'|[><#]\S+)`)

	// JSON 请求体里的凭据键(Elasticsearch 的 _security、快照仓库的 settings 等):"password": "<值>"。
	// 键名带着自己的双引号,上面那几条按 `password '…'` 写的规则认不出它 —— 反而会把 `": "` 当成值,
	// 打一个看着像打过码、口令却原样留着的码。这一条先跑,那几条遇到紧跟着双引号的键名时跳过(redactKV)。
	reJSONSecret = regexp.MustCompile(`(?i)("(?:password|passwd|pwd|secret|secret_key|access_key|secret_access_key|access_key_id|aws_secret_access_key|client_secret|api_key|token|refresh_token)"\s*:\s*)` + quotedVal)

	// 对象存储/外表的密钥:DWS/GaussDB 的 OBS 外表、COPY … CREDENTIALS 都用它。
	// 原先一条规则都没有。
	reAccessKey = regexp.MustCompile(
		`(?i)((?:aws_)?(?:secret_access_key|access_key_id|secret_key|access_key)\s*=?\s*)` + secretVal)
)

// identifiedKeywords are words that can follow IDENTIFIED BY without being the
// secret. Masking them would corrupt the statement while protecting nothing:
// `IDENTIFIED BY RANDOM PASSWORD` (MySQL 8) asks the server to generate one, and
// `IDENTIFIED EXTERNALLY`/`GLOBALLY` delegate authentication entirely. `password`
// is here for MariaDB's `USING PASSWORD('<pw>')`, where the literal sits inside
// the function call and rePasswordFn masks it.
var identifiedKeywords = map[string]bool{
	"random": true, "externally": true, "globally": true, "none": true, "password": true,
}

// RedactSecrets masks password/secret string literals in a SQL command so the
// audit log, approval notifications and anything pushed to Lark or webhooks
// never carry credentials in the clear (e.g. CREATE USER … IDENTIFIED BY
// '***'). It only rewrites the value after a known credential keyword, leaving
// the rest of the statement intact — the reviewer still has to be able to see
// which account is being created, on which host, with which plugin.
//
// It is idempotent: several paths redact text that was already redacted.
//
// 关键词预检(2026-11-20):每条规则都要把全文扫一遍,七条加起来约 0.46 秒/MB —— 审批
// 列表、待办、发布单列表每次请求都对每张单的整段命令做一遍,几张带大批量 INSERT 的单子
// 就把这些接口拖到 400ms。而每条规则都以一个固定关键词开头(identified / password /
// _key),文本里没有那个词,规则不可能命中,跳过它结果完全相同。见 secretKeywords。
func RedactSecrets(sql string) string {
	kw := secretKeywords(sql)
	out := sql
	if kw.password || kw.key || kw.pwd || kw.json {
		out = reJSONSecret.ReplaceAllString(out, `${1}'***'`)
	}
	if kw.identified {
		out = redactIdentifiedClauses(out)
	}
	if kw.password {
		out = rePasswordFn.ReplaceAllString(out, `${1}'***'${2}`)
		out = reSetPassword.ReplaceAllString(out, `${1}'***'`)
		out = redactKV(rePasswordKV, out)
		out = reReplicaPassword.ReplaceAllString(out, `${1}'***'`)
	}
	if kw.key {
		out = redactKV(reAccessKey, out)
	}
	if kw.pwd {
		out = reMongoPwd.ReplaceAllString(out, `${1}'***'`)
	}
	if kw.login {
		out = reCQLLogin.ReplaceAllString(out, `${1}'***'`)
	}
	if kw.redis {
		out = reRedisAuth.ReplaceAllString(out, `${1}'***'`)
		out = reRedisHelloAuth.ReplaceAllString(out, `${1}'***'`)
		out = reRedisMigrateAuth.ReplaceAllString(out, `${1}'***'`)
		out = reRedisConfigPass.ReplaceAllString(out, `${1}'***'`)
		out = reRedisACLLine.ReplaceAllStringFunc(out, func(line string) string {
			return reRedisACLSecret.ReplaceAllStringFunc(line, func(tok string) string {
				lead := tok[:1]
				body := strings.TrimLeft(tok[1:], `"'`)
				return lead + body[:1] + "'***'"
			})
		})
	}
	if kw.password {
		// 裸值规则**放在最后**:前面几条已经把带引号的值换成了 '***',而 '***' 以引号
		// 开头,落不进这条的值集合([^\s'";)]+),所以不会被二次改写 —— 幂等仍然成立。
		out = reConninfoPassword.ReplaceAllString(out, `${1}***`)
	}
	return out
}

type secretKw struct{ identified, password, key, pwd, redis, json, login bool }

// secretKeywords 说文本里出现了哪些规则的关键词。
//
// 每条规则的字面关键词:reIdentifiedClause 是 identified;rePasswordFn / reSetPassword /
// rePasswordKV / reConninfoPassword 是 password,reReplicaPassword 的
// master_password / source_password 也含 password;reAccessKey 的四个键名都含 _key;reMongoPwd 是 pwd;Redis 的几条是 auth(含 masterauth、auth2)、setuser、requirepass。
// 前面规则的替换只写入 '***',不会凭空造出关键词,所以按**原文**判断即可。
//
// 大小写按正则 (?i) 的口径:Go 的简单大小写折叠里,ASCII 字母只有 k、s 还有别的成员 ——
// K(U+212A 开尔文符号)和 ſ(U+017F 长 s)。strings.ToLower 会把 K 折成 k,但 ſ 本身就是
// 小写、不动;所以文本里有 ſ 就不做预检,全跑 —— 宁可慢,不能漏一条口令。
func secretKeywords(sql string) secretKw {
	if strings.ContainsRune(sql, 'ſ') {
		return secretKw{true, true, true, true, true, true, true}
	}
	low := strings.ToLower(sql)
	return secretKw{
		identified: strings.Contains(low, "identified"),
		password:   strings.Contains(low, "password"),
		key:        strings.Contains(low, "_key"),
		pwd:        strings.Contains(low, "pwd"),
		redis:      strings.Contains(low, "auth") || strings.Contains(low, "setuser") || strings.Contains(low, "requirepass"),
		login:      strings.Contains(low, "login"),
		json:       strings.Contains(low, "passwd") || strings.Contains(low, "secret") || strings.Contains(low, "token") || strings.Contains(low, "api_key"),
	}
}

// redactIdentifiedClauses masks the value (and any REPLACE value) of every
// IDENTIFIED clause, leaving the keyword, the plugin name and the rest alone.
//
// Written as a submatch walk rather than a ReplaceAllString template because the
// decision is conditional: a match whose value is a keyword must be left exactly
// as it was, which a replacement template cannot express.
func redactIdentifiedClauses(sql string) string {
	ms := reIdentifiedClause.FindAllStringSubmatchIndex(sql, -1)
	if ms == nil {
		return sql
	}
	var b strings.Builder
	last := 0
	for _, m := range ms {
		// m[4]:m[5] = the value; m[8]:m[9] = the REPLACE value (-1 when absent).
		valStart, valEnd := m[4], m[5]
		if valStart < 0 {
			continue
		}
		if identifiedKeywords[strings.ToLower(strings.Trim(sql[valStart:valEnd], `'"`))] {
			continue // not the secret — see identifiedKeywords
		}
		b.WriteString(sql[last:valStart])
		b.WriteString(`'***'`)
		last = valEnd
		if oldStart, oldEnd := m[8], m[9]; oldStart >= 0 {
			b.WriteString(sql[last:oldStart]) // the " REPLACE " separator, verbatim
			b.WriteString(`'***'`)
			last = oldEnd
		}
	}
	b.WriteString(sql[last:])
	return b.String()
}

// redactKV 把 re 的每个匹配里的值(第 1 组之后的部分)换成 '***',但跳过 JSON 字符串的结尾:键名后面紧跟着
// 双引号("password": …、"grant_type": "password", …)时,那个引号是键名 / 值自己的,不是口令的开头 ——
// 真正的 JSON 口令已经由 reJSONSecret 打过码。
func redactKV(re *regexp.Regexp, s string) string {
	ms := re.FindAllStringSubmatchIndex(s, -1)
	if ms == nil {
		return s
	}
	var b strings.Builder
	last := 0
	for _, m := range ms {
		keyEnd, valEnd := m[3], m[1]
		if keyEnd < len(s) && s[keyEnd] == '"' && keyEnd > 0 && s[keyEnd-1] != ' ' && s[keyEnd-1] != '=' && s[keyEnd-1] != '\t' {
			continue
		}
		b.WriteString(s[last:keyEnd])
		b.WriteString("'***'")
		last = valEnd
	}
	b.WriteString(s[last:])
	return b.String()
}
