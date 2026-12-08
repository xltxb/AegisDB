package gateway

// Redis 的集成测试(#259)。
//
// AEGISDB_TEST_REDIS=host:port/用户/口令/库号。测试会清空这个库号的库(FLUSHDB),别指到有数据的库:
//
//	docker run -d --name redis -p 6379:6379 redis:7.4 redis-server --requirepass apppw
//	AEGISDB_TEST_REDIS=127.0.0.1:6379/default/apppw/9

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/model"
)

func redisConnT(t *testing.T) *model.Connection {
	t.Helper()
	v := os.Getenv("AEGISDB_TEST_REDIS")
	if v == "" {
		t.Skip("未设置 AEGISDB_TEST_REDIS")
	}
	p := strings.SplitN(v, "/", 4)
	if len(p) < 4 {
		t.Fatal("AEGISDB_TEST_REDIS 的格式是 host:port/用户/口令/库号")
	}
	host, port := p[0], 6379
	if i := strings.LastIndexByte(host, ':'); i > 0 {
		n, err := strconv.Atoi(host[i+1:])
		if err != nil {
			t.Fatal(err)
		}
		host, port = host[:i], n
	}
	conn := &model.Connection{ID: 9259, Name: "redis", Engine: "Redis", Host: host, Port: port, Username: p[1], Password: p[2], Database: p[3]}
	t.Cleanup(func() { closeCachedRunners("redis") })
	ctx := context.Background()
	for _, q := range []string{
		"FLUSHDB",
		`HSET user:1 name zhang phone 13800138000 city 北京`,
		`HSET user:2 name li phone 13900139000`,
		`SET counter 10`,
		`SET greeting "hello world"`,
		`RPUSH queue a b c`,
		`SADD tags x y`,
		`ZADD board 1 a 2.5 b`,
		`XADD events 1-1 type login uid 1`,
		`SET bin "\xff\x00"`,
	} {
		if _, err := RealRun(ctx, conn, q, time.Minute); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return conn
}

func TestRedis_ExecuteAndBrowse(t *testing.T) {
	conn := redisConnT(t)
	ctx := context.Background()
	run := func(q string) ExecResult {
		t.Helper()
		r, err := RealRun(ctx, conn, q, time.Minute)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}
	rows := func(r ExecResult) []string {
		var out []string
		for _, row := range r.Data {
			out = append(out, strings.Join(row, "|"))
		}
		return out
	}
	expect := func(q string, cols []string, want ...string) {
		t.Helper()
		r := run(q)
		if !slices.Equal(r.Columns, cols) || !slices.Equal(rows(r), want) {
			t.Errorf("%s:\n%q %q\n应为\n%q %q", q, r.Columns, rows(r), cols, want)
		}
	}
	expect(`GET greeting`, []string{"value"}, "hello world")
	expect(`get counter`, []string{"value"}, "10")
	expect(`INCRBY counter 5`, []string{"value"}, "15")
	expect(`HGETALL user:1`, []string{"field", "value"}, "city|北京", "name|zhang", "phone|13800138000")
	expect(`HMGET user:2 name nope`, []string{"#", "value"}, "1|li", "2|(nil)")
	expect(`LRANGE queue 0 -1`, []string{"#", "value"}, "1|a", "2|b", "3|c")
	expect(`ZRANGE board 0 -1 WITHSCORES`, []string{"#", "member", "score"}, "1|a|1", "2|b|2.5")
	expect(`XRANGE events - +`, []string{"#", "id", "fields"}, `1|1-1|{"type":"login","uid":"1"}`)
	expect(`GET bin`, []string{"value"}, `"\xff\x00"`)
	expect(`SET greeting "hi there"`, []string{"value"}, "OK")
	expect(`DEL tags nope`, []string{"value"}, "1")
	if r := run(`GET nope`); len(r.Data) != 0 || !strings.Contains(r.Notice, "nil") {
		t.Errorf("不存在的键: %+v", r)
	}
	if r := run(`SCAN 0 MATCH user:* COUNT 1000`); !slices.Equal(r.Columns, []string{"key"}) || len(r.Data) != 2 || !strings.Contains(r.Notice, "游标") {
		t.Errorf("SCAN: %+v", r)
	}
	if r := run(`INFO server`); !slices.Equal(r.Columns, []string{"section", "field", "value"}) ||
		!slices.ContainsFunc(r.Data, func(row []string) bool { return row[1] == "redis_version" }) {
		t.Errorf("INFO: %+v", r)
	}
	if r := run(`CONFIG GET maxmemory-policy`); !slices.Equal(r.Columns, []string{"field", "value"}) || r.Data[0][0] != "maxmemory-policy" {
		t.Errorf("CONFIG GET: %+v", r)
	}
	if r := run(`DBSIZE`); r.Data[0][0] != "8" {
		t.Errorf("DBSIZE: %+v", r)
	}

	// 打码:HGETALL 的字段名在行里
	prev := SensitiveRulesProvider
	SensitiveRulesProvider = func() []SensitiveRule { return []SensitiveRule{{Table: "user", Column: "phone", Style: MaskFull}} }
	r := run(`HGETALL user:1`)
	SensitiveRulesProvider = prev
	if !slices.Equal(r.MaskedColumns, []string{"value"}) || slices.ContainsFunc(r.Data, func(row []string) bool { return row[1] == "13800138000" }) {
		t.Errorf("打码: %+v", r)
	}

	// 不执行的、服务器报错的
	for q, frag := range map[string]string{
		`SELECT 1`:      "\\c",
		`MULTI`:         "事务",
		`SUBSCRIBE ch`:  "订阅",
		`AUTH x`:        "连接上",
		`GET "x`:        "引号",
		`INCR greeting`: "not an integer",
		`NOSUCHCMD`:     "unknown command",
	} {
		if _, err := RealRun(ctx, conn, q, time.Minute); err == nil || !strings.Contains(err.Error(), frag) {
			t.Errorf("%s 应报错(含 %q): %v", q, frag, err)
		}
	}

	// 浏览:库号 → 键(同一前缀归组)
	groups, err := RealSchema(conn)
	if err != nil || len(groups) != 1 || groups[0].Database != conn.Database ||
		!slices.Contains(groups[0].Tables, "user:*") || !slices.Contains(groups[0].Tables, "queue") {
		t.Fatalf("库表树: %+v %v", groups, err)
	}
	cols, err := TableColumns(conn, "user:*")
	if err != nil || !slices.Contains(cols, "phone") || !slices.Contains(cols, "city") {
		t.Fatalf("字段: %v %v", cols, err)
	}
	if cols, err = TableColumns(conn, "board"); err != nil || !slices.Equal(cols, []string{"member", "score"}) {
		t.Fatalf("zset 的列: %v %v", cols, err)
	}
	tables, mcols, err := RealMetadata(conn)
	if err != nil {
		t.Fatal(err)
	}
	comments := map[string]string{}
	for _, tb := range tables {
		comments[tb.Table] = tb.Comment
	}
	if comments["user:*"] != "hash · 2 keys" || comments["queue"] != "list" {
		t.Fatalf("元数据的键: %+v", tables)
	}
	if !slices.ContainsFunc(mcols, func(c MetaColumnRow) bool { return c.Table == "user:*" && c.Name == "phone" && c.DataType == "hash" }) {
		t.Fatalf("元数据的字段: %+v", mcols)
	}
	src, err := RealObjectSource(conn, "", "table", "queue")
	if err != nil || !strings.Contains(src, `"type": "list"`) || !strings.Contains(src, `"length": 3`) {
		t.Fatalf("键的说明: %s %v", src, err)
	}
	if src, err = RealObjectSource(conn, "", "table", "user:*"); err != nil || !strings.Contains(src, `"pattern": "user:*"`) {
		t.Fatalf("一组键的说明: %s %v", src, err)
	}
	if c := Check(conn); c.Kind != CheckOK {
		t.Fatalf("连通性: %+v", c)
	}
	bad := *conn
	bad.Password = "wrong"
	if c := Check(&bad); c.Kind != CheckAuthFailed {
		t.Fatalf("口令错应归为认证失败: %+v", c)
	}
}

func TestRedis_ReadOnly(t *testing.T) {
	conn := redisConnT(t)
	ro := WithReadOnlyGuard(context.Background())
	if r, err := RealRun(ro, conn, `HGET user:1 name`, time.Minute); err != nil || r.Data[0][0] != "zhang" {
		t.Fatalf("只读下的查询应照常: %+v %v", r, err)
	}
	for _, q := range []string{`SET k v`, `DEL counter`, `EVAL "return 1" 0`, `FLUSHDB`, `JSON.GET x`, `CONFIG SET maxmemory 1`} {
		if _, err := RealRun(ro, conn, q, time.Minute); err == nil {
			t.Errorf("只读下应拒绝: %s", q)
		}
	}
	if r, err := RealRun(ro, conn, `EVAL_RO "return redis.call('get', KEYS[1])" 1 counter`, time.Minute); err != nil || r.Data[0][0] != "10" {
		t.Fatalf("只读脚本: %+v %v", r, err)
	}
	if n, err := RealRunAsyncGuarded(conn, `DEL counter`, time.Minute, nil, true); err == nil {
		t.Fatalf("只读的后台任务应拒绝写: %d", n)
	}
	if n, err := RealRunAsyncGuarded(conn, `LRANGE queue 0 -1`, time.Minute, nil, true); err != nil || n != 3 {
		t.Fatalf("只读的后台任务读: %d %v", n, err)
	}
	// 多条命令的后台任务逐条执行(#313)
	if n, err := RealRunAsyncGuarded(conn, "LRANGE queue 0 -1\nLRANGE queue 0 -1", time.Minute, nil, true); err != nil || n != 6 {
		t.Fatalf("两条读命令的后台任务: %d %v", n, err)
	}
	if _, err := RealRunAsyncGuarded(conn, "SET it:async:a 1\nSET it:async:b 2", time.Minute, nil, false); err != nil {
		t.Fatalf("两行写命令的后台任务: %v", err)
	}
	if r, err := RealRun(context.Background(), conn, `MGET it:async:a it:async:b`, time.Minute); err != nil || r.Data[0][0] != "1" || r.Data[1][0] != "2" {
		t.Fatalf("两行应各自执行: %+v %v", r, err)
	}
}

// 取消:ctx 结束后 Runner 断开执行中的那条连接(CLIENT KILL),阻塞的命令随之结束。
func TestRedis_Cancel(t *testing.T) {
	conn := redisConnT(t)
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := RealRun(ctx, conn, `BLPOP aegis_never 0`, time.Minute)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 5*time.Second {
		t.Fatalf("取消后应很快返回: %v after %s", err, time.Since(started))
	}
	rr, err := redisRunnerFor(conn)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		list, err := rr.client.ClientList(context.Background()).Result()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(list, "cmd=blpop") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("取消后服务器上的命令还在: %s", list)
		}
		time.Sleep(200 * time.Millisecond)
	}
	// 跑着的脚本:SCRIPT KILL
	ctx2, cancel2 := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel2()
	_, err = RealRun(ctx2, conn, `EVAL_RO "local t = redis.call('time')[1] + 0 while redis.call('time')[1] - t < 20 do end return 1" 0`, time.Minute)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("脚本取消: %v", err)
	}
	if r, err := RealRun(context.Background(), conn, "GET counter", time.Minute); err != nil || r.Data[0][0] != "10" {
		t.Fatalf("取消之后照常: %+v %v", r, err)
	}
}

