package gateway

// Azure Cosmos DB(NoSQL API)的 Runner、库表浏览、元数据与打码补充(#283,ADR 0047)。
//
//   - 查询:按 FROM 的容器名发给那个容器;按页取,读到结果上限多一条就停,不往下翻。网关模式只支持有限的跨分区查询
//     (简单的投影与过滤),不支持的由服务器报错。
//   - 操作:白名单里的条目读写与容器管理,参数是 JSON。条目操作不带服务器端触发器。
//   - 取消:请求跟着 ctx;ctx 结束时请求断开、翻页停下。Cosmos DB 的请求都是单次的,服务器上没有长时间运行的操作。
//   - 不重试写:写请求重发一次可能写两次(驱动只重试读与限流)。
//   - 只读执行:Cosmos DB 没有只读会话;网关只放行判定为读的命令(要数据库层面的保证,用只读密钥)。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/engines"
	"aegisdb/internal/model"
)

func init() { RegisterRunner(engines.CosmosDB, newCosmosRunner) }

const (
	cosmosKeyTTL      = 5 * time.Minute
	cosmosSampleItems = 20
)

var cosmosNameRe = regexp.MustCompile(`^[A-Za-z0-9_\-.]{1,255}$`)

type cosmosRunner struct {
	client *azcosmos.Client
	db     string

	mu   sync.Mutex
	keys map[string]cosmosKeyEntry
}

type cosmosKeyEntry struct {
	paths []string
	at    time.Time
}

// CheckCosmosDatabase / CheckCosmosOptions:保存连接时的写法检查。
func CheckCosmosDatabase(db string) error {
	if db == "" || !cosmosNameRe.MatchString(db) {
		return apimsg.Errorf("Cosmos DB 的数据库名写法不对:%s", db)
	}
	return nil
}

func CheckCosmosOptions(opts map[string]string) error {
	_, err := cosmosTLS(opts["tls"])
	return err
}

func cosmosTLS(v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "true", "1", "yes", "on":
		return true, nil
	case "false", "0", "no", "off":
		return false, nil
	}
	return false, apimsg.Errorf("Cosmos DB 的 tls 只能填 true 或 false")
}

func newCosmosRunner(conn *model.Connection) (Runner, error) {
	_, key, err := ConnCredentials(conn)
	if err != nil {
		return nil, err
	}
	host := strings.Trim(strings.TrimSpace(conn.Host), "[]")
	if host == "" || !ValidHost(host) {
		return nil, apimsg.Errorf("Cosmos DB 地址写法不对:%s", conn.Host)
	}
	db := strings.TrimSpace(conn.Database)
	if err := CheckCosmosDatabase(db); err != nil {
		return nil, err
	}
	useTLS, err := cosmosTLS(conn.EngineOptions["tls"])
	if err != nil {
		return nil, err
	}
	port := conn.Port
	if port <= 0 {
		port = 443
	}
	scheme := "https"
	if !useTLS {
		scheme = "http"
	}
	cred, err := azcosmos.NewKeyCredential(key)
	if err != nil {
		return nil, apimsg.Errorf("Cosmos DB 的账号密钥写法不对")
	}
	opts := &azcosmos.ClientOptions{}
	opts.InsecureAllowCredentialWithHTTP = !useTLS // 只给本机模拟器的 HTTP 端口
	opts.Retry = policy.RetryOptions{MaxRetries: -1}
	opts.Transport = &http.Client{Transport: &http.Transport{
		Proxy:               nil,
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		MaxIdleConnsPerHost: 10,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}}
	client, err := azcosmos.NewClientWithKey(scheme+"://"+net.JoinHostPort(host, strconv.Itoa(port))+"/", cred, opts)
	if err != nil {
		return nil, err
	}
	return &cosmosRunner{client: client, db: db, keys: map[string]cosmosKeyEntry{}}, nil
}

func (r *cosmosRunner) Caps() RunnerCaps { return RunnerCaps{ReadOnly: true} }
func (r *cosmosRunner) Close() error     { r.client.Close(); return nil }

