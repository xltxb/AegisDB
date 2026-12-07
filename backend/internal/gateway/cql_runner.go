package gateway

// Cassandra 的 Runner(#275,ADR 0046):解析好的 CQL(cql_judge.go)经 cassandra-gocql-driver v2 执行。
//
//   - 一致性级别在连接参数 consistency 里配(默认 LOCAL_QUORUM),每条语句按它执行;cqlsh 的 CONSISTENCY 等
//     客户端命令不执行(共用连接池,没有会话)。
//   - 成本护栏:读按页取,读到结果上限多一行就停,不往下翻(驱动不预取下一页)。
//   - 取消:请求跟着 ctx,ctx 结束时驱动放弃这次请求、立即返回;服务器上已经发出去的查询跑到它自己的超时为止
//     (CQL 没有停掉别人查询的语句)。
//   - 不重试:写语句重发一次可能写两次(计数器、非幂等的 UPDATE)。
//   - 只读执行:Cassandra 没有只读会话;网关只放行判定为读的语句。

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/engines"
	"aegisdb/internal/model"
)

func init() { RegisterRunner(engines.Cassandra, newCassandraRunner) }

const cqlKeyTTL = 5 * time.Minute

var cqlNameRe = regexp.MustCompile(`^[A-Za-z0-9_]{1,222}$`)

type cassandraRunner struct {
	cluster  *gocql.ClusterConfig
	keyspace string
	cons     gocql.Consistency

	mu   sync.Mutex
	sess *gocql.Session
	keys map[string]cqlKeyEntry
}

type cqlKeyEntry struct {
	pks []string
	at  time.Time
}

// cqlHosts 把地址字段(逗号分隔的节点,可带端口)展成 host:port 列表。
func cqlHosts(host string, port int) ([]string, error) {
	if port <= 0 {
		port = 9042
	}
	var out []string
	for _, h := range strings.Split(host, ",") {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		hostPart, portPart, err := net.SplitHostPort(h)
		if err != nil {
			hostPart, portPart = strings.Trim(h, "[]"), strconv.Itoa(port)
		}
		if p, perr := strconv.Atoi(portPart); perr != nil || p <= 0 || p > 65535 || hostPart == "" || !ValidHost(hostPart) {
			return nil, apimsg.Errorf("Cassandra 地址写法不对:%s", h)
		}
		out = append(out, net.JoinHostPort(hostPart, portPart))
	}
	if len(out) == 0 {
		return nil, apimsg.Errorf("Cassandra 地址写法不对:%s", host)
	}
	return out, nil
}

// CheckCassandraHost 检查地址字段(保存连接时与连接时)。
func CheckCassandraHost(host string) error {
	_, err := cqlHosts(host, 9042)
	return err
}

// CheckCassandraDatabase 检查库字段(默认 keyspace,可以不填)。
func CheckCassandraDatabase(ks string) error {
	if ks != "" && !cqlNameRe.MatchString(ks) {
		return apimsg.Errorf("Cassandra 的 keyspace 写法不对:%s", ks)
	}
	return nil
}

// CheckCassandraOptions 检查引擎参数:一致性级别、数据中心名、tls。
func CheckCassandraOptions(opts map[string]string) error {
	if _, err := cqlConsistency(opts["consistency"]); err != nil {
		return err
	}
	if dc := strings.TrimSpace(opts["localDC"]); dc != "" && !regexp.MustCompile(`^[A-Za-z0-9_.\-]{1,64}$`).MatchString(dc) {
		return apimsg.Errorf("Cassandra 的数据中心名写法不对:%s", dc)
	}
	if _, err := cqlTLS(opts["tls"]); err != nil {
		return err
	}
	return nil
}

