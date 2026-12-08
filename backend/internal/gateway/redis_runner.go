package gateway

// Redis 的 Runner(#259,ADR 0043):把解析好的命令(redis_judge.go)原样经 go-redis v9 发给服务器。
//
//   - 每条命令借一条独占的连接执行,先取这条连接的 CLIENT ID。取消(ctx 结束)时用另一条连接
//     CLIENT KILL ID 断开它(阻塞命令随之结束),跑着的脚本先 SCRIPT KILL / FUNCTION KILL。
//   - 会话状态命令(SELECT、MULTI / EXEC、WATCH、订阅、MONITOR …)不执行:连接是共用的连接池。
//   - 只读执行没有数据库层面的手段;网关只放行判定为读的命令(redisReadOnlyCmd)。
//   - 结果按回复的形状成表:单值一列;数组按序号;映射(HGETALL、CONFIG GET)两列;SCAN 系列给出这一页,
//     下一页的游标写在提示里;INFO 拆成段、项、值三列。

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/engines"
	"aegisdb/internal/model"
)

func init() { RegisterRunner(engines.Redis, newRedisRunner) }

// redisMaxDB:库号的上限(Redis 默认 16 个库,配置可以更多)。
const redisMaxDB = 1000

type redisRunner struct {
	opts   redis.Options // 各库的客户端共用的选项(DB 另填)
	db     int           // 连接的库号
	mu     sync.Mutex
	byDB   map[int]*redis.Client
	client *redis.Client // 连接的库
}

// CheckRedisDatabase 检查库字段:不填(0)或库号。
func CheckRedisDatabase(db string) error {
	_, err := redisDBNumber(db)
	return err
}

func redisDBNumber(db string) (int, error) {
	db = strings.TrimSpace(db)
	if db == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(db)
	if err != nil || n < 0 || n >= redisMaxDB {
		return 0, apimsg.Errorf("Redis 的库是库号(0、1、2 …):%s", db)
	}
	return n, nil
}

// CheckRedisOptions 检查引擎参数:tls 只能是 true / false。
func CheckRedisOptions(opts map[string]string) error {
	_, err := redisTLS(opts["tls"])
	return err
}

func redisTLS(v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "false", "0", "no", "off":
		return false, nil
	case "true", "1", "yes", "on":
		return true, nil
	}
	return false, apimsg.Errorf("Redis 的 tls 只能填 true 或 false")
}

func newRedisRunner(conn *model.Connection) (Runner, error) {
	pw, _, err := ConnCredentials(conn)
	if err != nil {
		return nil, err
	}
	host := strings.Trim(strings.TrimSpace(conn.Host), "[]")
	if host == "" || !ValidHost(host) {
		return nil, apimsg.Errorf("Redis 地址写法不对:%s", conn.Host)
	}
	port := conn.Port
	if port <= 0 {
		port = 6379
	}
	db, err := redisDBNumber(conn.Database)
	if err != nil {
		return nil, err
	}
	if err := CheckRedisOptions(conn.EngineOptions); err != nil {
		return nil, err
	}
	o := redis.Options{
		Addr:     net.JoinHostPort(host, strconv.Itoa(port)),
		Username: conn.Username,
		Password: pw,
		Protocol: 3,
		// 不发 CLIENT SETINFO(老版本不认);连接名写 aegisdb,CLIENT LIST 里认得出网关的连接
		DisableIdentity: true,
		ClientName:      "aegisdb",
		DialTimeout:     10 * time.Second,
		// 慢命令(KEYS、BLPOP …)的时限由 ctx 管,不另设读超时
		ReadTimeout:           -1,
		WriteTimeout:          10 * time.Second,
		ContextTimeoutEnabled: true,
		PoolSize:              10,
		MaxRetries:            -1, // 不重试:写命令重发一次就是写两次
	}
	if useTLS, _ := redisTLS(conn.EngineOptions["tls"]); useTLS {
		o.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}
	}
	r := &redisRunner{opts: o, db: db, byDB: map[int]*redis.Client{}}
	r.client = r.clientFor(db)
	return r, nil
}

