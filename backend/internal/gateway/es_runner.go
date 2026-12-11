package gateway

// Elasticsearch 的 Runner(#263,ADR 0044):把解析好的命令(es_judge.go)原样发给 REST 接口。
//
//   - 每个请求带网关生成的 X-Opaque-Id。取消(ctx 结束)时断开 HTTP 连接 —— 搜索会随之停下;后台还在跑的任务
//     (_update_by_query、_delete_by_query、_reindex …)按 X-Opaque-Id 在 _tasks 里找到并取消。
//   - 不重试:写请求重发一次就是写两次。
//   - 只读执行没有数据库层面的手段;网关只放行判定为读的命令(esReadOnlyCmd)。
//   - 结果按回复的形状成表:搜索的命中一行一份文档(_index、_id、_source 的顶层字段);只有聚合时一行一个桶;
//     SQL 接口按列成表;_cat 系列按列成表;写请求报影响条数;其余对象两列 field / value。

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/elastic/go-elasticsearch/v8"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/engines"
	"aegisdb/internal/model"
)

func init() { RegisterRunner(engines.Elasticsearch, newESRunner) }

const esMaxResponse = 64 << 20 // 一次回复最多读这么多字节

type esRunner struct {
	client *elasticsearch.Client
}

// CheckESOptions 检查引擎参数:tls 只能是 true / false。
func CheckESOptions(opts map[string]string) error {
	_, err := esTLS(opts["tls"])
	return err
}

func esTLS(v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "false", "0", "no", "off":
		return false, nil
	case "true", "1", "yes", "on":
		return true, nil
	}
	return false, apimsg.Errorf("Elasticsearch 的 tls 只能填 true 或 false")
}

func newESRunner(conn *model.Connection) (Runner, error) {
	pw, _, err := ConnCredentials(conn)
	if err != nil {
		return nil, err
	}
	host := strings.Trim(strings.TrimSpace(conn.Host), "[]")
	if host == "" || !ValidHost(host) {
		return nil, apimsg.Errorf("Elasticsearch 地址写法不对:%s", conn.Host)
	}
	port := conn.Port
	if port <= 0 {
		port = 9200
	}
	useTLS, err := esTLS(conn.EngineOptions["tls"])
	if err != nil {
		return nil, err
	}
	scheme := "http"
	tr := &http.Transport{
		Proxy:               nil, // 目标库是内网地址,不走进程的代理设置
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		MaxIdleConnsPerHost: 10,
		IdleConnTimeout:     90 * time.Second,
	}
	if useTLS {
		scheme = "https"
		tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}
	}
	client, err := elasticsearch.NewClient(elasticsearch.Config{
		Addresses:            []string{scheme + "://" + net.JoinHostPort(host, strconv.Itoa(port))},
		Username:             conn.Username,
		Password:             pw,
		Transport:            tr,
		DisableRetry:         true,
		EnableMetrics:        false,
		DiscoverNodesOnStart: false,
	})
	if err != nil {
		return nil, err
	}
	return &esRunner{client: client}, nil
}

func (r *esRunner) Caps() RunnerCaps { return RunnerCaps{ReadOnly: true} }
func (r *esRunner) Close() error     { return nil }

func (r *esRunner) Ping(ctx context.Context) error {
	status, body, err := r.do(ctx, http.MethodGet, "/", nil, nil, "")
	if err != nil {
		return err
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return fmt.Errorf("%w: %s", ErrRunnerAuth, esErrorText(status, body))
	}
	if status >= 400 {
		return errors.New(esErrorText(status, body))
	}
	return nil
}

