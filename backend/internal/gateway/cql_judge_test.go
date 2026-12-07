package gateway

import (
	"slices"
	"strings"
	"testing"

	"aegisdb/internal/model"
)

const cqlEngine = "Cassandra"

// 判定(#275):读 / 写 / 结构 / 权限、BATCH 取最严、只看文本的全表扫描与全量写(严格模式)、高危(删改 keyspace、
// UDF 与触发器、cqlsh 的文件与身份命令、认不出的命令)、解析不了的命令(最严)。有 WHERE 的 SELECT 是不是全表扫描
// 要看分区键,见集成测试里的 EvaluateConn。
func TestCassandra_Judgement(t *testing.T) {
	prod := NewRiskEngine(&fakeStore{caps: map[string]string{
		"select|prod": model.LevelAllow, "write|prod": model.LevelDeny,
		"ddl|prod": model.LevelDeny, "grant|prod": model.LevelDeny,
	}, strict: true})
	dev := NewRiskEngine(&fakeStore{strict: true})

	cases := []struct {
		cmd, cap  string
		prod, dev string
	}{
		// 读
		{`SELECT * FROM shop.orders WHERE user_id = 1`, "select", "allow", "allow"},
		{`select name from orders where user_id = 1 and day = '2026-12-01';`, "select", "allow", "allow"},
		{`SELECT * FROM orders WHERE note = 'DROP KEYSPACE x' AND user_id = 1`, "select", "allow", "allow"},
		{`DESCRIBE KEYSPACES`, "select", "allow", "allow"},
		{`DESC TABLE shop.orders`, "select", "allow", "allow"},
		{`LIST ROLES`, "select", "allow", "allow"},
		// 全表扫描:严格模式(读也要审批)
		{`SELECT * FROM orders`, "select", "approve", "approve"},
		{`SELECT * FROM orders WHERE amount > 10 ALLOW FILTERING`, "select", "approve", "approve"},
		// 写
		{`INSERT INTO orders (user_id, day, amount) VALUES (1, '2026-12-01', 10)`, "write", "deny", "allow"},
		{`UPDATE orders SET amount = 20 WHERE user_id = 1 AND day = '2026-12-01'`, "write", "deny", "allow"},
		{`DELETE FROM orders WHERE user_id = 1`, "write", "deny", "allow"},
		{"BEGIN BATCH\n INSERT INTO a (k) VALUES (1);\n UPDATE b SET v = 1 WHERE k = 2;\nAPPLY BATCH;", "write", "deny", "allow"},
		{"BEGIN UNLOGGED BATCH USING TIMESTAMP 1 INSERT INTO a (k) VALUES (1); APPLY BATCH", "write", "deny", "allow"},
		// 全量写:严格模式
		{`UPDATE orders SET amount = 1`, "write", "deny", "approve"},
		{`DELETE FROM orders`, "write", "deny", "approve"},
		{"BEGIN BATCH INSERT INTO a (k) VALUES (1); DELETE FROM b; APPLY BATCH", "write", "deny", "approve"},
		{`TRUNCATE orders`, "ddl", "deny", "approve"},
		{`TRUNCATE TABLE shop.orders`, "ddl", "deny", "approve"},
		// 结构
		{`CREATE TABLE shop.t (k int PRIMARY KEY, v text)`, "ddl", "deny", "allow"},
		{`CREATE TABLE IF NOT EXISTS t (k int PRIMARY KEY)`, "ddl", "deny", "allow"},
		{`ALTER TABLE t ADD c text`, "ddl", "deny", "allow"},
		{`DROP TABLE IF EXISTS t`, "ddl", "deny", "allow"},
		{`CREATE INDEX ON t (v)`, "ddl", "deny", "allow"},
		{`CREATE MATERIALIZED VIEW mv AS SELECT * FROM t WHERE k IS NOT NULL PRIMARY KEY (k)`, "ddl", "deny", "allow"},
		{`CREATE KEYSPACE ks WITH replication = {'class': 'SimpleStrategy', 'replication_factor': 1}`, "ddl", "deny", "allow"},
		// 权限
		{`CREATE ROLE app WITH PASSWORD = 'x' AND LOGIN = true`, "grant", "deny", "allow"},
		{`GRANT SELECT ON KEYSPACE shop TO app`, "grant", "deny", "allow"},
		{`DROP USER u`, "grant", "deny", "allow"},
		// 高危:删改 keyspace、在服务器上加载代码
		{`DROP KEYSPACE shop`, "ddl", "deny", "approve"},
		{`DROP KEYSPACE IF EXISTS shop`, "ddl", "deny", "approve"},
		{`ALTER KEYSPACE shop WITH replication = {'class': 'SimpleStrategy', 'replication_factor': 3}`, "ddl", "deny", "approve"},
		{`CREATE OR REPLACE FUNCTION f(x int) RETURNS NULL ON NULL INPUT RETURNS int LANGUAGE java AS $$ return x; $$`, "ddl", "deny", "approve"},
		{`CREATE TRIGGER tr ON t USING 'org.example.Trigger'`, "ddl", "deny", "approve"},
		// cqlsh 的客户端命令:不碰数据的按读(Runner 不执行),读写文件与换身份的按写且高危
		{`CONSISTENCY QUORUM`, "select", "allow", "allow"},
		{`USE shop`, "select", "allow", "allow"},
		{`COPY orders TO '/tmp/x.csv'`, "write", "deny", "approve"},
		{`SOURCE '/tmp/x.cql'`, "write", "deny", "approve"},
		// 认不出的、解析不了的:不当读
		{`MERGE INTO t`, "write", "deny", "approve"},
		{`CREATE SOMETHING x`, "write", "deny", "approve"},
		{`SELECT * FROM t WHERE k = 'x`, "write", "deny", "allow"},
		{`SELECT * FROM t WHERE k = 1; DROP TABLE t`, "write", "deny", "allow"},
		{"BEGIN BATCH INSERT INTO a (k) VALUES (1);", "write", "deny", "allow"},
		{"BEGIN BATCH SELECT * FROM a; APPLY BATCH", "write", "deny", "allow"},
	}
	for _, c := range cases {
		if got := StatementCapability(cqlEngine, c.cmd); got != c.cap {
			t.Errorf("%s: 能力 %s,应为 %s", c.cmd, got, c.cap)
		}
		if v := prod.EvaluateFor([]int64{1}, cqlEngine, "PROD", c.cmd); v.Action != c.prod {
			t.Errorf("生产 %s: %s(%s),应为 %s", c.cmd, v.Action, v.Rule, c.prod)
		}
		if v := dev.EvaluateFor([]int64{1}, cqlEngine, "DEV", c.cmd); v.Action != c.dev {
			t.Errorf("开发 %s: %s(%s),应为 %s", c.cmd, v.Action, v.Rule, c.dev)
		}
	}
	if v := dev.EvaluateFor([]int64{1}, cqlEngine, "DEV", `SELECT * FROM t`); v.Ref == nil || v.Ref.Code != model.RuleCassandraFullScan {
		t.Fatalf("全表扫描的规则: %+v", v)
	}
	if v := dev.EvaluateFor([]int64{1}, cqlEngine, "DEV", `DROP KEYSPACE ks`); v.Ref == nil || v.Ref.Code != model.RuleCassandraHighRisk {
		t.Fatalf("高危规则: %+v", v)
	}
}

