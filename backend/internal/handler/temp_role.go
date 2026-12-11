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

// RequestableRoles godoc
// @Summary 可申请的临时角色;ownTagsOverride 表示调用者自己设了实例标签,角色带的实例范围对他不起作用
// @Router  /temp-roles/requestable [get]
func (h *Handler) RequestableRoles(c *gin.Context) {
	roles, override, err := h.Svc.RequestableRolesFor(middleware.CurrentUser(c))
	if err != nil {
		tempRoleErr(c, err)
		return
	}
	resp.OK(c, gin.H{"roles": roles, "ownTagsOverride": override, "maxDaysCap": h.Svc.TempRoleMaxDaysCap()})
}

// ApplyTempRole godoc
// @Summary 申请临时加入某个角色;生成一张只有平台管理员能批的审批单
// @Router  /temp-roles/apply [post]
func (h *Handler) ApplyTempRole(c *gin.Context) {
	var req struct {
		RoleID int64  `json:"roleId"`
		Days   int    `json:"days"`
		Reason string `json:"reason"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.RoleID <= 0 {
		resp.Fail(c, resp.CodeBadRequest, "参数错误")
		return
	}
	ap, err := h.Svc.ApplyTempRole(middleware.CurrentUser(c), req.RoleID, req.Days, req.Reason)
	if err != nil {
		tempRoleErr(c, err)
		return
	}
	resp.OK(c, gin.H{"apNo": ap.ApNo, "approvalId": ap.ID, "grantId": ap.TempRoleGrantID})
}

// MyTempRoles godoc
// @Summary 我的临时角色申请与授权
// @Router  /temp-roles/mine [get]
func (h *Handler) MyTempRoles(c *gin.Context) {
	out, err := h.Svc.MyTempRoles(middleware.CurrentUser(c))
	if err != nil {
		tempRoleErr(c, err)
		return
	}
	resp.OK(c, out)
}

// CancelTempRoleRequest godoc
// @Summary 撤回自己还在等审批的临时角色申请
// @Router  /temp-roles/{id}/cancel [post]
func (h *Handler) CancelTempRoleRequest(c *gin.Context) {
	if err := h.Svc.CancelTempRoleRequest(middleware.CurrentUser(c), pathID(c)); err != nil {
		tempRoleErr(c, err)
		return
	}
	resp.OK(c, nil)
}

// RenewTempRole godoc
// @Summary 申请续期一条生效中的临时角色;同样走只有平台管理员能批的审批单
// @Router  /temp-roles/{id}/renew [post]
func (h *Handler) RenewTempRole(c *gin.Context) {
	var req struct {
		Days   int    `json:"days"`
		Reason string `json:"reason"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.Fail(c, resp.CodeBadRequest, "参数错误")
		return
	}
	ap, err := h.Svc.RenewTempRole(middleware.CurrentUser(c), pathID(c), req.Days, req.Reason)
	if err != nil {
		tempRoleErr(c, err)
		return
	}
	resp.OK(c, gin.H{"apNo": ap.ApNo, "approvalId": ap.ID, "grantId": ap.TempRoleGrantID})
}

// RelinquishTempRole godoc
// @Summary 本人提前放弃一条临时角色
// @Router  /temp-roles/{id}/relinquish [post]
func (h *Handler) RelinquishTempRole(c *gin.Context) {
	if err := h.Svc.RelinquishTempRole(middleware.CurrentUser(c), pathID(c)); err != nil {
		tempRoleErr(c, err)
		return
	}
	resp.OK(c, nil)
}

// RevokeTempRole godoc
// @Summary 平台管理员撤销一条临时角色,立即失效
// @Router  /temp-roles/{id}/revoke [post]
func (h *Handler) RevokeTempRole(c *gin.Context) {
	var req struct {
		Reason string `json:"reason"`
	}
	_ = c.ShouldBindJSON(&req)
	if err := h.Svc.RevokeTempRole(middleware.CurrentUser(c), pathID(c), req.Reason); err != nil {
		tempRoleErr(c, err)
		return
	}
	resp.OK(c, nil)
}

// ListTempRoles godoc
// @Summary 全部临时角色(平台管理员看);status 可筛 active / expired / revoked
// @Router  /temp-roles [get]
func (h *Handler) ListTempRoles(c *gin.Context) {
	out, err := h.Svc.ListTempRoles(c.Query("status"))
	if err != nil {
		tempRoleErr(c, err)
		return
	}
	resp.OK(c, out)
}