// do 发一个请求,读回复(最多 esMaxResponse)。
func (r *esRunner) do(ctx context.Context, method, path string, query map[string][]string, body []byte, opaque string) (int, []byte, error) {
	u := path
	if len(query) > 0 {
		u += "?" + encodeQuery(query)
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		ct := "application/json"
		if bytes.Count(bytes.TrimSpace(body), []byte("\n")) > 0 && (strings.Contains(path, "_bulk") || strings.Contains(path, "_msearch")) {
			ct = "application/x-ndjson"
		}
		req.Header.Set("Content-Type", ct)
	}
	if opaque != "" {
		req.Header.Set("X-Opaque-Id", opaque)
	}
	resp, err := r.client.Perform(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, esMaxResponse+1))
	if err != nil {
		return 0, nil, err
	}
	if len(b) > esMaxResponse {
		return 0, nil, apimsg.Errorf("回复超过 %d MB,请缩小查询范围", esMaxResponse>>20)
	}
	return resp.StatusCode, b, nil
}

func encodeQuery(q map[string][]string) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		for _, v := range q[k] {
			if b.Len() > 0 {
				b.WriteByte('&')
			}
			b.WriteString(url.QueryEscape(k))
			if v != "" {
				b.WriteByte('=')
				b.WriteString(url.QueryEscape(v))
			}
		}
	}
	return b.String()
}

