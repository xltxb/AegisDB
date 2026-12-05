package ai

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/anthropics/anthropic-sdk-go/v2/shared/constant"
)

// AnthropicBaseURL 是 Claude API 的官方地址。
const AnthropicBaseURL = "https://api.anthropic.com"

// anthropicProvider 走官方 Go SDK 的 Beta 消息接口:服务端拒答回退(fallbacks)只在 Beta 上有。
type anthropicProvider struct {
	client anthropic.Client
	model  string
}

func newAnthropic(c Config) *anthropicProvider {
	opts := []option.RequestOption{
		option.WithAPIKey(c.APIKey),
		option.WithHTTPClient(c.HTTPClient),
		option.WithRequestTimeout(c.Timeout),
		// SDK 默认重试 2 次;判定在终端的提交路径上,一次重试足够,再多只是让人干等。
		option.WithMaxRetries(1),
	}
	// 地址留空就用官方地址,而不是让 SDK 去读进程环境里的 ANTHROPIC_BASE_URL:请求发到哪里、带着密钥,
	// 只该由管理员在设置里决定。
	base := c.BaseURL
	if base == "" {
		base = AnthropicBaseURL
	}
	opts = append(opts, option.WithBaseURL(base))
	return &anthropicProvider{client: anthropic.NewClient(opts...), model: c.Model}
}

func (p *anthropicProvider) Name() string  { return ProviderAnthropic }
func (p *anthropicProvider) Model() string { return p.model }

// fallbackModels:支持服务端拒答回退的模型。安全分类器偶尔会误拒一条普通的 SQL 审查请求,
// 开了回退,同一次调用里换一个模型重答,而不是让这一次判定落空。
var fallbackModels = map[string]bool{
	"claude-opus-5-5": true, "claude-opus-5": true, "claude-sonnet-5-5": true,
	"claude-fable-5-1": true, "claude-fable-5-2": true,
}

// effortModels:接受 output_config.effort 的模型前缀。老模型带上它会被拒。
var effortModels = []string{
	"claude-opus-5", "claude-fable-5", "claude-mythos-5", "claude-sonnet-5", "claude-haiku-5",
	"claude-opus-4-8", "claude-opus-4-7", "claude-opus-4-6", "claude-sonnet-4-6",
}

func supportsEffort(model string) bool {
	for _, p := range effortModels {
		if strings.HasPrefix(model, p) {
			return true
		}
	}
	return false
}

func (p *anthropicProvider) Complete(ctx context.Context, req Request) (*Result, error) {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 4096
	}
	params := anthropic.BetaMessageNewParams{
		Model:     anthropic.Model(p.model),
		MaxTokens: maxTokens,
		System:    []anthropic.BetaTextBlockParam{{Text: req.System}},
		Messages:  []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(req.User))},
		OutputConfig: anthropic.BetaOutputConfigParam{
			Format: anthropic.BetaJSONOutputFormatParam{Schema: req.Schema},
		},
	}
	if req.Effort != "" && supportsEffort(p.model) {
		params.OutputConfig.Effort = anthropic.BetaOutputConfigEffort(req.Effort)
	}
	if fallbackModels[p.model] {
		params.Betas = []anthropic.AnthropicBeta{"server-side-fallback-2026-07-01"}
		params.Fallbacks = anthropic.BetaFallbacksParamUnion{OfDefault: constant.ValueOf[constant.Default]()}
	}
	msg, err := p.client.Beta.Messages.New(ctx, params)
	if err != nil {
		return nil, err
	}
	switch msg.StopReason {
	case "refusal":
		return nil, ErrRefused
	case "max_tokens":
		return nil, ErrBadOutput
	}
	var b strings.Builder
	for _, block := range msg.Content {
		if t, ok := block.AsAny().(anthropic.BetaTextBlock); ok {
			b.WriteString(t.Text)
		}
	}
	out := []byte(strings.TrimSpace(b.String()))
	if !json.Valid(out) {
		return nil, ErrBadOutput
	}
	return &Result{JSON: out, Model: string(msg.Model), InputTokens: msg.Usage.InputTokens, OutputTokens: msg.Usage.OutputTokens}, nil
}
