package bootstrap

// 连接的引擎专属参数与长凭据(#220,ADR 0026)。
//
// 钉住各引擎的连接形状:能建、能改,secret 加密存、永不回传、不进审计,改了决定凭据去向的参数
// 就得重新输入凭据。MarkDrivableForTest 是这些引擎还没有驱动时留下的,现在它们都能驱动了,留着无害。

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"aegisdb/internal/engines"
	"aegisdb/internal/model"
	"aegisdb/pkg/crypto"
)

const bqKey = `{"type":"service_account","project_id":"acme-analytics","private_key":"-----BEGIN PRIVATE KEY-----\nMIIE-very-secret\n-----END PRIVATE KEY-----\n","client_email":"gw@acme-analytics.iam.gserviceaccount.com"}`

type engineShape struct {
	engine  string
	body    map[string]any
	secret  string // 期望存下的 secret 明文("" = 这个形状不用 secret)
	option  string // 一个不决定去向的参数,改它不必重输凭据
	locates string // 一个决定去向的参数(或 host)
}

func engineShapes() []engineShape {
	return []engineShape{
		{
			engine: "Snowflake",
			body: map[string]any{"username": "GW_RO", "password": "sf-pass-123", "database": "ANALYTICS",
				"options": map[string]string{"account": "acme-xy12345", "warehouse": "COMPUTE_WH", "role": "READER"}},
			option: "warehouse", locates: "account",
		},
		{
			engine: "BigQuery",
			body:   map[string]any{"database": "events", "options": map[string]string{"project": "acme-analytics"}, "secret": bqKey},
			secret: bqKey, locates: "project",
		},
		{
			engine: "DynamoDB",
			body: map[string]any{"options": map[string]string{"region": "ap-southeast-1", "accessKeyId": "AKIAEXAMPLEKEY"},
				"secret": "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"},
			secret: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", option: "accessKeyId", locates: "region",
		},
		{
			engine: "Databricks",
			body: map[string]any{"host": "dbc-1234.cloud.databricks.com", "database": "main.sales",
				"options": map[string]string{"httpPath": "/sql/1.0/warehouses/abc123"}, "secret": "dapi0123456789abcdef"},
			secret: "dapi0123456789abcdef", option: "httpPath", locates: "host",
		},
		{
			// 地址是副本集成员,原样存下
			engine: "MongoDB",
			body: map[string]any{"host": "m1.example.com:27017, m2.example.com:27018", "username": "app", "password": "mongo-pw-1", "database": "aegis",
				"options": map[string]string{"authSource": "admin", "replicaSet": "rs0"}},
			option: "replicaSet", locates: "host",
		},
		{
			// 地址是账号的端点主机;库是数据库(必填);凭据是账号密钥,加密存
			engine: "Azure Cosmos DB",
			body: map[string]any{"host": "acct.documents.azure.com", "database": "shop", "options": map[string]string{"tls": "true"},
				"secret": "c2VjcmV0LWNvc21vcy1rZXktZm9yLXRlc3Rpbmctb25seQ=="},
			secret: "c2VjcmV0LWNvc21vcy1rZXktZm9yLXRlc3Rpbmctb25seQ==", locates: "host",
		},
		{
			// 地址可以是逗号分隔的多个节点,原样存;库是默认 keyspace;一致性级别是普通参数
			engine: "Cassandra",
			body: map[string]any{"host": "c1.example.com:9042, c2.example.com", "username": "app", "password": "cas-pw-1", "database": "shop",
				"options": map[string]string{"consistency": "LOCAL_QUORUM", "localDC": "dc1"}},
			option: "localDC", locates: "host",
		},
		{
			// 没有库字段;账号可以不填(没开安全的集群)
			engine:  "Elasticsearch",
			body:    map[string]any{"host": "es.example.com", "username": "elastic", "password": "es-pw-1", "options": map[string]string{"tls": "true"}},
			locates: "host", // tls 也决定去向
		},
		{
			// 库是库号;账号可以不填(Redis 6 以前只有口令)
			engine:  "Redis",
			body:    map[string]any{"host": "redis.example.com", "password": "redis-pw-1", "database": "3", "options": map[string]string{"tls": "true"}},
			locates: "host", // tls 也决定去向,没有"不决定去向的参数"可改
		},
	}
}

func (a *testApp) storedConn(id int64) model.Connection {
	a.t.Helper()
	var c model.Connection
	if err := a.repo.DB().First(&c, id).Error; err != nil {
		a.t.Fatalf("读连接 %d: %v", id, err)
	}
	return c
}

