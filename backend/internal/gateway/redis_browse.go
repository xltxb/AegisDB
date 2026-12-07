package gateway

// Redis 的库表浏览与元数据(#259,ADR 0043):库号 → 键。
//
// 一个库可以有上百万个键,不能一个个列:按 SCAN 扫前 redisBrowseScan 个键,以第一个 `:` 之前的部分
// 归组 —— 同一个前缀下有多个键时显示成「前缀:*」,只有一个时显示键本身。"列"按键的类型给出:
// hash 是抽样到的字段,其余类型是固定的几列(string → value,list → index / value,set → member,
// zset → member / score,stream → id / fields)。

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
)

const (
	redisBrowseScan  = 10000 // 浏览时每个库最多扫这么多个键
	redisSampleKeys  = 20    // 一组键里抽样这么多个看类型与字段
	redisMaxKeyBytes = 1024
)

func redisRunnerFor(conn *model.Connection) (*redisRunner, error) {
	r, err := sharedRunner(conn)
	if err != nil {
		return nil, err
	}
	rr, ok := r.(*redisRunner)
	if !ok {
		return nil, errors.New("redis: unexpected runner")
	}
	return rr, nil
}

// databases:连接上填了库号就只有它;没填时是有键的库(INFO keyspace),没有键时是 0 号库。
func (r *redisRunner) databases(ctx context.Context, explicit bool) ([]int, error) {
	if explicit {
		return []int{r.db}, nil
	}
	info, err := r.client.Info(ctx, "keyspace").Result()
	if err != nil {
		return nil, err
	}
	seen := map[int]bool{r.db: true}
	for _, row := range redisInfoRows(info) {
		if n, err := strconv.Atoi(strings.TrimPrefix(row[1], "db")); err == nil && strings.HasPrefix(row[1], "db") {
			seen[n] = true
		}
	}
	out := make([]int, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Ints(out)
	return out, nil
}

// redisGroup 是浏览树里的一项:一个键,或同一前缀下的一组键。
type redisGroup struct {
	name string   // 键,或「前缀:*」
	keys []string // 扫到的键(一组时最多 redisSampleKeys 个)
	n    int      // 扫到的键数
}

// groups 扫一个库的键并归组。truncated:库里的键比扫的多。
func (r *redisRunner) groups(ctx context.Context, db int) ([]*redisGroup, bool, error) {
	c := r.clientFor(db)
	at := map[string]*redisGroup{}
	var order []string
	var cursor uint64
	seen := 0
	for {
		keys, next, err := c.Scan(ctx, cursor, "", 1000).Result()
		if err != nil {
			return nil, false, err
		}
		for _, k := range keys {
			seen++
			prefix, _, grouped := strings.Cut(k, ":")
			id := k
			if grouped {
				id = prefix + ":*"
			}
			g := at[id]
			if g == nil {
				g = &redisGroup{name: id}
				at[id] = g
				order = append(order, id)
			}
			g.n++
			if len(g.keys) < redisSampleKeys {
				g.keys = append(g.keys, k)
			}
		}
		cursor = next
		if cursor == 0 {
			break
		}
		if seen >= redisBrowseScan {
			break
		}
	}
	out := make([]*redisGroup, 0, len(order))
	for _, id := range order {
		g := at[id]
		if g.n == 1 && strings.HasSuffix(g.name, ":*") {
			g.name = g.keys[0] // 前缀下只有一个键:显示键本身
		}
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, cursor != 0, nil
}

func redisSchema(conn *model.Connection) ([]SchemaGroup, error) {
	r, err := redisRunnerFor(conn)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dbs, err := r.databases(ctx, strings.TrimSpace(conn.Database) != "")
	if err != nil {
		return nil, err
	}
	out := []SchemaGroup{}
	n := 0
	for _, d := range dbs {
		gs, _, err := r.groups(ctx, d)
		if err != nil {
			return nil, err
		}
		names := make([]string, 0, len(gs))
		for _, g := range gs {
			names = append(names, g.name)
		}
		out = append(out, SchemaGroup{Database: strconv.Itoa(d), Tables: names})
		if n += len(names) + 1; n >= maxSchemaRows {
			break
		}
	}
	return out, nil
}

// redisShape 是一组键的类型与"列"。
type redisShape struct {
	types  []string
	fields []string // 列名
	typed  map[string]string
}

// shape 看一组键:类型(多种时都列出),hash 的字段取抽样到的并集。
func (r *redisRunner) shape(ctx context.Context, db int, keys []string) (*redisShape, error) {
	c := r.clientFor(db)
	sh := &redisShape{typed: map[string]string{}}
	seenType := map[string]bool{}
	seenField := map[string]bool{}
	addField := func(f, t string) {
		if !seenField[f] {
			seenField[f] = true
			sh.fields = append(sh.fields, f)
			sh.typed[f] = t
		}
	}
	for _, k := range keys {
		t, err := c.Type(ctx, k).Result()
		if err != nil {
			return nil, err
		}
		if t == "none" {
			continue
		}
		if !seenType[t] {
			seenType[t] = true
			sh.types = append(sh.types, t)
		}
		switch t {
		case "hash":
			fs, _, err := c.HScan(ctx, k, 0, "", 100).Result()
			if err != nil {
				return nil, err
			}
			for i := 0; i < len(fs); i += 2 {
				addField(fs[i], "hash")
			}
		case "string":
			addField("value", t)
		case "list":
			addField("index", t)
			addField("value", t)
		case "set":
			addField("member", t)
		case "zset":
			addField("member", t)
			addField("score", t)
		case "stream":
			addField("id", t)
			addField("fields", t)
		default:
			addField("value", t)
		}
	}
	return sh, nil
}

// redisKeyArg:浏览接口传来的键名(或「前缀:*」)。键可以是任意字节,只限长度与控制字符。
func redisKeyArg(name string) (string, error) {
	if name == "" || len(name) > redisMaxKeyBytes || strings.ContainsAny(name, "\r\n\x00") {
		return "", apimsg.Errorf("非法的对象名")
	}
	return name, nil
}

// keysOf:键,或「前缀:*」那一组里抽样的键。
func (r *redisRunner) keysOf(ctx context.Context, db int, name string) ([]string, error) {
	if prefix, ok := strings.CutSuffix(name, ":*"); ok {
		keys, _, err := r.clientFor(db).Scan(ctx, 0, redisGlobEscape(prefix)+":*", 1000).Result()
		if err != nil {
			return nil, err
		}
		if len(keys) > redisSampleKeys {
			keys = keys[:redisSampleKeys]
		}
		return keys, nil
	}
	return []string{name}, nil
}

// redisGlobEscape 转义 SCAN MATCH 的通配符。
func redisGlobEscape(s string) string {
	var b strings.Builder
	for _, ch := range s {
		if strings.ContainsRune(`*?[]\`, ch) {
			b.WriteByte('\\')
		}
		b.WriteRune(ch)
	}
	return b.String()
}

func redisColumns(conn *model.Connection, name string) ([]string, error) {
	name, err := redisKeyArg(name)
	if err != nil {
		return nil, ErrBadTableName
	}
	r, err := redisRunnerFor(conn)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	keys, err := r.keysOf(ctx, r.db, name)
	if err != nil {
		return nil, err
	}
	sh, err := r.shape(ctx, r.db, keys)
	if err != nil {
		return nil, err
	}
	if sh.fields == nil {
		return []string{}, nil
	}
	return sh.fields, nil
}

func realMetadataRedis(conn *model.Connection) ([]MetaTableRow, []MetaColumnRow, error) {
	r, err := redisRunnerFor(conn)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), metadataTimeout)
	defer cancel()
	dbs, err := r.databases(ctx, strings.TrimSpace(conn.Database) != "")
	if err != nil {
		return nil, nil, err
	}
	tables, cols := []MetaTableRow{}, []MetaColumnRow{}
	for _, d := range dbs {
		gs, _, err := r.groups(ctx, d)
		if err != nil {
			return nil, nil, err
		}
		db := strconv.Itoa(d)
		for _, g := range gs {
			sh, err := r.shape(ctx, d, g.keys)
			if err != nil {
				return nil, nil, err
			}
			comment := strings.Join(sh.types, "|")
			if g.n > 1 {
				comment += " · " + strconv.Itoa(g.n) + " keys"
			}
			tables = append(tables, MetaTableRow{Database: db, Table: g.name, Kind: "table", Comment: comment})
			for i, f := range sh.fields {
				cols = append(cols, MetaColumnRow{Database: db, Table: g.name, Ordinal: i + 1, Name: f, DataType: sh.typed[f],
					Nullable: sh.typed[f] == "hash"})
			}
			if len(cols) >= maxMetaRows {
				return tables, cols, ErrMetaTruncated
			}
		}
	}
	return tables, cols, nil
}

// redisObjectSource:一个键(或一组键)的说明,写成 JSON:类型、编码、过期时间、长度、占用内存;一组键时
// 另给扫到的键数与样例。
func redisObjectSource(conn *model.Connection, scope, typ, name string) (string, error) {
	if typ != "table" {
		return "", apimsg.Errorf("引擎 %q 暂不支持对象浏览", conn.Engine)
	}
	name, err := redisKeyArg(name)
	if err != nil {
		return "", err
	}
	r, err := redisRunnerFor(conn)
	if err != nil {
		return "", err
	}
	db := r.db
	if scope != "" {
		if db, err = redisDBNumber(scope); err != nil {
			return "", err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), objectQueryTimeout)
	defer cancel()
	keys, err := r.keysOf(ctx, db, name)
	if err != nil {
		return "", err
	}
	describe := func(k string) (map[string]any, error) {
		c := r.clientFor(db)
		t, err := c.Type(ctx, k).Result()
		if err != nil {
			return nil, err
		}
		if t == "none" {
			return nil, nil
		}
		info := map[string]any{"key": k, "type": t}
		if ttl, err := c.Do(ctx, "TTL", k).Int64(); err == nil {
			info["ttl"] = ttl // -1:不过期
		}
		if enc, err := c.ObjectEncoding(ctx, k).Result(); err == nil {
			info["encoding"] = enc
		}
		if mem, err := c.MemoryUsage(ctx, k).Result(); err == nil {
			info["memoryBytes"] = mem
		}
		var length *redis.IntCmd
		switch t {
		case "string":
			length = c.StrLen(ctx, k)
		case "list":
			length = c.LLen(ctx, k)
		case "set":
			length = c.SCard(ctx, k)
		case "zset":
			length = c.ZCard(ctx, k)
		case "hash":
			length = c.HLen(ctx, k)
		case "stream":
			length = c.XLen(ctx, k)
		}
		if length != nil {
			if n, err := length.Result(); err == nil {
				info["length"] = n
			}
		}
		return info, nil
	}
	var doc any
	if strings.HasSuffix(name, ":*") {
		var samples []any
		for _, k := range keys {
			d, err := describe(k)
			if err != nil {
				return "", err
			}
			if d != nil {
				samples = append(samples, d)
			}
		}
		doc = map[string]any{"pattern": name, "sampled": samples}
	} else {
		d, err := describe(name)
		if err != nil {
			return "", err
		}
		if d == nil {
			return "", apimsg.Errorf("没有找到键 %s", name)
		}
		doc = d
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", err
	}
	return string(b), nil
}