func (r *cosmosRunner) Ping(ctx context.Context) error {
	d, err := r.client.NewDatabase(r.db)
	if err != nil {
		return err
	}
	_, err = d.Read(ctx, nil)
	return cosmosErr(ctx, err)
}

// cosmosErr:认证失败归为 ErrRunnerAuth;服务器的报错留状态码与说明。
func cosmosErr(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var re *azcore.ResponseError
	if errors.As(err, &re) {
		msg := cosmosErrMessage(re)
		if re.StatusCode == http.StatusUnauthorized || re.StatusCode == http.StatusForbidden && strings.Contains(strings.ToLower(msg), "auth") {
			return fmt.Errorf("%w: %s", ErrRunnerAuth, msg)
		}
		return errors.New(msg)
	}
	return err
}

// cosmosErrMessage:状态码加服务器的说明(错误文本里那段 JSON 的 message,或模拟器的 Errors),不带驱动附带的请求明细。
func cosmosErrMessage(re *azcore.ResponseError) string {
	text := re.Error()
	if a, b := strings.Index(text, "{"), strings.LastIndex(text, "}"); a >= 0 && b > a {
		var e struct {
			Code    string   `json:"code"`
			Message string   `json:"message"`
			Errors  []string `json:"Errors"`
		}
		if json.Unmarshal([]byte(text[a:b+1]), &e) == nil {
			msg := e.Message
			if msg == "" && len(e.Errors) > 0 {
				msg = strings.Join(e.Errors, "; ")
			}
			if k := strings.Index(msg, "\r\n"); k > 0 {
				msg = msg[:k]
			}
			if k := strings.Index(msg, "ActivityId"); k > 0 {
				msg = strings.TrimRight(msg[:k], " ,;")
			}
			if msg != "" {
				code := e.Code
				if code == "" {
					code = http.StatusText(re.StatusCode)
				}
				return fmt.Sprintf("%d %s: %s", re.StatusCode, code, msg)
			}
		}
	}
	return fmt.Sprintf("%d %s", re.StatusCode, http.StatusText(re.StatusCode))
}

func (r *cosmosRunner) container(name string) (*azcosmos.ContainerClient, error) {
	if !cosmosNameRe.MatchString(name) {
		return nil, apimsg.Errorf("容器名写法不对:%s", name)
	}
	return r.client.NewContainer(r.db, name)
}

// partitionPaths:容器的分区键路径(/a、/a/b;层级分区键有多条)。带缓存。
func (r *cosmosRunner) partitionPaths(ctx context.Context, name string) ([]string, error) {
	r.mu.Lock()
	if e, ok := r.keys[name]; ok && time.Since(e.at) < cosmosKeyTTL {
		r.mu.Unlock()
		return e.paths, nil
	}
	r.mu.Unlock()
	c, err := r.container(name)
	if err != nil {
		return nil, err
	}
	resp, err := c.Read(ctx, nil)
	if err != nil {
		return nil, cosmosErr(ctx, err)
	}
	paths := resp.ContainerProperties.PartitionKeyDefinition.Paths
	r.mu.Lock()
	r.keys[name] = cosmosKeyEntry{paths: paths, at: time.Now()}
	r.mu.Unlock()
	return paths, nil
}

// cosmosPK:JSON 里的分区键值 → azcosmos 的分区键(字符串、数字、布尔、null;数组是层级分区键)。
func cosmosPK(v any, present bool) (azcosmos.PartitionKey, error) {
	if !present {
		return azcosmos.PartitionKey{}, apimsg.Errorf("要写 partitionKey(分区键的值)")
	}
	add := func(pk azcosmos.PartitionKey, x any) (azcosmos.PartitionKey, error) {
		switch y := x.(type) {
		case nil:
			return pk.AppendNull(), nil
		case string:
			return pk.AppendString(y), nil
		case bool:
			return pk.AppendBool(y), nil
		case json.Number:
			f, err := y.Float64()
			if err != nil {
				return pk, apimsg.Errorf("partitionKey 的数字写法不对")
			}
			return pk.AppendNumber(f), nil
		}
		return pk, apimsg.Errorf("partitionKey 只能是字符串、数字、布尔、null,或它们的数组")
	}
	if arr, ok := v.([]any); ok {
		pk := azcosmos.NewPartitionKey()
		for _, x := range arr {
			var err error
			if pk, err = add(pk, x); err != nil {
				return pk, err
			}
		}
		return pk, nil
	}
	return add(azcosmos.NewPartitionKey(), v)
}

