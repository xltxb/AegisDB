package gateway

import (
	"math"
	"slices"
	"strings"
	"testing"

	"aegisdb/internal/model"
)

const redisEngine = "Redis"

// 判定(#259):读 / 写 / 结构 / 权限、清库与看不清范围的脚本(严格模式)、高危(清库、KEYS、脚本、
// 服务器配置、调试、ACL、认不出的命令)、解析不了的命令(最严)。
func TestRedis_Judgement(t *testing.T) {
	prod := NewRiskEngine(&fakeStore{caps: map[string]string{
		"select|prod": model.LevelAllow, "write|prod": model.LevelDeny,
		"ddl|prod": model.LevelDeny, "grant|prod": model.LevelDeny,
	}, strict: true})
	dev := NewRiskEngine(&fakeStore{strict: true})

	cases := []struct {
		cmd, cap  string
		prod, dev string
	}{
		// 读
		{`GET user:1`, "select", "allow", "allow"},
		{`get "user:1"`, "select", "allow", "allow"},
		{`HGETALL user:1`, "select", "allow", "allow"},
		{`MGET a b c`, "select", "allow", "allow"},
		{`SCAN 0 MATCH user:* COUNT 100`, "select", "allow", "allow"},
		{`ZRANGE board 0 -1 WITHSCORES`, "select", "allow", "allow"},
		{`XRANGE s - +`, "select", "allow", "allow"},
		{`TTL k`, "select", "allow", "allow"},
		{`INFO memory`, "select", "allow", "allow"},
		{`CONFIG GET maxmemory`, "select", "allow", "allow"},
		{`config get *`, "select", "approve", "approve"}, // 通配会一并读出 requirepass 等口令类配置(#434)
		{`CONFIG GET requirepass`, "select", "approve", "approve"},
		{`ACL LIST`, "select", "approve", "approve"},
		{`CLIENT LIST`, "select", "allow", "allow"},
		{`SLOWLOG GET 10`, "select", "allow", "allow"},
		{`MEMORY USAGE k`, "select", "allow", "allow"},
		{`OBJECT ENCODING k`, "select", "allow", "allow"},
		{`SORT list LIMIT 0 10`, "write", "deny", "allow"}, // SORT 不带 STORE 也按写(SORT_RO 才是读)
		{`SORT_RO list`, "select", "allow", "allow"},
		{`GEORADIUS g 0 0 10 km`, "select", "allow", "allow"},
		{`ACL WHOAMI`, "select", "allow", "allow"},
		{`ACL LOG`, "select", "allow", "allow"},
		{`SET note "FLUSHALL"`, "write", "deny", "allow"}, // 字符串里的不算
		// 写
		{`SET k v EX 60`, "write", "deny", "allow"},
		{`HSET user:1 name "张 三"`, "write", "deny", "allow"},
		{`DEL a b`, "write", "deny", "allow"},
		{`LPUSH q x`, "write", "deny", "allow"},
		{`BLPOP q 0`, "write", "deny", "allow"},
		{`INCR counter`, "write", "deny", "allow"},
		{`EXPIRE k 10`, "write", "deny", "allow"},
		{`RENAME a b`, "write", "deny", "allow"},
		{`SORT list STORE dst`, "write", "deny", "allow"},
		{`GEORADIUS g 0 0 10 km STORE dst`, "write", "deny", "allow"},
		{`PUBLISH ch hello`, "write", "deny", "allow"},
		{`XADD s * a 1`, "write", "deny", "allow"},
		{`XGROUP CREATE s g $`, "write", "deny", "allow"},
		// 清库:严格模式(而且是高危)
		{`FLUSHDB`, "write", "deny", "approve"},
		{`flushall async`, "write", "deny", "approve"},
		{`SWAPDB 0 1`, "write", "deny", "approve"},
		{`EVAL "for _,k in ipairs(redis.call('keys','*')) do redis.call('del',k) end" 0`, "write", "deny", "approve"},
		{`EVALSHA abc 0`, "write", "deny", "approve"},
		// 结构:服务器配置、持久化、复制、模块、调试
		{`CONFIG SET maxmemory 1gb`, "ddl", "deny", "approve"},
		{`CONFIG REWRITE`, "ddl", "deny", "approve"},
		{`SHUTDOWN NOSAVE`, "ddl", "deny", "approve"},
		{`BGSAVE`, "ddl", "deny", "approve"},
		{`REPLICAOF host 6379`, "ddl", "deny", "approve"},
		{`MODULE LOAD /tmp/x.so`, "ddl", "deny", "approve"},
		{`DEBUG SLEEP 1`, "write", "deny", "approve"},
		// 权限
		{`ACL SETUSER u on >p ~* +@all`, "grant", "deny", "approve"},
		{`ACL DELUSER u`, "grant", "deny", "approve"},
		// 高危:遍历全部键、脚本、停别的连接、把键搬走、清日志
		{`KEYS *`, "select", "approve", "approve"},
		{`EVAL_RO "return redis.call('get', KEYS[1])" 1 k`, "select", "approve", "approve"},
		{`EVAL "return 1" 0`, "write", "deny", "approve"},
		{`FCALL f 0`, "write", "deny", "approve"},
		{`SCRIPT LOAD "return 1"`, "write", "deny", "approve"},
		{`CLIENT KILL ID 5`, "write", "deny", "approve"},
		{`MIGRATE host 6379 k 0 1000`, "write", "deny", "approve"},
		{`ACL LOG RESET`, "write", "deny", "approve"},
		// 认不出的命令、容器命令的新子命令、解析不了的:不当读
		{`JSON.GET doc $`, "write", "deny", "approve"},
		{`FT.SEARCH idx "*"`, "write", "deny", "approve"},
		{`CONFIG`, "write", "deny", "approve"},
		{`CONFIG FUTURESUB x`, "write", "deny", "approve"},
		{`CLIENT NEWTHING`, "write", "deny", "approve"},
		{`GET "unterminated`, "write", "deny", "allow"},
		{`GET "a"b`, "write", "deny", "allow"},
		// 会话命令:判成读(不碰数据),但 Runner 不执行
		{`SELECT 1`, "select", "allow", "allow"},
		{`MULTI`, "select", "allow", "allow"},
	}
	for _, c := range cases {
		if got := StatementCapability(redisEngine, c.cmd); got != c.cap {
			t.Errorf("%s: 能力 %s,应为 %s", c.cmd, got, c.cap)
		}
		if v := prod.EvaluateFor([]int64{1}, redisEngine, "PROD", c.cmd); v.Action != c.prod {
			t.Errorf("生产 %s: %s(%s),应为 %s", c.cmd, v.Action, v.Rule, c.prod)
		}
		if v := dev.EvaluateFor([]int64{1}, redisEngine, "DEV", c.cmd); v.Action != c.dev {
			t.Errorf("开发 %s: %s(%s),应为 %s", c.cmd, v.Action, v.Rule, c.dev)
		}
	}
}

