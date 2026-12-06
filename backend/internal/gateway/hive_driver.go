package gateway

// Hive 的 database/sql 适配层(#249,ADR 0038)。
//
// gohive 不是 database/sql 驱动(它有自己的 Connection / Cursor),而网关的浏览、元数据、导出、预检、只读守卫
// 都建在 database/sql 上。这里把它包成一个最小的驱动 "aegis-hive",其余代码与别的引擎走同一条路。
//
//   - 一条 database/sql 连接就是一个 HiveServer2 会话(OpenSession)。
//   - 没有事务,没有预备语句;参数在客户端按 Hive 的字符串字面量写进语句(只给网关自己的目录查询用)。
//   - 取消:ctx 结束时 gohive 发 CancelOperation,服务器上的查询停下。之后这条会话不再复用。
//   - USE / SET / ADD JAR 这类改会话的语句执行过,连接回池时丢掉(ResetSession 报 ErrBadConn),
//     共享连接池不会把换过的库、改过的设置带给下一个人。
//   - 取值:按结果集元数据里的列类型给 gohive 对应的指针;BINARY 以外的复杂类型、DECIMAL、时间都是字符串。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/beltran/gohive"

	"aegisdb/internal/apimsg"
)

const hiveDriverName = "aegis-hive"

func init() { sql.Register(hiveDriverName, hiveDriver{}) }

type hiveDriver struct{}

// hiveDSN:hive://user:password@host:port/database
func hiveDSNString(host string, port int, user, pw, database string) string {
	u := url.URL{Scheme: "hive", Host: host + ":" + strconv.Itoa(port), Path: "/" + database}
	if pw != "" {
		u.User = url.UserPassword(user, pw)
	} else {
		u.User = url.User(user)
	}
	return u.String()
}

func (hiveDriver) Open(dsn string) (driver.Conn, error) {
	return hiveConnector{dsn: dsn}.Connect(context.Background())
}

func (d hiveDriver) OpenConnector(dsn string) (driver.Connector, error) {
	return hiveConnector{dsn: dsn}, nil
}

type hiveConnector struct{ dsn string }

func (c hiveConnector) Driver() driver.Driver { return hiveDriver{} }

func (c hiveConnector) Connect(ctx context.Context) (driver.Conn, error) {
	u, err := url.Parse(c.dsn)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		return nil, err
	}
	cfg := gohive.NewConnectConfiguration()
	cfg.Username = u.User.Username()
	if pw, ok := u.User.Password(); ok {
		cfg.Password = pw
	}
	cfg.Database = strings.TrimPrefix(u.Path, "/")
	cfg.ConnectTimeout = 15 * time.Second
	if dl, ok := ctx.Deadline(); ok {
		if d := time.Until(dl); d > 0 && d < cfg.ConnectTimeout {
			cfg.ConnectTimeout = d
		}
	}
	cfg.FetchSize = 1000
	cfg.PollIntervalInMillis = 100
	// SASL PLAIN:服务器不认证(NONE)时随便什么口令都收;LDAP / 自定义认证时口令在这里校验
	hc, err := gohive.Connect(strings.Trim(u.Hostname(), "[]"), port, "NONE", cfg)
	if err != nil {
		return nil, err
	}
	return &hiveConn{c: hc}, nil
}

type hiveConn struct {
	mu     sync.Mutex
	c      *gohive.Connection
	dirty  bool // 执行过改会话的语句,或一条查询被取消:不再回池
	closed bool
	// busy:ctx 结束时还没返回的那次调用(服务器在执行请求里同步跑查询时,gohive 的调用不看 ctx)。
	// 不为 nil 时这条会话作废;调用返回之后再关。
	busy chan struct{}
}

var (
	_ driver.QueryerContext    = (*hiveConn)(nil)
	_ driver.ExecerContext     = (*hiveConn)(nil)
	_ driver.SessionResetter   = (*hiveConn)(nil)
	_ driver.Pinger            = (*hiveConn)(nil)
	_ driver.ConnBeginTx       = (*hiveConn)(nil)
	_ driver.NamedValueChecker = (*hiveConn)(nil)
)

func (h *hiveConn) Prepare(string) (driver.Stmt, error) {
	return nil, apimsg.Errorf("hive: 不支持预备语句")
}

func (h *hiveConn) Begin() (driver.Tx, error) { return nil, apimsg.Errorf("hive: 不支持事务") }