// ---------------------------------------------------------------- 执行

func (r *cosmosRunner) Run(ctx context.Context, cmd string, opts RunOptions) (RunResult, error) {
	c, err := cosmosParse(cmd)
	if err != nil {
		return RunResult{}, err
	}
	if opts.ReadOnly && !cosmosReadOnlyCmd(c) {
		return RunResult{}, apimsg.Errorf("只读执行只能运行读命令")
	}
	limit := opts.MaxRows + 1
	if opts.MaxRows <= 0 {
		limit = 1000
	}
	if c.Query != nil {
		return r.runQuery(ctx, c, limit)
	}
	if _, ok := cosmosOps[c.Op]; !ok {
		return RunResult{}, apimsg.Errorf("网关不执行 Cosmos DB 操作 %s(不在支持的清单里)", c.Op)
	}
	return r.runOp(ctx, c, limit)
}

func (r *cosmosRunner) runQuery(ctx context.Context, c *cosmosCmd, limit int) (RunResult, error) {
	cc, err := r.container(c.Query.Container)
	if err != nil {
		return RunResult{}, err
	}
	pager := cc.NewQueryItemsPager(c.Text, azcosmos.NewPartitionKey(), &azcosmos.QueryOptions{PageSizeHint: int32(min(limit, 1000))})
	var items [][]byte
	var ru float32
	more := false
	for pager.More() {
		if err := ctx.Err(); err != nil {
			return RunResult{}, err
		}
		page, err := pager.NextPage(ctx)
		if err != nil {
			return RunResult{}, cosmosErr(ctx, err)
		}
		ru += page.RequestCharge
		items = append(items, page.Items...)
		if len(items) >= limit {
			more = pager.More()
			break
		}
	}
	if len(items) > limit {
		items = items[:limit]
	}
	notice := fmt.Sprintf("消耗 %.2f RU", ru)
	if more {
		notice = "还有更多结果,只读了前 " + strconv.Itoa(len(items)) + " 条;" + notice
	}
	return cosmosItems(items, limit, notice), nil
}

// cosmosItems:一条条目一行;系统属性(_rid、_self、_etag、_attachments、_ts)不显示;标量结果(SELECT VALUE …)一列 value。
func cosmosItems(items [][]byte, limit int, notice string) RunResult {
	t := newESTable("id")
	scalar := false
	for _, b := range items {
		v, err := esDecodeOrdered(b)
		if err != nil {
			continue
		}
		o, ok := v.(esObj)
		if !ok {
			scalar = true
			t.add(esObj{{"value", v}})
			continue
		}
		row := esObj{}
		for _, kv := range o {
			switch kv.K {
			case "_rid", "_self", "_etag", "_attachments", "_ts", "_lsn":
				continue
			}
			row = append(row, kv)
		}
		t.add(row)
	}
	// 投影里没有 id(或全是标量)时,排在最前的 id 列是空的:去掉
	allEmpty := true
	for _, r := range t.rows {
		allEmpty = allEmpty && r[0] == ""
	}
	if allEmpty && len(t.cols) > 1 || (scalar && allEmpty) {
		t.cols = t.cols[1:]
		for i := range t.rows {
			t.rows[i] = t.rows[i][1:]
		}
	}
	res := t.result(limit, notice)
	return res
}