func decrypt(t *testing.T, enc string) string {
	t.Helper()
	pt, err := crypto.DecryptSecret(enc)
	if err != nil {
		t.Fatalf("解密: %v", err)
	}
	return pt
}

func TestConnectionEngineShapes_CreateEditAndSecretStaysEncrypted(t *testing.T) {
	engines.MarkDrivableForTest(t, engines.Snowflake, engines.BigQuery, engines.DynamoDB, engines.Databricks)
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")

	for _, sh := range engineShapes() {
		t.Run(sh.engine, func(t *testing.T) {
			body := map[string]any{"name": "shape-" + strings.ToLower(sh.engine), "engine": sh.engine, "env": "dev"}
			for k, v := range sh.body {
				body[k] = v
			}
			r := app.do(http.MethodPost, "/api/v1/connections", admin, body)
			if r.Code != 0 {
				t.Fatalf("新建: %s", r.Msg)
			}
			if sh.secret != "" && strings.Contains(string(r.Data), sh.secret) {
				t.Fatal("新建的响应里带了 secret")
			}
			var got model.Connection
			_ = json.Unmarshal(r.Data, &got)
			wantOpts := sh.body["options"].(map[string]string)
			for k, v := range wantOpts {
				if got.EngineOptions[k] != v {
					t.Errorf("响应里的参数 %s = %q,应为 %q", k, got.EngineOptions[k], v)
				}
			}

			c := app.storedConn(got.ID)
			if sh.engine == "Azure Cosmos DB" {
				eq(t, c.Port, 443, "Cosmos DB 的默认端口")
			}
			if sh.engine == "Cassandra" {
				eq(t, c.Host, "c1.example.com:9042,c2.example.com", "多个节点原样存")
				eq(t, c.Port, 9042, "Cassandra 的默认端口")
			}
			if sh.engine == "Elasticsearch" {
				eq(t, c.Port, 9200, "Elasticsearch 的默认端口")
			}
			if sh.engine == "Redis" {
				eq(t, c.Port, 6379, "Redis 的默认端口")
				eq(t, c.Database, "3", "库号")
			}
			if sh.engine == "MongoDB" {
				eq(t, c.Host, "m1.example.com:27017,m2.example.com:27018", "副本集成员原样存")
				eq(t, c.Port, 27017, "MongoDB 的默认端口")
			}
			if sh.secret != "" {
				if c.EngineSecret == "" || c.EngineSecret == sh.secret {
					t.Fatalf("secret 没有加密存:%q", c.EngineSecret)
				}
				eq(t, decrypt(t, c.EngineSecret), sh.secret, "secret 往返")
			}
			if !engines.Resolve(sh.engine).Has(engines.FieldHost) {
				eq(t, c.Host, "", "没有地址的引擎存空地址")
				eq(t, c.Port, 0, "没有端口的引擎存 0")
			}

			// 列表里也不带 secret。
			if lst := app.do(http.MethodGet, "/api/v1/connections", admin, nil); sh.secret != "" && strings.Contains(string(lst.Data), sh.secret) {
				t.Fatal("连接列表里带了 secret")
			}
			// 审计只说"凭据已设置",不带值;参数照记。
			for _, row := range app.auditCommandsLike("admin.connection.create id=" + itoa(got.ID) + " ") {
				if sh.secret != "" && (strings.Contains(row, sh.secret) || !strings.Contains(row, "凭据已设置")) {
					t.Errorf("审计: %s", row)
				}
				for k, v := range wantOpts {
					if !strings.Contains(row, k+":"+v) {
						t.Errorf("审计里没有参数 %s:%s: %s", k, v, row)
					}
				}
			}

			edit := func(over map[string]any) apiResp {
				b := map[string]any{"name": body["name"], "engine": sh.engine, "env": "dev",
					"host": body["host"], "username": body["username"], "database": body["database"]}
				opts := map[string]string{}
				for k, v := range wantOpts {
					opts[k] = v
				}
				b["options"] = opts
				for k, v := range over {
					if k == "opt" {
						for ok, ov := range v.(map[string]string) {
							opts[ok] = ov
						}
						continue
					}
					b[k] = v
				}
				return app.do(http.MethodPut, "/api/v1/connections/"+itoa(got.ID), admin, b)
			}

			// 改一个不决定去向的参数,凭据留空:沿用。
			if sh.option != "" {
				changed := "changed-" + sh.option
				if sh.engine == "Databricks" {
					changed = "/sql/1.0/warehouses/changed" // HTTP 路径要是路径的写法
				}
				r := edit(map[string]any{"opt": map[string]string{sh.option: changed}})
				eq(t, r.Code, 0, "改普通参数:"+r.Msg)
				c := app.storedConn(got.ID)
				eq(t, c.EngineOptions[sh.option], changed, "参数改了")
				if sh.secret != "" {
					eq(t, decrypt(t, c.EngineSecret), sh.secret, "secret 沿用")
				}
			}

			// 改决定去向的参数,凭据留空:拒绝 —— 存着的凭据不能发往新地方。
			moveTo := func() map[string]any {
				if sh.locates == "host" {
					return map[string]any{"host": "evil.example.com"}
				}
				if sh.locates == "region" { // region 有固定的写法(DynamoDB 校验它)
					return map[string]any{"opt": map[string]string{"region": "eu-west-9"}}
				}
				return map[string]any{"opt": map[string]string{sh.locates: "attacker-" + sh.locates}}
			}
			r = edit(moveTo())
			eq(t, r.Code, 40001, "挪了地方却沿用凭据")
			if sh.secret != "" && strings.Contains(r.Msg, sh.secret) {
				t.Error("报错里带了 secret")
			}
			// 带上新凭据就可以。
			over := moveTo()
			newSecret := ""
			if sh.secret != "" {
				newSecret = sh.secret + "-rotated"
				if sh.engine == "BigQuery" {
					newSecret = strings.Replace(bqKey, "acme-analytics", "other", 1)
				}
				over["secret"] = newSecret
			} else {
				over["password"] = "sf-pass-456"
			}
			r = edit(over)
			eq(t, r.Code, 0, "挪了地方并重新输入凭据:"+r.Msg)
			c = app.storedConn(got.ID)
			if newSecret != "" {
				eq(t, decrypt(t, c.EngineSecret), newSecret, "新 secret 加密存")
			} else {
				eq(t, decrypt(t, c.Password), "sf-pass-456", "新口令")
			}
			for _, row := range app.auditCommandsLike("admin.connection.update id=" + itoa(got.ID) + " ") {
				if newSecret != "" && strings.Contains(row, newSecret) {
					t.Errorf("审计里有 secret: %s", row)
				}
			}
		})
	}
}

