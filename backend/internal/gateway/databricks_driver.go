package gateway

// Databricks 的 database/sql 适配层(#255,ADR 0041)。
//
// databricks-sql-go 本身就是 database/sql 驱动。外面再包一层 "aegis-databricks",管网关自己的事:
//
//   - 连接串是网关的 JSON(地址、端口、HTTP 路径、catalog / schema、令牌),驱动的连接串由这里拼:
//     用户填的字段不会变成驱动的参数(驱动把认不出的参数都当会话配置)。驱动的使用统计(telemetry)关掉,
//     驱动自己的日志关掉(里面可能有语句)。
//   - PUT / GET / REMOVE 一律不执行:它们让驱动在网关主机上读写文件(驱动要求调用方给出允许的目录,网关从来不给,
//     这里再挡一道)。
//   - USE / SET / 会话变量 / 临时对象 / 事务这类改会话的语句执行过,连接回池时丢掉(ResetSession 报 ErrBadConn),
//     共享连接池不会把换过的库、改过的设置带给下一个人。
//   - 结果集的列类型带上 "DBX:" 前缀,取值、显示与导出按 Databricks 的类型处理(databricks.go)。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"net"
	"net/url"
	"strconv"
	"sync/atomic"

	dbsql "github.com/databricks/databricks-sql-go"
	dbsqllog "github.com/databricks/databricks-sql-go/logger"

	"aegisdb/internal/apimsg"
)

const (
	dbxDriverName = "aegis-databricks"
	dbxTypeTag    = "DBX:"
)

func init() {
	sql.Register(dbxDriverName, dbxDriver{})
	_ = dbsqllog.SetLogLevel("disabled")
}

// dbxConfig:网关自己的连接串(JSON)。
type dbxConfig struct {
	Host    string `json:"h"`
	Port    int    `json:"p"`
	Path    string `json:"x"`
	Catalog string `json:"c,omitempty"`
	Schema  string `json:"s,omitempty"`
	Token   string `json:"t"`
	Plain   bool   `json:"plain,omitempty"` // 只给测试:http(本地的替身没有 TLS)
}

func (c dbxConfig) dsn() string {
	b, _ := json.Marshal(c)
	return string(b)
}

// driverDSN:databricks-sql-go 的连接串。只有这里拼的参数。
func (c dbxConfig) driverDSN() string {
	q := url.Values{}
	q.Set("enableTelemetry", "false")
	q.Set("userAgentEntry", "AegisDB")
	if c.Catalog != "" {
		q.Set("catalog", c.Catalog)
	}
	if c.Schema != "" {
		q.Set("schema", c.Schema)
	}
	scheme := "https"
	if c.Plain {
		scheme = "http"
	}
	u := url.URL{Scheme: scheme, User: url.UserPassword("token", c.Token),
		Host: net.JoinHostPort(c.Host, strconv.Itoa(c.Port)), Path: c.Path, RawQuery: q.Encode()}
	return u.String()
}

type dbxDriver struct{}

func (d dbxDriver) Open(dsn string) (driver.Conn, error) {
	c, err := d.OpenConnector(dsn)
	if err != nil {
		return nil, err
	}
	return c.Connect(context.Background())
}

func (dbxDriver) OpenConnector(dsn string) (driver.Connector, error) {
	var cfg dbxConfig
	if err := json.Unmarshal([]byte(dsn), &cfg); err != nil || cfg.Host == "" || cfg.Token == "" || cfg.Path == "" {
		return nil, apimsg.Errorf("Databricks 连接参数不完整")
	}
	inner, err := dbxInnerDriver.OpenConnector(cfg.driverDSN())
	if err != nil {
		return nil, err
	}
	return &dbxConnector{inner: inner}, nil
}

// dbxInnerDriver:databricks-sql-go 注册的驱动(类型没有导出,从 database/sql 取)。
var dbxInnerDriver = func() driver.DriverContext {
	db, _ := sql.Open("databricks", "token:x@localhost:443/")
	defer db.Close()
	return db.Driver().(driver.DriverContext)
}()

var _ = dbsql.DriverVersion // 注册驱动 "databricks"

type dbxConnector struct{ inner driver.Connector }

func (c *dbxConnector) Driver() driver.Driver { return dbxDriver{} }

func (c *dbxConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &dbxConn{inner: conn}, nil
}

type dbxConn struct {
	inner driver.Conn
	dirty atomic.Bool // 执行过改会话的语句:不再回池
}

var (
	_ driver.QueryerContext    = (*dbxConn)(nil)
	_ driver.ExecerContext     = (*dbxConn)(nil)
	_ driver.SessionResetter   = (*dbxConn)(nil)
	_ driver.Validator         = (*dbxConn)(nil)
	_ driver.Pinger            = (*dbxConn)(nil)
	_ driver.NamedValueChecker = (*dbxConn)(nil)
)

func (c *dbxConn) Prepare(string) (driver.Stmt, error) {
	return nil, apimsg.Errorf("databricks: 不支持预备语句")
}
func (c *dbxConn) Begin() (driver.Tx, error) {
	return nil, apimsg.Errorf("databricks: 不支持经驱动开事务")
}
func (c *dbxConn) Close() error { return c.inner.Close() }

func (c *dbxConn) Ping(ctx context.Context) error {
	if p, ok := c.inner.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *dbxConn) ResetSession(ctx context.Context) error {
	if c.dirty.Load() {
		return driver.ErrBadConn
	}
	if r, ok := c.inner.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c *dbxConn) IsValid() bool {
	if c.dirty.Load() {
		return false
	}
	if v, ok := c.inner.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

// CheckNamedValue:网关不传参数(目录查询的名字都校验过、直接写进语句)。
func (c *dbxConn) CheckNamedValue(*driver.NamedValue) error {
	return apimsg.Errorf("databricks: 不支持查询参数")
}

// dbxPrepare:下发前的检查与会话标记。
func (c *dbxConn) dbxPrepare(query string) error {
	for _, p := range dbxPieces(query) {
		if dbxStagingRe.MatchString(p.norm) {
			return apimsg.Errorf("网关不执行 PUT / GET / REMOVE:它们会在网关主机上读写文件")
		}
	}
	if dbxTouchesSession(query) {
		c.dirty.Store(true)
	}
	return nil
}

func (c *dbxConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := c.dbxPrepare(query); err != nil {
		return nil, err
	}
	return c.inner.(driver.ExecerContext).ExecContext(ctx, query, args)
}

func (c *dbxConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.dbxPrepare(query); err != nil {
		return nil, err
	}
	rows, err := c.inner.(driver.QueryerContext).QueryContext(ctx, query, args)
	if err != nil {
		return nil, err
	}
	return &dbxRows{Rows: rows}, nil
}

// dbxRows:列类型带上 "DBX:" 前缀,其余照原样。
type dbxRows struct{ driver.Rows }

func (r *dbxRows) ColumnTypeDatabaseTypeName(i int) string {
	if t, ok := r.Rows.(driver.RowsColumnTypeDatabaseTypeName); ok {
		return dbxTypeTag + t.ColumnTypeDatabaseTypeName(i)
	}
	return ""
}
