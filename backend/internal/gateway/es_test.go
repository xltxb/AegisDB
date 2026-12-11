package gateway

// Elasticsearch 的集成测试(#263)。
//
// AEGISDB_TEST_ES=host:port/用户/口令。测试会删掉并重建以 aegis_ 开头的几个索引:
//
//	docker run -d --name es -p 9200:9200 -e discovery.type=single-node -e ELASTIC_PASSWORD=espw123 \
//	  -e xpack.security.http.ssl.enabled=false -e cluster.routing.allocation.disk.threshold_enabled=false \
//	  -e ES_JAVA_OPTS="-Xms512m -Xmx512m" elasticsearch:8.15.3   # 关掉磁盘水位:磁盘用量过 90% 时它不分配新分片
//	AEGISDB_TEST_ES=127.0.0.1:9200/elastic/espw123

import (
	"context"
	"errors"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/model"
)

func esConnT(t *testing.T) *model.Connection {
	t.Helper()
	v := os.Getenv("AEGISDB_TEST_ES")
	if v == "" {
		t.Skip("未设置 AEGISDB_TEST_ES")
	}
	p := strings.SplitN(v, "/", 3)
	if len(p) < 3 {
		t.Fatal("AEGISDB_TEST_ES 的格式是 host:port/用户/口令")
	}
	host, port := p[0], 9200
	if i := strings.LastIndexByte(host, ':'); i > 0 {
		n, err := strconv.Atoi(host[i+1:])
		if err != nil {
			t.Fatal(err)
		}
		host, port = host[:i], n
	}
	conn := &model.Connection{ID: 9263, Name: "es", Engine: "Elasticsearch", Host: host, Port: port, Username: p[1], Password: p[2]}
	t.Cleanup(func() { closeCachedRunners("elasticsearch") })
	ctx := context.Background()
	_, _ = RealRun(ctx, conn, `DELETE /aegis_orders/_alias/aegis_people`, time.Minute)
	for _, idx := range []string{"aegis_orders", "aegis_items", "aegis_slow"} {
		_, _ = RealRun(ctx, conn, "DELETE /"+idx+"?ignore_unavailable=true", time.Minute)
	}
	for _, q := range []string{
		`PUT /aegis_orders {"mappings": {"properties": {"name": {"type": "keyword"}, "phone": {"type": "keyword"},
			"amount": {"type": "double"}, "placed": {"type": "date"}, "addr": {"properties": {"city": {"type": "keyword"}, "zip": {"type": "keyword"}}}}}}`,
		"POST /_bulk?refresh=true\n" +
			`{"index": {"_index": "aegis_orders", "_id": "1"}}` + "\n" +
			`{"name": "zhang", "phone": "13800138000", "amount": 10.5, "placed": "2026-12-01T08:00:00Z", "addr": {"city": "北京", "zip": "100000"}}` + "\n" +
			`{"index": {"_index": "aegis_orders", "_id": "2"}}` + "\n" +
			`{"name": "li", "phone": "13900139000", "amount": 20, "placed": "2026-12-02T09:00:00Z"}` + "\n" +
			`{"index": {"_index": "aegis_orders", "_id": "3"}}` + "\n" +
			`{"name": "wang", "amount": 5}`,
	} {
		if _, err := RealRun(ctx, conn, q, time.Minute); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return conn
}

func TestES_ExecuteAndBrowse(t *testing.T) {
	conn := esConnT(t)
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

	r := run(`POST /aegis_orders/_search {"query": {"range": {"amount": {"gte": 10}}}, "sort": [{"amount": "asc"}], "_source": ["name", "amount", "addr"]}`)
	if !slices.Equal(r.Columns, []string{"_index", "_id", "name", "amount", "addr"}) ||
		!slices.Equal(rows(r), []string{`aegis_orders|1|zhang|10.5|{"city":"北京","zip":"100000"}`, `aegis_orders|2|li|20|`}) ||
		!strings.Contains(r.Notice, "命中 2 条") {
		t.Fatalf("搜索: %q %q %s", r.Columns, rows(r), r.Notice)
	}
	r = run("POST /aegis_orders/_search\n{\n  \"size\": 0,\n  \"aggs\": {\"total\": {\"sum\": {\"field\": \"amount\"}}}\n}")
	if !slices.Equal(rows(r), []string{"total|||35.5"}) {
		t.Fatalf("聚合: %q %q", r.Columns, rows(r))
	}
	if r = run(`GET /aegis_orders/_doc/2`); len(r.Data) != 1 || r.Data[0][2] != "li" {
		t.Fatalf("取文档: %+v", r)
	}
	if r = run(`GET /aegis_orders/_doc/404`); len(r.Data) != 0 || !strings.Contains(r.Notice, "没有找到") {
		t.Fatalf("不存在的文档: %+v", r)
	}
	if r = run(`GET /aegis_orders/_count`); r.Data[0][0] != "3" {
		t.Fatalf("count: %+v", r)
	}
	if r = run(`SELECT name, amount FROM aegis_orders WHERE amount > 6 ORDER BY amount DESC`); !slices.Equal(r.Columns, []string{"name", "amount"}) ||
		!slices.Equal(rows(r), []string{"li|20.0", "zhang|10.5"}) {
		t.Fatalf("SQL: %q %q", r.Columns, rows(r))
	}
	if r = run(`GET /_cat/indices/aegis_orders?h=index,docs.count`); !slices.Equal(rows(r), []string{"aegis_orders|3"}) {
		t.Fatalf("cat: %q %q", r.Columns, rows(r))
	}
	if r = run(`HEAD /aegis_orders`); r.Data[0][0] != "存在" {
		t.Fatalf("HEAD: %+v", r)
	}

	// 写:影响条数
	for _, w := range []struct {
		q string
		n int
	}{
		{`PUT /aegis_items/_doc/1?refresh=true {"sku": "x", "qty": 1}`, 1},
		{`POST /aegis_items/_doc?refresh=true {"sku": "y", "qty": 2}`, 1},
		{`POST /aegis_items/_update/1?refresh=true {"doc": {"qty": 5}}`, 1},
		{`POST /aegis_items/_update/1?refresh=true {"doc": {"qty": 5}}`, 0}, // noop
		{"POST /_bulk?refresh=true\n{\"index\": {\"_index\": \"aegis_items\", \"_id\": \"3\"}}\n{\"sku\": \"z\", \"qty\": 3}\n{\"delete\": {\"_index\": \"aegis_items\", \"_id\": \"404\"}}", 1},
		{`POST /aegis_items/_update_by_query?refresh=true {"query": {"range": {"qty": {"gte": 3}}}, "script": {"source": "ctx._source.qty += 10"}}`, 2},
		{`POST /aegis_items/_delete_by_query?refresh=true {"query": {"term": {"sku.keyword": "y"}}}`, 1},
		{`DELETE /aegis_items/_doc/3?refresh=true`, 1},
	} {
		r := run(w.q)
		if r.Rows != w.n || len(r.Columns) != 0 {
			t.Errorf("%s: 影响 %d 条,应为 %d(%+v)", w.q, r.Rows, w.n, r)
		}
	}
	// 服务器报错、不执行的写法
	for q, frag := range map[string]string{
		`GET /aegis_nope/_search`:                           "index_not_found",
		`POST /aegis_orders/_search {"query": {"bad": {}}}`: "parsing_exception",
		`POST /aegis_orders/_search {"a": 1, "a": 2}`:       "重复",
		`GET http://evil/x`:                                 "地址",
		`FETCH /x`:                                          "方法",
	} {
		if _, err := RealRun(ctx, conn, q, time.Minute); err == nil || !strings.Contains(err.Error(), frag) {
			t.Errorf("%s 应报错(含 %q): %v", q, frag, err)
		}
	}

	// 打码:嵌套字段、聚合里引用的敏感字段
	prev := SensitiveRulesProvider
	SensitiveRulesProvider = func() []SensitiveRule {
		return []SensitiveRule{{Table: "aegis_orders", Column: "phone", Style: MaskFull}, {Table: "aegis_orders", Column: "zip", Style: MaskFull}}
	}
	r = run(`GET /aegis_orders/_search {"query": {"ids": {"values": ["1"]}}}`)
	r2 := run(`POST /aegis_orders/_search {"size": 0, "aggs": {"p": {"terms": {"field": "phone"}}}}`)
	SensitiveRulesProvider = prev
	if !slices.Contains(r.MaskedColumns, "phone") || !slices.Contains(r.MaskedColumns, "addr") || strings.Contains(strings.Join(rows(r), ""), "13800138000") {
		t.Errorf("打码: %+v", r)
	}
	if strings.Contains(strings.Join(rows(r2), ""), "13800138000") {
		t.Errorf("聚合打码: %q", rows(r2))
	}

	// 经别名、通配查也照样打码(按索引限定的规则对的是实际的索引)
	run(`POST /_aliases {"actions": [{"add": {"index": "aegis_orders", "alias": "aegis_people"}}]}`)
	SensitiveRulesProvider = func() []SensitiveRule {
		return []SensitiveRule{{Table: "aegis_orders", Column: "phone", Style: MaskFull}}
	}
	ra := run(`GET /aegis_people/_search`)
	rw := run(`GET /aegis_ord*/_search`)
	rs := run(`SELECT name, phone FROM aegis_people`)
	SensitiveRulesProvider = prev
	for _, x := range []ExecResult{ra, rw, rs} {
		if strings.Contains(strings.Join(rows(x), ""), "13800138000") || !slices.Contains(x.MaskedColumns, "phone") {
			t.Errorf("别名 / 通配打码: %q %q", rows(x), x.MaskedColumns)
		}
	}

	// 浏览
	groups, err := RealSchema(conn)
	if err != nil || len(groups) != 1 || !slices.Contains(groups[0].Tables, "aegis_orders") {
		t.Fatalf("库表树: %+v %v", groups, err)
	}
	cols, err := TableColumns(conn, "aegis_orders")
	if err != nil || !slices.Contains(cols, "phone") || !slices.Contains(cols, "addr.city") {
		t.Fatalf("字段: %v %v", cols, err)
	}
	tables, mcols, err := RealMetadata(conn)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(tables, func(tb MetaTableRow) bool { return tb.Table == "aegis_orders" && tb.Comment == "3 docs" }) {
		t.Fatalf("元数据的索引: %+v", tables)
	}
	if !slices.ContainsFunc(mcols, func(c MetaColumnRow) bool {
		return c.Table == "aegis_orders" && c.Name == "addr.zip" && c.DataType == "keyword"
	}) {
		t.Fatalf("元数据的字段: %+v", mcols)
	}
	src, err := RealObjectSource(conn, "", "table", "aegis_orders")
	if err != nil || !strings.Contains(src, `"mappings"`) {
		t.Fatalf("索引定义: %s %v", src, err)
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

func TestES_ReadOnlyExec(t *testing.T) {
	conn := esConnT(t)
	ro := WithReadOnlyGuard(context.Background())
	if r, err := RealRun(ro, conn, `GET /aegis_orders/_count`, time.Minute); err != nil || r.Data[0][0] != "3" {
		t.Fatalf("只读下的查询应照常: %+v %v", r, err)
	}
	for _, q := range []string{`PUT /aegis_orders/_doc/9 {}`, `DELETE /aegis_orders`, `POST /aegis_orders/_delete_by_query {"query": {"match_all": {}}}`, `GET /_newthing`} {
		if _, err := RealRun(ro, conn, q, time.Minute); err == nil {
			t.Errorf("只读下应拒绝: %s", q)
		}
	}
	if n, err := RealRunAsyncGuarded(conn, `DELETE /aegis_orders/_doc/1`, time.Minute, nil, true); err == nil {
		t.Fatalf("只读的后台任务应拒绝写: %d", n)
	}
	if n, err := RealRunAsyncGuarded(conn, `SELECT name FROM aegis_orders`, time.Minute, nil, true); err != nil || n != 3 {
		t.Fatalf("只读的后台任务读: %d %v", n, err)
	}
	// 多条命令的后台任务逐条执行(#313)
	if n, err := RealRunAsyncGuarded(conn, "SELECT name FROM aegis_orders\nSELECT name FROM aegis_orders", time.Minute, nil, true); err != nil || n != 6 {
		t.Fatalf("两条读命令的后台任务: %d %v", n, err)
	}
}

// 取消:断开 HTTP 连接后,还在后台跑的按查询更新按 X-Opaque-Id 找到并取消。
func TestES_Cancel(t *testing.T) {
	conn := esConnT(t)
	var b strings.Builder
	b.WriteString("POST /_bulk?refresh=true\n")
	for i := 0; i < 50; i++ {
		b.WriteString(`{"index": {"_index": "aegis_slow"}}` + "\n" + `{"i": ` + strconv.Itoa(i) + "}\n")
	}
	if _, err := RealRun(context.Background(), conn, b.String(), time.Minute); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := RealRun(ctx, conn, `POST /aegis_slow/_update_by_query?requests_per_second=1&scroll_size=1`, time.Minute)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 5*time.Second {
		t.Fatalf("取消后应很快返回: %v after %s", err, time.Since(started))
	}
	er, err := esRunnerFor(conn)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, body, err := er.do(context.Background(), http.MethodGet, "/_tasks", map[string][]string{"actions": {"*byquery"}, "detailed": {"true"}}, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), "aegisdb:") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("取消后任务还在: %s", body)
		}
		time.Sleep(300 * time.Millisecond)
	}
	if r, err := RealRun(context.Background(), conn, "GET /aegis_orders/_count", time.Minute); err != nil || r.Data[0][0] != "3" {
		t.Fatalf("取消之后照常: %+v %v", r, err)
	}
}

