package gateway

import (
	"encoding/base64"
	"testing"
)

// ES 脚本识别补全(#428):wrapper 查询、键名里带 script 的参数、经 source 参数传进来的请求体,判定都要看得到。
func TestES_ScriptHiddenForms(t *testing.T) {
	inner := base64.StdEncoding.EncodeToString([]byte(`{"script":{"script":{"source":"doc['n'].value == 2"}}}`))
	wrapper := `GET /pa/_search
{"query":{"wrapper":{"query":"` + inner + `"}}}`
	termsSet := `GET /pa/_search
{"query":{"terms_set":{"tags":{"terms":["a"],"minimum_should_match_script":{"source":"1"}}}}}`
	for _, q := range []string{wrapper, termsSet} {
		if h := ElasticsearchHighRisk(q); h == "" {
			t.Errorf("应判为高危: %s", q)
		}
	}
	// 发布备份点:同样的写法不放行
	bk := `POST /_reindex
{"source":{"index":"a","query":{"wrapper":{"query":"` + inner + `"}}},"dest":{"index":"b"}}`
	if _, err := NonSQLBackupCheck("Elasticsearch", bk); err == nil {
		t.Error("备份点里的 wrapper 查询应被拒")
	}
	// 请求体经 source 参数传进来:不收
	for _, q := range []string{
		`GET /pa/_search?source={"script_fields":{"x":{"script":{"source":"1"}}}}&source_content_type=application/json`,
		`POST /pa/_update_by_query?source_content_type=application/json`,
	} {
		if _, err := esParse(q); err == nil {
			t.Errorf("source 参数应被拒: %s", q)
		}
	}
	// 普通查询照常
	if h := ElasticsearchHighRisk("GET /pa/_search\n{\"query\":{\"term\":{\"k\":1}}}"); h != "" {
		t.Errorf("普通查询不该是高危: %s", h)
	}
}