func cqlConsistency(v string) (gocql.Consistency, error) {
	v = strings.ToUpper(strings.TrimSpace(v))
	if v == "" {
		return gocql.LocalQuorum, nil
	}
	switch v {
	case "ANY", "ONE", "TWO", "THREE", "QUORUM", "ALL", "LOCAL_QUORUM", "EACH_QUORUM", "LOCAL_ONE":
		c, err := gocql.ParseConsistencyWrapper(v)
		if err == nil {
			return c, nil
		}
	}
	return 0, apimsg.Errorf("Cassandra 的一致性级别只能是 ONE、TWO、THREE、QUORUM、ALL、LOCAL_QUORUM、EACH_QUORUM、LOCAL_ONE、ANY 之一:%s", v)
}

func cqlTLS(v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "false", "0", "no", "off":
		return false, nil
	case "true", "1", "yes", "on":
		return true, nil
	}
	return false, apimsg.Errorf("Cassandra 的 tls 只能填 true 或 false")
}

func newCassandraRunner(conn *model.Connection) (Runner, error) {
	pw, _, err := ConnCredentials(conn)
	if err != nil {
		return nil, err
	}
	hosts, err := cqlHosts(conn.Host, conn.Port)
	if err != nil {
		return nil, err
	}
	ks := strings.TrimSpace(conn.Database)
	if err := CheckCassandraDatabase(ks); err != nil {
		return nil, err
	}
	if err := CheckCassandraOptions(conn.EngineOptions); err != nil {
		return nil, err
	}
	cons, _ := cqlConsistency(conn.EngineOptions["consistency"])
	c := gocql.NewCluster(hosts...)
	c.Keyspace = ks
	c.Consistency = cons
	c.ConnectTimeout = 10 * time.Second
	c.Timeout = 0 // 查询的时限由 ctx 管
	c.NumConns = 2
	c.RetryPolicy = &gocql.SimpleRetryPolicy{NumRetries: 0}
	c.NextPagePrefetch = 0
	if conn.Username != "" {
		c.Authenticator = gocql.PasswordAuthenticator{Username: conn.Username, Password: pw}
	}
	if dc := strings.TrimSpace(conn.EngineOptions["localDC"]); dc != "" {
		c.PoolConfig.HostSelectionPolicy = gocql.TokenAwareHostPolicy(gocql.DCAwareRoundRobinPolicy(dc))
	}
	if useTLS, _ := cqlTLS(conn.EngineOptions["tls"]); useTLS {
		c.SslOpts = &gocql.SslOptions{Config: &tls.Config{MinVersion: tls.VersionTLS12}, EnableHostVerification: true}
	}
	return &cassandraRunner{cluster: c, keyspace: ks, cons: cons, keys: map[string]cqlKeyEntry{}}, nil
}

// session 第一次用时才连(连不上、认证失败在 Ping / Run 里报)。
func (r *cassandraRunner) session() (*gocql.Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sess != nil {
		return r.sess, nil
	}
	s, err := r.cluster.CreateSession()
	if err != nil {
		if cqlAuthErr(err) {
			return nil, fmt.Errorf("%w: %v", ErrRunnerAuth, err)
		}
		return nil, err
	}
	r.sess = s
	return s, nil
}

func cqlAuthErr(err error) bool {
	var ce *gocql.RequestErrCredentials
	if errors.As(err, &ce) {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "Provided username") || strings.Contains(s, "authentication") && strings.Contains(s, "fail") ||
		strings.Contains(s, "AuthenticationException") || strings.Contains(s, "Bad credentials")
}

func (r *cassandraRunner) Caps() RunnerCaps { return RunnerCaps{ReadOnly: true} }

func (r *cassandraRunner) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sess != nil {
		r.sess.Close()
		r.sess = nil
	}
	return nil
}

func (r *cassandraRunner) Ping(ctx context.Context) error {
	s, err := r.session()
	if err != nil {
		return err
	}
	var v string
	return s.Query(`SELECT release_version FROM system.local`).WithContext(ctx).Scan(&v)
}

