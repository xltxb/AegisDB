package dto

import (
	"aegisdb/internal/model"
	"aegisdb/internal/review"
)

// ---- 数据库规范审查 (SQL review) ----

// ReviewRuleReq creates or edits one rule. Code/Category/Dialect are only read
// when creating (or when editing a custom rule) — a builtin rule's identity is
// what binds it to its checker.
type ReviewRuleReq struct {
	Code      string `json:"code"`
	Name      string `json:"name"`
	Dialect   string `json:"dialect"`
	Category  string `json:"category"`
	Level     string `json:"level"`
	Enabled   bool   `json:"enabled"`
	Params    string `json:"params"`
	Message   string `json:"message"`
	SortOrder int    `json:"sortOrder"`
	// 规范出处。用指针:缺席 = 不改(内置规则的出处不该被一次改级别顺手清空),
	// 显式传空串 = 标为"平台内置,规范未覆盖"。
	Spec    *string `json:"spec,omitempty"`
	SpecRef *string `json:"specRef,omitempty"`
}

// ReviewCheckReq asks for a review. ConnectionID wins over Dialect when both are
// present: the target instance decides which rules can possibly apply.
type ReviewCheckReq struct {
	ConnectionID int64  `json:"connectionId"`
	Dialect      string `json:"dialect"`
	SQL          string `json:"sql" binding:"required"`
	ChangeType   string `json:"changeType"` // dml|ddl;空 = 只查 DML/DDL 是否同单
	// AI:附带 AI 的审查意见(设置里开了 AI 辅助审查才生效,ADR 0025)
	AI bool `json:"ai"`
}

type ReviewCheckResp struct {
	Instance string        `json:"instance"`
	Result   review.Result `json:"result"`
	// AI:请求了 AI 意见时才有,说明这次 AI 有没有跑、跑出几条;没跑成时 error 说原因。
	// AI 的意见并在 result 里(code 以 ai.review. 开头),只到 warn / info,不影响 passed。
	AI *AIReviewStatus `json:"ai,omitempty"`
}

// AIReviewStatus 是一次 AI 辅助审查的结果概要。
type AIReviewStatus struct {
	Ran      bool   `json:"ran"`
	Model    string `json:"model,omitempty"`
	Findings int    `json:"findings"`
	Error    string `json:"error,omitempty"`
	// ErrorRef:Error 的机器可读身份(apiMsg),界面按读者语言显示
	ErrorRef *model.RuleRef `json:"errorRef,omitempty"`
}

// ReviewCatalogResp is the vocabulary the console renders its pickers from.
type ReviewCatalogResp struct {
	Dialects   []string `json:"dialects"`
	Categories []string `json:"categories"`
	Levels     []string `json:"levels"`
	// Specs:规范分级的展示顺序。空字符串(平台内置)不在其中 —— 它是"没有分级",
	// 不是第四级。
	Specs      []string `json:"specs"`
	// Params:每条有可调参数的规则的参数说明(键、类型、默认值、按方言的默认值)。
	// 不在其中的规则没有参数;自定义正则规则的参数在 "_regex" 下。
	Params map[string][]review.ParamSpec `json:"params"`
	// AIReview:设置里开了 AI 辅助审查,审查页据此显示"附带 AI 意见"的开关。
	AIReview bool `json:"aiReview"`
}

// ---- 发布流程 (CI/CD) ----

type PipelineStageReq struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	Config    string `json:"config"`
	OnFailure string `json:"onFailure"`
}

type PipelineReq struct {
	Name        string             `json:"name"`
	Description string             `json:"description"`
	TierCode    string             `json:"tierCode"`
	Enabled     bool               `json:"enabled"`
	IsDefault   bool               `json:"isDefault"`
	Stages      []PipelineStageReq `json:"stages"`
}

// PipelineDetail is a template together with its ordered stages — the two are
// never useful apart, so they travel as one.
type PipelineDetail struct {
	model.Pipeline
	Stages []model.PipelineStage `json:"stages"`
}

// ReleaseReq submits a change for release.
type ReleaseReq struct {
	Title          string `json:"title"`
	PipelineID     int64  `json:"pipelineId"` // 0 = the default flow for the target's tier
	ConnectionID   int64  `json:"connectionId" binding:"required"`
	Database       string `json:"database"`
	SQL            string `json:"sql"`
	ChangeType     string `json:"changeType"` // dml|ddl;空 = 由内容推断
	ScriptUploadID int64  `json:"scriptUploadId"`
	Reason         string `json:"reason"`
	MfaCode        string `json:"mfaCode"`
}

// ReleaseView is one run with the stages the pipeline view draws.
type ReleaseView struct {
	model.Release
	Stages []model.ReleaseStage `json:"stages"`
	// SQLOmitted:调用方要求不带脚本(轮询,见 GetReleaseDetail),SQL 是故意留空的,不是脚本为空。
	SQLOmitted bool `json:"sqlOmitted,omitempty"`
}

type ReleasePage struct {
	Items    []ReleaseView `json:"items"`
	Total    int64         `json:"total"`
	Page     int           `json:"page"`
	PageSize int           `json:"pageSize"`
	// Envs 是环境筛选的选项:当前范围和项目下的发布单落过的环境,不随环境 / 单号收窄。
	Envs []string `json:"envs"`
}