func (h *hiveConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return nil, apimsg.Errorf("hive: 不支持事务")
}

func (h *hiveConn) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	h.closed = true
	if h.busy != nil {
		busy, c := h.busy, h.c
		go func() { <-busy; _ = c.Close() }()
		return nil
	}
	return h.c.Close()
}

func (h *hiveConn) ResetSession(context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.dirty || h.closed {
		return driver.ErrBadConn
	}
	return nil
}

func (h *hiveConn) Ping(ctx context.Context) error {
	rows, err := h.QueryContext(ctx, "SELECT 1", nil)
	if err != nil {
		return err
	}
	return rows.Close()
}

func (h *hiveConn) CheckNamedValue(*driver.NamedValue) error { return nil }

// hiveSessionVerbs:改会话状态的语句(执行过就不让连接回池)。
var hiveSessionVerbs = map[string]bool{"USE": true, "SET": true, "RESET": true, "ADD": true, "DELETE": true, "RELOAD": true, "COMPILE": true}

func (h *hiveConn) markSession(query string) {
	w := strings.ToUpper(firstWord(hiveNorm(query)))
	if hiveSessionVerbs[w] || hiveTempRe.MatchString(hiveNorm(query)) {
		h.dirty = true
	}
}

// run 执行一条语句,返回打开的游标(调用方负责关)。
func (h *hiveConn) run(ctx context.Context, query string, args []driver.NamedValue) (*gohive.Cursor, error) {
	q, err := hiveInterpolate(query, args)
	if err != nil {
		return nil, err
	}
	if h.busy != nil || h.closed {
		return nil, driver.ErrBadConn
	}
	h.markSession(q)
	cur := h.c.Cursor()
	done := make(chan struct{})
	go func() {
		defer close(done)
		cur.Exec(ctx, q) // ctx 结束时 gohive 发 CancelOperation
	}()
	select {
	case <-done:
	case <-ctx.Done():
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			// 还卡在服务器的执行请求里:先返回,这条会话作废(调用返回后 gohive 照样发 CancelOperation)
			h.dirty, h.busy = true, done
			return nil, apimsg.Errorf("%w (Hive 的执行请求还没返回,这条会话已作废)", ctx.Err())
		}
	}
	if err := cur.Error(); err != nil {
		cur.Close()
		if ctx.Err() != nil {
			h.dirty = true // 取消过的会话不复用
			return nil, fmt.Errorf("%w (%v)", ctx.Err(), hiveErr(err))
		}
		return nil, hiveErr(err)
	}
	return cur, nil
}

// hiveErr:服务器的报错只取那一句话(gohive 的原始错误带着整段 Thrift 状态)。
func hiveErr(err error) error {
	var he gohive.HiveError
	if errors.As(err, &he) && he.Message != "" {
		return errors.New(he.Message)
	}
	return err
}

type hiveResult struct{}

func (hiveResult) LastInsertId() (int64, error) { return 0, apimsg.Errorf("hive: 没有自增 ID") }
func (hiveResult) RowsAffected() (int64, error) {
	return 0, apimsg.Errorf("hive: 服务器不报影响行数")
}

func (h *hiveConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	cur, err := h.run(ctx, query, args)
	if err != nil {
		return nil, err
	}
	cur.Close()
	return hiveResult{}, nil
}

func (h *hiveConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	h.mu.Lock()
	cur, err := h.run(ctx, query, args)
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}
	r := &hiveRows{h: h, cur: cur, ctx: ctx}
	// 没有结果集的语句(DDL、USE、SET x=y)取元数据会报错:当成没有列
	desc := cur.Description()
	if cur.Error() == nil {
		for _, d := range desc {
			if len(d) < 2 {
				continue
			}
			// 列名带着表名前缀(t.id):只留列名
			name := d[0]
			if i := strings.LastIndexByte(name, '.'); i >= 0 {
				name = name[i+1:]
			}
			r.cols = append(r.cols, name)
			r.types = append(r.types, strings.TrimSuffix(d[1], "_TYPE"))
		}
	}
	return r, nil
}

type hiveRows struct {
	h     *hiveConn
	cur   *gohive.Cursor
	ctx   context.Context
	cols  []string
	types []string
	done  bool
}

var _ driver.RowsColumnTypeDatabaseTypeName = (*hiveRows)(nil)

func (r *hiveRows) Columns() []string { return r.cols }

