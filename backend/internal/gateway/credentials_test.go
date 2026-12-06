package gateway

import (
	"testing"

	"aegisdb/internal/model"
)

// 「配没配凭据」看引擎目录指定的字段(ADR 0026):现有引擎照旧看用户名,没有用户名的引擎看 secret。
func TestHasCredentials_PerEngine(t *testing.T) {
	cases := []struct {
		what string
		conn model.Connection
		want bool
	}{
		{"MySQL 有用户名", model.Connection{Engine: "MySQL", Username: "app"}, true},
		{"MySQL 没用户名", model.Connection{Engine: "MySQL", Password: "x"}, false},
		{"PostgreSQL 有用户名", model.Connection{Engine: "PostgreSQL", Username: "app"}, true},
		{"Oracle 没用户名", model.Connection{Engine: "Oracle"}, false},
		{"目录外的标签照旧看用户名", model.Connection{Engine: "SomethingElse", Username: "u"}, true},
		{"Snowflake 看用户名", model.Connection{Engine: "Snowflake", Username: "u"}, true},
		{"BigQuery 有服务账号", model.Connection{Engine: "BigQuery", EngineSecret: "enc"}, true},
		{"BigQuery 没服务账号", model.Connection{Engine: "BigQuery", Username: "ignored"}, false},
		{"DynamoDB 有密钥", model.Connection{Engine: "DynamoDB", EngineSecret: "enc"}, true},
		{"Databricks 没 token", model.Connection{Engine: "Databricks", Username: "u"}, false},
	}
	for _, c := range cases {
		if got := HasCredentials(&c.conn); got != c.want {
			t.Errorf("%s: %v", c.what, got)
		}
	}
}