// clientFor 给出某个库的客户端(浏览别的库时才建)。
func (r *redisRunner) clientFor(db int) *redis.Client {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c := r.byDB[db]; c != nil {
		return c
	}
	o := r.opts
	o.DB = db
	if db != r.db {
		o.PoolSize = 2
	}
	c := redis.NewClient(&o)
	r.byDB[db] = c
	return c
}

func (r *redisRunner) Caps() RunnerCaps { return RunnerCaps{ReadOnly: true} }

func (r *redisRunner) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.byDB {
		_ = c.Close()
	}
	r.byDB = map[int]*redis.Client{}
	return nil
}

func (r *redisRunner) Ping(ctx context.Context) error {
	err := r.client.Ping(ctx).Err()
	if err != nil && redisAuthErr(err) {
		return fmt.Errorf("%w: %v", ErrRunnerAuth, err)
	}
	return err
}

func redisAuthErr(err error) bool {
	s := err.Error()
	return strings.Contains(s, "WRONGPASS") || strings.Contains(s, "NOAUTH") || strings.Contains(s, "invalid password") ||
		strings.Contains(s, "invalid username-password")
}

// redisRefusal:不执行的命令给出的说明;要执行时返回 nil。
func redisRefusal(c *redisCmd, readOnly bool) error {
	v := redisVerbOf(c)
	hint, refused := redisSessionCmds[v]
	if !refused {
		hint, refused = redisSessionCmds[c.Name]
	}
	if refused {
		switch hint {
		case "db":
			return apimsg.Errorf("SELECT 不在网关执行:切库用终端的 \\c 库号,或在连接上填库号")
		case "tx":
			return apimsg.Errorf("%s 不在网关执行:网关不支持事务,每条命令独立执行", v)
		case "sub":
			return apimsg.Errorf("%s 不在网关执行:网关不支持订阅", v)
		case "hold":
			return apimsg.Errorf("%s 不在网关执行:它会一直占着连接", v)
		case "auth":
			return apimsg.Errorf("AUTH 不在网关执行:账号在连接上配置")
		}
		return apimsg.Errorf("%s 不在网关执行:网关的连接由网关管理", v)
	}
	if readOnly && !redisReadOnlyCmd(c) {
		return apimsg.Errorf("只读执行只能运行读命令")
	}
	return nil
}

func (r *redisRunner) Run(ctx context.Context, cmd string, opts RunOptions) (RunResult, error) {
	c, err := redisParse(cmd)
	if err != nil {
		return RunResult{}, err
	}
	if err := redisRefusal(c, opts.ReadOnly); err != nil {
		return RunResult{}, err
	}
	conn := r.client.Conn()
	id, err := conn.ClientID(ctx).Result()
	if err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return RunResult{}, ctx.Err()
		}
		if redisAuthErr(err) {
			return RunResult{}, fmt.Errorf("%w: %v", ErrRunnerAuth, err)
		}
		conn = r.client.Conn()
		id = 0 // 账号没有 CLIENT ID 的权限:照样执行,取消时只能等驱动按时限断开
	}
	// 跑脚本时先备好一条连好的连接:脚本跑着时服务器只认 SCRIPT KILL / FUNCTION KILL,新连接连认证都过不了
	var killer *redis.Conn
	if redisScriptCmd(c) {
		killer = r.client.Conn()
		defer killer.Close()
		if err := killer.Ping(ctx).Err(); err != nil {
			_ = conn.Close()
			return RunResult{}, err
		}
	}
	args := make([]any, 0, len(c.Args)+1)
	args = append(args, c.Name)
	for _, a := range c.Args {
		args = append(args, a)
	}
	type reply struct {
		v   any
		err error
	}
	// 连接由执行的那一边还回去:取消时它可能还在读回复
	done := make(chan reply, 1)
	go func() {
		v, err := conn.Do(ctx, args...).Result()
		_ = conn.Close()
		done <- reply{v, err}
	}()
	var rep reply
	select {
	case rep = <-done:
		// 驱动按 ctx 的截止时间给连接设了读超时,可能比 ctx 自己的计时器先到(这时 ctx.Err() 还是 nil),
		// 也可能和 ctx.Done() 同时就绪而被 select 选中:两种都是取消,照样要停掉服务器上的命令
		if rep.err != nil && (ctx.Err() != nil || errors.Is(rep.err, os.ErrDeadlineExceeded)) {
			r.kill(id, c, killer)
			if ctx.Err() != nil {
				return RunResult{}, ctx.Err()
			}
			return RunResult{}, context.DeadlineExceeded
		}
	case <-ctx.Done():
		r.kill(id, c, killer)
		select { // 连接被断开后,读回复的那一边很快返回
		case <-done:
		case <-time.After(5 * time.Second):
		}
		return RunResult{}, ctx.Err()
	}
	if errors.Is(rep.err, redis.Nil) {
		return RunResult{Columns: []string{"value"}, Rows: rowsOf(nil), Notice: "(nil)"}, nil
	}
	if rep.err != nil {
		return RunResult{}, rep.err
	}
	return redisResult(c, rep.v, opts.MaxRows), nil
}

