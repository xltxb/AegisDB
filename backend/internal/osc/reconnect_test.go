package osc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

func TestIsConnLost(t *testing.T) {
	lost := []error{
		driver.ErrBadConn,
		fmt.Errorf("读取分块边界: %w", driver.ErrBadConn),
		mysql.ErrInvalidConn,
		sql.ErrConnDone,
		&mysql.MySQLError{Number: 2013, Message: "Lost connection to MySQL server during query"},
		&mysql.MySQLError{Number: 4031, Message: "The client was disconnected by the server because of inactivity"},
	}
	for _, err := range lost {
		if !isConnLost(err) {
			t.Errorf("%v 应算连接断了", err)
		}
	}
	kept := []error{
		context.Canceled,
		context.DeadlineExceeded,
		&mysql.MySQLError{Number: 1062, Message: "Duplicate entry"},
		&mysql.MySQLError{Number: 1213, Message: "Deadlock found"},
		&ErrUniqueConflict{Index: "uq"},
	}
	for _, err := range kept {
		if isConnLost(err) {
			t.Errorf("%v 不是连接断了,不应重连重做", err)
		}
	}
}

func fastReconnect(t *testing.T) {
	r, b := connRetries, connBackoff
	connRetries, connBackoff = 6, 10*time.Millisecond
	t.Cleanup(func() { connRetries, connBackoff = r, b })
}

// 连接被库端 KILL 之后,同一步换一条新连接重做,而且新连接同样是准备好的会话。
func TestMySQL_PinnedSessionSurvivesAKilledConnection(t *testing.T) {
	db, schema := mysqlDB(t)
	fastReconnect(t)
	ctx := context.Background()
	m := New(db, nil, schema, "t", Change{}, Config{})
	p, err := m.pin(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	var first int64
	if err := p.conn.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&first); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, fmt.Sprintf("KILL %d", first))

	calls := 0
	var id int64
	var charset string
	err = p.run(ctx, func(c *sql.Conn) error {
		calls++
		return c.QueryRowContext(ctx, "SELECT CONNECTION_ID(), @@character_set_client").Scan(&id, &charset)
	})
	if err != nil {
		t.Fatalf("应当换连接后做成: %v", err)
	}
	if calls != 2 || id == first {
		t.Fatalf("应当在新连接上重做一次:调用 %d 次,连接 %d → %d", calls, first, id)
	}
	if charset != "binary" {
		t.Fatalf("新连接也要是准备好的会话(SET NAMES binary),实际 %s", charset)
	}

	// 不是连接问题的错误原样返回,不重做
	calls = 0
	err = p.run(ctx, func(c *sql.Conn) error {
		calls++
		_, err := c.ExecContext(ctx, "SELECT * FROM no_such_table")
		return err
	})
	if err == nil || calls != 1 {
		t.Fatalf("语句错误不应重做:调用 %d 次, err=%v", calls, err)
	}
}