func (r *cosmosRunner) runOp(ctx context.Context, c *cosmosCmd, limit int) (RunResult, error) {
	b := c.Body
	str := func(k string) string { s, _ := b[k].(string); return s }
	if c.Op == "ListContainers" {
		names, err := r.containers(ctx)
		if err != nil {
			return RunResult{}, err
		}
		rows := make([][]string, len(names))
		for i, n := range names {
			rows[i] = []string{n}
		}
		return RunResult{Columns: []string{"container"}, Rows: rowsOf(rows)}, nil
	}
	if c.Op == "CreateContainer" {
		return r.createContainer(ctx, b)
	}
	if str("container") == "" {
		return RunResult{}, apimsg.Errorf("%s 要写 container(容器名)", c.Op)
	}
	cc, err := r.container(str("container"))
	if err != nil {
		return RunResult{}, err
	}
	done := func(resp azcosmos.ItemResponse, verb string) RunResult {
		return RunResult{Affected: 1, Notice: fmt.Sprintf("%s · 消耗 %.2f RU", verb, resp.RequestCharge)}
	}
	switch c.Op {
	case "ReadContainer":
		resp, err := cc.Read(ctx, nil)
		if err != nil {
			return RunResult{}, cosmosErr(ctx, err)
		}
		return cosmosFieldValue(resp.ContainerProperties)
	case "ReadThroughput":
		resp, err := cc.ReadThroughput(ctx, nil)
		if err != nil {
			return RunResult{}, cosmosErr(ctx, err)
		}
		return cosmosFieldValue(resp.ThroughputProperties)
	case "DeleteContainer":
		if _, err := cc.Delete(ctx, nil); err != nil {
			return RunResult{}, cosmosErr(ctx, err)
		}
		r.mu.Lock()
		delete(r.keys, str("container"))
		r.mu.Unlock()
		return RunResult{AffectedUnknown: true, Notice: "已删除容器 " + str("container")}, nil
	case "ReplaceContainer":
		resp, err := cc.Read(ctx, nil)
		if err != nil {
			return RunResult{}, cosmosErr(ctx, err)
		}
		props := *resp.ContainerProperties
		if v, ok := b["defaultTtl"]; ok {
			n, ok := v.(json.Number)
			if !ok {
				return RunResult{}, apimsg.Errorf("defaultTtl 要是整数(秒,-1 表示不过期)")
			}
			i, err := strconv.ParseInt(n.String(), 10, 32)
			if err != nil {
				return RunResult{}, apimsg.Errorf("defaultTtl 要是整数(秒,-1 表示不过期)")
			}
			ttl := int32(i)
			props.DefaultTimeToLive = &ttl
		}
		if v, ok := b["indexingPolicy"]; ok {
			raw, _ := json.Marshal(v)
			var ip azcosmos.IndexingPolicy
			if err := json.Unmarshal(raw, &ip); err != nil {
				return RunResult{}, apimsg.Errorf("indexingPolicy 写法不对")
			}
			props.IndexingPolicy = &ip
		}
		if _, err := cc.Replace(ctx, props, nil); err != nil {
			return RunResult{}, cosmosErr(ctx, err)
		}
		return RunResult{AffectedUnknown: true, Notice: "已修改容器 " + str("container")}, nil
	case "ReplaceThroughput":
		tp, err := cosmosThroughput(b)
		if err != nil {
			return RunResult{}, err
		}
		if _, err := cc.ReplaceThroughput(ctx, tp, nil); err != nil {
			return RunResult{}, cosmosErr(ctx, err)
		}
		return RunResult{AffectedUnknown: true, Notice: "已修改吞吐量"}, nil
	}
	pkv, present := b["partitionKey"]
	pk, err := cosmosPK(pkv, present)
	if err != nil {
		return RunResult{}, err
	}
	switch c.Op {
	case "ReadItem":
		resp, err := cc.ReadItem(ctx, pk, str("id"), nil)
		if err != nil {
			var re *azcore.ResponseError
			if errors.As(err, &re) && re.StatusCode == http.StatusNotFound {
				return RunResult{Columns: []string{"id"}, Rows: rowsOf(nil), Notice: "没有找到条目"}, nil
			}
			return RunResult{}, cosmosErr(ctx, err)
		}
		return cosmosItems([][]byte{resp.Value}, limit, fmt.Sprintf("消耗 %.2f RU", resp.RequestCharge)), nil
	case "CreateItem", "UpsertItem", "ReplaceItem":
		item, ok := b["item"].(map[string]any)
		if !ok {
			return RunResult{}, apimsg.Errorf("%s 要写 item(条目的 JSON 对象)", c.Op)
		}
		raw, _ := json.Marshal(item)
		var resp azcosmos.ItemResponse
		switch c.Op {
		case "CreateItem":
			resp, err = cc.CreateItem(ctx, pk, raw, nil)
		case "UpsertItem":
			resp, err = cc.UpsertItem(ctx, pk, raw, nil)
		default:
			id := str("id")
			if id == "" {
				id, _ = item["id"].(string)
			}
			resp, err = cc.ReplaceItem(ctx, pk, id, raw, nil)
		}
		if err != nil {
			return RunResult{}, cosmosErr(ctx, err)
		}
		return done(resp, "执行成功"), nil
	case "PatchItem":
		ops, err := cosmosPatch(b)
		if err != nil {
			return RunResult{}, err
		}
		resp, err := cc.PatchItem(ctx, pk, str("id"), ops, nil)
		if err != nil {
			return RunResult{}, cosmosErr(ctx, err)
		}
		return done(resp, "执行成功"), nil
	case "DeleteItem":
		resp, err := cc.DeleteItem(ctx, pk, str("id"), nil)
		if err != nil {
			return RunResult{}, cosmosErr(ctx, err)
		}
		return done(resp, "已删除"), nil
	}
	return RunResult{}, apimsg.Errorf("网关不执行 Cosmos DB 操作 %s(不在支持的清单里)", c.Op)
}

