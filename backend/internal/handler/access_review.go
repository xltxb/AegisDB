package handler

import (
	"time"

	"github.com/gin-gonic/gin"

	"aegisdb/internal/middleware"
	"aegisdb/pkg/resp"
)

// AccessReview godoc
// @Summary 权限复核:每个人的角色、单独设的实例标签、临时角色、查询授权与最近登录 / 执行
// @Router  /access-review [get]
func (h *Handler) AccessReview(c *gin.Context) {
	d, err := h.Svc.AccessReview(time.Now())
	if err != nil {
		resp.FailErr(c, resp.CodeInternalError, err)
		return
	}
	resp.OK(c, d)
}

// ExportAccessReview godoc
// @Summary 导出权限复核 CSV(记审计)
// @Router  /access-review/export [get]
func (h *Handler) ExportAccessReview(c *gin.Context) {
	b, err := h.Svc.AccessReviewCSV(middleware.CurrentUser(c), c.Query("lang") == "en")
	if err != nil {
		resp.FailErr(c, resp.CodeInternalError, err)
		return
	}
	name := "access-review-" + time.Now().Format("20060102") + ".csv"
	c.Header("Content-Disposition", `attachment; filename="`+name+`"`)
	c.Data(200, "text/csv; charset=utf-8", b)
}
