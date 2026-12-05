package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// openaiProvider 调 OpenAI 兼容的 /chat/completions(DeepSeek、通义千问、vLLM、Ollama 等都实现了它)。
//
// 只用各家都支持的那部分:json_object 模式(不是 json_schema —— 很多兼容实现不认),schema 写进
// system 提示词。回包只保证是 JSON,是否符合 schema 由调用方校验。
type openaiProvider struct {
	http    *http.Client
	baseURL string
	model   string
	apiKey  string
}

func newOpenAI(c Config) *openaiProvider {
	return &openaiProvider{http: c.HTTPClient, baseURL: c.BaseURL, model: c.Model, apiKey: c.APIKey}
}

func (p *openaiProvider) Name() string  { return ProviderOpenAI }
func (p *openaiProvider) Model() string { return p.model }

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model          string            `json:"model"`
	Messages       []chatMessage     `json:"messages"`
	ResponseFormat map[string]string `json:"response_format"`
	MaxTokens      int64             `json:"max_tokens,omitempty"`
}

type chatResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Content string `json:"content"`
			Refusal string `json:"refusal"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (p *openaiProvider) Complete(ctx context.Context, req Request) (*Result, error) {
	schema, err := json.Marshal(req.Schema)
	if err != nil {
		return nil, err
	}
	system := req.System + "\n\n只输出一个 JSON 对象,不要任何其他文字,不要代码块标记。它必须符合这个 JSON Schema:\n" + string(schema)
	body, _ := json.Marshal(chatRequest{
		Model:          p.model,
		Messages:       []chatMessage{{Role: "system", Content: system}, {Role: "user", Content: req.User}},
		ResponseFormat: map[string]string{"type": "json_object"},
		MaxTokens:      req.MaxTokens,
	})
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("Authorization", "Bearer "+p.apiKey)
	res, err := p.http.Do(hr)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	var cr chatResponse
	if res.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(raw))
		if json.Unmarshal(raw, &cr) == nil && cr.Error != nil && cr.Error.Message != "" {
			msg = cr.Error.Message
		}
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return nil, fmt.Errorf("ai: %s returned HTTP %d: %s", p.baseURL, res.StatusCode, msg)
	}
	if err := json.Unmarshal(raw, &cr); err != nil || len(cr.Choices) == 0 {
		return nil, ErrBadOutput
	}
	ch := cr.Choices[0]
	switch {
	case ch.FinishReason == "content_filter" || ch.Message.Refusal != "":
		return nil, ErrRefused
	case ch.FinishReason == "length":
		return nil, ErrBadOutput
	}
	out := []byte(stripFence(ch.Message.Content))
	if !json.Valid(out) {
		return nil, ErrBadOutput
	}
	model := cr.Model
	if model == "" {
		model = p.model
	}
	return &Result{JSON: out, Model: model, InputTokens: cr.Usage.PromptTokens, OutputTokens: cr.Usage.CompletionTokens}, nil
}

// stripFence 去掉有的模型无视要求、照样包上的 ```json ... ``` 代码块标记。
func stripFence(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		s = strings.TrimPrefix(s, "```")
		s = strings.TrimPrefix(s, "json")
		s = strings.TrimSuffix(strings.TrimSpace(s), "```")
	}
	return strings.TrimSpace(s)
}
