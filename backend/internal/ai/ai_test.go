package ai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSanitize_StripsDataKeepsStructure(t *testing.T) {
	cases := []struct {
		engine, in, want string
	}{
		{"MySQL", "UPDATE users SET phone = '13800138000' WHERE id = 42", "UPDATE users SET phone = '?' WHERE id = 42"},
		{"MySQL", "DELETE FROM t WHERE id_card = 110101199001011234", "DELETE FROM t WHERE id_card = ?"},
		{"MySQL", `SELECT * FROM t WHERE name = "张三" AND amt > 99.95`, "SELECT * FROM t WHERE name = '?' AND amt > ?"},
		{"MySQL", "SELECT 'it''s', 'a\\'b' FROM t1", "SELECT '?', '?' FROM t1"},
		{"MySQL", "ALTER TABLE t2 MODIFY c VARCHAR(255) -- 手机号 13800138000\n", "ALTER TABLE t2 MODIFY c VARCHAR(255)"},
		{"MySQL", "SELECT /* 客户: 张三 */ col2 FROM `order_2024` # 备注 13800138000", "SELECT   col2 FROM `order_2024`"},
		{"MySQL", "SELECT /*+ MAX_EXECUTION_TIME(1000) */ * FROM t WHERE k = 0xDEADBEEF", "SELECT /*+ MAX_EXECUTION_TIME(1000) */ * FROM t WHERE k = ?"},
		{"MySQL", "/*!40101 SET NAMES 'utf8mb4' */", "/*!? SET NAMES '?' */"},
		{"PostgreSQL", `UPDATE "Users" SET note = 'x' WHERE "Id" = 123456`, `UPDATE "Users" SET note = '?' WHERE "Id" = ?`},
		{"PostgreSQL", "CREATE FUNCTION f() RETURNS int AS $body$ SELECT 13800138000 $body$ LANGUAGE sql", "CREATE FUNCTION f() RETURNS int AS '?' LANGUAGE sql"},
		{"PostgreSQL", "SELECT * FROM t WHERE a = $1 LIMIT 100", "SELECT * FROM t WHERE a = $1 LIMIT 100"},
		{"Oracle", "UPDATE emp SET note = q'[it's 张三]' WHERE empno = 7839", "UPDATE emp SET note = '?' WHERE empno = 7839"},
		{"Oracle", "INSERT INTO t VALUES (N'名字', 1e10)", "INSERT INTO t VALUES (N'?', ?)"},
		// 引擎按目录(internal/engines)认:PolarDB(PostgreSQL 版)的双引号是标识符,Aurora 的 # 是注释。
		{"PolarDB for PostgreSQL", `UPDATE "Users" SET note = 'x' WHERE "Id" = 123456`, `UPDATE "Users" SET note = '?' WHERE "Id" = ?`},
		{"Aurora MySQL", "SELECT col FROM t # 13800138000", "SELECT col FROM t"},
	}
	for _, c := range cases {
		if got := Sanitize(c.engine, c.in); got != c.want {
			t.Errorf("%s %q:\n got %q\nwant %q", c.engine, c.in, got, c.want)
		}
	}
}

// 不管什么写法,常见的个人信息都不能出现在发出去的文本里。
func TestSanitize_NoPersonalDataLeaks(t *testing.T) {
	secrets := []string{"13800138000", "110101199001011234", "6222020200112233445", "张三", "zhangsan@example.com", "8888.88"}
	inputs := []string{
		"UPDATE u SET phone='13800138000', id_card=\"110101199001011234\" WHERE name='张三'",
		"INSERT INTO pay(card, amount, mail) VALUES (6222020200112233445, 8888.88, 'zhangsan@example.com')",
		"SELECT * FROM u WHERE phone IN (13800138000) -- 张三",
		"DELETE FROM u WHERE mail = 'zhangsan@example.com' /* 110101199001011234 */",
	}
	for _, engine := range []string{"MySQL", "PostgreSQL", "Oracle", "TiDB"} {
		for _, in := range inputs {
			out := Sanitize(engine, in)
			for _, s := range secrets {
				if strings.Contains(out, s) {
					t.Errorf("%s: %q 抹完之后仍含 %q: %q", engine, in, s, out)
				}
			}
		}
	}
}