// 发布备份点(#331):目标索引不存在时 _reindex 复制出一份;复制后目标就存在了。
func TestES_BackupCommand(t *testing.T) {
	conn := esConnT(t)
	ctx := context.Background()
	_, _ = RealRun(ctx, conn, `DELETE /aegis_orders_bak`, time.Minute)
	t.Cleanup(func() { _, _ = RealRun(context.Background(), conn, `DELETE /aegis_orders_bak`, time.Minute) })
	cmd := `POST /_reindex?refresh=true {"source": {"index": "aegis_orders"}, "dest": {"index": "aegis_orders_bak"}}`
	if _, err := NonSQLBackupCheck(conn.Engine, cmd); err == nil {
		t.Fatal("带路径参数的 _reindex 应被拒")
	}
	cmd = `POST /_reindex {"source": {"index": "aegis_orders"}, "dest": {"index": "aegis_orders_bak"}}`
	target, err := NonSQLBackupCheck(conn.Engine, cmd)
	if err != nil || target != "aegis_orders_bak" {
		t.Fatalf("白名单: %q %v", target, err)
	}
	if exists, err := NonSQLBackupTargetExists(conn, target); err != nil || exists {
		t.Fatalf("备份前目标不应存在: %v %v", exists, err)
	}
	// 先占住目标(#442):第一次成功,再占一次就报已存在;占住之后照常复制
	if err := NonSQLBackupClaim(conn, target); err != nil {
		t.Fatalf("占住目标: %v", err)
	}
	if err := NonSQLBackupClaim(conn, target); err == nil || !strings.Contains(err.Error(), "已经存在") {
		t.Fatalf("目标已存在时占位应失败: %v", err)
	}
	if _, err := RealRun(ctx, conn, cmd, time.Minute); err != nil {
		t.Fatalf("备份: %v", err)
	}
	_, _ = RealRun(ctx, conn, `POST /aegis_orders_bak/_refresh`, time.Minute)
	if r, err := RealRun(ctx, conn, `GET /aegis_orders_bak/_count`, time.Minute); err != nil || !slices.Contains(r.Columns, "count") || r.Data[0][slices.Index(r.Columns, "count")] != "3" {
		t.Fatalf("备份的文档数: %+v %v", r, err)
	}
	if exists, err := NonSQLBackupTargetExists(conn, target); err != nil || !exists {
		t.Fatalf("备份后目标应存在: %v %v", exists, err)
	}
}

