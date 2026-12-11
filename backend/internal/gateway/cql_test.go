package gateway

// Cassandra 的集成测试(#275)。
//
// AEGISDB_TEST_CASSANDRA=host:port/用户/口令/keyspace。测试会删掉并重建这个 keyspace 里 aegis_ 开头的表:
//
//	docker run -d --name cas -p 9042:9042 -e MAX_HEAP_SIZE=768M -e HEAP_NEWSIZE=128M --entrypoint bash cassandra:5.0 -c \
//	  "sed -i 's/^authenticator: AllowAllAuthenticator/authenticator: PasswordAuthenticator/' /etc/cassandra/cassandra.yaml && exec docker-entrypoint.sh cassandra -f"
//	docker exec cas cqlsh -u cassandra -p cassandra -e "CREATE KEYSPACE aegis WITH replication = {'class': 'SimpleStrategy', 'replication_factor': 1}"
//	AEGISDB_TEST_CASSANDRA=127.0.0.1:9042/cassandra/cassandra/aegis

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/model"
)

func cassandraConnT(t *testing.T) *model.Connection {
	t.Helper()
	v := os.Getenv("AEGISDB_TEST_CASSANDRA")
	if v == "" {
		t.Skip("未设置 AEGISDB_TEST_CASSANDRA")
	}
	p := strings.SplitN(v, "/", 4)
	if len(p) < 4 {
		t.Fatal("AEGISDB_TEST_CASSANDRA 的格式是 host:port/用户/口令/keyspace")
	}
	host, port := p[0], 9042
	if i := strings.LastIndexByte(host, ':'); i > 0 {
		n, err := strconv.Atoi(host[i+1:])
		if err != nil {
			t.Fatal(err)
		}
		host, port = host[:i], n
	}
	conn := &model.Connection{ID: 9275, Name: "cas", Engine: "Cassandra", Host: host, Port: port, Username: p[1], Password: p[2],
		Database: p[3], EngineOptions: model.ConnOptions{"consistency": "ONE"}}
	t.Cleanup(func() { closeCachedRunners("cassandra") })
	ctx := context.Background()
	stmts := []string{
		`DROP TABLE IF EXISTS aegis_orders`, `DROP TABLE IF EXISTS aegis_many`,
		`CREATE TABLE aegis_orders (user_id int, day text, amount decimal, name text, phone text, tags set<text>,
			addr map<text, text>, note text, PRIMARY KEY ((user_id), day))`,
		`CREATE TABLE aegis_many (id int PRIMARY KEY, v int)`,
		`INSERT INTO aegis_orders (user_id, day, amount, name, phone, tags, addr) VALUES (1, '2026-12-01', 10.50, 'zhang', '13800138000', {'a', 'b'}, {'city': '北京', 'phone': '010-1'})`,
		`INSERT INTO aegis_orders (user_id, day, amount, name) VALUES (1, '2026-12-02', 20, 'li')`,
		`INSERT INTO aegis_orders (user_id, day, amount, name) VALUES (2, '2026-12-01', 5, 'wang')`,
	}
	for i := 0; i < 30; i++ {
		stmts = append(stmts, `INSERT INTO aegis_many (id, v) VALUES (`+strconv.Itoa(i)+`, `+strconv.Itoa(i)+`)`)
	}
	for _, q := range stmts {
		if _, err := RealRun(ctx, conn, q, time.Minute); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return conn
}

func TestCassandra_ExecuteAndBrowse(t *testing.T) {
	conn := cassandraConnT(t)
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

	r := run(`SELECT day, amount, name, tags, addr, note FROM aegis_orders WHERE user_id = 1`)
	if !slices.Equal(r.Columns, []string{"day", "amount", "name", "tags", "addr", "note"}) ||
		!slices.Equal(rows(r), []string{`2026-12-01|10.50|zhang|["a","b"]|{"city":"北京","phone":"010-1"}|null`, `2026-12-02|20|li|null|null|null`}) {
		t.Fatalf("查询: %q %q", r.Columns, rows(r))
	}
	if r = run(`SELECT count(*) FROM aegis.aegis_orders WHERE user_id = 1`); r.Data[0][0] != "2" {
		t.Fatalf("count: %q", rows(r))
	}
	if r = run(`INSERT INTO aegis_orders (user_id, day, name) VALUES (1, '2026-12-01', 'dup') IF NOT EXISTS`); r.Columns[0] != "[applied]" || r.Data[0][0] != "false" {
		t.Fatalf("LWT: %q %q", r.Columns, rows(r))
	}
	if r = run(`DESCRIBE TABLES`); len(r.Data) == 0 {
		t.Fatalf("DESCRIBE: %+v", r)
	}

	// 成本护栏:读到上限多一行就停
	cr, err := cassandraRunnerFor(conn)
	if err != nil {
		t.Fatal(err)
	}
	res, err := cr.Run(ctx, `SELECT * FROM aegis_many`, RunOptions{MaxRows: 5})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for range res.Rows {
		n++
	}
	if n != 6 {
		t.Fatalf("分页上限: %d", n)
	}

	// 写
	for _, q := range []string{
		`UPDATE aegis_orders SET amount = 7 WHERE user_id = 2 AND day = '2026-12-01'`,
		"BEGIN BATCH\n INSERT INTO aegis_many (id, v) VALUES (100, 1);\n DELETE FROM aegis_many WHERE id = 0;\nAPPLY BATCH",
		`DELETE FROM aegis_many WHERE id = 1`,
	} {
		if r := run(q); !r.RowsUnknown {
			t.Errorf("%s: %+v", q, r)
		}
	}
	if r = run(`SELECT amount FROM aegis_orders WHERE user_id = 2`); !slices.Equal(rows(r), []string{"7"}) {
		t.Fatalf("改后: %q", rows(r))
	}
	if r = run(`SELECT id FROM aegis_many WHERE id IN (0, 1, 100)`); !slices.Equal(rows(r), []string{"100"}) {
		t.Fatalf("BATCH 后: %q", rows(r))
	}
	// 服务器报错、不执行的
	for q, frag := range map[string]string{
		`SELECT * FROM aegis_orders WHERE amount > 1`: "ALLOW FILTERING",
		`SELECT * FROM aegis_nope`:                    "aegis_nope",
		`USE system`:                                  "\\c",
		`CONSISTENCY ALL`:                             "连接参数",
		`SELECT * FROM t WHERE a = 1; DROP TABLE t`:   "一条",
	} {
		if _, err := RealRun(ctx, conn, q, time.Minute); err == nil || !strings.Contains(err.Error(), frag) {
			t.Errorf("%s 应报错(含 %q): %v", q, frag, err)
		}
	}

	// 打码:列名、map 里的键
	prev := SensitiveRulesProvider
	SensitiveRulesProvider = func() []SensitiveRule {
		return []SensitiveRule{{Table: "aegis_orders", Column: "phone", Style: MaskFull}}
	}
	r = run(`SELECT * FROM aegis_orders WHERE user_id = 1`)
	SensitiveRulesProvider = prev
	if j := strings.Join(rows(r), ""); strings.Contains(j, "13800138000") || strings.Contains(j, "010-1") ||
		!slices.Contains(r.MaskedColumns, "phone") || !slices.Contains(r.MaskedColumns, "addr") {
		t.Errorf("打码: %q %q", rows(r), r.MaskedColumns)
	}

	// 浏览
	groups, err := RealSchema(conn)
	if err != nil || len(groups) != 1 || groups[0].Database != "aegis" || !slices.Contains(groups[0].Tables, "aegis_orders") {
		t.Fatalf("库表树: %+v %v", groups, err)
	}
	cols, err := TableColumns(conn, "aegis_orders")
	if err != nil || !slices.Equal(cols[:2], []string{"user_id", "day"}) || !slices.Contains(cols, "phone") {
		t.Fatalf("字段: %v %v", cols, err)
	}
	if cols, err = TableColumns(conn, "aegis.aegis_many"); err != nil || !slices.Equal(cols, []string{"id", "v"}) {
		t.Fatalf("带 keyspace 的字段: %v %v", cols, err)
	}
	_, mcols, err := RealMetadata(conn)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(mcols, func(c MetaColumnRow) bool {
		return c.Table == "aegis_orders" && c.Name == "day" && c.IsPK && c.DataType == "text"
	}) ||
		!slices.ContainsFunc(mcols, func(c MetaColumnRow) bool {
			return c.Table == "aegis_orders" && c.Name == "tags" && c.DataType == "set<text>"
		}) {
		t.Fatalf("元数据的字段: %+v", mcols)
	}
	src, err := RealObjectSource(conn, "", "table", "aegis_orders")
	if err != nil || !strings.Contains(src, "CREATE TABLE aegis.aegis_orders") {
		t.Fatalf("表定义: %s %v", src, err)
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

// 全表扫描(成本护栏):EvaluateConn 按连接查分区键。
func TestCassandra_FullScanGuard(t *testing.T) {
	conn := cassandraConnT(t)
	dev := NewRiskEngine(&fakeStore{strict: true})
	loose := NewRiskEngine(&fakeStore{strict: false})
	for q, want := range map[string]string{
		`SELECT * FROM aegis_orders WHERE user_id = 1`:                                "allow",
		`SELECT * FROM aegis.aegis_orders WHERE user_id IN (1, 2) AND day > 'a'`:      "allow",
		`SELECT * FROM aegis_orders WHERE day = '2026-12-01'`:                         "approve",
		`SELECT * FROM aegis_orders WHERE user_id = 1 AND amount > 1 ALLOW FILTERING`: "approve",
		`SELECT * FROM aegis_orders`:                                                  "approve",
		`SELECT * FROM aegis_nope WHERE user_id = 1`:                                  "approve", // 查不到表结构:按会扫描算
		`SELECT * FROM aegis_orders WHERE token(user_id) > 0`:                         "approve",
	} {
		v := dev.EvaluateConn([]int64{1}, conn, "DEV", q)
		if v.Action != want {
			t.Errorf("%s: %s(%s),应为 %s", q, v.Action, v.Rule, want)
		}
		if want == "approve" && (v.Ref == nil || v.Ref.Code != model.RuleCassandraFullScan) {
			t.Errorf("%s: 规则 %+v", q, v.Ref)
		}
		if v := loose.EvaluateConn([]int64{1}, conn, "DEV", q); v.Action != "allow" {
			t.Errorf("严格模式关掉时 %s: %s", q, v.Action)
		}
	}
}

func TestCassandra_ReadOnlyExec(t *testing.T) {
	conn := cassandraConnT(t)
	ro := WithReadOnlyGuard(context.Background())
	if r, err := RealRun(ro, conn, `SELECT name FROM aegis_orders WHERE user_id = 2`, time.Minute); err != nil || len(r.Data) != 1 {
		t.Fatalf("只读下的查询应照常: %+v %v", r, err)
	}
	for _, q := range []string{`INSERT INTO aegis_orders (user_id, day) VALUES (9, 'x')`, `TRUNCATE aegis_many`, `DROP TABLE aegis_many`, `CONSISTENCY ONE`} {
		if _, err := RealRun(ro, conn, q, time.Minute); err == nil {
			t.Errorf("只读下应拒绝: %s", q)
		}
	}
	if n, err := RealRunAsyncGuarded(conn, `DELETE FROM aegis_orders WHERE user_id = 2`, time.Minute, nil, true); err == nil {
		t.Fatalf("只读的后台任务应拒绝写: %d", n)
	}
	if n, err := RealRunAsyncGuarded(conn, `SELECT * FROM aegis_orders WHERE user_id = 1`, time.Minute, nil, true); err != nil || n != 2 {
		t.Fatalf("只读的后台任务读: %d %v", n, err)
	}
	// 多条命令的后台任务逐条执行(#313)
	if n, err := RealRunAsyncGuarded(conn, "SELECT * FROM aegis_orders WHERE user_id = 1;\nSELECT * FROM aegis_orders WHERE user_id = 1", time.Minute, nil, true); err != nil || n != 4 {
		t.Fatalf("两条读命令的后台任务: %d %v", n, err)
	}
}

// 取消:ctx 结束时驱动放弃这次请求、很快返回;之后照常。
func TestCassandra_Cancel(t *testing.T) {
	conn := cassandraConnT(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	started := time.Now()
	_, err := RealRun(ctx, conn, `SELECT * FROM aegis_many`, time.Minute)
	if err == nil || !errors.Is(err, context.Canceled) || time.Since(started) > 2*time.Second {
		t.Fatalf("取消后应很快返回: %v after %s", err, time.Since(started))
	}
	if r, err := RealRun(context.Background(), conn, `SELECT * FROM aegis_orders WHERE user_id = 1`, time.Minute); err != nil || len(r.Data) != 2 {
		t.Fatalf("取消之后照常: %+v %v", r, err)
	}
}

// 发布备份点(#335):网关按条件读出源表、建备份表、逐行写入;null 照样是 null;超过行数上限时不建表。
func TestCassandra_BackupCopy(t *testing.T) {
	conn := cassandraConnT(t)
	ctx := context.Background()
	drop := func() {
		_, _ = RealRun(context.Background(), conn, `DROP TABLE IF EXISTS aegis_orders_bak`, time.Minute)
	}
	drop()
	t.Cleanup(drop)

	cmd := `INSERT INTO aegis_orders_bak SELECT * FROM aegis_orders WHERE user_id = 1`
	target, err := NonSQLBackupCheck(conn.Engine, cmd)
	if err != nil || target != "aegis_orders_bak" {
		t.Fatalf("白名单: %q %v", target, err)
	}
	if exists, err := NonSQLBackupTargetExists(conn, target); err != nil || exists {
		t.Fatalf("备份前目标不应存在: %v %v", exists, err)
	}
	// 超过上限:整段失败,不建表
	if _, err := NonSQLBackupRun(ctx, conn, cmd, 1); err == nil || !strings.Contains(err.Error(), "上限") {
		t.Fatalf("超过上限应失败: %v", err)
	}
	if exists, _ := NonSQLBackupTargetExists(conn, target); exists {
		t.Fatal("超过上限时不该建备份表")
	}
	n, err := NonSQLBackupRun(ctx, conn, cmd, 100)
	if err != nil || n != 2 {
		t.Fatalf("备份: %d %v", n, err)
	}
	r, err := RealRun(ctx, conn, `SELECT day, amount, name, phone, tags, addr, note FROM aegis_orders_bak WHERE user_id = 1`, time.Minute)
	if err != nil || len(r.Data) != 2 {
		t.Fatalf("备份表: %+v %v", r, err)
	}
	src, _ := RealRun(ctx, conn, `SELECT day, amount, name, phone, tags, addr, note FROM aegis_orders WHERE user_id = 1`, time.Minute)
	if !slices.EqualFunc(r.Data, src.Data, slices.Equal) {
		t.Fatalf("备份与源不一致:\n%q\n%q", r.Data, src.Data)
	}
	if exists, err := NonSQLBackupTargetExists(conn, target); err != nil || !exists {
		t.Fatalf("备份后目标应存在: %v %v", exists, err)
	}
}

// 备份点限定在连接的 keyspace(#430):换到别的 keyspace、系统 keyspace 都不放行;副本的规则表名不带 keyspace 前缀。
func TestCassandra_BackupStaysInKeyspace(t *testing.T) {
	conn := cassandraConnT(t)
	ctx := context.Background()
	for _, cmd := range []string{
		`INSERT INTO system_auth.bak SELECT * FROM system_auth.roles`,
		`INSERT INTO other_ks.bak SELECT * FROM other_ks.users`,
	} {
		if _, err := NonSQLBackupRun(ctx, conn, cmd, 100); err == nil {
			t.Errorf("应拒绝: %s", cmd)
		}
		dst := strings.Fields(cmd)[2]
		if _, err := NonSQLBackupTargetExists(conn, dst); err == nil {
			t.Errorf("目标检查也应拒绝: %s", dst)
		}
	}
	// 写明的就是连接的 keyspace:照常
	ks := strings.ToLower(conn.Database)
	if _, err := NonSQLBackupTargetExists(conn, ks+".aegis_orders_bak2"); err != nil {
		t.Errorf("连接自己的 keyspace 应放行: %v", err)
	}
	// 副本规则不带 keyspace 前缀
	_, follow, ok := BackupMaskFollow(conn.Engine, `INSERT INTO `+ks+`.bak SELECT * FROM `+ks+`.users`,
		[]SensitiveRule{{Table: "users", Column: "phone", Style: MaskFull}})
	if !ok || len(follow) != 1 || follow[0].Table != "bak" {
		t.Errorf("副本规则的表名应是 bak: %+v %v", follow, ok)
	}
}