// cqlRefusal:cqlsh 的客户端命令不执行,给出替代的写法。
func cqlRefusal(st *cqlStmt, readOnly bool) error {
	switch st.Verb {
	case "USE":
		return apimsg.Errorf("USE 不在网关执行:切 keyspace 用终端的 \\c keyspace,或在连接上填默认 keyspace;语句里也可以写 keyspace.表")
	case "CONSISTENCY", "SERIAL":
		return apimsg.Errorf("%s 不在网关执行:一致性级别在连接参数里配", st.Verb)
	}
	if _, client := cqlClientCmds[st.Verb]; client {
		return apimsg.Errorf("%s 是 cqlsh 的客户端命令,网关不执行", st.Verb)
	}
	if readOnly && !cqlReadOnlyCmd(st) {
		return apimsg.Errorf("只读执行只能运行读命令")
	}
	return nil
}

func (r *cassandraRunner) Run(ctx context.Context, cmd string, opts RunOptions) (RunResult, error) {
	st, err := cqlParse(cmd)
	if err != nil {
		return RunResult{}, err
	}
	if err := cqlRefusal(st, opts.ReadOnly); err != nil {
		return RunResult{}, err
	}
	s, err := r.session()
	if err != nil {
		return RunResult{}, err
	}
	limit := opts.MaxRows + 1
	if opts.MaxRows <= 0 {
		limit = 1000
	}
	text := strings.TrimSuffix(strings.TrimSpace(cmd), ";")
	q := s.Query(text).WithContext(ctx).Consistency(r.cons).PageSize(min(limit, 5000)).Prefetch(0)
	iter := q.Iter()
	cols := iter.Columns()
	if len(cols) == 0 {
		if err := iter.Close(); err != nil {
			return RunResult{}, cqlErr(ctx, err)
		}
		return RunResult{AffectedUnknown: true, Notice: "执行成功"}, nil
	}
	names := make([]string, len(cols))
	dests := make([]any, len(cols))
	for i, c := range cols {
		names[i] = c.Name
		// **T:值是 null 时指针留 nil,与空串 / 0 分得开
		v, err := cqlZero(c.TypeInfo)
		if err != nil {
			_ = iter.Close()
			return RunResult{}, err
		}
		base := reflect.TypeOf(v)
		if base.Kind() != reflect.Pointer {
			base = reflect.PointerTo(base)
		}
		dests[i] = reflect.New(base).Interface() // **T(decimal 一类本来就是 *T 的,也是 **T)
	}
	var rows [][]string
	for len(rows) < limit && iter.Scan(dests...) {
		row := make([]string, len(dests))
		for i, d := range dests {
			row[i] = cqlCell(reflect.ValueOf(d).Elem().Interface())
		}
		rows = append(rows, row)
	}
	if err := iter.Close(); err != nil {
		return RunResult{}, cqlErr(ctx, err)
	}
	return RunResult{Columns: names, Rows: rowsOf(rows)}, nil
}

// cqlZero:一列的类型对应的 *T(驱动按它解码)。
func cqlZero(ti gocql.TypeInfo) (v any, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("cassandra: unsupported column type %v", ti)
		}
	}()
	return ti.Zero(), nil
}

func cqlErr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if cqlAuthErr(err) {
		return fmt.Errorf("%w: %v", ErrRunnerAuth, err)
	}
	return err
}

// cqlCell 把一个值写成单元格:null 写 null;字符串原样;blob 写 0x 十六进制;时间写 ISO 8601 的 UTC;
// 集合、映射、UDT 写成 JSON。
func cqlCell(v any) string {
	rv := reflect.ValueOf(v)
	for rv.IsValid() && rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return "null"
		}
		if st, ok := rv.Interface().(fmt.Stringer); ok { // *inf.Dec 一类:String 在指针上
			if _, isTime := rv.Interface().(*time.Time); !isTime {
				return st.String()
			}
		}
		rv = rv.Elem()
	}
	if !rv.IsValid() {
		return "null"
	}
	n := cqlNormalize(rv.Interface())
	switch x := n.(type) {
	case string:
		return x
	case nil:
		return "null"
	case map[string]any, []any:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprint(x)
		}
		return string(b)
	}
	return fmt.Sprint(n)
}