// ClickHouse:'…' 里的 \' 不结束字符串,$tag$…$tag$ 是字符串,`# ` 是注释 —— 三处都不能把值漏出去(#243)。
func TestSanitize_ClickHouse(t *testing.T) {
	for _, in := range []string{
		`SELECT * FROM u WHERE name = 'x\' , 张三 , \'' AND 1`,
		"SELECT * FROM u WHERE phone = $$13800138000$$",
		"SELECT * FROM u WHERE phone = $p$13800138000$p$ AND 1",
		"SELECT 1 # 张三",
	} {
		out := Sanitize("ClickHouse", in)
		for _, s := range []string{"张三", "13800138000"} {
			if strings.Contains(out, s) {
				t.Errorf("%q 抹完之后仍含 %q: %q", in, s, out)
			}
		}
	}
	if out := Sanitize("ClickHouse", "SELECT a$b FROM `t` WHERE x = 1"); !strings.Contains(out, "a$b") || !strings.Contains(out, "`t`") {
		t.Errorf("标识符应原样保留: %q", out)
	}
}

func TestSanitize_Snowflake(t *testing.T) {
	for _, in := range []string{
		`SELECT * FROM u WHERE name = 'x\' , 张三 , \'' AND 1`,
		"SELECT * FROM u WHERE phone = $$13800138000$$",
		"SELECT 1 // 张三",
		"SELECT 1 -- 张三",
	} {
		out := Sanitize("Snowflake", in)
		for _, s := range []string{"张三", "13800138000"} {
			if strings.Contains(out, s) {
				t.Errorf("%q 抹完之后仍含 %q: %q", in, s, out)
			}
		}
	}
	if out := Sanitize("Snowflake", `SELECT a$b FROM "T" WHERE x = 1`); !strings.Contains(out, "a$b") || !strings.Contains(out, `"T"`) {
		t.Errorf("标识符应原样保留: %q", out)
	}
}

func TestCheckDial_BlocksMetadataAllowsPrivate(t *testing.T) {
	for _, a := range []string{"169.254.169.254:80", "[fe80::1]:443", "0.0.0.0:80", "[64:ff9b::a9fe:a9fe]:80"} {
		if checkDial(a) == nil {
			t.Errorf("%s 应被拒", a)
		}
	}
	for _, a := range []string{"10.0.0.5:8000", "127.0.0.1:11434", "192.168.1.2:443", "[::1]:80"} {
		if err := checkDial(a); err != nil {
			t.Errorf("%s 应放行(自建模型常在内网): %v", a, err)
		}
	}
}

var okSchema = map[string]any{
	"type": "object", "additionalProperties": false, "required": []string{"ok"},
	"properties": map[string]any{"ok": map[string]any{"type": "boolean"}},
}

func TestAnthropic_SendsStructuredOutputAndFallbacks(t *testing.T) {
	var got struct {
		path, key, beta string
		body            map[string]any
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path, got.key, got.beta = r.URL.Path, r.Header.Get("X-Api-Key")+r.Header.Get("Authorization"), r.Header.Get("Anthropic-Beta")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got.body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5",
			"content":[{"type":"text","text":"{\"ok\":true}"}],"stop_reason":"end_turn",
			"usage":{"input_tokens":12,"output_tokens":3}}`)
	}))
	defer srv.Close()
	p, err := New(Config{Provider: ProviderAnthropic, BaseURL: srv.URL, APIKey: "sk-test", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.Complete(context.Background(), Request{System: "sys", User: "hi", Schema: okSchema, Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	if string(res.JSON) != `{"ok":true}` || res.InputTokens != 12 || res.Model != "claude-opus-5-5" {
		t.Fatalf("回答解析不对: %+v", res)
	}
	if got.path != "/v1/messages" || !strings.Contains(got.key, "sk-test") || !strings.Contains(got.beta, "server-side-fallback-2026-07-01") {
		t.Fatalf("请求不对: path=%s key=%s beta=%s", got.path, got.key, got.beta)
	}
	oc, _ := got.body["output_config"].(map[string]any)
	format, _ := oc["format"].(map[string]any)
	if format["type"] != "json_schema" || format["schema"] == nil || oc["effort"] != "low" || got.body["fallbacks"] != "default" {
		t.Fatalf("应带结构化输出、effort 与拒答回退: %v", got.body)
	}
	if got.body["model"] != DefaultModel {
		t.Fatalf("默认模型应为 %s: %v", DefaultModel, got.body["model"])
	}
}

func TestAnthropic_RefusalAndTruncation(t *testing.T) {
	for reason, want := range map[string]error{"refusal": ErrRefused, "max_tokens": ErrBadOutput} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"m","type":"message","role":"assistant","model":"claude-opus-5-5",
				"content":[{"type":"text","text":"{\"ok\""}],"stop_reason":"`+reason+`","usage":{"input_tokens":1,"output_tokens":1}}`)
		}))
		p, _ := New(Config{BaseURL: srv.URL, APIKey: "k"})
		_, err := p.Complete(context.Background(), Request{Schema: okSchema})
		srv.Close()
		if !errors.Is(err, want) {
			t.Errorf("%s: 应得 %v,实际 %v", reason, want, err)
		}
	}
}

