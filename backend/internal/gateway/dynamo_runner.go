package gateway

// DynamoDB 的 Runner(#269,ADR 0045):命令(dynamo_judge.go)直接走 DynamoDB 的 JSON 协议发出 —— POST 到端点,
// X-Amz-Target 写 API 名,请求体是 AWS CLI / SDK 那份参数,用 aws-sdk-go-v2 的 SigV4 签名。不经 SDK 的类型,
// 白名单里的 API 都能原样发,PartiQL 走 ExecuteStatement。
//
//   - 成本护栏:读按页取,读到结果上限多一条就停,不往下翻;Scan / Query 没写 Limit 时网关补上,只取一页,
//     下一页的起点写在提示里。
//   - 取消:请求跟着 ctx,ctx 结束时连接断开,翻页也停(DynamoDB 的请求都是单次的,服务器上没有长时间运行的操作)。
//   - 不重试:写请求重发一次就是写两次。
//   - 只读执行:DynamoDB 没有只读会话;网关只放行判定为读的命令。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/engines"
	"aegisdb/internal/model"
)

func init() { RegisterRunner(engines.DynamoDB, newDynamoRunner) }

const (
	ddbMaxResponse = 32 << 20
	ddbPageMax     = 1000 // 一页最多取这么多条
	ddbKeyTTL      = 5 * time.Minute
)

type dynamoRunner struct {
	endpoint string
	region   string
	creds    aws.Credentials
	http     *http.Client
	signer   *v4.Signer

	mu   sync.Mutex
	keys map[string]ddbKeyEntry // 表(或 表/索引)→ 主键,带时间
}

type ddbKeyEntry struct {
	keys []string // 分区键在前,排序键(有的话)在后
	at   time.Time
}

var ddbRegionRe = regexp.MustCompile(`^[a-z]{2}(-[a-z0-9]+){1,4}$`)

// CheckDynamoOptions 检查引擎参数:region 的写法,endpoint 是 http(s) 地址(不带账号、路径与参数)。
func CheckDynamoOptions(opts map[string]string) error {
	if r := strings.TrimSpace(opts["region"]); r != "" && !ddbRegionRe.MatchString(r) {
		return apimsg.Errorf("DynamoDB 的 region 写法不对:%s", r)
	}
	if e := strings.TrimSpace(opts["endpoint"]); e != "" {
		if _, err := ddbEndpoint(e); err != nil {
			return err
		}
	}
	return nil
}

func ddbEndpoint(e string) (string, error) {
	u, err := url.Parse(e)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || !ValidHost(u.Hostname()) {
		return "", apimsg.Errorf("DynamoDB 的 endpoint 要写成 http(s)://主机[:端口]:%s", e)
	}
	return u.Scheme + "://" + u.Host + "/", nil
}

