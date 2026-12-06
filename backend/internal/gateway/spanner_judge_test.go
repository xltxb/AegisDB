package gateway

import (
	"database/sql/driver"
	"math"
	"slices"
	"strings"
	"testing"

	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/protobuf/types/known/structpb"

	"aegisdb/internal/model"
)

const spEngine = "Cloud Spanner"

// GoogleSQL 的词法:三引号串、r / b 前缀、反斜杠转义、# 注释、反引号标识符;下发不带结尾分号。
func TestSpanner_Pieces(t *testing.T) {
	cases := []struct {
		sql  string
		exec []string
	}{
		{"SELECT 1", []string{"SELECT 1"}},
		{"SELECT 1;", []string{"SELECT 1"}},
		{"SELECT 1; SELECT 2;", []string{"SELECT 1", "SELECT 2"}},
		{`SELECT 'a\';b'; SELECT 2`, []string{`SELECT 'a\';b'`, "SELECT 2"}},
		{`SELECT "x;y"; SELECT 2`, []string{`SELECT "x;y"`, "SELECT 2"}},
		{`SELECT '''a';b'''; SELECT 2`, []string{`SELECT '''a';b'''`, "SELECT 2"}},
		{`SELECT """a"";b"""; SELECT 2`, []string{`SELECT """a"";b"""`, "SELECT 2"}},
		{`SELECT r'a\';b'; SELECT 2`, []string{`SELECT r'a\';b'`, "SELECT 2"}},
		{`SELECT b"\x00;"; SELECT 2`, []string{`SELECT b"\x00;"`, "SELECT 2"}},
		{"SELECT `a;b` FROM t; SELECT 2", []string{"SELECT `a;b` FROM t", "SELECT 2"}},
		{"SELECT `a\\`;b` FROM t; SELECT 2", []string{"SELECT `a\\`;b` FROM t", "SELECT 2"}},
		{"SELECT 1 /* ; */ + 1; SELECT 2", []string{"SELECT 1 /* ; */ + 1", "SELECT 2"}},
		{"SELECT 1 -- ;\n; SELECT 2", []string{"SELECT 1 -- ;", "SELECT 2"}},
		{"SELECT 1 # ;\n; SELECT 2", []string{"SELECT 1 # ;", "SELECT 2"}},
		{";; # 只有注释", nil},
	}
	for _, c := range cases {
		if got := spExecUnits(c.sql); !slices.Equal(got, c.exec) {
			t.Errorf("%q 下发 %q,应为 %q", c.sql, got, c.exec)
		}
	}
	for sql, want := range map[string]string{
		"SELECT `a\\`b`, \"it's\" FROM t -- x":        `SELECT "a/_b", 'it_s' FROM t`,
		`SELECT r'C:\x', b'\'' , '''it's'''`:          `SELECT 'C:/x', '/_' , 'it_s'`,
		"@{USE_ADDITIONAL_PARALLELISM=TRUE} SELECT 1": "SELECT 1",
		"rb'x' AS rb, br":                             "'x' AS rb, br",
	} {
		if got := spNorm(sql); got != want {
			t.Errorf("规范化 %q = %q,应为 %q", sql, got, want)
		}
	}
}