// 结果脱敏覆盖更多写法(#349):目标写在请求体里、路径里没有索引、ES|QL、SQL 接口的完整写法里改名、terms enum;
// 非 JSON 的响应格式与路径里的百分号编码不收。
func TestES_MaskingCoversMoreShapes(t *testing.T) {
	conn := esConnT(t)
	ctx := context.Background()
	prev := SensitiveRulesProvider
	SensitiveRulesProvider = func() []SensitiveRule {
		return []SensitiveRule{{Table: "aegis_orders", Column: "phone", Style: MaskFull}}
	}
	t.Cleanup(func() { SensitiveRulesProvider = prev })
	rows := func(r ExecResult) []string {
		out := []string{}
		for _, row := range r.Data {
			out = append(out, strings.Join(row, ","))
		}
		return out
	}
	for _, q := range []string{
		`POST /_query {"query": "FROM aegis_orders | KEEP phone"}`,
		`POST /_query {"query": "FROM aegis_orders | EVAL p = phone | KEEP p"}`,
		`POST /_sql?format=json {"query": "SELECT phone AS p FROM aegis_orders"}`,
		"POST /_msearch\n{\"index\": \"aegis_orders\"}\n{\"query\": {\"match_all\": {}}}\n",
		`POST /_mget {"docs": [{"_index": "aegis_orders", "_id": "1"}]}`,
		`GET /_search`,
		`POST /aegis_orders/_terms_enum {"field": "phone", "string": "138"}`,
	} {
		r, err := RealRun(ctx, conn, q, time.Minute)
		if err != nil {
			t.Logf("%s: %v(这个版本不支持时跳过)", q, err)
			continue
		}
		all := r.Output + strings.Join(rows(r), "|")
		if strings.Contains(all, "13800138000") {
			t.Errorf("%s 没有打码: %q", q, rows(r))
		}
	}
	for q, frag := range map[string]string{
		`POST /_sql?format=txt {"query": "SELECT phone FROM aegis_orders"}`: "JSON",
		`GET /aegis_orders/_search?format=yaml`:                             "JSON",
		`GET /%61egis_orders/_search`:                                       "百分号",
	} {
		if _, err := RealRun(ctx, conn, q, time.Minute); err == nil || !strings.Contains(err.Error(), frag) {
			t.Errorf("%s 应被拒(含 %q): %v", q, frag, err)
		}
	}
}
