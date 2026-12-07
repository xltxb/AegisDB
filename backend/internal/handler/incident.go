package handler

// 诊断单(.scratch/ai-incident 一期)。权限与巡检报告相同(路由上的 menu + InspectionViewer)。

import (
	"errors"
	"strconv"

	"github.com/gin-gonic/gin"

	"aegisdb/internal/middleware"
	"aegisdb/internal/service"
	"aegisdb/pkg/resp"
)

func incidentID(c *gin.Context) (int64, bool) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		resp.Fail(c, resp.CodeBadRequest, "id 不合法")
		return 0, false
	}
	return id, true
}

// incidentFail:找不到是 40400;其余(正在诊断 / 已闭环、没写说明、语句不在快照里、不是 SELECT、连不上、
// 没配凭据)都是 40001 带原因;引擎不支持时 FeatureError 自带 42700。
func incidentFail(c *gin.Context, err error) {
	if errors.Is(err, service.ErrNotFound) {
		resp.FailErr(c, resp.CodeNotFound, err)
		return
	}
	resp.FailErr(c, resp.CodeBadRequest, err)
}

// ListIncidents godoc
// @Summary 诊断单列表(按状态 / 实例筛选)
// @Router  /incidents [get]
func (h *Handler) ListIncidents(c *gin.Context) {
	conn, _ := strconv.ParseInt(c.Query("instanceId"), 10, 64)
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	size, _ := strconv.Atoi(c.DefaultQuery("pageSize", "20"))
	out, err := h.Svc.ListIncidents(c.Query("status"), conn, page, size)
	if err != nil {
		resp.Fail(c, resp.CodeInternalError, "加载失败")
		return
	}
	resp.OK(c, out)
}

// CreateIncident godoc
// @Summary 发起一次诊断(建单,后台只读采集 + AI 推理)
// @Router  /incidents [post]
func (h *Handler) CreateIncident(c *gin.Context) {
	var req struct {
		InstanceID int64  `json:"instanceId"`
		Question   string `json:"question"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.InstanceID <= 0 {
		resp.Fail(c, resp.CodeBadRequest, "instanceId 必填")
		return
	}
	v, err := h.Svc.CreateIncident(middleware.CurrentUser(c), req.InstanceID, req.Question)
	if err != nil {
		incidentFail(c, err)
		return
	}
	resp.OK(c, v)
}

// GetIncident godoc
// @Summary 诊断单详情(快照、问题、AI 结论、时间轴)
// @Router  /incidents/{id} [get]
func (h *Handler) GetIncident(c *gin.Context) {
	id, ok := incidentID(c)
	if !ok {
		return
	}
	v, err := h.Svc.GetIncident(id)
	if err != nil {
		incidentFail(c, err)
		return
	}
	resp.OK(c, v)
}

// RediagnoseIncident godoc
// @Summary 重新采集诊断
// @Router  /incidents/{id}/rediagnose [post]
func (h *Handler) RediagnoseIncident(c *gin.Context) {
	id, ok := incidentID(c)
	if !ok {
		return
	}
	v, err := h.Svc.RediagnoseIncident(middleware.CurrentUser(c), id)
	if err != nil {
		incidentFail(c, err)
		return
	}
	resp.OK(c, v)
}

// CloseIncident godoc
// @Summary 闭环(已处置 / 忽略),必须写说明
// @Router  /incidents/{id}/close [post]
func (h *Handler) CloseIncident(c *gin.Context) {
	id, ok := incidentID(c)
	if !ok {
		return
	}
	var req struct {
		Kind string `json:"kind"`
		Note string `json:"note"`
	}
	_ = c.ShouldBindJSON(&req)
	v, err := h.Svc.CloseIncident(middleware.CurrentUser(c), id, req.Kind, req.Note)
	if err != nil {
		incidentFail(c, err)
		return
	}
	resp.OK(c, v)
}

// ExplainIncidentStmt godoc
// @Summary 对诊断快照里的一条 Top SQL 只取执行计划
// @Router  /incidents/{id}/explain [post]
func (h *Handler) ExplainIncidentStmt(c *gin.Context) {
	id, ok := incidentID(c)
	if !ok {
		return
	}
	var req struct {
		Digest string `json:"digest"`
	}
	_ = c.ShouldBindJSON(&req)
	v, err := h.Svc.ExplainIncidentStmt(c.Request.Context(), middleware.CurrentUser(c), id, req.Digest)
	if err != nil {
		incidentFail(c, err)
		return
	}
	resp.OK(c, v)
}

// IncidentChanges godoc
// @Summary 诊断单前后该实例的结构变更与发布
// @Router  /incidents/{id}/changes [get]
func (h *Handler) IncidentChanges(c *gin.Context) {
	id, ok := incidentID(c)
	if !ok {
		return
	}
	v, err := h.Svc.IncidentChanges(id)
	if err != nil {
		incidentFail(c, err)
		return
	}
	resp.OK(c, v)
}