func TestSpanner_Judgement(t *testing.T) {
	prod := NewRiskEngine(&fakeStore{caps: map[string]string{
		"select|prod": model.LevelAllow, "write|prod": model.LevelDeny,
		"ddl|prod": model.LevelDeny, "grant|prod": model.LevelDeny,
	}, strict: true})
	dev := NewRiskEngine(&fakeStore{strict: true})

	cases := []struct {
		sql, cap  string
		prod, dev string
	}{
		// 读
		{"SELECT * FROM orders WHERE id = 1", "select", "allow", "allow"},
		{"WITH a AS (SELECT 1 AS x) SELECT x FROM a", "select", "allow", "allow"},
		{"@{USE_ADDITIONAL_PARALLELISM=TRUE} SELECT id FROM orders", "select", "allow", "allow"},
		{"SELECT * FROM orders@{FORCE_INDEX=idx_note} WHERE note = 'x'", "select", "allow", "allow"},
		{"FROM orders |> WHERE id > 1 |> SELECT id", "select", "allow", "allow"},
		{"GRAPH fin MATCH (a:Account) RETURN a.id", "select", "allow", "allow"},
		{"(SELECT 1) UNION ALL (SELECT 2)", "select", "allow", "allow"},
		{"SELECT * FROM UNNEST([1, 2, 3]) AS x", "select", "allow", "allow"},
		{`SELECT 'a\'b', "c", r'\d+', b'\x00', '''x''', ` + "`Col`" + ` FROM sch.t`, "select", "allow", "allow"},
		{"SELECT GET_INTERNAL_SEQUENCE_STATE(SEQUENCE s)", "select", "allow", "allow"},
		{"SELECT * FROM READ_orders_stream(start_timestamp => CURRENT_TIMESTAMP())", "select", "allow", "allow"},
		{"SHOW VARIABLE AUTOCOMMIT_DML_MODE", "select", "allow", "allow"},
		{"EXPLAIN SELECT * FROM orders", "select", "allow", "allow"},
		{"EXPLAIN UPDATE orders SET note = 'x' WHERE id = 1", "write", "allow", "allow"}, // 只出计划,不执行
		// 会话设置(驱动的客户端语句;执行时网关拒绝)
		{"SET AUTOCOMMIT_DML_MODE = 'PARTITIONED_NON_ATOMIC'", "write", "allow", "allow"},
		{"SET STATEMENT_TIMEOUT = '10s'", "write", "allow", "allow"},
		{"RESET ALL", "write", "deny", "allow"},
		{"BEGIN", "write", "deny", "allow"},
		{"COMMIT", "select", "allow", "allow"},
		{"START BATCH DML", "write", "deny", "allow"},
		{"RUN BATCH", "write", "deny", "allow"},
		// 写
		{"INSERT INTO orders (id, note) VALUES (1, 'a')", "write", "deny", "allow"},
		{"INSERT OR UPDATE INTO orders (id, note) VALUES (1, 'a')", "write", "deny", "allow"},
		{"INSERT OR IGNORE INTO orders (id) SELECT id FROM staging", "write", "deny", "allow"},
		{"INSERT INTO orders (id) VALUES (3) THEN RETURN id", "write", "deny", "allow"},
		{"UPDATE orders SET note = 'x' WHERE id = 1", "write", "deny", "allow"},
		{"DELETE FROM orders WHERE id = 1", "write", "deny", "allow"},
		{"@{PDML_MAX_PARALLELISM=4} DELETE FROM orders WHERE id = 1", "write", "deny", "allow"},
		{"EXPLAIN ANALYZE DELETE FROM orders WHERE id = 1", "write", "deny", "allow"},
		// 无 WHERE / 恒真条件的写:严格模式(Spanner 要求写 WHERE,全表就是 WHERE TRUE)
		{"DELETE FROM orders WHERE TRUE", "write", "deny", "approve"},
		{"UPDATE orders SET note = 'x' WHERE 1 = 1", "write", "deny", "approve"},
		{"DELETE FROM orders", "write", "deny", "approve"},
		// DDL
		{"CREATE TABLE t (id INT64 NOT NULL) PRIMARY KEY (id)", "ddl", "deny", "allow"},
		{"CREATE TABLE c (pid INT64, id INT64) PRIMARY KEY (pid, id), INTERLEAVE IN PARENT t ON DELETE CASCADE", "ddl", "deny", "allow"},
		{"ALTER TABLE t ADD COLUMN note STRING(MAX)", "ddl", "deny", "allow"},
		{"CREATE INDEX idx ON t (note) STORING (id)", "ddl", "deny", "allow"},
		{"CREATE VIEW v SQL SECURITY INVOKER AS SELECT id FROM t", "ddl", "deny", "allow"},
		{"CREATE CHANGE STREAM s FOR ALL", "ddl", "deny", "allow"},
		{"CREATE SEQUENCE s OPTIONS (sequence_kind = 'bit_reversed_positive')", "ddl", "deny", "allow"},
		{"CREATE SCHEMA sch", "ddl", "deny", "allow"},
		{"ALTER DATABASE d SET OPTIONS (version_retention_period = '7d')", "ddl", "deny", "allow"},
		{"ANALYZE", "ddl", "deny", "allow"},
		{"DROP TABLE t", "ddl", "deny", "allow"},
		{"RENAME TABLE a TO b", "ddl", "deny", "allow"},
		{"CREATE DATABASE other", "ddl", "deny", "allow"},
		// 授权、角色
		{"GRANT SELECT ON TABLE t TO ROLE analyst", "grant", "deny", "allow"},
		{"REVOKE SELECT ON TABLE t FROM ROLE analyst", "grant", "deny", "allow"},
		{"CREATE ROLE analyst", "grant", "deny", "allow"},
		{"DROP ROLE analyst", "grant", "deny", "allow"},
		// 越出这次查询:至少高危审批
		{"CREATE MODEL m INPUT (x STRING(MAX)) OUTPUT (y FLOAT64) REMOTE OPTIONS (endpoint = '//aiplatform.googleapis.com/x')", "ddl", "deny", "approve"},
		{"CALL cancel_query('12345')", "write", "deny", "approve"},
		// 有副作用的函数:读语句里调用,按写,并且高危
		{"SELECT * FROM ML.PREDICT(MODEL m, (SELECT note AS x FROM orders))", "select", "deny", "approve"},
		{"SELECT * FROM SAFE.ML.PREDICT(MODEL m, TABLE orders)", "select", "deny", "approve"},
		{"SELECT GET_NEXT_SEQUENCE_VALUE(SEQUENCE s)", "select", "deny", "approve"},
		// 写文件:Spanner 的 SQL 里没有,通用的写法照样禁止
		{"SELECT * FROM orders INTO OUTFILE '/tmp/x'", "select", "deny", "deny"},
		// 字符串、注释里的不算
		{"SELECT 'ML.PREDICT(x)', 'DELETE FROM t' FROM orders", "select", "allow", "allow"},
		{"SELECT 1 /* ; DROP TABLE t */ FROM t", "select", "allow", "allow"},
		{"SELECT `a;b` FROM t; SELECT 2", "select", "allow", "allow"},
		// 藏在词法差异里的
		{`SELECT 'a\'; DELETE FROM t WHERE TRUE; --'`, "select", "allow", "allow"}, // 反斜杠转义:分号在字符串里
		{`SELECT """a'; DELETE FROM t WHERE TRUE; --"""`, "select", "allow", "allow"},
		{"SELECT 1 # ; DELETE FROM t WHERE TRUE\n", "select", "allow", "allow"},
		{"SELECT 1; DELETE FROM t WHERE TRUE", "write", "deny", "approve"},
		{"SELECT r'\\'; DELETE FROM t WHERE TRUE; --'", "select", "allow", "allow"},
	}
	for _, c := range cases {
		if got := StatementCapability(spEngine, c.sql); got != c.cap {
			t.Errorf("%s: 能力 %s,应为 %s", c.sql, got, c.cap)
		}
		if v := prod.EvaluateFor([]int64{1}, spEngine, "PROD", c.sql); v.Action != c.prod {
			t.Errorf("生产 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.prod)
		}
		if v := dev.EvaluateFor([]int64{1}, spEngine, "DEV", c.sql); v.Action != c.dev {
			t.Errorf("开发 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.dev)
		}
	}
}

// 只读语句的认定(只读用户、导出)与判定同一套拆法。
func TestSpanner_ReadOnlyStatements(t *testing.T) {
	for sql, want := range map[string]bool{
		"SELECT * FROM t":                            true,
		"FROM t |> SELECT id":                        true,
		"EXPLAIN SELECT 1":                           true,
		"SHOW VARIABLE READ_ONLY_STALENESS":          true,
		"SELECT * FROM ML.PREDICT(MODEL m, TABLE t)": false,
		"SELECT GET_NEXT_SEQUENCE_VALUE(SEQUENCE s)": false,
		"INSERT INTO t (id) VALUES (1)":              false,
		"BEGIN":                                      false,
		"SELECT 1; DELETE FROM t WHERE TRUE":         false,
	} {
		if got := ReadOnlyStatements(spEngine, sql); got != want {
			t.Errorf("%s: %v,应为 %v", sql, got, want)
		}
	}
}

// 连接参数:不合规的 project / instance / database 不拼进资源路径;多条、客户端会话语句不交给驱动。
func TestSpanner_ConfigRefuse(t *testing.T) {
	ok := &model.Connection{Engine: spEngine, Database: "orders-db",
		EngineOptions: model.ConnOptions{"project": "aegis-prod", "instance": "main-1"}, EngineSecret: spFakeKey}
	cfg, good := spConfigOf(ok)
	if !good || cfg.Project != "aegis-prod" || cfg.Instance != "main-1" || cfg.Database != "orders-db" || cfg.Credentials == "" {
		t.Fatalf("配置 %+v %v", cfg, good)
	}
	if _, good := spConfigOf(&model.Connection{Engine: spEngine, Database: "orders-db",
		EngineOptions: model.ConnOptions{"project": "aegis-prod", "instance": "main-1"}}); good {
		t.Error("没有凭据时不能连")
	}
	for _, bad := range []model.ConnOptions{
		{"project": "aegis-prod/instances/x", "instance": "main-1"},
		{"project": "aegis-prod", "instance": "main;1"},
		{"project": "Aegis", "instance": "main-1"},
		{"project": "aegis-prod"},
	} {
		c := *ok
		c.EngineOptions = bad
		if _, good := spConfigOf(&c); good {
			t.Errorf("%v 应拒绝", bad)
		}
	}
	for _, bad := range []string{"", "{}", `{"type":"service_account"}`} {
		c := *ok
		c.EngineSecret = bad
		if _, good := spConfigOf(&c); good {
			t.Errorf("凭据 %q 应拒绝", bad)
		}
	}
	for _, db := range []string{"a/b", "Orders", "x", "orders db"} {
		c := *ok
		c.Database = db
		if _, good := spConfigOf(&c); good {
			t.Errorf("库 %q 应拒绝", db)
		}
	}
	for sql, refused := range map[string]bool{
		"SELECT 1": false, "SELECT 1;": false, "SELECT 1; SELECT 2": true, `SELECT 'a;b'`: false,
		"SHOW VARIABLE AUTOCOMMIT_DML_MODE": false, "SET AUTOCOMMIT_DML_MODE = 'PARTITIONED_NON_ATOMIC'": true,
		"BEGIN": true, "COMMIT": true, "START BATCH DDL": true, "RUN BATCH": true, "ABORT BATCH": true,
		"/* x */ set statement_timeout = '1s'": true, "CREATE TABLE t (a INT64) PRIMARY KEY (a);": false,
	} {
		if _, err := spPrepare(sql); (err != nil) != refused {
			t.Errorf("%q: 拒绝 %v,应为 %v(%v)", sql, err != nil, refused, err)
		}
	}
	if q, err := spPrepare("CREATE TABLE t (a INT64) PRIMARY KEY (a);"); err != nil || strings.HasSuffix(q, ";") {
		t.Errorf("DDL 应去掉结尾分号: %q %v", q, err)
	}
}

const spFakeKey = `{"type":"service_account","project_id":"aegis-prod","client_email":"gw@aegis-prod.iam.gserviceaccount.com",` +
	`"private_key":"-----BEGIN PRIVATE KEY-----\nx\n-----END PRIVATE KEY-----\n","token_uri":"https://oauth2.googleapis.com/token",` +
	`"universe_domain":"googleapis.com"}`

// 凭据只认服务账号密钥:别的类型会让网关读本机文件、执行命令、访问任意地址来换令牌。
func TestSpanner_ServiceAccountOnly(t *testing.T) {
	if err := CheckGoogleServiceAccount(spFakeKey); err != nil {
		t.Fatalf("服务账号密钥应接受: %v", err)
	}
	for name, js := range map[string]string{
		"空":                    "",
		"不是对象":                 `["x"]`,
		"external_account":     `{"type":"external_account","audience":"x","credential_source":{"file":"/etc/passwd"}}`,
		"authorized_user":      `{"type":"authorized_user","client_id":"a","client_secret":"b","refresh_token":"c"}`,
		"impersonated":         `{"type":"impersonated_service_account","service_account_impersonation_url":"https://x","source_credentials":{}}`,
		"缺私钥":                  `{"type":"service_account","client_email":"a@b"}`,
		"别的 token_uri":         strings.Replace(spFakeKey, "https://oauth2.googleapis.com/token", "https://evil.example/token", 1),
		"别的 universe_domain":   strings.Replace(spFakeKey, `"googleapis.com"}`, `"evil.example"}`, 1),
		"夹带 credential_source": strings.Replace(spFakeKey, `{"type"`, `{"credential_source":{"file":"/etc/passwd"},"type"`, 1),
	} {
		err := CheckGoogleServiceAccount(js)
		if err == nil {
			t.Errorf("%s 应拒绝", name)
			continue
		}
		if strings.Contains(err.Error(), "evil") || strings.Contains(err.Error(), "passwd") {
			t.Errorf("%s: 错误信息不该带值: %v", name, err)
		}
	}
	// 连接器也不接
	if _, err := (spDriver{}).OpenConnector(spConfig{Project: "aegis-prod", Instance: "main", Database: "db",
		Credentials: `{"type":"external_account","audience":"x","credential_source":{"file":"/etc/passwd"}}`}.dsn()); err == nil {
		t.Error("连接器应拒绝 external_account")
	}
}

// 执行计划:关系算子按树缩进列出,标量节点不列;PROFILE 的行数与耗时写进细节。
func TestSpanner_PlanRows(t *testing.T) {
	md, _ := structpb.NewStruct(map[string]any{"scan_type": "TableScan", "scan_target": "orders"})
	stats, _ := structpb.NewStruct(map[string]any{"rows": map[string]any{"total": "2", "unit": "rows"},
		"latency": map[string]any{"total": "1.2", "unit": "msecs"}})
	qp := &sppb.QueryPlan{PlanNodes: []*sppb.PlanNode{
		{Index: 0, Kind: sppb.PlanNode_RELATIONAL, DisplayName: "Distributed Union",
			ChildLinks: []*sppb.PlanNode_ChildLink{{ChildIndex: 1}, {ChildIndex: 2}}},
		{Index: 1, Kind: sppb.PlanNode_SCALAR, DisplayName: "Constant", ShortRepresentation: &sppb.PlanNode_ShortRepresentation{Description: "true"}},
		{Index: 2, Kind: sppb.PlanNode_RELATIONAL, DisplayName: "Scan", Metadata: md, ExecutionStats: stats},
	}}
	rows := spPlanRows(qp)
	var got [][]string
	dest := make([]driver.Value, 3)
	for rows.Next(dest) == nil {
		got = append(got, []string{cellString(dest[0]), cellString(dest[1]), cellString(dest[2])})
	}
	want := [][]string{
		{"0", "Distributed Union", ""},
		{"2", "  Scan", "scan_target=orders, scan_type=TableScan, rows=2 rows, latency=1.2 msecs"},
	}
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("计划:\n%q\n应为\n%q", got, want)
	}
	if n := spPlanRows(&sppb.QueryPlan{}); n.Next(dest) == nil {
		t.Error("空计划应没有行")
	}
}

// 取值与导出字面量。
func TestSpanner_ValuesAndLiterals(t *testing.T) {
	typ := func(c sppb.TypeCode) *sppb.Type { return &sppb.Type{Code: c} }
	arr := func(e *sppb.Type) *sppb.Type { return &sppb.Type{Code: sppb.TypeCode_ARRAY, ArrayElementType: e} }
	str := structpb.NewStringValue
	null := structpb.NewNullValue()
	list := func(vs ...*structpb.Value) *structpb.Value {
		return structpb.NewListValue(&structpb.ListValue{Values: vs})
	}

	cases := []struct {
		t       *sppb.Type
		v       *structpb.Value
		display string
		lit     string
	}{
		{typ(sppb.TypeCode_INT64), str("42"), "42", "42"},
		{typ(sppb.TypeCode_FLOAT64), structpb.NewNumberValue(1000000.5), "1000000.5", "1.0000005e+06"},
		{typ(sppb.TypeCode_FLOAT64), str("NaN"), "NaN", "CAST('NaN' AS FLOAT64)"},
		{typ(sppb.TypeCode_FLOAT64), str("-Infinity"), "-Inf", "CAST('-Inf' AS FLOAT64)"},
		{typ(sppb.TypeCode_BOOL), structpb.NewBoolValue(true), "true", "TRUE"},
		{typ(sppb.TypeCode_STRING), str("it's\n\\"), "it's\n\\", `'it\'s\n\\'`},
		{typ(sppb.TypeCode_BYTES), str("AP8n"), "\x00\xff'", `b'\x00\xff\''`},
		{typ(sppb.TypeCode_NUMERIC), str("12.50"), "12.50", "NUMERIC '12.50'"},
		{typ(sppb.TypeCode_DATE), str("2024-01-02"), "2024-01-02", "DATE '2024-01-02'"},
		{typ(sppb.TypeCode_TIMESTAMP), str("2024-01-02T03:04:05.123Z"), "2024-01-02T03:04:05.123Z", "TIMESTAMP '2024-01-02T03:04:05.123Z'"},
		{typ(sppb.TypeCode_JSON), str(`{"a":1}`), `{"a":1}`, `JSON '{"a":1}'`},
		{arr(typ(sppb.TypeCode_STRING)), list(str("x"), null), `["x",null]`, "ARRAY<STRING>['x', NULL]"},
		{arr(typ(sppb.TypeCode_NUMERIC)), list(str("1.5")), `["1.5"]`, "ARRAY<NUMERIC>[NUMERIC '1.5']"},
		{arr(typ(sppb.TypeCode_FLOAT64)), list(str("NaN"), structpb.NewNumberValue(2)), `["NaN",2]`, "ARRAY<FLOAT64>[CAST('NaN' AS FLOAT64), 2]"},
		{&sppb.Type{Code: sppb.TypeCode_STRUCT, StructType: &sppb.StructType{Fields: []*sppb.StructType_Field{
			{Name: "a", Type: typ(sppb.TypeCode_INT64)}, {Name: "b", Type: typ(sppb.TypeCode_BYTES)}}}},
			list(str("1"), str("AA==")), `{"a":1,"b":"AA=="}`, "STRUCT<`a` INT64, `b` BYTES>(1, b'\\x00')"},
	}
	for _, c := range cases {
		v, err := spValue(c.t, c.v)
		if err != nil {
			t.Fatalf("%v: %v", c.t, err)
		}
		tn := spTypeTag + spTypeName(c.t)
		if got := typedCellString(v, tn); got != c.display {
			t.Errorf("%s 显示 %q,应为 %q", tn, got, c.display)
		}
		if got := spCellLiteral(v, tn); got != c.lit {
			t.Errorf("%s 字面量 %q,应为 %q", tn, got, c.lit)
		}
	}
	if v, _ := spValue(typ(sppb.TypeCode_BYTES), null); v != nil {
		t.Error("NULL 的 BYTES 应是 nil")
	}
	if v, _ := spValue(arr(typ(sppb.TypeCode_INT64)), null); v != nil {
		t.Error("NULL 的 ARRAY 应是 nil")
	}
	if f, _ := spValue(typ(sppb.TypeCode_FLOAT64), str("Infinity")); !math.IsInf(f.(float64), 1) {
		t.Error("Infinity")
	}
	// 打码改写过的格子是文本
	if got := spLiteral(Cell{Text: "a'b", Kind: KindText, Lit: "NUMERIC '1'"}); got != `'a\'b'` {
		t.Errorf("文本格 %s", got)
	}
	if got := QuoteTableName(spEngine, "sch.Orders"); got != "`sch`.`Orders`" {
		t.Errorf("表名 %s", got)
	}
}