func newDynamoRunner(conn *model.Connection) (Runner, error) {
	_, secret, err := ConnCredentials(conn)
	if err != nil {
		return nil, err
	}
	if err := CheckDynamoOptions(conn.EngineOptions); err != nil {
		return nil, err
	}
	region := strings.TrimSpace(conn.EngineOptions["region"])
	if region == "" {
		return nil, apimsg.Errorf("DynamoDB 要填 region")
	}
	endpoint := "https://dynamodb." + region + ".amazonaws.com/"
	if strings.HasPrefix(region, "cn-") {
		endpoint = "https://dynamodb." + region + ".amazonaws.com.cn/"
	}
	if e := strings.TrimSpace(conn.EngineOptions["endpoint"]); e != "" {
		if endpoint, err = ddbEndpoint(e); err != nil {
			return nil, err
		}
	}
	tr := &http.Transport{
		Proxy:               nil,
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		MaxIdleConnsPerHost: 10,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	return &dynamoRunner{
		endpoint: endpoint,
		region:   region,
		creds:    aws.Credentials{AccessKeyID: strings.TrimSpace(conn.EngineOptions["accessKeyId"]), SecretAccessKey: secret, Source: "aegisdb"},
		http:     &http.Client{Transport: tr},
		signer:   v4.NewSigner(),
		keys:     map[string]ddbKeyEntry{},
	}, nil
}

func (r *dynamoRunner) Caps() RunnerCaps { return RunnerCaps{ReadOnly: true} }
func (r *dynamoRunner) Close() error     { r.http.CloseIdleConnections(); return nil }

func (r *dynamoRunner) Ping(ctx context.Context) error {
	_, err := r.call(ctx, "ListTables", map[string]any{"Limit": 1})
	return err
}

// ddbError 是服务器回的错误。
type ddbError struct {
	Status int
	Type   string
	Msg    string
}

func (e *ddbError) Error() string { return fmt.Sprintf("%s: %s", e.Type, e.Msg) }

// call 发一个 API 请求,回复按 JSON 解开(有序,见 es_runner.go 的 esObj)。
func (r *dynamoRunner) call(ctx context.Context, op string, body any) (esObj, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return r.callRaw(ctx, op, payload)
}

func (r *dynamoRunner) callRaw(ctx context.Context, op string, payload []byte) (esObj, error) {
	if len(payload) == 0 {
		payload = []byte("{}")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.0")
	req.Header.Set("X-Amz-Target", "DynamoDB_20120810."+op)
	sum := sha256.Sum256(payload)
	if err := r.signer.SignHTTP(ctx, r.creds, req, hex.EncodeToString(sum[:]), "dynamodb", r.region, time.Now()); err != nil {
		return nil, err
	}
	resp, err := r.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, ddbMaxResponse+1))
	if err != nil {
		return nil, err
	}
	if len(b) > ddbMaxResponse {
		return nil, apimsg.Errorf("回复超过 %d MB,请缩小查询范围", ddbMaxResponse>>20)
	}
	if resp.StatusCode >= 400 {
		var e struct {
			Type string `json:"__type"`
			Msg  string `json:"message"`
			Msg2 string `json:"Message"`
		}
		_ = json.Unmarshal(b, &e)
		t := e.Type
		if i := strings.LastIndexByte(t, '#'); i >= 0 {
			t = t[i+1:]
		}
		msg := e.Msg + e.Msg2
		if t == "" {
			t, msg = strconv.Itoa(resp.StatusCode), strings.TrimSpace(string(b))
		}
		de := &ddbError{Status: resp.StatusCode, Type: t, Msg: msg}
		switch t {
		case "UnrecognizedClientException", "InvalidSignatureException", "MissingAuthenticationTokenException", "ExpiredTokenException":
			return nil, fmt.Errorf("%w: %v", ErrRunnerAuth, de)
		}
		return nil, de
	}
	v, err := esDecodeOrdered(b)
	if err != nil {
		return nil, err
	}
	o, _ := v.(esObj)
	return o, nil
}

// keySchema 给出表(或索引)的主键属性名:分区键在前。带缓存。
func (r *dynamoRunner) keySchema(ctx context.Context, table, index string) ([]string, error) {
	k := table + "/" + index
	r.mu.Lock()
	if e, ok := r.keys[k]; ok && time.Since(e.at) < ddbKeyTTL {
		r.mu.Unlock()
		return e.keys, nil
	}
	r.mu.Unlock()
	o, err := r.call(ctx, "DescribeTable", map[string]any{"TableName": table})
	if err != nil {
		return nil, err
	}
	t, _ := esGet(o, "Table").(esObj)
	schema := esGet(t, "KeySchema")
	if index != "" {
		schema = nil
		for _, list := range []string{"GlobalSecondaryIndexes", "LocalSecondaryIndexes"} {
			arr, _ := esGet(t, list).([]any)
			for _, e := range arr {
				io, _ := e.(esObj)
				if esCell(esGet(io, "IndexName")) == index {
					schema = esGet(io, "KeySchema")
				}
			}
		}
		if schema == nil {
			return nil, apimsg.Errorf("表 %s 上没有索引 %s", table, index)
		}
	}
	var keys []string
	arr, _ := schema.([]any)
	for _, typ := range []string{"HASH", "RANGE"} {
		for _, e := range arr {
			eo, _ := e.(esObj)
			if esCell(esGet(eo, "KeyType")) == typ {
				keys = append(keys, esCell(esGet(eo, "AttributeName")))
			}
		}
	}
	r.mu.Lock()
	r.keys[k] = ddbKeyEntry{keys: keys, at: time.Now()}
	r.mu.Unlock()
	return keys, nil
}

