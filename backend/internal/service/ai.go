package service

// AI 辅助(.scratch/ai-assist,ADR 0025):读设置、建提供方、测试连接。
// 判定加严在 ai_risk.go,审查辅助在 ai_review.go。

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"aegisdb/internal/ai"
	"aegisdb/internal/apimsg"
	"aegisdb/internal/dto"
	"aegisdb/internal/model"
	"aegisdb/pkg/crypto"
)

// 设置键。没有种子数据:读不到就用这里的默认值(和 SSO 一样),老库升级上来什么都不用做。
const (
	SettingAIEnabled      = "ai.enabled"
	SettingAIProvider     = "ai.provider"
	SettingAIBaseURL      = "ai.baseUrl"
	SettingAIModel        = "ai.model"
	SettingAIAPIKey       = "ai.apiKey" // 加密存储(handler 的 encryptedSettingKeys)
	SettingAITimeoutSec   = "ai.timeoutSec"
	SettingAIRiskJudge    = "ai.riskJudge"
	SettingAIRiskTiers    = "ai.riskTiers"
	SettingAIReviewAssist = "ai.reviewAssist"
)

const (
	DefaultAITimeoutSec = 15
	DefaultAIRiskTiers  = "prod"
)

// AISettings 是当前生效的 AI 设置。
type AISettings struct {
	Enabled      bool
	Provider     string
	BaseURL      string
	Model        string
	APIKey       string
	Timeout      time.Duration
	RiskJudge    bool
	RiskTiers    []string
	ReviewAssist bool
}

// aiState 挂在 Services 上:建好的提供方(设置不变就复用)与判定结论的缓存。
type aiState struct {
	mu   sync.Mutex
	fp   string
	p    ai.Provider
	risk *ai.Cache[aiRiskAnswer]
}

// AISettingsNow 读当前的 AI 设置。
func (s *Services) AISettingsNow() AISettings {
	c := AISettings{
		Enabled:      s.settingBool(SettingAIEnabled, false),
		Provider:     strings.TrimSpace(s.settingString(SettingAIProvider, ai.ProviderAnthropic)),
		BaseURL:      strings.TrimSpace(s.settingString(SettingAIBaseURL, "")),
		Model:        strings.TrimSpace(s.settingString(SettingAIModel, "")),
		Timeout:      time.Duration(s.settingInt(SettingAITimeoutSec, DefaultAITimeoutSec)) * time.Second,
		RiskJudge:    s.settingBool(SettingAIRiskJudge, false),
		RiskTiers:    splitList(s.settingString(SettingAIRiskTiers, DefaultAIRiskTiers)),
		ReviewAssist: s.settingBool(SettingAIReviewAssist, false),
	}
	if raw := strings.TrimSpace(s.settingString(SettingAIAPIKey, "")); raw != "" {
		if plain, err := crypto.DecryptSecret(raw); err == nil {
			c.APIKey = plain
		}
	}
	if c.Model == "" && c.Provider != ai.ProviderOpenAI {
		c.Model = ai.DefaultModel
	}
	return c
}