func TestCassandra_DictAndParse(t *testing.T) {
	for cmd, w := range map[string]string{
		`DROP TABLE t`: "DROP", `TRUNCATE t`: "TRUNCATE", `DELETE FROM t WHERE k = 1`: "DELETE", `ALTER TABLE t ADD c int`: "ALTER",
		`GRANT ALL ON KEYSPACE k TO r`: "GRANT", "BEGIN BATCH INSERT INTO a (k) VALUES (1); DELETE FROM b WHERE k = 1; APPLY BATCH": "DELETE",
		`SELECT * FROM t WHERE k = 1`: "",
	} {
		if got := cqlDictText(cmd); got != w {
			t.Errorf("cqlDictText(%s) = %q,应为 %q", cmd, got, w)
		}
	}
	st, err := cqlParse(`SELECT "Name", amount FROM Shop."Orders" WHERE "UserId" = 1 -- x`)
	if err != nil || st.Keyspace != "shop" || st.Table != "Orders" || !st.HasWhere {
		t.Fatalf("%+v %v", st, err)
	}
	if st, err = cqlParse(`DROP KEYSPACE IF EXISTS "Shop"`); err != nil || st.Object != "KEYSPACE" || st.Keyspace != "Shop" {
		t.Fatalf("%+v %v", st, err)
	}
	for _, c := range []struct {
		where string
		pks   []string
		want  bool
	}{
		{`user_id = 1`, []string{"user_id"}, true},
		{`user_id = 1 AND day > '2026'`, []string{"user_id"}, true},
		{`user_id IN (1, 2)`, []string{"user_id"}, true},
		{`USER_ID = 1`, []string{"user_id"}, true},
		{`"UserId" = 1`, []string{"UserId"}, true},
		{`"USER_ID" = 1`, []string{"user_id"}, false},
		{`a = 1 AND b = 2`, []string{"a", "b"}, true},
		{`a = 1`, []string{"a", "b"}, false},
		{`token(a) > 1`, []string{"a"}, false},
		{`day = '2026'`, []string{"user_id"}, false},
	} {
		st, err := cqlParse("SELECT * FROM t WHERE " + c.where)
		if err != nil {
			t.Fatal(err)
		}
		if got := cqlKeyed(st.Where, c.pks); got != c.want {
			t.Errorf("%s %v: %v", c.where, c.pks, got)
		}
	}
	for _, bad := range []string{"", "SELECT * FROM t WHERE a = 'x", "BEGIN BATCH INSERT INTO a (k) VALUES (1);", "a; b", "SELECT 1 /* x"} {
		if _, err := cqlParse(bad); err == nil {
			t.Errorf("%q: 应报错", bad)
		}
	}
}

