package handler

import (
	"strconv"

	"github.com/gin-gonic/gin"

	"aegisdb/internal/middleware"
	"aegisdb/internal/service"
	"aegisdb/pkg/resp"
)

// ListRollbackSnapshots 列一张单据上的回滚快照:?sourceKind=approval|release&sourceId=…(#379)。
func (h *Handler) ListRollbackSnapshots(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Query("sourceId"), 10, 64)
	rows, err := h.Svc.RollbackSnapshotsOf(middleware.CurrentUser(c), c.Query("sourceKind"), id)
	if err != nil {
		resp.FailErr(c, resp.CodeBadRequest, err)
		return
	}
	resp.OK(c, rows)
}

// PreviewRollback 是一份快照的回滚语句预览(按脱敏规则打码)。
func (h *Handler) PreviewRollback(c *gin.Context) {
	p, err := h.Svc.PreviewRollback(middleware.CurrentUser(c), pathID(c))
	switch err {
	case nil:
		resp.OK(c, p)
	case service.ErrNotFound:
		resp.Fail(c, resp.CodeBadRequest, "回滚快照不存在")
	case service.ErrForbidden:
		resp.Fail(c, resp.CodeForbidden, "无权查看这份回滚快照")
	default:
		resp.FailErr(c, resp.CodeBadRequest, err)
	}
}

// RequestRollback 从一份快照发起回滚单(#381):body {reason}。
func (h *Handler) RequestRollback(c *gin.Context) {
	var req struct {
		Reason string `json:"reason"`
	}
	_ = c.ShouldBindJSON(&req)
	ap, err := h.Svc.RequestRollback(middleware.CurrentUser(c), pathID(c), req.Reason)
	switch err {
	case nil:
		resp.OK(c, gin.H{"id": ap.ID, "approvalNo": ap.ApNo})
	case service.ErrNotFound:
		resp.Fail(c, resp.CodeBadRequest, "回滚快照不存在")
	case service.ErrForbidden:
		resp.Fail(c, resp.CodeForbidden, "无权查看这份回滚快照")
	default:
		resp.FailErr(c, resp.CodeBadRequest, err)
	}
}

// RequestRollbackBySource 整单回滚(#389):body {sourceKind, sourceId, reason}。
func (h *Handler) RequestRollbackBySource(c *gin.Context) {
	var req struct {
		SourceKind string `json:"sourceKind"`
		SourceID   int64  `json:"sourceId"`
		Reason     string `json:"reason"`
	}
	_ = c.ShouldBindJSON(&req)
	ap, err := h.Svc.RequestRollbackBySource(middleware.CurrentUser(c), req.SourceKind, req.SourceID, req.Reason)
	switch err {
	case nil:
		resp.OK(c, gin.H{"id": ap.ID, "approvalNo": ap.ApNo})
	case service.ErrForbidden:
		resp.Fail(c, resp.CodeForbidden, "无权查看这份回滚快照")
	default:
		resp.FailErr(c, resp.CodeBadRequest, err)
	}
}