func splitList(s string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '，' || r == '\n' }) {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

func (c AISettings) config() ai.Config {
	return ai.Config{Provider: c.Provider, BaseURL: c.BaseURL, Model: c.Model, APIKey: c.APIKey, Timeout: c.Timeout}
}

// aiProvider 返回按 c 建好的提供方;设置没变就复用同一个(SDK 的客户端带着连接池)。
func (s *Services) aiProvider(c AISettings) (ai.Provider, error) {
	fp := ai.Key(c.Provider, c.BaseURL, c.Model, c.APIKey, c.Timeout.String())
	st := &s.ai
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.p != nil && st.fp == fp {
		return st.p, nil
	}
	p, err := ai.New(c.config())
	if err != nil {
		return nil, err
	}
	st.p, st.fp = p, fp
	// 换了模型或地址,旧回答不再作数
	if st.risk != nil {
		st.risk.Clear()
	}
	return p, nil
}

// CheckAISettings 把这次要存的 ai.* 叠到当前值上,看开关打开时必填项齐不齐。
// 一个开着、却缺了密钥的 AI 不会报错,只会让每一次判定都悄悄落回规则 —— 管理员以为开了,其实没有。
func (s *Services) CheckAISettings(body map[string]any) error {
	touched := false
	for k := range body {
		if strings.HasPrefix(k, "ai.") {
			touched = true
			break
		}
	}
	if !touched {
		return nil
	}
	c := s.AISettingsNow()
	str := func(k string, dst *string) {
		if v, ok := body[k].(string); ok {
			*dst = strings.TrimSpace(v)
		}
	}
	if v, ok := body[SettingAIEnabled].(bool); ok {
		c.Enabled = v
	}
	str(SettingAIProvider, &c.Provider)
	str(SettingAIBaseURL, &c.BaseURL)
	str(SettingAIModel, &c.Model)
	// 密钥:空串 = 不改(界面拿不到已存的值,留空提交),null = 清除
	if v, present := body[SettingAIAPIKey]; present {
		if sv, ok := v.(string); ok && strings.TrimSpace(sv) != "" {
			c.APIKey = strings.TrimSpace(sv)
		} else if v == nil {
			c.APIKey = ""
		}
	}
	if !c.Enabled {
		return nil
	}
	switch {
	case c.APIKey == "":
		return apimsg.Errorf("打开 AI 辅助需要先填写密钥")
	case c.Provider == ai.ProviderOpenAI && (c.BaseURL == "" || c.Model == ""):
		return apimsg.Errorf("OpenAI 兼容接口需要填写地址与模型名")
	}
	return nil
}

// TestAI 用一个极小的请求试一下 AI 设置能不能用。req 里没给的字段用已保存的值 —— 设置页在
// 保存之前就能测;密钥留空表示用已保存的那个(GET /settings 不回显密钥)。
func (s *Services) TestAI(ctx context.Context, u *model.User, req dto.AITestReq) (*dto.AITestResp, error) {
	c := s.AISettingsNow()
	if req.Provider != "" {
		c.Provider = strings.TrimSpace(req.Provider)
	}
	if req.BaseURL != nil {
		c.BaseURL = strings.TrimSpace(*req.BaseURL)
	}
	if req.Model != nil {
		c.Model = strings.TrimSpace(*req.Model)
	}
	if k := strings.TrimSpace(req.APIKey); k != "" {
		c.APIKey = k
	}
	if c.Model == "" && c.Provider != ai.ProviderOpenAI {
		c.Model = ai.DefaultModel
	}
	p, err := ai.New(c.config())
	if err != nil {
		return nil, aiUserError(err)
	}
	start := time.Now()
	res, err := p.Complete(ctx, ai.Request{
		System:    "你是连通性检查。",
		User:      `回答 {"ok": true}`,
		Schema:    map[string]any{"type": "object", "additionalProperties": false, "required": []string{"ok"}, "properties": map[string]any{"ok": map[string]any{"type": "boolean"}}},
		MaxTokens: 1024,
		Effort:    "low",
	})
	s.auditAdminAction(u, "admin.ai.test "+c.Provider+" · "+c.Model)
	if err != nil {
		return nil, aiUserError(err)
	}
	return &dto.AITestResp{OK: true, Provider: p.Name(), Model: res.Model, LatencyMs: time.Since(start).Milliseconds(),
		InputTokens: res.InputTokens, OutputTokens: res.OutputTokens}, nil
}

// aiUserError 把提供方的错误翻成给管理员看的话。对方的原始错误(英文)附在后面:配错地址、
// 密钥失效、模型名不对,这些只有原文说得清。
func aiUserError(err error) error {
	switch {
	case errors.Is(err, ai.ErrNotConfigured):
		return apimsg.Errorf("AI 设置不完整:需要密钥;OpenAI 兼容接口还需要地址与模型名")
	case errors.Is(err, ai.ErrRefused):
		return apimsg.Errorf("模型拒绝回答这次请求")
	case errors.Is(err, ai.ErrBadOutput):
		return apimsg.Errorf("模型的回答不是要求的 JSON 格式")
	case errors.Is(err, context.DeadlineExceeded):
		return apimsg.Errorf("调用模型超时")
	}
	return apimsg.Errorf("调用模型失败:%s", err.Error())
}