func TestConnectionEngineFields_Validation(t *testing.T) {
	engines.MarkDrivableForTest(t, engines.Snowflake, engines.BigQuery, engines.DynamoDB, engines.Databricks)
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	mk := func(b map[string]any) apiResp {
		b["name"], b["env"] = "v-fields", "dev"
		return app.do(http.MethodPost, "/api/v1/connections", admin, b)
	}
	cases := []struct {
		what string
		body map[string]any
	}{
		{"MySQL 没有引擎参数", map[string]any{"engine": "MySQL", "host": "10.1.1.1", "options": map[string]string{"account": "x"}}},
		{"MySQL 没有 secret", map[string]any{"engine": "MySQL", "host": "10.1.1.1", "secret": "tok"}},
		{"MySQL 缺地址", map[string]any{"engine": "MySQL"}},
		{"BigQuery 缺 project", map[string]any{"engine": "BigQuery", "secret": bqKey}},
		{"BigQuery 缺服务账号", map[string]any{"engine": "BigQuery", "options": map[string]string{"project": "acme-analytics"}}},
		{"BigQuery 服务账号不是 JSON", map[string]any{"engine": "BigQuery", "options": map[string]string{"project": "acme-analytics"}, "secret": "not-json-secret"}},
		{"BigQuery 没有地址", map[string]any{"engine": "BigQuery", "host": "10.1.1.1", "options": map[string]string{"project": "acme-analytics"}, "secret": bqKey}},
		{"BigQuery 凭据不是服务账号", map[string]any{"engine": "BigQuery", "options": map[string]string{"project": "acme-analytics"},
			"secret": `{"type":"authorized_user","client_id":"x","client_secret":"y","refresh_token":"z"}`}},
		{"BigQuery 区域写法不对", map[string]any{"engine": "BigQuery", "options": map[string]string{"project": "acme-analytics", "location": "us east"}, "secret": bqKey}},
		{"BigQuery 扫描上限不是正整数", map[string]any{"engine": "BigQuery", "options": map[string]string{"project": "acme-analytics", "maxBilledGiB": "1.5"}, "secret": bqKey}},
		{"BigQuery project 写法不对", map[string]any{"engine": "BigQuery", "options": map[string]string{"project": "Bad/Project"}, "secret": bqKey}},
		{"BigQuery 没有用户名", map[string]any{"engine": "BigQuery", "username": "u", "options": map[string]string{"project": "acme-analytics"}, "secret": bqKey}},
		{"DynamoDB region 写法不对", map[string]any{"engine": "DynamoDB", "options": map[string]string{"region": "US EAST", "accessKeyId": "a"}, "secret": "s"}},
		{"DynamoDB endpoint 带路径", map[string]any{"engine": "DynamoDB", "options": map[string]string{"region": "us-east-1", "accessKeyId": "a", "endpoint": "http://h:8000/x"}, "secret": "s"}},
		{"DynamoDB endpoint 带账号", map[string]any{"engine": "DynamoDB", "options": map[string]string{"region": "us-east-1", "accessKeyId": "a", "endpoint": "http://u:p@h:8000"}, "secret": "s"}},
		{"DynamoDB endpoint 不是 http", map[string]any{"engine": "DynamoDB", "options": map[string]string{"region": "us-east-1", "accessKeyId": "a", "endpoint": "file:///etc/passwd"}, "secret": "s"}},
		{"DynamoDB 不认识的参数", map[string]any{"engine": "DynamoDB", "options": map[string]string{"region": "r", "accessKeyId": "a", "bogus": "x"}, "secret": "s"}},
		{"Snowflake 缺用户名", map[string]any{"engine": "Snowflake", "options": map[string]string{"account": "a"}}},
		{"参数里有控制字符", map[string]any{"engine": "Snowflake", "username": "u", "options": map[string]string{"account": "a\nb"}}},
		{"参数超长", map[string]any{"engine": "Snowflake", "username": "u", "options": map[string]string{"account": strings.Repeat("a", 513)}}},
		{"Spanner 凭据不是服务账号", map[string]any{"engine": "Cloud Spanner", "database": "d", "options": map[string]string{"project": "p", "instance": "i"},
			"secret": `{"type":"external_account","audience":"x","token_url":"https://sts.googleapis.com/v1/token","credential_source":{"file":"/etc/hostname"}}`}},
		{"Spanner 服务账号的 token_uri 不是 Google 的", map[string]any{"engine": "Cloud Spanner", "database": "d", "options": map[string]string{"project": "p", "instance": "i"},
			"secret": `{"type":"service_account","client_email":"a@p.iam.gserviceaccount.com","private_key":"MIIE-k","token_uri":"https://evil.example.com/token"}`}},
		{"Spanner 缺 instance", map[string]any{"engine": "Cloud Spanner", "database": "d", "options": map[string]string{"project": "p"}, "secret": bqKey}},
		{"Databricks 缺 httpPath", map[string]any{"engine": "Databricks", "host": "h.example.com", "secret": "dapi1"}},
		{"Databricks 缺令牌", map[string]any{"engine": "Databricks", "host": "h.example.com", "options": map[string]string{"httpPath": "/sql/1.0/warehouses/a"}}},
		{"Databricks httpPath 不是路径", map[string]any{"engine": "Databricks", "host": "h.example.com", "options": map[string]string{"httpPath": "sql?x=1"}, "secret": "dapi1"}},
		{"Databricks httpPath 往上跳", map[string]any{"engine": "Databricks", "host": "h.example.com", "options": map[string]string{"httpPath": "/sql/../admin"}, "secret": "dapi1"}},
		{"Databricks 库字段段数多了", map[string]any{"engine": "Databricks", "host": "h.example.com", "database": "a.b.c",
			"options": map[string]string{"httpPath": "/sql/1.0/warehouses/a"}, "secret": "dapi1"}},
		{"Databricks 没有用户名", map[string]any{"engine": "Databricks", "host": "h.example.com", "username": "u",
			"options": map[string]string{"httpPath": "/sql/1.0/warehouses/a"}, "secret": "dapi1"}},
		{"MongoDB 缺地址", map[string]any{"engine": "MongoDB", "database": "aegis"}},
		{"Cosmos DB 缺数据库", map[string]any{"engine": "Azure Cosmos DB", "host": "a.documents.azure.com", "secret": "a2V5"}},
		{"Cosmos DB 缺密钥", map[string]any{"engine": "Azure Cosmos DB", "host": "a.documents.azure.com", "database": "d"}},
		{"Cosmos DB 数据库名不对", map[string]any{"engine": "Azure Cosmos DB", "host": "a.documents.azure.com", "database": "a/b", "secret": "a2V5"}},
		{"Cosmos DB tls 不是真假", map[string]any{"engine": "Azure Cosmos DB", "host": "a.documents.azure.com", "database": "d", "secret": "a2V5", "options": map[string]string{"tls": "maybe"}}},
		{"Cassandra 缺地址", map[string]any{"engine": "Cassandra"}},
		{"Cassandra 节点端口不对", map[string]any{"engine": "Cassandra", "host": "a.example.com:1,b.example.com:99999"}},
		{"Cassandra keyspace 写法不对", map[string]any{"engine": "Cassandra", "host": "a.example.com", "database": "shop-1"}},
		{"Cassandra 一致性级别不对", map[string]any{"engine": "Cassandra", "host": "a.example.com", "options": map[string]string{"consistency": "SOME"}}},
		{"Cassandra 数据中心名不对", map[string]any{"engine": "Cassandra", "host": "a.example.com", "options": map[string]string{"localDC": "dc 1"}}},
		{"Elasticsearch 缺地址", map[string]any{"engine": "Elasticsearch"}},
		{"Elasticsearch 填了库", map[string]any{"engine": "Elasticsearch", "host": "es.example.com", "database": "orders"}},
		{"Elasticsearch tls 不是真假", map[string]any{"engine": "Elasticsearch", "host": "es.example.com", "options": map[string]string{"tls": "maybe"}}},
		{"Elasticsearch 地址带协议", map[string]any{"engine": "Elasticsearch", "host": "https://es.example.com"}},
		{"Redis 缺地址", map[string]any{"engine": "Redis", "database": "0"}},
		{"Redis 库号不是数字", map[string]any{"engine": "Redis", "host": "r.example.com", "database": "users"}},
		{"Redis 库号是负数", map[string]any{"engine": "Redis", "host": "r.example.com", "database": "-1"}},
		{"Redis tls 不是真假", map[string]any{"engine": "Redis", "host": "r.example.com", "options": map[string]string{"tls": "maybe"}}},
		{"Redis 地址是逗号分隔的", map[string]any{"engine": "Redis", "host": "a.example.com,b.example.com"}},
		{"MongoDB 成员地址带路径", map[string]any{"engine": "MongoDB", "host": "a.example.com,b.example.com/x"}},
		{"MongoDB 成员端口不对", map[string]any{"engine": "MongoDB", "host": "a.example.com:1,b.example.com:99999"}},
		{"MongoDB 地址带参数", map[string]any{"engine": "MongoDB", "host": "a.example.com?authMechanism=PLAIN"}},
		{"MongoDB tls 不是真假", map[string]any{"engine": "MongoDB", "host": "a.example.com", "options": map[string]string{"tls": "maybe"}}},
		{"MongoDB 认证库写法不对", map[string]any{"engine": "MongoDB", "host": "a.example.com", "options": map[string]string{"authSource": "a/b"}}},
		{"MongoDB 库名写法不对", map[string]any{"engine": "MongoDB", "host": "a.example.com", "database": "a b"}},
		{"MongoDB 没有 secret", map[string]any{"engine": "MongoDB", "host": "a.example.com", "secret": "x"}},
		{"secret 超长", map[string]any{"engine": "Databricks", "host": "h.example.com", "options": map[string]string{"httpPath": "/p"}, "secret": strings.Repeat("t", 32<<10+1)}},
	}
	for _, c := range cases {
		r := mk(c.body)
		eq(t, r.Code, 40001, c.what)
		if strings.Contains(r.Msg, "not-json-secret") || strings.Contains(r.Msg, "MIIE") {
			t.Errorf("%s:报错里带了 secret: %s", c.what, r.Msg)
		}
	}
}

// 没写端口按引擎的默认端口落,不再一律 3306。
func TestConnectionCreate_DefaultPortPerEngine(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	for engine, want := range map[string]int{"MySQL": 3306, "PostgreSQL": 5432, "Oracle": 1521, "TiDB": 4000, "GaussDB (DWS)": 8000} {
		r := app.do(http.MethodPost, "/api/v1/connections", admin,
			map[string]any{"name": "port-" + strings.ToLower(strings.Fields(engine)[0]), "engine": engine, "host": "10.1.1.9", "env": "dev"})
		if r.Code != 0 {
			t.Fatalf("%s: %s", engine, r.Msg)
		}
		var c model.Connection
		_ = json.Unmarshal(r.Data, &c)
		eq(t, c.Port, want, engine+" 的默认端口")
	}
}