// cosmosPatch:operations 是 [{"op": "set|add|replace|remove|incr", "path": "/a", "value": …}]。
func cosmosPatch(b map[string]any) (azcosmos.PatchOperations, error) {
	var ops azcosmos.PatchOperations
	arr, ok := b["operations"].([]any)
	if !ok || len(arr) == 0 {
		return ops, apimsg.Errorf("PatchItem 要写 operations(补丁操作的数组)")
	}
	for _, e := range arr {
		o, _ := e.(map[string]any)
		op, _ := o["op"].(string)
		path, _ := o["path"].(string)
		if !strings.HasPrefix(path, "/") {
			return ops, apimsg.Errorf("补丁操作的 path 要以 / 开头")
		}
		switch strings.ToLower(op) {
		case "set":
			ops.AppendSet(path, o["value"])
		case "add":
			ops.AppendAdd(path, o["value"])
		case "replace":
			ops.AppendReplace(path, o["value"])
		case "remove":
			ops.AppendRemove(path)
		case "incr", "increment":
			n, ok := o["value"].(json.Number)
			if !ok {
				return ops, apimsg.Errorf("incr 的 value 要是整数")
			}
			i, err := n.Int64()
			if err != nil {
				return ops, apimsg.Errorf("incr 的 value 要是整数")
			}
			ops.AppendIncrement(path, i)
		default:
			return ops, apimsg.Errorf("补丁操作只能是 set、add、replace、remove、incr")
		}
	}
	if cond, ok := b["condition"].(string); ok && cond != "" {
		ops.SetCondition(cond)
	}
	return ops, nil
}

// cosmosThroughput:{"throughput": 400}(手动)或 {"autoscaleMax": 4000}(自动伸缩)。
func cosmosThroughput(b map[string]any) (azcosmos.ThroughputProperties, error) {
	num := func(k string) (int32, bool) {
		n, ok := b[k].(json.Number)
		if !ok {
			return 0, false
		}
		i, err := strconv.ParseInt(n.String(), 10, 32)
		return int32(i), err == nil && i > 0
	}
	if v, ok := num("throughput"); ok {
		return azcosmos.NewManualThroughputProperties(v), nil
	}
	if v, ok := num("autoscaleMax"); ok {
		return azcosmos.NewAutoscaleThroughputProperties(v), nil
	}
	return azcosmos.ThroughputProperties{}, apimsg.Errorf("要写 throughput(手动,RU/s)或 autoscaleMax(自动伸缩的上限)")
}

