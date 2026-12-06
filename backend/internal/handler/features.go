package handler

import (
	"github.com/gin-gonic/gin"

	"aegisdb/internal/engines"
	"aegisdb/internal/middleware"
	"aegisdb/pkg/resp"
)

// NeedFeature 挂在 /connections/:id/… 路由上:连接的引擎不支持 f 就以
// resp.CodeEngineUnsupported 拒绝(功能矩阵,ADR 0028)。
func (h *Handler) NeedFeature(f engines.Feature) gin.HandlerFunc {
	return func(c *gin.Context) {
		if err := h.Svc.ConnFeature(middleware.CurrentUser(c), pathID(c), f); err != nil {
			resp.AbortErr(c, resp.CodeEngineUnsupported, err)
			return
		}
		c.Next()
	}
}