// esErrorText:错误回复里的 type 与 reason。
func esErrorText(status int, body []byte) string {
	var e struct {
		Error any `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error != nil {
		switch x := e.Error.(type) {
		case string:
			return fmt.Sprintf("%d %s", status, x)
		case map[string]any:
			t, _ := x["type"].(string)
			reason, _ := x["reason"].(string)
			if rc, ok := x["root_cause"].([]any); ok && len(rc) > 0 {
				if m, ok := rc[0].(map[string]any); ok {
					if rr, _ := m["reason"].(string); rr != "" && rr != reason {
						reason += "(" + rr + ")"
					}
				}
			}
			return fmt.Sprintf("%d %s: %s", status, t, reason)
		}
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 500 {
		s = s[:500] + "…"
	}
	if s == "" {
		s = http.StatusText(status)
	}
	return fmt.Sprintf("%d %s", status, s)
}

func (r *esRunner) Run(ctx context.Context, cmd string, opts RunOptions) (RunResult, error) {
	c, err := esParse(cmd)
	if err != nil {
		return RunResult{}, err
	}
	if opts.ReadOnly && !esReadOnlyCmd(c) {
		return RunResult{}, apimsg.Errorf("只读执行只能运行读命令")
	}
	q := map[string][]string{}
	for k, v := range c.Query {
		q[k] = v
	}
	// 只收 JSON 的响应(#349):别的格式(txt、csv、yaml、cbor …)整块成一个值,按字段打码就无从下手
	for _, f := range q["format"] {
		if !strings.EqualFold(strings.TrimSpace(f), "json") {
			return RunResult{}, apimsg.Errorf("网关只收 JSON 格式的响应,请去掉 format=%s", f)
		}
	}
	if (c.API == "_cat" || c.API == "_sql") && q["format"] == nil {
		q["format"] = []string{"json"} // 成表要 JSON
	}
	var tagBytes [8]byte
	_, _ = rand.Read(tagBytes[:])
	tag := "aegisdb:" + hex.EncodeToString(tagBytes[:])
	status, body, err := r.do(ctx, c.Method, c.Path, q, c.Body, tag)
	if ctx.Err() != nil {
		go r.cancelTagged(tag) // 断开连接后,后台任务还在跑的停掉
		return RunResult{}, ctx.Err()
	}
	if err != nil {
		return RunResult{}, err
	}
	if c.Method == http.MethodHead {
		v := "存在"
		if status == http.StatusNotFound {
			v = "不存在"
		} else if status >= 400 {
			return RunResult{}, errors.New(esErrorText(status, body))
		}
		return RunResult{Columns: []string{"value"}, Rows: rowsOf([][]string{{v}})}, nil
	}
	if status == http.StatusNotFound && c.API == "_doc" && c.Method == http.MethodGet {
		return RunResult{Columns: []string{"_index", "_id"}, Rows: rowsOf(nil), Notice: "没有找到文档"}, nil
	}
	if status >= 400 {
		if status == http.StatusUnauthorized {
			return RunResult{}, fmt.Errorf("%w: %s", ErrRunnerAuth, esErrorText(status, body))
		}
		return RunResult{}, errors.New(esErrorText(status, body))
	}
	v, err := esDecodeOrdered(body)
	if err != nil {
		// 不是 JSON(_cat 写了 format=txt 之类):原样一列
		return RunResult{Columns: []string{"value"}, Rows: rowsOf([][]string{{string(body)}})}, nil
	}
	return esResult(c, v, opts.MaxRows), nil
}

// cancelTagged 按 X-Opaque-Id 找到还在跑的任务并取消(搜索在连接断开时已经停了,这里管的是后台任务)。
func (r *esRunner) cancelTagged(tag string) {
	for round := 0; round < 3; round++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		status, body, err := r.do(ctx, http.MethodGet, "/_tasks", map[string][]string{"detailed": {"true"}, "group_by": {"none"}}, nil, "")
		if err != nil || status >= 400 {
			cancel()
			return
		}
		var resp struct {
			Tasks []struct {
				Node    string            `json:"node"`
				ID      int64             `json:"id"`
				Headers map[string]string `json:"headers"`
				Cancel  bool              `json:"cancellable"`
				Parent  string            `json:"parent_task_id"`
			} `json:"tasks"`
		}
		_ = json.Unmarshal(body, &resp)
		found := 0
		for _, t := range resp.Tasks {
			if t.Headers["X-Opaque-Id"] != tag || !t.Cancel || t.Parent != "" {
				continue
			}
			found++
			_, _, _ = r.do(ctx, http.MethodPost, "/_tasks/"+t.Node+":"+strconv.FormatInt(t.ID, 10)+"/_cancel", nil, nil, "")
		}
		cancel()
		if found == 0 {
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// ---------------------------------------------------------------- 有序的 JSON(回复里的列序按服务器给的)

type esKV struct {
	K string
	V any
}

// esObj 是保留键序的对象。
type esObj []esKV

func (o esObj) get(k string) (any, bool) {
	for _, kv := range o {
		if kv.K == k {
			return kv.V, true
		}
	}
	return nil, false
}

func (o esObj) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, kv := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(kv.K)
		b.Write(k)
		b.WriteByte(':')
		v, err := json.Marshal(kv.V)
		if err != nil {
			return nil, err
		}
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func esDecodeOrdered(b []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	return esOrderedValue(d)
}

func esOrderedValue(d *json.Decoder) (any, error) {
	t, err := d.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := t.(json.Delim); ok {
		switch delim {
		case '{':
			o := esObj{}
			for d.More() {
				kt, err := d.Token()
				if err != nil {
					return nil, err
				}
				v, err := esOrderedValue(d)
				if err != nil {
					return nil, err
				}
				o = append(o, esKV{kt.(string), v})
			}
			_, err := d.Token()
			return o, err
		case '[':
			a := []any{}
			for d.More() {
				v, err := esOrderedValue(d)
				if err != nil {
					return nil, err
				}
				a = append(a, v)
			}
			_, err := d.Token()
			return a, err
		}
	}
	return t, nil
}

// esCell 把一个值写成单元格:字符串原样,数字照服务器给的写法,null 写 null,对象 / 数组写成紧凑的 JSON。
func esCell(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		if x {
			return "true"
		}
		return "false"
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

func esNum(v any) int64 {
	if n, ok := v.(json.Number); ok {
		i, _ := n.Int64()
		return i
	}
	return 0
}

// ---------------------------------------------------------------- 结果成表

// esTable 按对象的键成表(列序按首次出现),lead 是排在最前的列。
type esTable struct {
	cols []string
	at   map[string]int
	rows [][]string
}

func newESTable(lead ...string) *esTable {
	t := &esTable{at: map[string]int{}}
	for _, c := range lead {
		t.col(c)
	}
	return t
}

func (t *esTable) col(name string) int {
	if i, ok := t.at[name]; ok {
		return i
	}
	t.at[name] = len(t.cols)
	t.cols = append(t.cols, name)
	for i := range t.rows {
		t.rows[i] = append(t.rows[i], "")
	}
	return t.at[name]
}

func (t *esTable) add(vals esObj) {
	for _, kv := range vals {
		t.col(kv.K)
	}
	row := make([]string, len(t.cols))
	for _, kv := range vals {
		row[t.at[kv.K]] = esCell(kv.V)
	}
	t.rows = append(t.rows, row)
}

func (t *esTable) result(maxRows int, notice string) RunResult {
	rows := t.rows
	if maxRows > 0 && len(rows) > maxRows+1 {
		rows = rows[:maxRows+1]
	}
	// 列在后面才出现的行补齐
	for i := range rows {
		for len(rows[i]) < len(t.cols) {
			rows[i] = append(rows[i], "")
		}
	}
	return RunResult{Columns: t.cols, Rows: rowsOf(rows), Notice: notice}
}

// esHitRow:一条命中 / 一份文档:_index、_id、(有分数时)_score,然后是 _source 的顶层字段与 fields。
func esHitRow(h esObj) esObj {
	row := esObj{}
	for _, k := range []string{"_index", "_id"} {
		if v, ok := h.get(k); ok {
			row = append(row, esKV{k, v})
		}
	}
	if v, ok := h.get("_score"); ok && v != nil {
		row = append(row, esKV{"_score", v})
	}
	if src, ok := h.get("_source"); ok {
		if o, ok := src.(esObj); ok {
			row = append(row, o...)
		}
	}
	if f, ok := h.get("fields"); ok {
		if o, ok := f.(esObj); ok {
			for _, kv := range o {
				if _, dup := row.get(kv.K); !dup {
					row = append(row, kv)
				}
			}
		}
	}
	return row
}

func esResult(c *esCmd, v any, maxRows int) RunResult {
	o, isObj := v.(esObj)
	if isObj {
		if inner, ok := o.get("response"); ok && c.API == "_async_search" {
			if io, ok := inner.(esObj); ok {
				o = io
			}
		}
	}
	switch {
	case (c.API == "_sql" || c.API == "_query") && isObj: // ES|QL 的结果同形,行在 values 里(#349)
		if cols, ok := o.get("columns"); ok {
			t := &esTable{at: map[string]int{}}
			names := []string{}
			for _, cc := range cols.([]any) {
				if co, ok := cc.(esObj); ok {
					n, _ := co.get("name")
					names = append(names, esCell(n))
				}
			}
			t.cols = names
			rowsV, _ := o.get("rows")
			if c.API == "_query" {
				rowsV, _ = o.get("values")
			}
			rows, _ := rowsV.([]any)
			for _, rv := range rows {
				ra, _ := rv.([]any)
				row := make([]string, len(names))
				for i := range row {
					if i < len(ra) {
						row[i] = esCell(ra[i])
					}
				}
				t.rows = append(t.rows, row)
			}
			notice := ""
			if cur, ok := o.get("cursor"); ok && cur != nil {
				notice = "还有更多结果:游标 " + esCell(cur)
			}
			return t.result(maxRows, notice)
		}
	case isObj && esHasHits(o):
		return esSearchResult(o, maxRows)
	case c.API == "_msearch" && isObj:
		if rs, ok := o.get("responses"); ok {
			t := newESTable("search")
			for i, r := range rs.([]any) {
				ro, _ := r.(esObj)
				if e, bad := ro.get("error"); bad {
					t.add(esObj{{"search", json.Number(strconv.Itoa(i + 1))}, {"error", e}})
					continue
				}
				for _, h := range esHits(ro) {
					t.add(append(esObj{{"search", json.Number(strconv.Itoa(i + 1))}}, esHitRow(h)...))
				}
			}
			return t.result(maxRows, "")
		}
	case c.API == "_mget" && isObj:
		if docs, ok := o.get("docs"); ok {
			t := newESTable("_index", "_id")
			for _, d := range docs.([]any) {
				if do, ok := d.(esObj); ok {
					if f, _ := do.get("found"); f == false {
						t.add(esObj{{"_index", esGet(do, "_index")}, {"_id", esGet(do, "_id")}, {"found", false}})
						continue
					}
					t.add(esHitRow(do))
				}
			}
			return t.result(maxRows, "")
		}
	case c.API == "_doc" && c.Method == http.MethodGet && isObj:
		if f, _ := o.get("found"); f == false {
			return RunResult{Columns: []string{"_index", "_id"}, Rows: rowsOf(nil), Notice: "没有找到文档"}
		}
		t := newESTable()
		t.add(esHitRow(o))
		return t.result(maxRows, "")
	case c.API == "_count" && isObj:
		if n, ok := o.get("count"); ok {
			return RunResult{Columns: []string{"count"}, Rows: rowsOf([][]string{{esCell(n)}})}
		}
	}
	if isObj {
		if r, ok := esWriteResult(c, o); ok {
			return r
		}
	}
	switch x := v.(type) {
	case []any:
		t := newESTable()
		for _, e := range x {
			if eo, ok := e.(esObj); ok {
				t.add(eo)
			} else {
				t.add(esObj{{"value", e}})
			}
		}
		return t.result(maxRows, "")
	case esObj:
		rows := make([][]string, 0, len(x))
		for _, kv := range x {
			rows = append(rows, []string{kv.K, esCell(kv.V)})
		}
		if maxRows > 0 && len(rows) > maxRows+1 {
			rows = rows[:maxRows+1]
		}
		return RunResult{Columns: []string{"field", "value"}, Rows: rowsOf(rows)}
	}
	return RunResult{Columns: []string{"value"}, Rows: rowsOf([][]string{{esCell(v)}})}
}

func esGet(o esObj, k string) any {
	v, _ := o.get(k)
	return v
}

func esHasHits(o esObj) bool {
	h, ok := o.get("hits")
	if !ok {
		return false
	}
	ho, ok := h.(esObj)
	if !ok {
		return false
	}
	_, ok = ho.get("hits")
	return ok
}

func esHits(o esObj) []esObj {
	var out []esObj
	h, _ := o.get("hits")
	ho, _ := h.(esObj)
	hh, _ := ho.get("hits")
	arr, _ := hh.([]any)
	for _, e := range arr {
		if eo, ok := e.(esObj); ok {
			out = append(out, eo)
		}
	}
	return out
}

// esSearchResult:有命中时一行一份文档;没有命中、有聚合时一行一个桶(或一个指标)。总数与耗时写在提示里。
func esSearchResult(o esObj, maxRows int) RunResult {
	notice := ""
	if h, ok := o.get("hits"); ok {
		if ho, ok := h.(esObj); ok {
			if tot, ok := ho.get("total"); ok {
				switch t := tot.(type) {
				case esObj:
					rel := esCell(esGet(t, "relation"))
					n := esCell(esGet(t, "value"))
					if rel == "gte" {
						n = "≥ " + n
					}
					notice = "命中 " + n + " 条"
				default:
					notice = "命中 " + esCell(t) + " 条"
				}
			}
		}
	}
	if took, ok := o.get("took"); ok {
		notice += ",耗时 " + esCell(took) + " ms"
	}
	if sid, ok := o.get("_scroll_id"); ok && sid != nil {
		notice += ";下一页:POST /_search/scroll {\"scroll\": \"1m\", \"scroll_id\": \"" + esCell(sid) + "\"}"
	}
	hits := esHits(o)
	aggs, hasAggs := o.get("aggregations")
	if len(hits) == 0 && hasAggs {
		if ao, ok := aggs.(esObj); ok {
			return esAggResult(ao, maxRows, notice)
		}
	}
	if len(hits) > 0 && hasAggs {
		notice += ";另有聚合结果,要看聚合请把 size 设为 0"
	}
	t := newESTable("_index", "_id")
	for _, h := range hits {
		t.add(esHitRow(h))
	}
	return t.result(maxRows, strings.TrimPrefix(notice, ","))
}

// esAggResult:每个顶层聚合:有桶的一行一个桶(key、doc_count、子聚合的值);指标聚合一行(value)。
func esAggResult(aggs esObj, maxRows int, notice string) RunResult {
	t := newESTable("aggregation", "key", "doc_count")
	for _, kv := range aggs {
		ao, ok := kv.V.(esObj)
		if !ok {
			continue
		}
		if b, ok := ao.get("buckets"); ok {
			var buckets []esObj
			switch bb := b.(type) {
			case []any:
				for _, e := range bb {
					if eo, ok := e.(esObj); ok {
						buckets = append(buckets, eo)
					}
				}
			case esObj: // 带名字的桶(filters)
				for _, e := range bb {
					if eo, ok := e.V.(esObj); ok {
						buckets = append(buckets, append(esObj{{"key", e.K}}, eo...))
					}
				}
			}
			for _, bk := range buckets {
				row := esObj{{"aggregation", kv.K}}
				key := esGet(bk, "key")
				if ks, ok := bk.get("key_as_string"); ok {
					key = ks
				}
				row = append(row, esKV{"key", key}, esKV{"doc_count", esGet(bk, "doc_count")})
				for _, sub := range bk {
					switch sub.K {
					case "key", "key_as_string", "doc_count":
						continue
					}
					if so, ok := sub.V.(esObj); ok {
						if val, ok := so.get("value"); ok && len(so) <= 2 {
							row = append(row, esKV{sub.K, val})
							continue
						}
					}
					row = append(row, sub)
				}
				t.add(row)
			}
			continue
		}
		row := esObj{{"aggregation", kv.K}}
		if val, ok := ao.get("value"); ok {
			row = append(row, esKV{"value", val})
		} else {
			row = append(row, esKV{"value", ao})
		}
		t.add(row)
	}
	return t.result(maxRows, strings.TrimPrefix(notice, ","))
}

// esWriteResult:写请求的回复报影响条数。
func esWriteResult(c *esCmd, o esObj) (RunResult, bool) {
	switch c.API {
	case "_doc", "_create", "_update":
		res, ok := o.get("result")
		if !ok {
			return RunResult{}, false
		}
		n := int64(1)
		if s := esCell(res); s == "noop" || s == "not_found" {
			n = 0
		}
		return RunResult{Affected: n, Notice: esCell(res) + " · _id " + esCell(esGet(o, "_id"))}, true
	case "_update_by_query", "_delete_by_query", "_reindex":
		if task, ok := o.get("task"); ok { // wait_for_completion=false
			return RunResult{AffectedUnknown: true, Notice: "已在后台执行:任务 " + esCell(task)}, true
		}
		n := esNum(esGet(o, "deleted")) + esNum(esGet(o, "updated")) + esNum(esGet(o, "created"))
		notice := fmt.Sprintf("处理 %s 条,版本冲突 %s 条", esCell(esGet(o, "total")), esCell(esGet(o, "version_conflicts")))
		var failed int64
		if f, ok := o.get("failures"); ok {
			if fa, ok := f.([]any); ok && len(fa) > 0 {
				failed = int64(len(fa))
				notice += ",失败 " + strconv.Itoa(len(fa)) + " 条:" + esCell(fa[0])
			}
		}
		return RunResult{Affected: n, Notice: notice, Failed: failed}, true
	case "_bulk":
		items, ok := o.get("items")
		if !ok {
			return RunResult{}, false
		}
		var okN, bad int64
		firstErr := ""
		for _, it := range items.([]any) {
			io, _ := it.(esObj)
			for _, kv := range io {
				r, _ := kv.V.(esObj)
				if e, ok := r.get("error"); ok && e != nil {
					bad++
					if firstErr == "" {
						firstErr = esCell(e)
					}
					continue
				}
				if s := esCell(esGet(r, "result")); s != "noop" && s != "not_found" {
					okN++
				}
			}
		}
		notice := ""
		if bad > 0 {
			notice = fmt.Sprintf("%d 条失败,第一条:%s", bad, firstErr)
		}
		return RunResult{Affected: okN, Notice: notice, Failed: bad}, true
	}
	return RunResult{}, false
}