func TestRedis_HighRiskRule(t *testing.T) {
	for cmd, op := range map[string]string{
		`FLUSHALL`:             "FLUSHALL",
		`keys user:*`:          "KEYS",
		`CONFIG SET x 1`:       "CONFIG SET",
		`DEBUG OBJECT k`:       "DEBUG OBJECT",
		`JSON.SET d $ 1`:       "JSON.SET",
		`ACL LOG RESET`:        "ACL LOG RESET",
		`GET k`:                "",
		`CONFIG GET maxmemory`: "",
		`DEL k`:                "",
		`GET "x`:               "",
	} {
		if got := RedisHighRisk(cmd); got != op {
			t.Errorf("RedisHighRisk(%s) = %q,应为 %q", cmd, got, op)
		}
	}
	v := NewRiskEngine(&fakeStore{strict: true}).EvaluateFor([]int64{1}, redisEngine, "DEV", `KEYS *`)
	if v.Ref == nil || v.Ref.Code != model.RuleRedisHighRisk {
		t.Fatalf("规则: %+v", v)
	}
	// 高危字典:DEL → DELETE、FLUSHDB → TRUNCATE、RENAME、CONFIG SET → ALTER、ACL → GRANT / REVOKE
	for cmd, w := range map[string]string{
		`DEL k`: "DELETE", `HDEL h f`: "DELETE", `FLUSHDB`: "TRUNCATE", `RENAME a b`: "RENAME",
		`CONFIG SET a b`: "ALTER", `ACL SETUSER u`: "GRANT", `ACL DELUSER u`: "REVOKE", `GET k`: "",
	} {
		if got := redisDictText(cmd); got != w {
			t.Errorf("redisDictText(%s) = %q,应为 %q", cmd, got, w)
		}
	}
}

