package service

import (
	"encoding/json"
	"sort"
	"strings"
	"unicode"

	"aegisdb/internal/engines"
	"aegisdb/internal/gateway"
	"aegisdb/internal/model"
	"aegisdb/pkg/crypto"
)

// 连接字段按引擎目录校验(ADR 0026):哪些字段、存在哪里、是否必填,都由 engines.Engine.Fields 定。

const (
	maxConnOptionLen = 512
	maxConnSecretLen = 32 << 10
)

func engineName(e engines.Engine, label string) string {
	switch {
	case e.Label != "":
		return e.Label
	case strings.TrimSpace(label) != "":
		return strings.TrimSpace(label)
	}
	return "该引擎"
}

// connDefaultPort 是没写端口时用的端口。目录外的标签(存量连接上的历史写法)照旧落 3306。
func connDefaultPort(e engines.Engine) int {
	if e.DefaultPort > 0 {
		return e.DefaultPort
	}
	return 3306
}

// connHostPort 规整新建表单的地址。引擎没有地址字段时地址必须留空,存空串、端口 0。
func connHostPort(e engines.Engine, label, raw string, port *int) (string, int, error) {
	raw = strings.TrimSpace(raw)
	if !e.Has(engines.FieldHost) {
		if raw != "" || (port != nil && *port != 0) {
			return "", 0, invalidf("%s 不用连接地址", engineName(e, label))
		}
		return "", 0, nil
	}
	if strings.Contains(raw, "://") {
		// 写成 https://host 时,按冒号拆会拆出主机 https、端口取默认值,悄悄存下一个连不上的地址
		return "", 0, invalidf("连接地址不要带协议:%s(走 TLS 的引擎在参数里填 tls)", raw)
	}
	if raw == "" {
		return "", 0, invalidf("缺少必填项:%s", engines.FieldHost)
	}
	if h, p, ok := mongoMembers(e, raw, port); ok {
		return h, p, nil
	}
	return createHostPort(raw, port, connDefaultPort(e))
}

// updateHostPort 是编辑表单的地址(host 或 host:port,不带端口落引擎的默认端口)。
func updateHostPort(e engines.Engine, label, raw string) (string, int, error) {
	raw = strings.TrimSpace(raw)
	if !e.Has(engines.FieldHost) {
		if raw != "" {
			return "", 0, invalidf("%s 不用连接地址", engineName(e, label))
		}
		return "", 0, nil
	}
	if strings.Contains(raw, "://") {
		// 写成 https://host 时,按冒号拆会拆出主机 https、端口取默认值,悄悄存下一个连不上的地址
		return "", 0, invalidf("连接地址不要带协议:%s(走 TLS 的引擎在参数里填 tls)", raw)
	}
	if raw == "" {
		return "", 0, invalidf("缺少必填项:%s", engines.FieldHost)
	}
	if h, p, ok := mongoMembers(e, raw, nil); ok {
		return h, p, nil
	}
	h, p := splitHostPort(raw, connDefaultPort(e))
	return h, p, nil
}

// mongoMembers:MongoDB 的地址写多个副本集成员(a:27017,b:27017)时原样保存(去掉空白),端口字段只给
// 没写端口的成员用;拆成 host 与 port 会把最后一个成员的端口当成整个地址的端口。
func mongoMembers(e engines.Engine, raw string, port *int) (string, int, bool) {
	if (e.Family != engines.FamilyMongo && e.Family != engines.FamilyCassandra) || !strings.Contains(raw, ",") {
		return "", 0, false
	}
	p := connDefaultPort(e)
	if port != nil && *port > 0 {
		p = *port
	}
	return strings.Join(strings.Fields(raw), ""), p, true
}

// checkConnColumns 校验 username / password / database:引擎不用的字段不能填,必填的不能空。
// password 由调用方另判必填(编辑时留空 = 沿用)。
func checkConnColumns(e engines.Engine, label, username, password, database string) error {
	for _, c := range []struct{ key, v string }{
		{engines.FieldUsername, username}, {engines.FieldPassword, password}, {engines.FieldDatabase, database},
	} {
		f, ok := e.Field(c.key)
		if !ok {
			if strings.TrimSpace(c.v) != "" {
				return invalidf("%s 不用 %s 字段", engineName(e, label), c.key)
			}
			continue
		}
		if f.Required && c.key != engines.FieldPassword && strings.TrimSpace(c.v) == "" {
			return invalidf("缺少必填项:%s", c.key)
		}
	}
	if e.ID == engines.CosmosDB {
		if err := gateway.CheckCosmosDatabase(strings.TrimSpace(database)); err != nil {
			return asInputError(err)
		}
	}
	if e.ID == engines.Cassandra {
		if err := gateway.CheckCassandraDatabase(strings.TrimSpace(database)); err != nil {
			return asInputError(err)
		}
	}
	if e.ID == engines.Redis {
		if err := gateway.CheckRedisDatabase(strings.TrimSpace(database)); err != nil {
			return asInputError(err)
		}
	}
	if e.ID == engines.MongoDB {
		if err := gateway.CheckMongoDatabase(strings.TrimSpace(database)); err != nil {
			return asInputError(err)
		}
	}
	if e.ID == engines.Databricks {
		// 库字段是 catalog,或 catalog.schema(gateway.CheckDatabricksDatabase)
		if err := gateway.CheckDatabricksDatabase(strings.TrimSpace(database)); err != nil {
			return asInputError(err)
		}
	}
	return nil
}