func TestCassandra_Split(t *testing.T) {
	in := "SELECT * FROM t WHERE k = 'a;b';\n-- 注释 ; 里\nINSERT INTO t (k, v) VALUES (1, $$x;y$$);\nBEGIN BATCH\n  INSERT INTO a (k) VALUES (1);\n  DELETE FROM b WHERE k = 2;\nAPPLY BATCH;\nDROP TABLE t"
	want := []string{
		"SELECT * FROM t WHERE k = 'a;b'",
		"-- 注释 ; 里\nINSERT INTO t (k, v) VALUES (1, $$x;y$$)",
		"BEGIN BATCH\n  INSERT INTO a (k) VALUES (1);\nDELETE FROM b WHERE k = 2;\nAPPLY BATCH",
		"DROP TABLE t",
	}
	if got := (cqlDialect{}).Split(in); !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
	stmts, execs := SplitExec(cqlEngine, in)
	if !slices.Equal(stmts, execs) || len(stmts) != 4 {
		t.Fatalf("%q", stmts)
	}
}

func TestCassandra_ReadOnlyAndRefusals(t *testing.T) {
	for cmd, ok := range map[string]bool{
		`SELECT * FROM t WHERE k = 1`: true, `DESCRIBE TABLES`: true, `LIST ROLES`: true,
		`INSERT INTO t (k) VALUES (1)`: false, `TRUNCATE t`: false, `CONSISTENCY ONE`: false, `USE ks`: false, `MERGE x`: false,
	} {
		st, err := cqlParse(cmd)
		if err != nil {
			t.Fatal(err)
		}
		if got := cqlReadOnlyCmd(st); got != ok {
			t.Errorf("只读 %s: %v", cmd, got)
		}
	}
	for cmd, frag := range map[string]string{`USE ks`: "\\c", `CONSISTENCY ALL`: "连接参数", `SERIAL CONSISTENCY SERIAL`: "连接参数", `COPY t TO 'x'`: "cqlsh", `TRACING ON`: "cqlsh"} {
		st, _ := cqlParse(cmd)
		if err := cqlRefusal(st, false); err == nil || !strings.Contains(err.Error(), frag) {
			t.Errorf("%s: %v", cmd, err)
		}
	}
	if !ReadOnlyStatements(cqlEngine, "SELECT * FROM a WHERE k = 1; DESCRIBE TABLES") || ReadOnlyStatements(cqlEngine, "SELECT * FROM a WHERE k = 1; TRUNCATE a") {
		t.Error("ReadOnlyStatements")
	}
}

func TestCassandra_Cells(t *testing.T) {
	s := "x"
	var nilp *string
	for want, v := range map[string]any{
		"null": nilp, "x": &s, "0x0102": []byte{1, 2}, `["a","b"]`: []string{"a", "b"}, `{"k":1}`: map[string]int{"k": 1},
		`{"1":"a"}`: map[int]string{1: "a"},
	} {
		if got := cqlCell(v); got != want {
			t.Errorf("cqlCell(%#v) = %q,应为 %q", v, got, want)
		}
	}
}