// ---------------------------------------------------------------- 执行

func (r *dynamoRunner) Run(ctx context.Context, cmd string, opts RunOptions) (RunResult, error) {
	c, err := dynamoParse(cmd)
	if err != nil {
		return RunResult{}, err
	}
	if opts.ReadOnly && !dynamoReadOnlyCmd(c) {
		return RunResult{}, apimsg.Errorf("只读执行只能运行读命令")
	}
	if c.API != "" {
		if _, ok := dynamoAPIs[c.API]; !ok {
			return RunResult{}, apimsg.Errorf("网关不执行 DynamoDB API %s(不在支持的清单里)", c.API)
		}
	}
	limit := opts.MaxRows + 1
	if opts.MaxRows <= 0 {
		limit = 1000
	}
	switch {
	case c.API == "" || (c.API == "ExecuteStatement" && len(c.Stmts) == 1):
		body := map[string]any{}
		if c.API == "ExecuteStatement" {
			body = c.Body
		} else {
			body["Statement"] = c.Texts[0]
		}
		return r.runStatement(ctx, c.Stmts[0], body, limit)
	case c.API == "Scan" || c.API == "Query":
		if _, ok := c.Body["Limit"]; !ok {
			c.Body["Limit"] = min(limit, ddbPageMax)
		}
		o, err := r.call(ctx, c.API, c.Body)
		if err != nil {
			return RunResult{}, err
		}
		notice := ""
		if lek, ok := o.get("LastEvaluatedKey"); ok && lek != nil {
			b, _ := json.Marshal(lek)
			notice = "只取了一页;下一页在参数里加 \"ExclusiveStartKey\": " + string(b)
		}
		return r.itemsResult(ctx, ddbTableOf(c), esGet(o, "Items"), nil, limit, notice), nil
	}
	// 发判定时解析出的参数,不发原样的文本:判定看的和服务器收到的是同一份(#353)
	o, err := r.call(ctx, c.API, c.Body)
	if err != nil {
		return RunResult{}, err
	}
	return r.apiResult(ctx, c, o, limit), nil
}

// runStatement 执行一条 PartiQL。读按页取到 limit 条就停;写只报成功(DynamoDB 不报影响条数)。
func (r *dynamoRunner) runStatement(ctx context.Context, st *ddbStmt, body map[string]any, limit int) (RunResult, error) {
	if ddbStmtCap(st) != "select" {
		if _, err := r.call(ctx, "ExecuteStatement", body); err != nil {
			return RunResult{}, err
		}
		return RunResult{AffectedUnknown: true, Notice: "执行成功"}, nil
	}
	var items []any
	more := false
	for {
		if err := ctx.Err(); err != nil {
			return RunResult{}, err
		}
		if _, set := body["Limit"]; !set || len(items) > 0 {
			body["Limit"] = min(limit-len(items), ddbPageMax)
		}
		o, err := r.call(ctx, "ExecuteStatement", body)
		if err != nil {
			return RunResult{}, err
		}
		arr, _ := esGet(o, "Items").([]any)
		items = append(items, arr...)
		next, ok := o.get("NextToken")
		if !ok || next == nil {
			break
		}
		if len(items) >= limit {
			more = true
			break
		}
		body["NextToken"] = next
	}
	notice := ""
	if more {
		notice = "还有更多结果,只读了前 " + strconv.Itoa(len(items)) + " 条"
	}
	return r.itemsResult(ctx, st.Table, items, st.Cols, limit, notice), nil
}

// ddbTableOf:API 参数里的表名。
func ddbTableOf(c *ddbCmd) string {
	s, _ := c.Body["TableName"].(string)
	return s
}

