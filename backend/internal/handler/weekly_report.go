package handler

import (
	"time"

	"github.com/gin-gonic/gin"

	"aegisdb/internal/middleware"
	"aegisdb/pkg/resp"
)

// GenerateWeeklyReport godoc
// @Summary 手动生成(或重新生成)某一周的慢查询与风险语句周报,覆盖那一周已有的一份
// @Router  /weekly-reports/generate [post]
func (h *Handler) GenerateWeeklyReport(c *gin.Context) {
	var req struct {
		Week   string `json:"week"`   // 这一周里任意一天,YYYY-MM-DD
		Notify bool   `json:"notify"` // 生成后推送到聊天渠道与 webhook
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Week == "" {
		resp.Fail(c, resp.CodeBadRequest, "week 必填(YYYY-MM-DD)")
		return
	}
	rep, err := h.Svc.RegenerateWeeklyReport(middleware.CurrentUser(c), req.Week, req.Notify)
	if err != nil {
		resp.FailErr(c, resp.CodeBadRequest, err)
		return
	}
	resp.OK(c, rep)
}

// ListWeeklyReports godoc
// @Summary 周报列表:已有的周、定时设置、能不能手动生成
// @Router  /weekly-reports [get]
func (h *Handler) ListWeeklyReports(c *gin.Context) {
	u := middleware.CurrentUser(c)
	weeks, err := h.Svc.WeeklyReportWeeks()
	if err != nil {
		resp.FailErr(c, resp.CodeInternalError, err)
		return
	}
	resp.OK(c, gin.H{"items": weeks, "schedule": h.Svc.WeeklyScheduleInfo(), "canGenerate": h.Svc.IsAdmin(u),
		"full": h.Svc.WeeklyFullView(u, middleware.AdminIPAllowed(h.Repo, c))})
}

// GetWeeklyReport godoc
// @Summary 某一周的周报;管理员与审计员看全部实例,其他人只看自己能访问的实例
// @Router  /weekly-reports/{week} [get]
func (h *Handler) GetWeeklyReport(c *gin.Context) {
	d, err := time.ParseInLocation("2006-01-02", c.Param("week"), time.Local)
	if err != nil {
		resp.Fail(c, resp.CodeBadRequest, "week 应为 YYYY-MM-DD")
		return
	}
	v, found, err := h.Svc.WeeklyReportFor(middleware.CurrentUser(c), d, middleware.AdminIPAllowed(h.Repo, c))
	if err != nil {
		resp.FailErr(c, resp.CodeInternalError, err)
		return
	}
	if !found {
		resp.Fail(c, resp.CodeNotFound, "这一周还没有周报")
		return
	}
	resp.OK(c, v)
}
