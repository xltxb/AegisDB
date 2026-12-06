package gateway

// SQL Server 真实实例上的集成测试(#241)。
//
// 需要 AEGISDB_TEST_MSSQL=host:port/user/password/database,例如容器:
//
//	docker run -d --name mssql -e ACCEPT_EULA=Y -e MSSQL_SA_PASSWORD=<口令> -p 1433:1433 mcr.microsoft.com/mssql/server:2022-latest
//	AEGISDB_TEST_MSSQL=127.0.0.1:1433/sa/<口令>/aegis_test
//
// 库不在就建;测试在库里建 schema aegis_ms(先删后建)。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/model"
)

func msConn(t *testing.T) (*model.Connection, *sql.DB) {
	t.Helper()
	v := os.Getenv("AEGISDB_TEST_MSSQL")
	if v == "" {
		t.Skip("未设置 AEGISDB_TEST_MSSQL")
	}
	p := strings.SplitN(v, "/", 4)
	if len(p) < 4 {
		t.Fatal("AEGISDB_TEST_MSSQL 的格式是 host:port/user/password/database")
	}
	hp := strings.SplitN(p[0], ":", 2)
	port, _ := strconv.Atoi(hp[1])
	master := &model.Connection{Name: "ms-master", Engine: "SQL Server", Host: hp[0], Port: port,
		Username: p[1], Password: p[2], Database: "master"}
	mdb, release, err := openConn(master)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := mdb.Exec("IF DB_ID(@p1) IS NULL EXEC('CREATE DATABASE ' + @p2)", p[3], mssqlQuoteIdent(p[3])); err != nil {
		t.Fatal(err)
	}
	conn := &model.Connection{Name: "ms", Engine: "SQL Server", Host: hp[0], Port: port,
		Username: p[1], Password: p[2], Database: p[3]}
	admin, release2, err := openConn(conn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release2)
	for _, s := range []string{
		"IF OBJECT_ID('aegis_ms.trg_orders') IS NOT NULL DROP TRIGGER aegis_ms.trg_orders",
		"IF OBJECT_ID('aegis_ms.v_orders') IS NOT NULL DROP VIEW aegis_ms.v_orders",
		"IF OBJECT_ID('aegis_ms.f_add') IS NOT NULL DROP FUNCTION aegis_ms.f_add",
		"IF OBJECT_ID('aegis_ms.f_shell') IS NOT NULL DROP FUNCTION aegis_ms.f_shell",
		"IF OBJECT_ID('aegis_ms.p_touch') IS NOT NULL DROP PROCEDURE aegis_ms.p_touch",
		"IF OBJECT_ID('aegis_ms.syn_far') IS NOT NULL DROP SYNONYM aegis_ms.syn_far",
		"IF OBJECT_ID('aegis_ms.orders') IS NOT NULL DROP TABLE aegis_ms.orders",
		"IF SCHEMA_ID('aegis_ms') IS NOT NULL DROP SCHEMA aegis_ms",
		"CREATE SCHEMA aegis_ms",
		`CREATE TABLE aegis_ms.orders (id INT NOT NULL PRIMARY KEY, amount DECIMAL(10,2), note NVARCHAR(100),
			placed DATETIME2(0), flag BIT, uid UNIQUEIDENTIFIER, blob VARBINARY(16))`,
		"EXEC sp_addextendedproperty 'MS_Description', N'aegis 测试', 'SCHEMA', 'aegis_ms', 'TABLE', 'orders'",
		"CREATE VIEW aegis_ms.v_orders AS SELECT id, amount FROM aegis_ms.orders",
		"CREATE FUNCTION aegis_ms.f_add(@x INT) RETURNS INT AS BEGIN RETURN @x + 1 END",
		"CREATE PROCEDURE aegis_ms.p_touch AS BEGIN UPDATE aegis_ms.orders SET note = N'proc' WHERE id = 1; END",
		"CREATE TRIGGER aegis_ms.trg_orders ON aegis_ms.orders AFTER UPDATE AS BEGIN SET NOCOUNT ON; END",
	} {
		if _, err := admin.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if _, err := admin.Exec(`INSERT INTO aegis_ms.orders VALUES
		(1, 10.50, @p1, '2026-12-01 08:00:00', 1, '6F9619FF-8B86-D011-B42D-00C04FC964FF', 0x00FF10),
		(2, 20.00, NULL, '2026-12-02 09:00:00', 0, NULL, NULL)`, "it's C:\\new\nGO\n中文"); err != nil {
		t.Fatal(err)
	}
	return conn, admin
}

func TestMSSQL_ExecuteBrowseExport(t *testing.T) {
	conn, _ := msConn(t)
	ctx := context.Background()

	r, err := RealRun(ctx, conn, "SELECT id, note, flag, uid FROM aegis_ms.orders ORDER BY id", 10*time.Second)
	if err != nil || len(r.Data) != 2 || r.Data[0][1] != "it's C:\\new\nGO\n中文" || r.Data[0][2] != "true" ||
		r.Data[0][3] != "6F9619FF-8B86-D011-B42D-00C04FC964FF" {
		t.Fatalf("查询: %+v %v", r.Data, err)
	}
	if r, err = RealRun(ctx, conn, "UPDATE aegis_ms.orders SET amount = amount WHERE id IN (1, 2)", 10*time.Second); err != nil || r.Rows != 2 {
		t.Fatalf("写: %+v %v", r, err)
	}
	// 一个批次里好几条:第一个结果集给人看
	if r, err = RealRun(ctx, conn, "SET NOCOUNT ON; DECLARE @n INT = 1; SELECT id FROM aegis_ms.orders WHERE id = @n; SELECT 2", 10*time.Second); err != nil || len(r.Data) != 1 || r.Data[0][0] != "1" {
		t.Fatalf("批次: %+v %v", r, err)
	}
	// 批次后面的语句报错要报出来
	if _, err = RealRun(ctx, conn, "SELECT 1; SELECT * FROM aegis_ms.nosuch", 10*time.Second); err == nil {
		t.Fatal("批次里第二条的错误应报出来")
	}

	groups, err := RealSchema(conn)
	if err != nil {
		t.Fatalf("库表树: %v", err)
	}
	var tables []string
	for _, g := range groups {
		for _, sc := range g.Schemas {
			if sc.Name == "aegis_ms" {
				tables = sc.Tables
			}
		}
	}
	if !slices.Contains(tables, "orders") || !slices.Contains(tables, "v_orders") {
		t.Fatalf("库表树里没有 orders / v_orders: %+v", groups)
	}
	noDB := *conn
	noDB.Database = ""
	if groups, err := RealSchema(&noDB); err != nil || !slices.ContainsFunc(groups, func(g SchemaGroup) bool { return g.Database == conn.Database }) {
		t.Fatalf("没选库时列库: %+v %v", groups, err)
	}
	cols, err := TableColumns(conn, "[aegis_ms].[orders]")
	if err != nil || strings.Join(cols, ",") != "id,amount,note,placed,flag,uid,blob" {
		t.Fatalf("列: %v %v", cols, err)
	}
	mt, mc, err := RealMetadata(conn)
	if err != nil {
		t.Fatalf("元数据: %v", err)
	}
	var pk, comment bool
	for _, c := range mc {
		pk = pk || (c.Schema == "aegis_ms" && c.Table == "orders" && c.Name == "id" && c.IsPK && c.DataType == "int")
	}
	for _, x := range mt {
		comment = comment || (x.Schema == "aegis_ms" && x.Table == "orders" && x.Comment == "aegis 测试" && x.Database == conn.Database)
	}
	if !pk || !comment {
		t.Fatalf("元数据:主键 %v 注释 %v(%d 表 %d 列)", pk, comment, len(mt), len(mc))
	}
	ddl, err := RealObjectSource(conn, "aegis_ms", "table", "orders")
	if err != nil || !strings.Contains(ddl, "[amount] decimal(10,2)") || !strings.Contains(ddl, "PRIMARY KEY ([id])") {
		t.Fatalf("表结构: %q %v", ddl, err)
	}
	if ddl, err = RealObjectSource(conn, "aegis_ms", "table", "v_orders"); err != nil || !strings.Contains(ddl, "CREATE VIEW") {
		t.Fatalf("视图: %q %v", ddl, err)
	}

	// 导出:INSERT 字面量能原样导回(引号、反斜杠、换行与单独一行的 GO、中文、GUID、二进制、bit)
	var rows [][]Cell
	err = RealQueryEachCells(ctx, conn, "SELECT id, amount, note, placed, flag, uid, blob FROM aegis_ms.orders ORDER BY id", 10*time.Second,
		func([]string) error { return nil }, func(c []Cell) error { rows = append(rows, append([]Cell(nil), c...)); return nil })
	if err != nil || len(rows) != 2 {
		t.Fatalf("导出: %d 行 %v", len(rows), err)
	}
	ins := InsertStatements(conn.Engine, "aegis_ms.orders", []string{"id", "amount", "note", "placed", "flag", "uid", "blob"}, rows)
	if strings.Contains(ins, "\nGO") {
		t.Fatalf("导出文件里不能有单独一行的 GO:\n%s", ins)
	}
	if _, err := RealRun(ctx, conn, "DELETE FROM aegis_ms.orders WHERE id > 0", 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := RealRun(ctx, conn, ins, 10*time.Second); err != nil {
		t.Fatalf("导回: %v\n%s", err, ins)
	}
	r, _ = RealRun(ctx, conn, "SELECT id, amount, note, placed, flag, uid, CONVERT(varchar(20), blob, 1) FROM aegis_ms.orders ORDER BY id", 10*time.Second)
	if len(r.Data) != 2 || r.Data[0][2] != "it's C:\\new\nGO\n中文" || r.Data[1][1] != "20.00" || !strings.HasPrefix(r.Data[0][3], "2026-12-01") ||
		r.Data[0][4] != "true" || r.Data[0][5] != "6F9619FF-8B86-D011-B42D-00C04FC964FF" || r.Data[0][6] != "0x00FF10" {
		t.Fatalf("导回后的数据: %+v\n%s", r.Data, ins)
	}

	if err := CheckSyntax(conn, "SELECT id FROM aegis_ms.orders"); err != nil {
		t.Errorf("语法预检(正确语句): %v", err)
	}
	if err := CheckSyntax(conn, "DELETE FROM aegis_ms.orders WHERE id = 1"); err != nil {
		t.Errorf("语法预检(写语句): %v", err)
	}
	if err := CheckSyntax(conn, "SELECT id FROM aegis_ms.nosuch"); err == nil {
		t.Error("语法预检应指出不存在的表")
	}
	if err := CheckSyntax(conn, "SELECT id FROM aegis_ms.orders WHERE"); err == nil {
		t.Error("语法预检应指出语法错误")
	}
	var n int
	if _, err := RealRun(ctx, conn, "SELECT 1", time.Second); err != nil {
		t.Fatal(err)
	}
	r, _ = RealRun(ctx, conn, "SELECT COUNT(*) FROM aegis_ms.orders", 10*time.Second)
	if n, _ = strconv.Atoi(r.Data[0][0]); n != 2 {
		t.Fatalf("预检不该执行语句:还剩 %d 行", n)
	}
}

// EXPLAIN:在 SHOWPLAN 下发出,只给计划,不执行;连接回到池里时 SHOWPLAN 已经关掉。
func TestMSSQL_Explain(t *testing.T) {
	conn, _ := msConn(t)
	ctx := context.Background()
	r, err := RealRun(ctx, conn, "EXPLAIN DELETE FROM aegis_ms.orders", 10*time.Second)
	if err != nil || len(r.Data) == 0 || !strings.Contains(fmt.Sprint(r.Data), "Index Delete") {
		t.Fatalf("计划: %+v %v", r, err)
	}
	for i := 0; i < 5; i++ { // 池里每条连接都要还能执行
		r, err = RealRun(ctx, conn, "SELECT COUNT(*) FROM aegis_ms.orders", 10*time.Second)
		if err != nil || len(r.Data) != 1 || r.Data[0][0] != "2" {
			t.Fatalf("EXPLAIN 不该执行语句,也不该把 SHOWPLAN 留在连接上: %+v %v", r, err)
		}
	}
	if _, err := RealRun(ctx, conn, "EXPLAIN SELECT 1 DELETE FROM aegis_ms.orders", 10*time.Second); err == nil {
		t.Fatal("EXPLAIN 后面跟着别的语句,应拒绝")
	}
}

// 函数、存储过程、触发器:对象列表与源码。
func TestMSSQL_Routines(t *testing.T) {
	conn, _ := msConn(t)
	objs, err := RealObjects(conn, "aegis_ms")
	if err != nil || !slices.Contains(objs.Functions, "f_add") || !slices.Contains(objs.Procedures, "p_touch") ||
		!slices.Contains(objs.Triggers, "trg_orders") {
		t.Fatalf("对象: %+v %v", objs, err)
	}
	src, err := RealObjectSource(conn, "aegis_ms", "function", "f_add")
	if err != nil || !strings.Contains(src, "@x + 1") {
		t.Fatalf("函数源码: %q %v", src, err)
	}
	if src, err = RealObjectSource(conn, "aegis_ms", "procedure", "p_touch"); err != nil || !strings.Contains(src, "CREATE PROCEDURE") {
		t.Fatalf("存储过程源码: %q %v", src, err)
	}
}

// 只读守卫:库里只有普通函数时照常执行;有调扩展过程的函数、指向别的库的同义词、语句调别的库的函数
// 时拒绝。
func TestMSSQL_ReadOnlyGuard(t *testing.T) {
	conn, admin := msConn(t)
	ctx := context.Background()
	ro := WithReadOnlyGuard(ctx)
	if r, err := RealRun(ro, conn, "SELECT aegis_ms.f_add(id) FROM aegis_ms.orders ORDER BY id", 10*time.Second); err != nil || len(r.Data) != 2 {
		t.Fatalf("守卫下的查询应照常: %+v %v", r, err)
	}
	var refused *ErrReadOnlyRefused
	if _, err := RealRun(ro, conn, "SELECT master.dbo.fn_varbintohexstr(0x01)", 10*time.Second); !errors.As(err, &refused) {
		t.Fatalf("调别的库的函数应拒绝: %v", err)
	}
	if _, err := admin.Exec("CREATE SYNONYM aegis_ms.syn_far FOR master.dbo.spt_values"); err != nil {
		t.Fatal(err)
	}
	if _, err := RealRun(ro, conn, "SELECT 1", 10*time.Second); !errors.As(err, &refused) {
		t.Fatalf("指向别的库的同义词应拒绝: %v", err)
	}
	if _, err := admin.Exec("DROP SYNONYM aegis_ms.syn_far"); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec("CREATE FUNCTION aegis_ms.f_shell() RETURNS INT AS BEGIN EXEC master..xp_cmdshell 'whoami'; RETURN 1 END"); err != nil {
		t.Fatal(err)
	}
	if _, err := RealRun(ro, conn, "SELECT id FROM aegis_ms.orders", 10*time.Second); !errors.As(err, &refused) || refused.Ref.Args["name"] != "aegis_ms.f_shell" {
		t.Fatalf("库里有调扩展过程的函数应拒绝: %v", err)
	}
	err := RealQueryEach(ro, conn, "SELECT id FROM aegis_ms.orders", 10*time.Second,
		func([]string) error { return nil }, func([]string) error { return nil })
	if !errors.As(err, &refused) {
		t.Fatalf("导出(只读)同样拒绝: %v", err)
	}
	// 不加守卫(有写权限的人)照常
	if _, err := RealRun(ctx, conn, "SELECT id FROM aegis_ms.orders", 10*time.Second); err != nil {
		t.Fatal(err)
	}
}

// 取消:驱动在 ctx 结束时发 attention,服务器停下这一批。
func TestMSSQL_Cancel(t *testing.T) {
	conn, _ := msConn(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	started := time.Now()
	if _, err := RealRun(ctx, conn, "WAITFOR DELAY '00:00:30'", time.Minute); err == nil || time.Since(started) > 10*time.Second {
		t.Fatalf("取消后应很快返回: %v after %s", err, time.Since(started))
	}
	if r, err := RealRun(context.Background(), conn, "SELECT 1", 10*time.Second); err != nil || r.Data[0][0] != "1" {
		t.Fatalf("取消之后连接池照常: %+v %v", r, err)
	}
}
