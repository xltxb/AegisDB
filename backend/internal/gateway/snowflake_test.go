package gateway

// Snowflake 的集成测试(#245)。
//
// 真实账号:AEGISDB_TEST_SNOWFLAKE=account/user/password/database(库要已存在,测试在库里建 AEGIS schema)。
//
// 没有账号时用本地的模拟服务 fakesnow(DuckDB 上模拟 Snowflake 的 REST 协议,gosnowflake 能直接连):
//
//	python3 -m venv fs && fs/bin/pip install 'fakesnow[server]'
//	fs/bin/fakesnow -s -p 8085 &
//	AEGISDB_TEST_SNOWFLAKE=test/u/p/AEGIS_TEST AEGISDB_TEST_SNOWFLAKE_URL=http://127.0.0.1:8085
//
// fakesnow 没有 GET_DDL、information_schema.functions、SHOW PRIMARY KEYS IN DATABASE、EXPLAIN USING,
// 也不校验一次请求里的语句条数;这几项只在真实账号上测。

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/model"
)

// sfConn 返回连接(库字段是 库.AEGIS)、建表用的连接,以及是不是模拟服务。
func sfConn(t *testing.T) (*model.Connection, *sql.DB, bool) {
	t.Helper()
	v := os.Getenv("AEGISDB_TEST_SNOWFLAKE")
	if v == "" {
		t.Skip("未设置 AEGISDB_TEST_SNOWFLAKE")
	}
	p := strings.SplitN(v, "/", 4)
	if len(p) < 4 {
		t.Fatal("AEGISDB_TEST_SNOWFLAKE 的格式是 account/user/password/database")
	}
	fake := false
	if u := os.Getenv("AEGISDB_TEST_SNOWFLAKE_URL"); u != "" {
		pu, err := url.Parse(u)
		if err != nil {
			t.Fatal(err)
		}
		sfTestEndpoint = pu
		t.Cleanup(func() { sfTestEndpoint = nil })
		fake = true
	}
	mk := func(db string) *model.Connection {
		return &model.Connection{ID: 9245, Name: "sf", Engine: "Snowflake", Username: p[1], Password: p[2], Database: db,
			EngineOptions: model.ConnOptions{"account": p[0]}}
	}
	base, release, err := openConn(mk(""))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	db := strings.ToUpper(p[3])
	setup := []string{"CREATE SCHEMA IF NOT EXISTS " + db + ".AEGIS"}
	if fake {
		setup = append([]string{"CREATE DATABASE IF NOT EXISTS " + db}, setup...)
	}
	for _, s := range setup {
		if _, err := base.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	conn := mk(db + ".AEGIS")
	admin, release2, err := openConn(conn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release2)
	for _, s := range []string{
		"DROP VIEW IF EXISTS V_ORDERS",
		"DROP TABLE IF EXISTS ORDERS",
		`CREATE TABLE ORDERS (ID INT PRIMARY KEY, AMOUNT NUMBER(10, 2), NOTE VARCHAR, PLACED TIMESTAMP_NTZ(3), FLAG BOOLEAN,
			B BINARY, V VARIANT, F FLOAT, D DATE) COMMENT = 'aegis 测试'`,
		"CREATE VIEW V_ORDERS AS SELECT ID, AMOUNT FROM ORDERS",
		`INSERT INTO ORDERS SELECT 1, 10.5, 'it''s C:\\new\nline 中文', '2026-12-01 08:00:00.123', TRUE, TO_BINARY('00ff', 'HEX'),
			PARSE_JSON('{"k": [1, "x"]}'), 0.1, '2026-12-01'`,
		`INSERT INTO ORDERS SELECT 2, 20, '', '2026-12-02 09:00:00', FALSE, NULL, NULL, -1.5, '2026-12-02'`,
	} {
		if _, err := admin.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	return conn, admin, fake
}

func TestSF_ExecuteBrowseExport(t *testing.T) {
	conn, admin, fake := sfConn(t)
	ctx := context.Background()
	run := func(q string) ExecResult {
		t.Helper()
		r, err := RealRun(ctx, conn, q, 30*time.Second)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}

	r := run("SELECT ID, NOTE, FLAG, AMOUNT, PLACED, D, F FROM ORDERS ORDER BY ID")
	if len(r.Data) != 2 || r.Data[0][1] != "it's C:\\new\nline 中文" || r.Data[0][2] != "true" || r.Data[0][3] != "10.50" ||
		r.Data[0][4] != "2026-12-01 08:00:00.123" || r.Data[0][5] != "2026-12-01" || r.Data[1][6] != "-1.5" {
		t.Fatalf("查询: %q", r.Data)
	}
	// 写走 Exec,报影响行数
	if r = run("INSERT INTO ORDERS (ID, NOTE) VALUES (3, 'x')"); r.Rows != 1 {
		t.Fatalf("INSERT 影响行数: %+v", r)
	}
	if r = run("DELETE FROM ORDERS WHERE ID = 3"); r.Rows != 1 {
		t.Fatalf("DELETE 影响行数: %+v", r)
	}
	if _, err := RealRun(ctx, conn, "SELECT 1; SELECT 2", 10*time.Second); err == nil {
		t.Fatal("一次两条应报错")
	}
	if _, err := RealRun(ctx, conn, "GET @~ file:///tmp/", 10*time.Second); err == nil {
		t.Fatal("GET 应被网关拒绝")
	}
	if !fake {
		if r = run("EXPLAIN USING TEXT SELECT * FROM ORDERS WHERE ID = 1"); len(r.Data) == 0 {
			t.Fatalf("执行计划: %+v", r)
		}
	}

	// 库表树:没填库时列库,填了列 schema → 表
	c0 := *conn
	c0.Database = ""
	groups, err := RealSchema(&c0)
	if err != nil {
		t.Fatalf("库清单: %v", err)
	}
	db, _ := sfSplitDatabase(conn.Database)
	if !slices.ContainsFunc(groups, func(g SchemaGroup) bool { return g.Database == db }) {
		t.Fatalf("库清单里没有 %s: %+v", db, groups)
	}
	groups, err = RealSchema(conn)
	if err != nil {
		t.Fatalf("库表树: %v", err)
	}
	var tables []string
	for _, g := range groups {
		for _, s := range g.Schemas {
			if s.Name == "AEGIS" {
				tables = s.Tables
			}
		}
	}
	// fakesnow 的 information_schema.tables 不含视图(真实 Snowflake 含)
	if !slices.Contains(tables, "ORDERS") || (!fake && !slices.Contains(tables, "V_ORDERS")) {
		t.Fatalf("库表树里没有 ORDERS / V_ORDERS: %+v", groups)
	}
	if cols, err := TableColumns(conn, "orders"); err != nil || strings.Join(cols, ",") != "ID,AMOUNT,NOTE,PLACED,FLAG,B,V,F,D" {
		t.Fatalf("列(不加引号的名字折成大写): %v %v", cols, err)
	}
	if cols, err := TableColumns(conn, "AEGIS.V_ORDERS"); err != nil || strings.Join(cols, ",") != "ID,AMOUNT" {
		t.Fatalf("限定名取列: %v %v", cols, err)
	}
	mt, mc, err := RealMetadata(conn)
	if err != nil {
		t.Fatalf("元数据: %v", err)
	}
	var pk, comment, view, typ bool
	for _, c := range mc {
		pk = pk || (c.Schema == "AEGIS" && c.Table == "ORDERS" && c.Name == "ID" && c.IsPK)
		typ = typ || (c.Schema == "AEGIS" && c.Table == "ORDERS" && c.Name == "AMOUNT" && c.DataType == "NUMBER")
	}
	for _, x := range mt {
		comment = comment || (x.Schema == "AEGIS" && x.Table == "ORDERS" && x.Comment == "aegis 测试")
		view = view || (x.Schema == "AEGIS" && x.Table == "V_ORDERS" && x.Kind == "view")
	}
	if !typ || !comment || (!view && !fake) || (!pk && !fake) {
		t.Fatalf("元数据:类型 %v 注释 %v 视图 %v 主键 %v", typ, comment, view, pk)
	}
	if !fake {
		if src, err := RealObjectSource(conn, "AEGIS", "table", "ORDERS"); err != nil || !strings.Contains(strings.ToUpper(src), "CREATE OR REPLACE TABLE") {
			t.Fatalf("建表语句: %q %v", src, err)
		}
		if _, err := RealObjects(conn, "AEGIS"); err != nil {
			t.Fatalf("函数与存储过程: %v", err)
		}
	}

	// 导出:INSERT … SELECT 的字面量原样导回(引号、反斜杠、换行、中文、二进制、VARIANT、小数、时间、NULL)
	all := "ID, AMOUNT, NOTE, PLACED, FLAG, B, V, F, D"
	var rows [][]Cell
	err = RealQueryEachCells(ctx, conn, "SELECT "+all+" FROM ORDERS ORDER BY ID", 30*time.Second,
		func([]string) error { return nil }, func(c []Cell) error { rows = append(rows, append([]Cell(nil), c...)); return nil })
	if err != nil || len(rows) != 2 {
		t.Fatalf("导出: %d 行 %v", len(rows), err)
	}
	if rows[0][1].Kind != KindNumber || rows[0][5].Kind != KindBinary || rows[0][6].Kind != KindRaw {
		t.Fatalf("导出的格子种类: %+v", rows[0])
	}
	ins := InsertStatements(conn.Engine, "orders_copy", strings.Split(strings.ReplaceAll(all, " ", ""), ","), rows)
	if _, err := admin.Exec("CREATE OR REPLACE TABLE ORDERS_COPY LIKE ORDERS"); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec("DROP TABLE IF EXISTS ORDERS_COPY")
	if _, err := RealRun(ctx, conn, ins, 30*time.Second); err != nil {
		t.Fatalf("导回: %v\n%s", err, ins)
	}
	cmp := "SELECT ID, AMOUNT, NOTE, PLACED, FLAG, HEX_ENCODE(B), TO_JSON(V), F, D FROM "
	r = run("SELECT COUNT(*) FROM (" + cmp + "ORDERS EXCEPT " + cmp + "ORDERS_COPY)")
	if r.Data[0][0] != "0" {
		t.Fatalf("导回后的数据不一致:\n%s\n%q", ins, run(cmp+"ORDERS_COPY ORDER BY ID").Data)
	}

	for q, ok := range map[string]bool{
		"SELECT ID FROM ORDERS":           true,
		"DELETE FROM ORDERS WHERE ID = 1": true,
		"SELECT ID FROM NOSUCH":           false,
		"SELECT ID FROM ORDERS WHERE":     false,
		"CREATE TABLE NEVER_MADE (A INT)": false, // 不能只编译:不预检,如实说没查
	} {
		if !fake || !SyntaxCheckable(conn.Engine, q) {
			if err := CheckSyntax(conn, q); (err == nil) != ok && !(errors.Is(err, ErrSyntaxCheckUnsupported) && !ok) {
				t.Errorf("语法预检 %s: %v", q, err)
			}
		}
	}
	if r = run("SELECT COUNT(*) FROM ORDERS"); r.Data[0][0] != "2" {
		t.Fatalf("预检不该执行语句: %q", r.Data)
	}
}

// 共享连接池上单独执行一条 USE:执行完那条连接被丢掉,不带着换过的 schema 回到池里。
func TestSF_SessionStatementNotPooled(t *testing.T) {
	conn, admin, _ := sfConn(t)
	if _, err := admin.Exec("CREATE SCHEMA IF NOT EXISTS AEGIS_OTHER"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := RealRun(ctx, conn, "USE SCHEMA AEGIS_OTHER", 10*time.Second); err != nil {
		t.Fatal(err)
	}
	for range 5 { // 池里每一条都还在 AEGIS
		r, err := RealRun(ctx, conn, "SELECT CURRENT_SCHEMA()", 10*time.Second)
		if err != nil || r.Data[0][0] != "AEGIS" {
			t.Fatalf("USE 之后共享池里的连接换了 schema: %+v %v", r.Data, err)
		}
	}
}

// 只读守卫:账号下没有外部函数时照常执行(拒绝的那一支在 TestSF_HiddenEffect 里用假结果集测)。
func TestSF_ReadOnlyGuard(t *testing.T) {
	conn, _, _ := sfConn(t)
	ro := WithReadOnlyGuard(context.Background())
	if r, err := RealRun(ro, conn, "SELECT ID FROM ORDERS ORDER BY ID", 30*time.Second); err != nil || r.Data[0][0] != "1" {
		var refused *ErrReadOnlyRefused
		if errors.As(err, &refused) {
			t.Skipf("账号下有外部函数 / 能联网的函数(%v),其余用例要在没有它的账号上跑", err)
		}
		t.Fatalf("守卫下的查询应照常: %+v %v", r, err)
	}
	err := RealQueryEach(context.Background(), conn, "SELECT ID FROM ORDERS", 30*time.Second,
		func([]string) error { return nil }, func([]string) error { return nil })
	if err != nil {
		t.Fatalf("导出(总是只读): %v", err)
	}
}

// 取消:ctx 结束后驱动向服务器发 abort-request,执行很快返回,连接池照常。
func TestSF_Cancel(t *testing.T) {
	conn, _, fake := sfConn(t)
	q := "CALL SYSTEM$WAIT(30)"
	if fake {
		// fakesnow 收到 abort-request 但停不下 DuckDB 里跑着的查询,串行处理的它要等这条跑完:挑一条几秒的
		q = "SELECT COUNT(*) FROM TABLE(GENERATOR(ROWCOUNT => 300000000)) WHERE RANDOM() > 0"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := RealRun(ctx, conn, q, time.Minute); err == nil || time.Since(started) > 10*time.Second {
		t.Fatalf("取消后应很快返回: %v after %s", err, time.Since(started))
	}
	if r, err := RealRun(context.Background(), conn, "SELECT 1", time.Minute); err != nil || r.Data[0][0] != "1" {
		t.Fatalf("取消之后连接池照常: %+v %v", r, err)
	}
}
