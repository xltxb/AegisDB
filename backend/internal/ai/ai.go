// Package ai 是网关调用大模型的唯一出口(.scratch/ai-assist,ADR 0025)。
//
// 这里只管"怎么问、怎么拿回一份合格式的 JSON":问什么(提示词)、拿回来怎么用(加严判定、
// 追加审查发现)在 service 层。两个提供方:
//
//   - anthropic:Claude,官方 Go SDK,结构化输出由服务端按 JSON Schema 约束。
//   - openai:OpenAI 兼容接口(DeepSeek、通义千问、内网自建等),json_object 模式,schema 写进提示词,
//     回包由调用方再校验 —— 这类接口不保证遵守 schema。
//
// 发出去的内容必须先过 Sanitize(见 sanitize.go):字面量一律抹掉,不发数据值。
package ai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// 提供方名字,也是设置 ai.provider 的取值。
const (
	ProviderAnthropic = "anthropic"
	ProviderOpenAI    = "openai"
)

// DefaultModel 是 anthropic 的默认模型。openai 兼容接口没有通用默认值,必须配置。
const DefaultModel = "claude-opus-5-5"

// Config 是一个提供方的连接参数。
type Config struct {
	Provider string
	BaseURL  string // anthropic 可空(官方地址);openai 必填,形如 https://api.deepseek.com/v1
	Model    string
	APIKey   string
	Timeout  time.Duration // 单次调用的总时长上限(含重试)
	// HTTPClient 留给测试;为空时用 NewHTTPClient 的出站客户端。
	HTTPClient *http.Client
}

// Request 是一次问答:system 定角色与规矩,user 是这次的材料;Schema 是回答必须满足的 JSON Schema
// (顶层 object,所有 object 都要 additionalProperties: false)。
type Request struct {
	System    string
	User      string
	Schema    map[string]any
	MaxTokens int64
	// Effort 只对支持的 Claude 模型生效(low / medium / high);空 = 模型默认。
	Effort string
}

// Result 是模型的回答:JSON 原文与用量。
type Result struct {
	JSON         []byte
	Model        string
	InputTokens  int64
	OutputTokens int64
}

// Provider 是一个已配置好的模型提供方。并发安全。
type Provider interface {
	Name() string
	Model() string
	Complete(ctx context.Context, req Request) (*Result, error)
}

var (
	// ErrNotConfigured:必填项没配(密钥、模型、openai 的地址)。
	ErrNotConfigured = errors.New("ai: provider is not configured")
	// ErrRefused:模型出于安全策略拒答(Claude 的 stop_reason = refusal,或兼容接口的 content_filter)。
	ErrRefused = errors.New("ai: the model declined to answer")
	// ErrBadOutput:回答不是合格的 JSON,或者被 max_tokens 截断。
	ErrBadOutput = errors.New("ai: the model's answer is not the expected JSON")
)

// New 按配置建一个提供方。
func New(c Config) (Provider, error) {
	c.Provider = strings.TrimSpace(c.Provider)
	c.BaseURL = strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	c.Model = strings.TrimSpace(c.Model)
	c.APIKey = strings.TrimSpace(c.APIKey)
	if c.Timeout <= 0 {
		c.Timeout = 15 * time.Second
	}
	if c.HTTPClient == nil {
		c.HTTPClient = NewHTTPClient(c.Timeout)
	}
	switch c.Provider {
	case "", ProviderAnthropic:
		if c.Model == "" {
			c.Model = DefaultModel
		}
		if c.APIKey == "" {
			return nil, ErrNotConfigured
		}
		return newAnthropic(c), nil
	case ProviderOpenAI:
		if c.BaseURL == "" || c.Model == "" || c.APIKey == "" {
			return nil, ErrNotConfigured
		}
		return newOpenAI(c), nil
	}
	return nil, fmt.Errorf("ai: unknown provider %q", c.Provider)
}