func TestAnthropic_OlderModelGetsNoEffortOrFallbacks(t *testing.T) {
	var body map[string]any
	var beta string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		beta = r.Header.Get("Anthropic-Beta")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"m","type":"message","role":"assistant","model":"claude-haiku-4-5","content":[{"type":"text","text":"{}"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer srv.Close()
	p, _ := New(Config{BaseURL: srv.URL, APIKey: "k", Model: "claude-haiku-4-5"})
	if _, err := p.Complete(context.Background(), Request{Schema: okSchema, Effort: "low"}); err != nil {
		t.Fatal(err)
	}
	oc, _ := body["output_config"].(map[string]any)
	if _, has := oc["effort"]; has || body["fallbacks"] != nil || strings.Contains(beta, "fallback") {
		t.Fatalf("老模型不该带 effort / fallbacks: %v beta=%s", body, beta)
	}
}

func TestOpenAI_JSONModeAndSchemaInPrompt(t *testing.T) {
	var auth string
	var req chatRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		auth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&req)
		io.WriteString(w, "{\"model\":\"deepseek-chat\",\"choices\":[{\"finish_reason\":\"stop\",\"message\":{\"content\":\"```json\\n{\\\"ok\\\": true}\\n```\"}}],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":4}}")
	}))
	defer srv.Close()
	p, err := New(Config{Provider: ProviderOpenAI, BaseURL: srv.URL + "/v1/", Model: "deepseek-chat", APIKey: "sk-ds"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.Complete(context.Background(), Request{System: "sys", User: "u", Schema: okSchema})
	if err != nil {
		t.Fatal(err)
	}
	if string(res.JSON) != `{"ok": true}` || res.OutputTokens != 4 {
		t.Fatalf("应去掉代码块标记并带回用量: %+v", res)
	}
	if auth != "Bearer sk-ds" || req.ResponseFormat["type"] != "json_object" || !strings.Contains(req.Messages[0].Content, `"additionalProperties":false`) {
		t.Fatalf("请求不对: auth=%s req=%+v", auth, req)
	}
}

func TestOpenAI_ErrorsAreReadable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":{"message":"Invalid API key"}}`)
	}))
	defer srv.Close()
	p, _ := New(Config{Provider: ProviderOpenAI, BaseURL: srv.URL, Model: "m", APIKey: "bad"})
	_, err := p.Complete(context.Background(), Request{Schema: okSchema})
	if err == nil || !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "Invalid API key") {
		t.Fatalf("应带上状态码和对方的错误信息: %v", err)
	}
	for _, fr := range []string{"content_filter", "length"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"choices":[{"finish_reason":"`+fr+`","message":{"content":"{}"}}]}`)
		}))
		p, _ := New(Config{Provider: ProviderOpenAI, BaseURL: srv.URL, Model: "m", APIKey: "k"})
		_, err := p.Complete(context.Background(), Request{Schema: okSchema})
		srv.Close()
		if !errors.Is(err, ErrRefused) && !errors.Is(err, ErrBadOutput) {
			t.Errorf("%s 应报拒答或格式不对: %v", fr, err)
		}
	}
}

func TestNew_RequiresWhatEachProviderNeeds(t *testing.T) {
	for _, c := range []Config{
		{Provider: ProviderAnthropic},
		{Provider: ProviderOpenAI, APIKey: "k", Model: "m"},
		{Provider: ProviderOpenAI, APIKey: "k", BaseURL: "http://x"},
	} {
		if _, err := New(c); !errors.Is(err, ErrNotConfigured) {
			t.Errorf("%+v 应报未配置: %v", c, err)
		}
	}
	if _, err := New(Config{Provider: "gemini", APIKey: "k"}); err == nil {
		t.Error("不认识的提供方应报错")
	}
}

func TestCache_ExpiresAndEvicts(t *testing.T) {
	c := NewCache[int](2, time.Minute)
	now := time.Now()
	c.now = func() time.Time { return now }
	c.Put("a", 1)
	c.Put("b", 2)
	c.Put("c", 3)
	if _, ok := c.Get("a"); ok {
		t.Error("超过条数上限,最旧的应被淘汰")
	}
	if v, ok := c.Get("c"); !ok || v != 3 {
		t.Error("新放进去的应取得到")
	}
	now = now.Add(2 * time.Minute)
	if _, ok := c.Get("c"); ok {
		t.Error("过期的不应再取到")
	}
}