// kill 停掉一条执行中的命令:跑着的脚本先停(只有没写过数据的脚本停得下),再断开那条连接。
func (r *redisRunner) kill(id int64, c *redisCmd, killer *redis.Conn) {
	// 服务器要等脚本跑满忙碌阈值(busy-reply-threshold,默认 5 秒,从脚本开始算)才处理 SCRIPT KILL;
	// 取消可能发生在脚本刚开始时,时限要盖得住整个阈值再留余量。
	wait := 5 * time.Second
	if killer != nil {
		wait = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if killer != nil {
		switch c.Name {
		case "FCALL", "FCALL_RO":
			_ = killer.Do(ctx, "FUNCTION", "KILL").Err()
		default:
			_ = killer.Do(ctx, "SCRIPT", "KILL").Err()
		}
	}
	if id > 0 {
		if killer != nil {
			_ = killer.Do(ctx, "CLIENT", "KILL", "ID", id).Err()
		} else {
			_ = r.client.Do(ctx, "CLIENT", "KILL", "ID", id).Err()
		}
	}
}

func redisScriptCmd(c *redisCmd) bool {
	switch c.Name {
	case "EVAL", "EVALSHA", "EVAL_RO", "EVALSHA_RO", "FCALL", "FCALL_RO":
		return true
	}
	return false
}

func rowsOf(rows [][]string) func(func([]string, error) bool) {
	return func(yield func([]string, error) bool) {
		for _, row := range rows {
			if !yield(row, nil) {
				return
			}
		}
	}
}

// redisResult 把一份回复排成表。
func redisResult(c *redisCmd, v any, maxRows int) RunResult {
	limit := func(rows [][]string) [][]string {
		if maxRows > 0 && len(rows) > maxRows+1 {
			return rows[:maxRows+1] // 多一行,让网关看得出截断
		}
		return rows
	}
	res := RunResult{}
	switch c.Name {
	case "SCAN", "SSCAN", "HSCAN", "ZSCAN":
		if a, ok := v.([]any); ok && len(a) == 2 {
			items, _ := a[1].([]any)
			res.Notice = fmt.Sprintf("下一页的游标:%s(0 表示已经扫完)", redisCell(a[0]))
			switch c.Name {
			case "HSCAN", "ZSCAN":
				second := "value"
				if c.Name == "ZSCAN" {
					second = "score"
				}
				first := "field"
				if c.Name == "ZSCAN" {
					first = "member"
				}
				res.Columns = []string{first, second}
				var rows [][]string
				for i := 0; i+1 < len(items); i += 2 {
					rows = append(rows, []string{redisCell(items[i]), redisCell(items[i+1])})
				}
				res.Rows = rowsOf(limit(rows))
			default:
				col := "key"
				if c.Name == "SSCAN" {
					col = "member"
				}
				res.Columns = []string{col}
				var rows [][]string
				for _, it := range items {
					rows = append(rows, []string{redisCell(it)})
				}
				res.Rows = rowsOf(limit(rows))
			}
			return res
		}
	case "INFO":
		if s, ok := v.(string); ok {
			res.Columns = []string{"section", "field", "value"}
			res.Rows = rowsOf(limit(redisInfoRows(s)))
			return res
		}
	}
	switch x := v.(type) {
	case map[any]any:
		res.Columns = []string{"field", "value"}
		keys := make([]string, 0, len(x))
		vals := map[string]string{}
		for k, val := range x {
			ks := redisCell(k)
			keys = append(keys, ks)
			vals[ks] = redisCell(val)
		}
		sort.Strings(keys)
		rows := make([][]string, 0, len(keys))
		for _, k := range keys {
			rows = append(rows, []string{k, vals[k]})
		}
		res.Rows = rowsOf(limit(rows))
	case []any:
		res.Columns, res.Rows = redisArray(c, x, limit)
	default:
		res.Columns = []string{"value"}
		res.Rows = rowsOf([][]string{{redisCell(v)}})
	}
	return res
}

// redisArray:数组回复。元素都是等长的数组时(ZRANGE … WITHSCORES、XRANGE …)每个元素一行、按位置成列;
// 否则一个元素一行。行首是从 1 起的序号(与 redis-cli 一样)。
func redisArray(c *redisCmd, a []any, limit func([][]string) [][]string) ([]string, func(func([]string, error) bool)) {
	width := -1
	for _, e := range a {
		inner, ok := e.([]any)
		if !ok || (width >= 0 && len(inner) != width) {
			width = -1
			break
		}
		width = len(inner)
	}
	var rows [][]string
	if width > 0 {
		cols := []string{"#"}
		switch {
		case width == 2 && c.hasArg("WITHSCORES"):
			cols = append(cols, "member", "score")
		case width == 2 && (c.Name == "XRANGE" || c.Name == "XREVRANGE"):
			cols = append(cols, "id", "fields")
		default:
			for i := 1; i <= width; i++ {
				cols = append(cols, strconv.Itoa(i))
			}
		}
		for i, e := range a {
			inner := e.([]any)
			row := []string{strconv.Itoa(i + 1)}
			for j, x := range inner {
				if j == 1 && cols[2] == "fields" {
					row = append(row, redisPairsJSON(x))
					continue
				}
				row = append(row, redisCell(x))
			}
			rows = append(rows, row)
		}
		return cols, rowsOf(limit(rows))
	}
	for i, e := range a {
		rows = append(rows, []string{strconv.Itoa(i + 1), redisCell(e)})
	}
	return []string{"#", "value"}, rowsOf(limit(rows))
}

// redisPairsJSON:[f1, v1, f2, v2 …](流的条目)写成 JSON 对象。
func redisPairsJSON(v any) string {
	a, ok := v.([]any)
	if !ok || len(a)%2 != 0 {
		return redisCell(v)
	}
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i+1 < len(a); i += 2 {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(redisCell(a[i]))
		val, _ := json.Marshal(redisCell(a[i+1]))
		b.Write(k)
		b.WriteByte(':')
		b.Write(val)
	}
	b.WriteByte('}')
	return b.String()
}

// redisInfoRows:INFO 的文本拆成(段, 项, 值)。
func redisInfoRows(s string) [][]string {
	var rows [][]string
	section := ""
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case line == "":
		case strings.HasPrefix(line, "# "):
			section = strings.TrimSpace(line[2:])
		default:
			k, v, _ := strings.Cut(line, ":")
			rows = append(rows, []string{section, k, v})
		}
	}
	return rows
}