// AP-3003(#196):迁移进行中拷贝、重放的连接一再被 KILL,迁移照样完成,结果与原表逐行一致。
func TestRealBinlog_MigrationSurvivesKilledConnections(t *testing.T) {
	db, schema := mysqlDB(t)
	fastReconnect(t)
	db.SetMaxOpenConns(16)
	ctx := context.Background()
	mustExec(t, db, "CREATE TABLE t (id INT NOT NULL PRIMARY KEY, v INT NOT NULL, s VARCHAR(40))")
	const seed = 50000
	var vals []string
	model := map[int]int{}
	for i := 1; i <= seed; i++ {
		vals = append(vals, fmt.Sprintf("(%d, %d, 'row-%d')", i, i, i))
		model[i] = i
		if len(vals) == 1000 {
			mustExec(t, db, "INSERT INTO t VALUES "+strings.Join(vals, ","))
			vals = vals[:0]
		}
	}

	// 写入方用一个不带默认库的连接池:杀连接时按"默认库是测试库"挑,不会杀到它
	cfg, _ := mysql.ParseDSN(os.Getenv("AEGISDB_OSC_TEST_DSN"))
	cfg.DBName = ""
	wdb, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer wdb.Close()
	var mu sync.Mutex
	stop := make(chan struct{})
	werr := make(chan error, 1)
	go func() {
		werr <- func() error {
			rnd := rand.New(rand.NewSource(196))
			next := seed + 1
			for {
				select {
				case <-stop:
					return nil
				default:
				}
				id := 1 + rnd.Intn(next-1)
				var q string
				var apply func()
				switch rnd.Intn(4) {
				case 0:
					id, next = next, next+1
					q = fmt.Sprintf("INSERT INTO %s.t VALUES (%d, %d, 'new')", schema, id, id)
					apply = func() { model[id] = id }
				case 1:
					q = fmt.Sprintf("DELETE FROM %s.t WHERE id = %d", schema, id)
					apply = func() { delete(model, id) }
				default:
					q = fmt.Sprintf("UPDATE %s.t SET v = v + 1 WHERE id = %d", schema, id)
					apply = func() {
						if v, ok := model[id]; ok {
							model[id] = v + 1
						}
					}
				}
				mu.Lock()
				_, err := wdb.ExecContext(ctx, q)
				if err == nil {
					apply()
				}
				mu.Unlock()
				if err != nil {
					return err
				}
			}
		}()
	}()

	m := New(db, realBinlog(t, db, schema, "t"), schema, "t", alterChange(t, "ADD INDEX idx_v (v)"),
		Config{ChunkSize: 100, CatchUpTimeout: 10 * time.Second, CutOverRetries: 10, CutOverRetryWait: 100 * time.Millisecond})

	// 拷贝阶段每隔一会儿把测试库上的连接(拷贝、重放、连接池里空闲的)全部 KILL 掉;
	// cut-over 那条持表锁的连接不在此列 —— 它断了由 cut-over 自己的重试处理。
	var kills, killedBusy atomic.Int64
	killDone := make(chan struct{})
	go func() {
		defer close(killDone)
		for {
			ph := m.Status().Phase
			if ph == PhaseDone || ph == PhaseFailed || ph == PhaseAborted || ph == PhaseCatchUp || ph == PhaseCutOver {
				return
			}
			time.Sleep(40 * time.Millisecond)
			if m.Status().Phase != PhaseCopying {
				continue
			}
			rows, err := wdb.Query("SELECT ID, IFNULL(INFO, '') FROM information_schema.PROCESSLIST WHERE DB = ? AND ID <> CONNECTION_ID()", schema)
			if err != nil {
				continue
			}
			var ids []int64
			for rows.Next() {
				var id int64
				var info string
				if rows.Scan(&id, &info) == nil && !strings.Contains(strings.ToUpper(info), "LOCK") {
					ids = append(ids, id)
					if info != "" {
						killedBusy.Add(1)
					}
				}
			}
			rows.Close()
			for _, id := range ids {
				if _, err := wdb.Exec(fmt.Sprintf("KILL %d", id)); err == nil {
					kills.Add(1)
				}
			}
		}
	}()

	err = m.Run(ctx)
	<-killDone
	close(stop)
	if e := <-werr; e != nil {
		t.Fatalf("写入方出错: %v", e)
	}
	st := m.Status()
	t.Logf("KILL 了 %d 条连接(其中 %d 条正在执行语句),拷贝 %d 行,重放 %d 行", kills.Load(), killedBusy.Load(), st.RowsCopied, st.RowsReplayed)
	if err != nil {
		t.Fatalf("连接被断开后迁移应能接着做完: %v", err)
	}
	if kills.Load() < 20 {
		t.Fatalf("只 KILL 了 %d 条连接,没测到断线", kills.Load())
	}

	rows, err := db.Query("SELECT id, v FROM t")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[int]int{}
	for rows.Next() {
		var id, v int
		if err := rows.Scan(&id, &v); err != nil {
			t.Fatal(err)
		}
		got[id] = v
	}
	if len(got) != len(model) {
		t.Fatalf("迁移后 %d 行,应为 %d 行", len(got), len(model))
	}
	for id, v := range model {
		if got[id] != v {
			t.Fatalf("id=%d: v=%d,应为 %d", id, got[id], v)
		}
	}
	var idx int
	db.QueryRow("SELECT COUNT(*) FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = 't' AND INDEX_NAME = 'idx_v'", schema).Scan(&idx)
	if idx == 0 {
		t.Fatal("新索引不在")
	}
}

// halfCutProxy 转发 TCP;cut() 只断开网关一侧,库端那一侧留着 —— 库端的会话因此还活着,
// 事务也还开着,就像代理重置、NAT 超时时那样。
type halfCutProxy struct {
	addr string
	mu   sync.Mutex
	down []net.Conn
	up   []net.Conn
}

func newHalfCutProxy(t *testing.T, target string) *halfCutProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &halfCutProxy{addr: ln.Addr().String()}
	t.Cleanup(func() {
		ln.Close()
		p.mu.Lock()
		for _, c := range append(p.down, p.up...) {
			c.Close()
		}
		p.mu.Unlock()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", target)
			if err != nil {
				c.Close()
				continue
			}
			p.mu.Lock()
			p.down, p.up = append(p.down, c), append(p.up, s)
			p.mu.Unlock()
			go io.Copy(s, c) // 网关一侧断了,这里退出,但不关库端那一侧
			go io.Copy(c, s)
		}
	}()
	return p
}

func (p *halfCutProxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.down {
		c.Close()
	}
	p.down = nil
}

