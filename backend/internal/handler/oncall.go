package handler

// 值班排班(#289)。管理员在管理后台配;读写都收在系统设置菜单 + 管理员下。

import (
	"errors"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"aegisdb/internal/middleware"
	"aegisdb/internal/model"
	"aegisdb/internal/service"
	"aegisdb/pkg/resp"
)

func pathInt64(c *gin.Context, key string) (int64, bool) {
	id, err := strconv.ParseInt(c.Param(key), 10, 64)
	if err != nil || id <= 0 {
		resp.Fail(c, resp.CodeBadRequest, "id 不合法")
		return 0, false
	}
	return id, true
}

func oncallFail(c *gin.Context, err error) {
	if errors.Is(err, service.ErrNotFound) {
		resp.Fail(c, resp.CodeNotFound, "排班不存在")
		return
	}
	resp.FailErr(c, resp.CodeBadRequest, err)
}

// ListOnCallSchedules godoc
// @Summary 值班排班列表(含此刻值班人与未结束的换班)
// @Router  /oncall/schedules [get]
func (h *Handler) ListOnCallSchedules(c *gin.Context) {
	out, err := h.Svc.ListOnCallSchedules()
	if err != nil {
		resp.Fail(c, resp.CodeInternalError, "加载失败")
		return
	}
	resp.OK(c, out)
}

// SaveOnCallSchedule godoc
// @Summary 新建(POST)/ 修改(PUT /:id)值班排班
// @Router  /oncall/schedules [post]
func (h *Handler) SaveOnCallSchedule(c *gin.Context) {
	var id int64
	if c.Param("id") != "" {
		var ok bool
		if id, ok = pathInt64(c, "id"); !ok {
			return
		}
	}
	var in service.OnCallInput
	if err := c.ShouldBindJSON(&in); err != nil {
		resp.Fail(c, resp.CodeBadRequest, "参数不合法")
		return
	}
	v, err := h.Svc.SaveOnCallSchedule(middleware.CurrentUser(c), id, &in)
	if err != nil {
		oncallFail(c, err)
		return
	}
	resp.OK(c, v)
}

// DeleteOnCallSchedule godoc
// @Summary 删除值班排班(连同它的换班)
// @Router  /oncall/schedules/{id} [delete]
func (h *Handler) DeleteOnCallSchedule(c *gin.Context) {
	id, ok := pathInt64(c, "id")
	if !ok {
		return
	}
	if err := h.Svc.DeleteOnCallSchedule(middleware.CurrentUser(c), id); err != nil {
		oncallFail(c, err)
		return
	}
	resp.OK(c, nil)
}

// PreviewOnCall godoc
// @Summary 接下来若干天的班次(内置轮值 + 换班)
// @Router  /oncall/schedules/{id}/preview [get]
func (h *Handler) PreviewOnCall(c *gin.Context) {
	id, ok := pathInt64(c, "id")
	if !ok {
		return
	}
	days, _ := strconv.Atoi(c.DefaultQuery("days", "14"))
	out, err := h.Svc.PreviewOnCall(id, days)
	if err != nil {
		oncallFail(c, err)
		return
	}
	resp.OK(c, out)
}

// AddOnCallOverride godoc
// @Summary 临时换班:某段时间某一层由某人顶替
// @Router  /oncall/schedules/{id}/overrides [post]
func (h *Handler) AddOnCallOverride(c *gin.Context) {
	id, ok := pathInt64(c, "id")
	if !ok {
		return
	}
	var req struct {
		Layer    string    `json:"layer"`
		UserID   int64     `json:"userId"`
		StartsAt time.Time `json:"startsAt"`
		EndsAt   time.Time `json:"endsAt"`
		Note     string    `json:"note"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.Fail(c, resp.CodeBadRequest, "参数不合法")
		return
	}
	o, err := h.Svc.AddOnCallOverride(middleware.CurrentUser(c), id, &model.OnCallOverride{Layer: req.Layer, UserID: req.UserID,
		StartsAt: req.StartsAt, EndsAt: req.EndsAt, Note: req.Note})
	if err != nil {
		oncallFail(c, err)
		return
	}
	resp.OK(c, o)
}

// DeleteOnCallOverride godoc
// @Summary 撤销一次临时换班
// @Router  /oncall/overrides/{id} [delete]
func (h *Handler) DeleteOnCallOverride(c *gin.Context) {
	id, ok := pathInt64(c, "id")
	if !ok {
		return
	}
	if err := h.Svc.DeleteOnCallOverride(middleware.CurrentUser(c), id); err != nil {
		oncallFail(c, err)
		return
	}
	resp.OK(c, nil)
}
