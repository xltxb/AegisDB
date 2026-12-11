package handler

import (
	"errors"

	"github.com/gin-gonic/gin"

	"aegisdb/internal/middleware"
	"aegisdb/internal/service"
	"aegisdb/pkg/resp"
)

// tempRoleErr 把临时角色相关的服务错误映射成响应码。
func tempRoleErr(c *gin.Context, err error) {
	switch {
	case errors.Is(err, service.ErrBadRequest):
		resp.FailErr(c, resp.CodeBadRequest, err)
	case errors.Is(err, service.ErrNotFound):
		resp.Fail(c, resp.CodeNotFound, "角色不存在")
	case errors.Is(err, service.ErrForbidden):
		resp.FailErr(c, resp.CodeForbidden, err)
	default:
		resp.FailErr(c, resp.CodeInternalError, err)
	}
}

// SetRoleRequestable godoc
// @Summary 设置角色能不能被临时申请、每次最长几天(#471)
// @Router  /roles/{id}/requestable [put]
func (h *Handler) SetRoleRequestable(c *gin.Context) {
	var req struct {
		Requestable bool `json:"requestable"`
		MaxDays     int  `json:"maxDays"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.Fail(c, resp.CodeBadRequest, "参数错误")
		return
	}
	if _, err := h.Svc.SetRoleRequestable(middleware.CurrentUser(c), pathID(c), req.Requestable, req.MaxDays); err != nil {
		tempRoleErr(c, err)
		return
	}
	r, _ := h.Svc.RoleDetail(pathID(c))
	resp.OK(c, r)
}