// #200:只有网关这边看到断开时,库端的旧会话还开着事务、攥着锁。重连之前要把它 KILL 掉,
// 否则重做的那一步卡在它的锁上。
func TestMySQL_ReconnectKillsTheOrphanedSession(t *testing.T) {
	db, schema := mysqlDB(t)
	fastReconnect(t)
	ctx := context.Background()
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, v INT)")
	mustExec(t, db, "INSERT INTO t VALUES (1, 1)")
	mustExec(t, db, "SET GLOBAL innodb_lock_wait_timeout = 2")
	t.Cleanup(func() { db.Exec("SET GLOBAL innodb_lock_wait_timeout = 50") })

	cfg, _ := mysql.ParseDSN(os.Getenv("AEGISDB_OSC_TEST_DSN"))
	proxy := newHalfCutProxy(t, cfg.Addr)
	cfg.Addr, cfg.DBName = proxy.addr, schema
	pdb, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer pdb.Close()

	m := New(pdb, nil, schema, "t", Change{}, Config{})
	p, err := m.pin(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	orphan := p.self.id
	if orphan == 0 {
		t.Fatal("应当认出自己的连接号")
	}
	// 旧会话开着事务、锁着 id=1,然后网关这一侧断掉
	if _, err := p.conn.ExecContext(ctx, "BEGIN"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.conn.ExecContext(ctx, "SELECT * FROM t WHERE id = 1 FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	proxy.cut()

	err = p.run(ctx, func(c *sql.Conn) error {
		tx, err := c.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		_, err = tx.ExecContext(ctx, "UPDATE t SET v = 2 WHERE id = 1")
		if err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		t.Fatalf("旧会话被 KILL 之后,重做应当拿得到锁: %v", err)
	}
	var n int
	db.QueryRow("SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE ID = ?", orphan).Scan(&n)
	if n != 0 {
		t.Fatalf("旧会话 %d 应已被 KILL", orphan)
	}
	if p.self.id == 0 || p.self.id == orphan {
		t.Fatalf("新连接的身份应已更新: %+v", p.self)
	}
}

// 库重启过(或换了一台)时不 KILL:旧会话已随重启消失,那个连接号可能是别人的。
func TestMySQL_KillOrphanChecksItIsTheSameServerBoot(t *testing.T) {
	db, schema := mysqlDB(t)
	ctx := context.Background()
	m := New(db, nil, schema, "t", Change{}, Config{})
	victim, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer victim.Close()
	id, err := whoAmI(ctx, victim)
	if err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]sessionID{
		"另一台库":   {id: id.id, server: "00000000-0000-0000-0000-000000000000", boot: id.boot},
		"重启之前的号": {id: id.id, server: id.server, boot: id.boot - 3600},
	} {
		p := &pinnedSession{m: m, name: "test", self: s}
		p.killOrphan(ctx)
		if err := victim.PingContext(ctx); err != nil {
			t.Fatalf("%s:不该 KILL 掉连接 %d: %v", name, id.id, err)
		}
	}
	p := &pinnedSession{m: m, name: "test", self: id}
	p.killOrphan(ctx)
	if err := victim.PingContext(ctx); err == nil {
		t.Fatal("同一台库、同一次启动:应当 KILL 掉")
	}
}

// 重试用尽时,错误里要能看出最初是哪一步、怎么断的,而不只是最后一次连不上。
func TestPinnedSession_FinalErrorKeepsTheFirstFailure(t *testing.T) {
	fastReconnect(t)
	db, err := sql.Open("mysql", "u:p@tcp(127.0.0.1:1)/x?timeout=200ms")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	m := New(db, nil, "x", "t", Change{}, Config{})
	p := &pinnedSession{m: m, name: "test", conn: nil, release: func() {}}
	first := fmt.Errorf("读取分块边界: %w", driver.ErrBadConn)
	calls := 0
	err = p.run(context.Background(), func(*sql.Conn) error { calls++; return first })
	if calls != 0 {
		t.Fatalf("一次也没连上,f 不该被调用:%d 次", calls)
	}
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("应带着最后一次的原因: %v", err)
	}
	// p.conn 为 nil 时没有"最初的错误",退回最后一次的;有最初错误时两者都在
	p2 := &pinnedSession{m: m, name: "test"}
	c, _ := sql.Open("mysql", os.Getenv("AEGISDB_OSC_TEST_DSN"))
	defer c.Close()
	if os.Getenv("AEGISDB_OSC_TEST_DSN") == "" {
		return
	}
	conn, err := c.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	p2.conn, p2.release = conn, func() { conn.Close() }
	err = p2.run(context.Background(), func(*sql.Conn) error { return first })
	if !errors.Is(err, driver.ErrBadConn) || !strings.Contains(err.Error(), "读取分块边界") || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("应同时带着最初(读取分块边界)和最后一次(连不上)的错误: %v", err)
	}
}