func (r *cosmosRunner) createContainer(ctx context.Context, b map[string]any) (RunResult, error) {
	name, _ := b["container"].(string)
	if !cosmosNameRe.MatchString(name) {
		return RunResult{}, apimsg.Errorf("容器名写法不对:%s", name)
	}
	var paths []string
	switch p := b["partitionKey"].(type) {
	case string:
		paths = []string{p}
	case []any:
		for _, x := range p {
			if s, ok := x.(string); ok {
				paths = append(paths, s)
			}
		}
	}
	if len(paths) == 0 {
		return RunResult{}, apimsg.Errorf("CreateContainer 要写 partitionKey(分区键路径,如 \"/userId\";层级分区键写数组)")
	}
	for _, p := range paths {
		if !strings.HasPrefix(p, "/") {
			return RunResult{}, apimsg.Errorf("分区键路径要以 / 开头:%s", p)
		}
	}
	def := azcosmos.PartitionKeyDefinition{Paths: paths}
	if len(paths) > 1 {
		def.Kind = azcosmos.PartitionKeyKindMultiHash
		def.Version = 2
	}
	props := azcosmos.ContainerProperties{ID: name, PartitionKeyDefinition: def}
	if v, ok := b["defaultTtl"].(json.Number); ok {
		if i, err := strconv.ParseInt(v.String(), 10, 32); err == nil {
			ttl := int32(i)
			props.DefaultTimeToLive = &ttl
		}
	}
	var opts *azcosmos.CreateContainerOptions
	if _, has := b["throughput"]; has {
		tp, err := cosmosThroughput(b)
		if err != nil {
			return RunResult{}, err
		}
		opts = &azcosmos.CreateContainerOptions{ThroughputProperties: &tp}
	} else if _, has := b["autoscaleMax"]; has {
		tp, err := cosmosThroughput(b)
		if err != nil {
			return RunResult{}, err
		}
		opts = &azcosmos.CreateContainerOptions{ThroughputProperties: &tp}
	}
	d, err := r.client.NewDatabase(r.db)
	if err != nil {
		return RunResult{}, err
	}
	if _, err := d.CreateContainer(ctx, props, opts); err != nil {
		return RunResult{}, cosmosErr(ctx, err)
	}
	return RunResult{AffectedUnknown: true, Notice: "已创建容器 " + name}, nil
}

// cosmosFieldValue:一个对象展开成 field / value。
func cosmosFieldValue(v any) (RunResult, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return RunResult{}, err
	}
	o, err := esDecodeOrdered(b)
	if err != nil {
		return RunResult{}, err
	}
	obj, _ := o.(esObj)
	rows := make([][]string, 0, len(obj))
	for _, kv := range obj {
		if strings.HasPrefix(kv.K, "_") { // _rid、_etag、_self、_ts 一类系统属性
			continue
		}
		rows = append(rows, []string{kv.K, esCell(kv.V)})
	}
	return RunResult{Columns: []string{"field", "value"}, Rows: rowsOf(rows)}, nil
}

// cosmosScans:跨分区查询:没有 WHERE,或 WHERE 没有对每一个分区键路径写等值 / IN 条件。查不到容器定义时按跨分区算。
func cosmosScans(ctx context.Context, conn *model.Connection, text string) bool {
	c, err := cosmosParse(text)
	if err != nil || c.Query == nil {
		return false
	}
	if cosmosUnscoped(c) {
		return true
	}
	rr, err := sharedRunner(conn)
	if err != nil {
		return true
	}
	cr, ok := rr.(*cosmosRunner)
	if !ok {
		return true
	}
	paths, err := cr.partitionPaths(ctx, c.Query.Container)
	if err != nil || len(paths) == 0 {
		return true
	}
	return !cosmosKeyed(c.Query, paths)
}

// ---------------------------------------------------------------- 浏览与元数据