// cqlNormalize 把驱动给的值转成好显示的值(集合里的元素也转)。
func cqlNormalize(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		return x
	case []byte:
		return "0x" + hex.EncodeToString(x)
	case time.Time:
		if x.IsZero() {
			return nil
		}
		return x.UTC().Format("2006-01-02T15:04:05.000Z")
	case *big.Int:
		return x.String()
	case net.IP:
		return x.String()
	case bool, int, int8, int16, int32, int64, float32, float64:
		return x
	case fmt.Stringer:
		return x.String()
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer:
		if rv.IsNil() {
			return nil
		}
		return cqlNormalize(rv.Elem().Interface())
	case reflect.Slice, reflect.Array:
		out := make([]any, rv.Len())
		for i := range out {
			out[i] = cqlNormalize(rv.Index(i).Interface())
		}
		return out
	case reflect.Map:
		out := make(map[string]any, rv.Len())
		for _, k := range rv.MapKeys() {
			out[fmt.Sprint(cqlNormalize(k.Interface()))] = cqlNormalize(rv.MapIndex(k).Interface())
		}
		return out
	}
	return v
}

// partitionKeys:表(或物化视图)的分区键列,按位置排。带缓存。
func (r *cassandraRunner) partitionKeys(ctx context.Context, ks, table string) ([]string, error) {
	k := ks + "." + table
	r.mu.Lock()
	if e, ok := r.keys[k]; ok && time.Since(e.at) < cqlKeyTTL {
		r.mu.Unlock()
		return e.pks, nil
	}
	r.mu.Unlock()
	s, err := r.session()
	if err != nil {
		return nil, err
	}
	iter := s.Query(`SELECT column_name, position FROM system_schema.columns WHERE keyspace_name = ? AND table_name = ? AND kind = 'partition_key' ALLOW FILTERING`,
		ks, table).WithContext(ctx).Consistency(gocql.LocalOne).Iter()
	type col struct {
		name string
		pos  int
	}
	var cs []col
	var name string
	var pos int
	for iter.Scan(&name, &pos) {
		cs = append(cs, col{name, pos})
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	sort.Slice(cs, func(i, j int) bool { return cs[i].pos < cs[j].pos })
	pks := make([]string, len(cs))
	for i, c := range cs {
		pks[i] = c.name
	}
	r.mu.Lock()
	r.keys[k] = cqlKeyEntry{pks: pks, at: time.Now()}
	r.mu.Unlock()
	return pks, nil
}

// cqlScans:这条语句会全表扫描:只看文本就知道的(cqlUnscoped 里的 SELECT),或 WHERE 没有对全部分区键列写
// 等值 / IN 条件。查不到表结构时按会扫描算。
func cqlScans(ctx context.Context, conn *model.Connection, text string) bool {
	st, err := cqlParse(text)
	if err != nil || st.Verb != "SELECT" {
		return false
	}
	if cqlUnscoped(st) {
		return true
	}
	ks := st.Keyspace
	if ks == "" {
		ks = strings.ToLower(strings.TrimSpace(conn.Database)) // 连接上填的按不带引号的名字算
	}
	if ks == "" || st.Table == "" {
		return true
	}
	rr, err := sharedRunner(conn)
	if err != nil {
		return true
	}
	cr, ok := rr.(*cassandraRunner)
	if !ok {
		return true
	}
	pks, err := cr.partitionKeys(ctx, ks, st.Table)
	if err != nil || len(pks) == 0 {
		return true
	}
	return !cqlKeyed(st.Where, pks)
}