func TestRedis_Tokenize(t *testing.T) {
	for in, want := range map[string][]string{
		`SET k v`:                       {"SET", "k", "v"},
		`  set   "a b"   'c d'  `:       {"set", "a b", "c d"},
		`SET k "line\nnext\t\x41\"q\\"`: {"SET", "k", "line\nnext\tA\"q\\"},
		`SET k 'it\'s'`:                 {"SET", "k", "it's"},
		`SET k 'no\nescape'`:            {"SET", "k", `no\nescape`},
		`SET k ""`:                      {"SET", "k", ""},
		`HSET h f "中文 值"`:               {"HSET", "h", "f", "中文 值"},
	} {
		got, err := redisTokenize(in)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: %q %v,应为 %q", in, got, err, want)
		}
	}
	for _, bad := range []string{`GET "x`, `GET 'x`, `GET "a"b`, `GET 'a'b`, `SET k a"b`} {
		if _, err := redisTokenize(bad); err == nil {
			t.Errorf("%s: 应报错", bad)
		}
	}
}

func TestRedis_Split(t *testing.T) {
	got := redisDialect{}.Split("GET a\n\nSET b \"x\ny\"\r\n  DEL c  \n")
	want := []string{"GET a", "SET b \"x\ny\"", "DEL c"}
	if !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
	if u := SplitForJudge(redisEngine, "GET a; DEL b"); len(u) != 1 { // ; 不是分隔符(值里常有)
		t.Fatalf("%q", u)
	}
	stmts, execs := SplitExec(redisEngine, "GET a\nDEL b")
	if !slices.Equal(stmts, execs) || len(stmts) != 2 {
		t.Fatalf("%q %q", stmts, execs)
	}
}

func TestRedis_ReadOnlyAndRefusals(t *testing.T) {
	for cmd, ok := range map[string]bool{
		`GET k`: true, `HGETALL h`: true, `SCAN 0`: true, `CONFIG GET x`: true, `EVAL_RO "return 1" 0`: true,
		`SET k v`: false, `EVAL "return 1" 0`: false, `JSON.GET d`: false, `SELECT 1`: false, `MULTI`: false,
		`CONFIG SET x 1`: false, `SORT l`: false,
	} {
		c, err := redisParse(cmd)
		if err != nil {
			t.Fatal(err)
		}
		if got := redisReadOnlyCmd(c); got != ok {
			t.Errorf("只读 %s: %v", cmd, got)
		}
	}
	for _, cmd := range []string{`SELECT 1`, `MULTI`, `EXEC`, `WATCH k`, `SUBSCRIBE ch`, `MONITOR`, `AUTH p`, `HELLO 3`, `CLIENT SETNAME x`, `QUIT`} {
		c, _ := redisParse(cmd)
		if err := redisRefusal(c, false); err == nil {
			t.Errorf("%s 应不执行", cmd)
		}
	}
	for _, cmd := range []string{`GET k`, `SET k v`, `JSON.GET d`, `CLIENT LIST`} {
		c, _ := redisParse(cmd)
		if err := redisRefusal(c, false); err != nil {
			t.Errorf("%s: %v", cmd, err)
		}
	}
	if !ReadOnlyStatements(redisEngine, "GET a\nHGETALL b") || ReadOnlyStatements(redisEngine, "GET a\nDEL b") {
		t.Error("ReadOnlyStatements")
	}
}