func cosmosRunnerFor(conn *model.Connection) (*cosmosRunner, error) {
	r, err := sharedRunner(conn)
	if err != nil {
		return nil, err
	}
	cr, ok := r.(*cosmosRunner)
	if !ok {
		return nil, errors.New("cosmosdb: unexpected runner")
	}
	return cr, nil
}

func (r *cosmosRunner) containers(ctx context.Context) ([]string, error) {
	d, err := r.client.NewDatabase(r.db)
	if err != nil {
		return nil, err
	}
	pager := d.NewQueryContainersPager("SELECT c.id FROM c", nil)
	var out []string
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, cosmosErr(ctx, err)
		}
		for _, c := range page.Containers {
			out = append(out, c.ID)
		}
	}
	sort.Strings(out)
	return out, nil
}

type cosmosField struct {
	name, typ string
	key       bool
	seen      int
}

// fields:分区键(顶层的那一段)在前,然后是抽样条目里的顶层属性(id 在最前,其余按首次出现);类型是见到的 JSON 类型。
func (r *cosmosRunner) fields(ctx context.Context, name string) ([]*cosmosField, int, error) {
	paths, err := r.partitionPaths(ctx, name)
	if err != nil {
		return nil, 0, err
	}
	cc, err := r.container(name)
	if err != nil {
		return nil, 0, err
	}
	at := map[string]*cosmosField{}
	var out []*cosmosField
	add := func(n string) *cosmosField {
		f := at[n]
		if f == nil {
			f = &cosmosField{name: n}
			at[n] = f
			out = append(out, f)
		}
		return f
	}
	add("id")
	for _, p := range paths {
		if seg := strings.SplitN(strings.TrimPrefix(p, "/"), "/", 2)[0]; seg != "" {
			add(seg).key = true
		}
	}
	pager := cc.NewQueryItemsPager("SELECT TOP "+strconv.Itoa(cosmosSampleItems)+" * FROM c", azcosmos.NewPartitionKey(), nil)
	n := 0
	for pager.More() && n < cosmosSampleItems {
		page, err := pager.NextPage(ctx)
		if err != nil {
			break // 抽样失败时只给 id 与分区键
		}
		for _, b := range page.Items {
			v, err := esDecodeOrdered(b)
			o, ok := v.(esObj)
			if err != nil || !ok {
				continue
			}
			n++
			for _, kv := range o {
				if strings.HasPrefix(kv.K, "_") {
					continue
				}
				f := add(kv.K)
				f.seen++
				t := cosmosJSONType(kv.V)
				if f.typ == "" {
					f.typ = t
				} else if !strings.Contains("|"+f.typ+"|", "|"+t+"|") {
					f.typ += "|" + t
				}
			}
		}
	}
	return out, n, nil
}

func cosmosJSONType(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case json.Number:
		return "number"
	case bool:
		return "boolean"
	case esObj:
		return "object"
	case []any:
		return "array"
	}
	return "unknown"
}

func cosmosSchema(conn *model.Connection) ([]SchemaGroup, error) {
	r, err := cosmosRunnerFor(conn)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cs, err := r.containers(ctx)
	if err != nil {
		return nil, err
	}
	return []SchemaGroup{{Database: r.db, Tables: cs}}, nil
}

func cosmosColumns(conn *model.Connection, name string) ([]string, error) {
	if !cosmosNameRe.MatchString(name) {
		return nil, ErrBadTableName
	}
	r, err := cosmosRunnerFor(conn)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	fs, _, err := r.fields(ctx, name)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(fs))
	for _, f := range fs {
		out = append(out, f.name)
	}
	return out, nil
}

func realMetadataCosmos(conn *model.Connection) ([]MetaTableRow, []MetaColumnRow, error) {
	r, err := cosmosRunnerFor(conn)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), metadataTimeout)
	defer cancel()
	cs, err := r.containers(ctx)
	if err != nil {
		return nil, nil, err
	}
	tables, cols := []MetaTableRow{}, []MetaColumnRow{}
	for _, c := range cs {
		tables = append(tables, MetaTableRow{Database: r.db, Table: c, Kind: "table"})
		fs, n, err := r.fields(ctx, c)
		if err != nil {
			return nil, nil, err
		}
		for i, f := range fs {
			cols = append(cols, MetaColumnRow{Database: r.db, Table: c, Ordinal: i + 1, Name: f.name, DataType: f.typ,
				Nullable: !f.key && f.name != "id" && f.seen < n, IsPK: f.key || f.name == "id"})
		}
		if len(cols) >= maxMetaRows {
			return tables, cols, ErrMetaTruncated
		}
	}
	return tables, cols, nil
}

