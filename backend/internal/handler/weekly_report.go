package handler

import (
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