// itemsResult:一条条目一行。列序:投影里写明的属性,然后是表的主键,其余按名字。
func (r *dynamoRunner) itemsResult(ctx context.Context, table string, itemsV any, cols []string, limit int, notice string) RunResult {
	arr, _ := itemsV.([]any)
	if len(arr) > limit {
		arr = arr[:limit]
	}
	docs := make([]map[string]any, 0, len(arr))
	for _, it := range arr {
		if io, ok := it.(esObj); ok {
			docs = append(docs, ddbItem(io))
		}
	}
	order := append([]string{}, cols...)
	if table != "" && len(cols) == 0 {
		if keys, err := r.keySchema(ctx, table, ""); err == nil {
			order = append(order, keys...)
		}
	}
	res := DocumentsResult(docs, order...)
	if len(res.Columns) == 0 {
		res.Columns = []string{"(没有数据)"}
		if len(order) > 0 {
			res.Columns = order
		}
	}
	res.Notice = notice
	return res
}

// ddbItem 把一条 DynamoDB JSON 的条目({"name": {"S": "x"}})转成普通的值。
func ddbItem(o esObj) map[string]any {
	m := make(map[string]any, len(o))
	for _, kv := range o {
		m[kv.K] = ddbValue(kv.V)
	}
	return m
}

// ddbValue:S 字符串,N 数字(原样),B 是 base64,BOOL,NULL → null,M / L 递归,SS / NS / BS 是数组。
func ddbValue(v any) any {
	o, ok := v.(esObj)
	if !ok || len(o) != 1 {
		return v
	}
	t, x := o[0].K, o[0].V
	switch t {
	case "S", "B":
		return x
	case "N":
		if s, ok := x.(string); ok {
			return json.Number(s)
		}
		return x
	case "BOOL":
		return x
	case "NULL":
		return json.RawMessage("null")
	case "M":
		if mo, ok := x.(esObj); ok {
			return ddbItem(mo)
		}
	case "L":
		if arr, ok := x.([]any); ok {
			out := make([]any, len(arr))
			for i, e := range arr {
				out[i] = ddbValue(e)
			}
			return out
		}
	case "SS", "BS":
		return x
	case "NS":
		if arr, ok := x.([]any); ok {
			out := make([]any, len(arr))
			for i, e := range arr {
				if s, ok := e.(string); ok {
					out[i] = json.Number(s)
				} else {
					out[i] = e
				}
			}
			return out
		}
	}
	return x
}