// cosmosObjectSource:容器的定义(分区键、索引策略、TTL、唯一键 …),写成 JSON。
func cosmosObjectSource(conn *model.Connection, scope, typ, name string) (string, error) {
	if typ != "table" {
		return "", apimsg.Errorf("引擎 %q 暂不支持对象浏览", conn.Engine)
	}
	if !cosmosNameRe.MatchString(name) {
		return "", apimsg.Errorf("非法的对象名")
	}
	r, err := cosmosRunnerFor(conn)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), objectQueryTimeout)
	defer cancel()
	cc, err := r.container(name)
	if err != nil {
		return "", err
	}
	resp, err := cc.Read(ctx, nil)
	if err != nil {
		return "", cosmosErr(ctx, err)
	}
	b, err := json.MarshalIndent(resp.ContainerProperties, "", "  ")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// MaskResult 实现 resultMasker(只会多打):列名是敏感字段整列打码;嵌套对象 / 数组里含敏感字段名的单元格打码;
// field / value 形状按行打码。按表限定的规则对的是命令涉及的容器。
func (r *cosmosRunner) MaskResult(query string, cols []string, data [][]string, rules []SensitiveRule) []string {
	c, err := cosmosParse(query)
	if err != nil || len(cols) == 0 || len(rules) == 0 {
		return nil
	}
	tables := map[string]bool{strings.ToLower(cosmosContainerOf(c)): true}
	ix := newSensitiveIndex(rules)
	active := ix.active(tables)
	if active.empty() {
		return nil
	}
	sensitive := func(s string) bool { return active.whole[strings.ToLower(strings.TrimSpace(s))] }
	touched, whole := map[int]bool{}, map[int]bool{}
	// 查询文本里提到敏感字段(标识符,或引号里的属性名 c['phone'];JOIN 的来源也算):结果的哪一列装着它
	// 说不准,整个结果打码(#355)
	if c.Query != nil {
		style := ""
		for _, w := range esWordRe.FindAllString(c.Text, -1) {
			if sensitive(w) {
				style = stricterStyle(style, ix.styleFor(w))
			}
		}
		if style != "" {
			for i := range cols {
				for _, row := range data {
					if i < len(row) {
						row[i] = MaskValue(row[i], style)
					}
				}
				touched[i] = true
			}
			return redisMaskedNames(cols, touched)
		}
	}
	for i, col := range cols {
		if sensitive(col) {
			for _, row := range data {
				if i < len(row) {
					row[i] = MaskValue(row[i], ix.styleFor(col))
				}
			}
			touched[i], whole[i] = true, true
		}
	}
	field, value := -1, -1
	for i, col := range cols {
		switch col {
		case "field":
			field = i
		case "value":
			value = i
		}
	}
	for _, row := range data {
		rowField := field >= 0 && value >= 0 && field < len(row) && value < len(row) && sensitive(row[field])
		if rowField && !whole[value] {
			row[value] = MaskValue(row[value], ix.styleFor(row[field]))
			touched[value] = true
		}
		for i := range row {
			if whole[i] || (rowField && i == value) {
				continue
			}
			cell := strings.TrimSpace(row[i])
			if cell == "" || (cell[0] != '{' && cell[0] != '[') {
				continue
			}
			var v any
			if json.Unmarshal([]byte(cell), &v) != nil {
				continue
			}
			if name := mongoNestedSensitive(v, sensitive); name != "" {
				row[i] = MaskValue(row[i], ix.styleFor(name))
				touched[i] = true
			}
		}
	}
	return redisMaskedNames(cols, touched)
}