func (r *hiveRows) ColumnTypeDatabaseTypeName(i int) string { return r.types[i] }

func (r *hiveRows) Close() error {
	if r.done {
		return nil
	}
	r.done = true
	r.cur.Close()
	r.h.mu.Unlock()
	return nil
}

func (r *hiveRows) Next(dest []driver.Value) error {
	if len(r.cols) == 0 {
		return io.EOF
	}
	if !r.cur.HasMore(r.ctx) {
		if err := r.cur.Error(); err != nil {
			return r.fail(err)
		}
		return io.EOF
	}
	if err := r.cur.Error(); err != nil {
		return r.fail(err)
	}
	ptrs := make([]any, len(r.cols))
	for i, t := range r.types {
		switch t {
		case "BOOLEAN":
			ptrs[i] = new(*bool)
		case "TINYINT":
			ptrs[i] = new(*int8)
		case "SMALLINT":
			ptrs[i] = new(*int16)
		case "INT":
			ptrs[i] = new(*int32)
		case "BIGINT":
			ptrs[i] = new(*int64)
		case "FLOAT", "DOUBLE":
			ptrs[i] = new(*float64)
		case "BINARY":
			ptrs[i] = new([]byte)
		default:
			ptrs[i] = new(*string)
		}
	}
	r.cur.FetchOne(r.ctx, ptrs...)
	if err := r.cur.Error(); err != nil {
		return r.fail(err)
	}
	for i, p := range ptrs {
		switch x := p.(type) {
		case **bool:
			dest[i] = derefOrNil(*x)
		case **int8:
			if *x == nil {
				dest[i] = nil
			} else {
				dest[i] = int64(**x)
			}
		case **int16:
			if *x == nil {
				dest[i] = nil
			} else {
				dest[i] = int64(**x)
			}
		case **int32:
			if *x == nil {
				dest[i] = nil
			} else {
				dest[i] = int64(**x)
			}
		case **int64:
			dest[i] = derefOrNil(*x)
		case **float64:
			dest[i] = derefOrNil(*x)
		case *[]byte:
			if *x == nil {
				dest[i] = nil
			} else {
				dest[i] = *x
			}
		case **string:
			dest[i] = derefOrNil(*x)
		}
	}
	return nil
}

func derefOrNil[T any](p *T) driver.Value {
	if p == nil {
		return nil
	}
	return *p
}

func (r *hiveRows) fail(err error) error {
	if r.ctx.Err() != nil {
		r.h.dirty = true
		return fmt.Errorf("%w (%v)", r.ctx.Err(), hiveErr(err))
	}
	return hiveErr(err)
}

// hiveInterpolate:把 ? 换成参数的字面量(字符串、注释、反引号里的 ? 不换)。只给网关自己写的目录查询用。
func hiveInterpolate(query string, args []driver.NamedValue) (string, error) {
	if len(args) == 0 {
		return query, nil
	}
	var b strings.Builder
	n := 0
	for i := 0; i < len(query); i++ {
		c := query[i]
		switch c {
		case '\'', '"', '`':
			j := i + 1
			for j < len(query) && query[j] != c {
				if query[j] == '\\' && c != '`' {
					j++
				}
				j++
			}
			if j >= len(query) {
				j = len(query) - 1
			}
			b.WriteString(query[i : j+1])
			i = j
			continue
		case '?':
			if n >= len(args) {
				return "", apimsg.Errorf("hive: 参数个数不对")
			}
			lit, err := hiveArgLiteral(args[n].Value)
			if err != nil {
				return "", err
			}
			b.WriteString(lit)
			n++
			continue
		}
		b.WriteByte(c)
	}
	if n != len(args) {
		return "", apimsg.Errorf("hive: 参数个数不对")
	}
	return b.String(), nil
}

func hiveArgLiteral(v any) (string, error) {
	switch x := v.(type) {
	case nil:
		return "NULL", nil
	case string:
		return hiveQuoteString(x), nil
	case int64:
		return strconv.FormatInt(x, 10), nil
	case bool:
		return strconv.FormatBool(x), nil
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64), nil
	}
	return "", apimsg.Errorf("hive: 不支持的参数类型 %T", v)
}

// hiveQuoteString:Hive 的字符串里反斜杠是转义符。
func hiveQuoteString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "'", `\'`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	s = strings.ReplaceAll(s, "\r", `\r`)
	s = strings.ReplaceAll(s, "\x00", `\0`)
	return "'" + s + "'"
}