func TestRedis_Cells(t *testing.T) {
	for want, v := range map[string]any{
		"(nil)": nil, "abc": "abc", "42": int64(42), "1.5": 1.5, "inf": posInf(), "true": true,
		`"\xff\x00"`: "\xff\x00", `["a",1,null]`: []any{"a", int64(1), nil}, `{"f":"v"}`: map[any]any{"f": "v"},
	} {
		if got := redisCell(v); got != want {
			t.Errorf("redisCell(%#v) = %q,应为 %q", v, got, want)
		}
	}
	rows := redisInfoRows("# Server\r\nredis_version:7.4.0\r\n\r\n# Keyspace\r\ndb0:keys=1,expires=0\r\n")
	if len(rows) != 2 || rows[1][0] != "Keyspace" || rows[1][2] != "keys=1,expires=0" {
		t.Fatalf("%q", rows)
	}
	c, _ := redisParse("ZRANGE z 0 -1 WITHSCORES")
	res := redisResult(c, []any{[]any{"a", 1.0}, []any{"b", 2.5}}, 10)
	if !slices.Equal(res.Columns, []string{"#", "member", "score"}) {
		t.Fatalf("%q", res.Columns)
	}
	var got []string
	for r := range res.Rows {
		got = append(got, strings.Join(r, ","))
	}
	if !slices.Equal(got, []string{"1,a,1", "2,b,2.5"}) {
		t.Fatalf("%q", got)
	}
	c, _ = redisParse("SCAN 0")
	res = redisResult(c, []any{"17", []any{"k1", "k2"}}, 1)
	got = nil
	for r := range res.Rows {
		got = append(got, r[0])
	}
	if !slices.Equal(got, []string{"k1", "k2"}) || !strings.Contains(res.Notice, "17") {
		t.Fatalf("%q %s", got, res.Notice)
	}
}

func posInf() float64 { return math.Inf(1) }

// 打码补充:命令里点名的字段、field / value 形状的行、JSON 值里的键;按表限定的规则对键名与前缀。
func TestRedis_Mask(t *testing.T) {
	rules := []SensitiveRule{{Table: "user", Column: "phone", Style: MaskFull}}
	type tc struct {
		cmd   string
		cols  []string
		data  [][]string
		want  [][]string
		names []string
	}
	full := MaskValue("13800138000", MaskFull)
	for _, c := range []tc{
		{`HGETALL user:1`, []string{"field", "value"}, [][]string{{"name", "zhang"}, {"phone", "13800138000"}, {"PHONE", "13800138000"}},
			[][]string{{"name", "zhang"}, {"phone", full}, {"PHONE", full}}, []string{"value"}},
		{`HGET user:1 phone`, []string{"value"}, [][]string{{"13800138000"}}, [][]string{{full}}, []string{"value"}},
		{`HMGET user:1 name phone`, []string{"#", "value"}, [][]string{{"1", "zhang"}, {"2", "13800138000"}},
			[][]string{{"1", MaskValue("zhang", MaskFull)}, {"2", full}}, []string{"value"}},
		{`GET user:1:phone`, []string{"value"}, [][]string{{"13800138000"}}, [][]string{{full}}, []string{"value"}},
		{`GET user:1`, []string{"value"}, [][]string{{`{"name":"a","phone":"138"}`}}, [][]string{{MaskValue(`{"name":"a","phone":"138"}`, MaskFull)}}, []string{"value"}},
		{`HGETALL order:1`, []string{"field", "value"}, [][]string{{"phone", "1"}}, [][]string{{"phone", "1"}}, nil}, // 规则限定在 user
		{`HGETALL user:1`, []string{"field", "value"}, [][]string{{"name", "zhang"}}, [][]string{{"name", "zhang"}}, nil},
	} {
		names := redisMask(c.cmd, c.cols, c.data, rules)
		if !slices.EqualFunc(c.data, c.want, slices.Equal) || !slices.Equal(names, c.names) {
			t.Errorf("%s: %q %q,应为 %q %q", c.cmd, c.data, names, c.want, c.names)
		}
	}
}