// redisCell 把回复里的一个值写成单元格:字符串原样(不是 UTF-8 的写成带转义的引号串);嵌套的数组 / 映射
// 写成 JSON;nil 写 (nil)。
func redisCell(v any) string {
	switch x := v.(type) {
	case nil:
		return "(nil)"
	case string:
		if !utf8.ValidString(x) {
			return strconv.Quote(x)
		}
		return x
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		switch {
		case math.IsInf(x, 1):
			return "inf"
		case math.IsInf(x, -1):
			return "-inf"
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		if x {
			return "true"
		}
		return "false"
	case *big.Int:
		return x.String()
	case redis.Error:
		return "(error) " + x.Error()
	case error:
		return "(error) " + x.Error()
	case []any, map[any]any:
		b, err := json.Marshal(redisJSONable(x))
		if err != nil {
			return fmt.Sprint(x)
		}
		return string(b)
	}
	return fmt.Sprint(v)
}

func redisJSONable(v any) any {
	switch x := v.(type) {
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = redisJSONable(e)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[redisCell(k)] = redisJSONable(e)
		}
		return out
	case nil:
		return nil
	case int64, float64, bool:
		if f, ok := x.(float64); ok && (math.IsInf(f, 0) || math.IsNaN(f)) {
			return redisCell(f)
		}
		return x
	}
	return redisCell(v)
}