// 发布备份点(#329):目标键不存在时 COPY 复制出一份;复制后目标就存在了。
func TestRedis_BackupCommand(t *testing.T) {
	conn := redisConnT(t)
	ctx := context.Background()
	_, _ = RealRun(ctx, conn, `DEL user:1:bak`, time.Minute)
	t.Cleanup(func() { _, _ = RealRun(context.Background(), conn, `DEL user:1:bak`, time.Minute) })
	target, err := NonSQLBackupCheck(conn.Engine, `COPY user:1 user:1:bak`)
	if err != nil || target != "user:1:bak" {
		t.Fatalf("白名单: %q %v", target, err)
	}
	if exists, err := NonSQLBackupTargetExists(conn, target); err != nil || exists {
		t.Fatalf("备份前目标不应存在: %v %v", exists, err)
	}
	if _, err := RealRun(ctx, conn, `COPY user:1 user:1:bak`, time.Minute); err != nil {
		t.Fatalf("备份: %v", err)
	}
	if r, err := RealRun(ctx, conn, `HGET user:1:bak name`, time.Minute); err != nil || r.Data[0][0] != "zhang" {
		t.Fatalf("备份的内容: %+v %v", r, err)
	}
	if exists, err := NonSQLBackupTargetExists(conn, target); err != nil || !exists {
		t.Fatalf("备份后目标应存在: %v %v", exists, err)
	}
}