// apiResult:API 的回复成表。
func (r *dynamoRunner) apiResult(ctx context.Context, c *ddbCmd, o esObj, limit int) RunResult {
	switch c.API {
	case "GetItem":
		it, ok := o.get("Item")
		if !ok || it == nil {
			res := r.itemsResult(ctx, ddbTableOf(c), []any{}, nil, limit, "没有找到条目")
			res.Rows = rowsOf(nil)
			return res
		}
		return r.itemsResult(ctx, ddbTableOf(c), []any{it}, nil, limit, "")
	case "BatchGetItem":
		var docs []map[string]any
		resp, _ := esGet(o, "Responses").(esObj)
		for _, kv := range resp {
			arr, _ := kv.V.([]any)
			for _, it := range arr {
				if io, ok := it.(esObj); ok {
					d := ddbItem(io)
					d["_table"] = kv.K
					docs = append(docs, d)
				}
			}
		}
		res := DocumentsResult(docs, "_table")
		if u, ok := o.get("UnprocessedKeys"); ok {
			if uo, ok := u.(esObj); ok && len(uo) > 0 {
				res.Notice = "有键没有处理(UnprocessedKeys),请重试这部分"
			}
		}
		return res
	case "TransactGetItems":
		var docs []map[string]any
		arr, _ := esGet(o, "Responses").([]any)
		for _, e := range arr {
			eo, _ := e.(esObj)
			if it, ok := esGet(eo, "Item").(esObj); ok {
				docs = append(docs, ddbItem(it))
			}
		}
		return DocumentsResult(docs)
	case "BatchWriteItem":
		total := 0
		if ri, ok := c.Body["RequestItems"].(map[string]any); ok {
			for _, v := range ri {
				if a, ok := v.([]any); ok {
					total += len(a)
				}
			}
		}
		left := 0
		if u, ok := esGet(o, "UnprocessedItems").(esObj); ok {
			for _, kv := range u {
				if a, ok := kv.V.([]any); ok {
					left += len(a)
				}
			}
		}
		res := RunResult{Affected: int64(total - left)}
		if left > 0 {
			res.Notice = strconv.Itoa(left) + " 条没有处理(UnprocessedItems),请重试这部分"
		}
		return res
	case "PutItem", "UpdateItem", "DeleteItem", "TransactWriteItems", "ExecuteTransaction":
		if attrs, ok := esGet(o, "Attributes").(esObj); ok && len(attrs) > 0 {
			return DocumentsResult([]map[string]any{ddbItem(attrs)})
		}
		if c.API == "ExecuteTransaction" {
			if arr, ok := esGet(o, "Responses").([]any); ok && len(arr) > 0 {
				var docs []map[string]any
				for _, e := range arr {
					eo, _ := e.(esObj)
					if it, ok := esGet(eo, "Item").(esObj); ok {
						docs = append(docs, ddbItem(it))
					}
				}
				if len(docs) > 0 {
					return DocumentsResult(docs)
				}
			}
		}
		return RunResult{AffectedUnknown: true, Notice: "执行成功"}
	case "BatchExecuteStatement":
		var docs []map[string]any
		arr, _ := esGet(o, "Responses").([]any)
		for i, e := range arr {
			eo, _ := e.(esObj)
			d := map[string]any{"#": json.Number(strconv.Itoa(i + 1))}
			if it, ok := esGet(eo, "Item").(esObj); ok {
				for k, v := range ddbItem(it) {
					d[k] = v
				}
			}
			if er, ok := esGet(eo, "Error").(esObj); ok {
				d["_error"] = esCell(esGet(er, "Code")) + ": " + esCell(esGet(er, "Message"))
			}
			docs = append(docs, d)
		}
		return DocumentsResult(docs, "#")
	case "ListTables":
		var rows [][]string
		arr, _ := esGet(o, "TableNames").([]any)
		for _, t := range arr {
			rows = append(rows, []string{esCell(t)})
		}
		res := RunResult{Columns: []string{"table"}, Rows: rowsOf(rows)}
		if last, ok := o.get("LastEvaluatedTableName"); ok && last != nil {
			res.Notice = "还有更多表;下一页在参数里加 \"ExclusiveStartTableName\": \"" + esCell(last) + "\""
		}
		return res
	}
	// 其余:回复里唯一的那个对象(Table、TableDescription、BackupDescription …)展开成 field / value
	if len(o) == 1 {
		if inner, ok := o[0].V.(esObj); ok {
			o = inner
		}
	}
	rows := make([][]string, 0, len(o))
	for _, kv := range o {
		rows = append(rows, []string{kv.K, esCell(kv.V)})
	}
	if len(rows) == 0 {
		return RunResult{AffectedUnknown: true, Notice: "执行成功"}
	}
	return RunResult{Columns: []string{"field", "value"}, Rows: rowsOf(rows)}
}

// ---------------------------------------------------------------- 全表扫描的判定(EvaluateConn 调)

// dynamoScans:这条命令里有会全表扫描的读:没有 WHERE 的 SELECT、Scan,或 WHERE 里没有对(表或索引的)分区键做
// 等值 / IN 过滤的 SELECT。查不到表结构时按会扫描算。
func dynamoScans(ctx context.Context, conn *model.Connection, text string) bool {
	c, err := dynamoParse(text)
	if err != nil {
		return false // 解析不了的命令按写判,不在这里
	}
	if dynamoUnscoped(c) {
		return true
	}
	for _, st := range c.Stmts {
		if st.Verb != "SELECT" && st.Verb != "EXISTS" {
			continue
		}
		r, err := sharedRunner(conn)
		if err != nil {
			return true
		}
		dr, ok := r.(*dynamoRunner)
		if !ok {
			return true
		}
		keys, err := dr.keySchema(ctx, st.Table, st.Index)
		if err != nil || len(keys) == 0 || !ddbKeyed(st.Where, keys[0]) {
			return true
		}
	}
	return false
}