// connOptions 校验并规整引擎参数:键必须是这个引擎的参数,值去首尾空白、不超长、不含控制字符,
// 空值视同没填;必填的不能缺。没有参数返回 nil(存 NULL)。
func connOptions(e engines.Engine, label string, in map[string]string) (model.ConnOptions, error) {
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := model.ConnOptions{}
	for _, k := range keys {
		if f, ok := e.Field(k); !ok || f.Store != engines.StoreOption {
			return nil, invalidf("%s 没有参数 %s", engineName(e, label), k)
		}
		v := strings.TrimSpace(in[k])
		if len(v) > maxConnOptionLen || strings.IndexFunc(v, unicode.IsControl) >= 0 {
			return nil, invalidf("参数 %s 的值不对(最长 %d 字节,不能含控制字符)", k, maxConnOptionLen)
		}
		if v != "" {
			out[k] = v
		}
	}
	for _, f := range e.FieldList() {
		if f.Store == engines.StoreOption && f.Required && out[f.Key] == "" {
			return nil, invalidf("缺少必填项:%s", f.Key)
		}
	}
	if e.ID == engines.Databricks {
		// HTTP 路径的写法(gateway.CheckDatabricksOptions)
		if err := gateway.CheckDatabricksOptions(out); err != nil {
			return nil, asInputError(err)
		}
	}
	if e.ID == engines.CosmosDB {
		// tls 的写法(gateway.CheckCosmosOptions)
		if err := gateway.CheckCosmosOptions(out); err != nil {
			return nil, asInputError(err)
		}
	}
	if e.ID == engines.Cassandra {
		// 一致性级别、数据中心名、tls 的写法(gateway.CheckCassandraOptions)
		if err := gateway.CheckCassandraOptions(out); err != nil {
			return nil, asInputError(err)
		}
	}
	if e.ID == engines.DynamoDB {
		// region、endpoint 的写法(gateway.CheckDynamoOptions)
		if err := gateway.CheckDynamoOptions(out); err != nil {
			return nil, asInputError(err)
		}
	}
	if e.ID == engines.Elasticsearch {
		// tls 的写法(gateway.CheckESOptions)
		if err := gateway.CheckESOptions(out); err != nil {
			return nil, asInputError(err)
		}
	}
	if e.ID == engines.Redis {
		// tls 的写法(gateway.CheckRedisOptions)
		if err := gateway.CheckRedisOptions(out); err != nil {
			return nil, asInputError(err)
		}
	}
	if e.ID == engines.MongoDB {
		// 认证库、副本集名、tls 的写法(gateway.CheckMongoOptions)
		if err := gateway.CheckMongoOptions(out); err != nil {
			return nil, asInputError(err)
		}
	}
	if e.ID == engines.BigQuery {
		// 区域与单次扫描上限的写法(gateway.CheckBigQueryOptions)
		if err := gateway.CheckBigQueryOptions(out); err != nil {
			return nil, asInputError(err)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// locatingOptionsChanged 报告决定凭据发往哪里的参数(Locates)有没有变。
func locatingOptionsChanged(e engines.Engine, before, after model.ConnOptions) bool {
	for _, f := range e.FieldList() {
		if f.Store == engines.StoreOption && f.Locates && !strings.EqualFold(before[f.Key], after[f.Key]) {
			return true
		}
	}
	return false
}

// encryptConnSecret 校验并加密新给的 secret。空串返回空串:新建时由调用方判必填,编辑时表示沿用。
// 错误信息只说哪个字段、哪里不对,永远不带值。
func encryptConnSecret(e engines.Engine, label, in string) (string, error) {
	in = strings.TrimSpace(in)
	if in == "" {
		return "", nil
	}
	f, ok := e.SecretField()
	if !ok {
		return "", invalidf("%s 没有需要单独保存的凭据", engineName(e, label))
	}
	if len(in) > maxConnSecretLen {
		return "", invalidf("%s 太长(最长 %d 字节)", f.Key, maxConnSecretLen)
	}
	if f.Kind == engines.KindJSON {
		var obj map[string]any
		if json.Unmarshal([]byte(in), &obj) != nil || obj == nil {
			return "", invalidf("%s 必须是一个 JSON 对象", f.Key)
		}
	}
	if e.ID == engines.Spanner || e.ID == engines.BigQuery {
		// 只认服务账号密钥:别的凭据类型会让网关读本机文件、访问任意地址(gateway.CheckGoogleServiceAccount)
		if err := gateway.CheckGoogleServiceAccount(in); err != nil {
			return "", asInputError(err)
		}
	}
	return crypto.EncryptSecret(in)
}
