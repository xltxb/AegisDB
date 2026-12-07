package handler

// 告警、知识库与实时推送(.scratch/ai-incident 三期)。

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"aegisdb/internal/middleware"
	"aegisdb/internal/repository"
	"aegisdb/internal/service"
	"aegisdb/pkg/resp"
)

const alertMaxBody = 2 << 20

func (h *Handler) ingestAlerts(c *gin.Context, source string, items []service.AlertIn) {
	res, err := h.Svc.IngestAlerts(middleware.CurrentAPIClient(c), middleware.CurrentUser(c), source, items)
	if err != nil {
		if errors.Is(err, service.ErrAlertInvalid) {
			resp.FailErr(c, resp.CodeBadRequest, err)
			return
		}
		resp.FailErr(c, resp.CodeInternalError, err)
		return
	}
	resp.OK(c, res)
}

func readAlertBody(c *gin.Context, dst any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, alertMaxBody)
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		resp.Fail(c, resp.CodeTooLarge, "请求体过大")
		return false
	}
	if err := json.Unmarshal(body, dst); err != nil {
		resp.Fail(c, resp.CodeBadRequest, "请求体不是合法的 JSON")
		return false
	}
	return true
}

// OpenAlertmanager godoc
// @Summary 接收 Alertmanager webhook(scope alert:write)
// @Router  /open/alerts/alertmanager [post]
func (h *Handler) OpenAlertmanager(c *gin.Context) {
	var p service.AlertmanagerPayload
	if !readAlertBody(c, &p) {
		return
	}
	h.ingestAlerts(c, "alertmanager", service.FromAlertmanager(&p))
}

// OpenAlerts godoc
// @Summary 接收通用格式的告警(scope alert:write)
// @Router  /open/alerts [post]
func (h *Handler) OpenAlerts(c *gin.Context) {
	var p service.GenericAlertPayload
	if !readAlertBody(c, &p) {
		return
	}
	h.ingestAlerts(c, "webhook", p.Items())
}

// ListAlerts godoc
// @Summary 告警列表
// @Router  /alerts [get]
func (h *Handler) ListAlerts(c *gin.Context) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	size, _ := strconv.Atoi(c.DefaultQuery("pageSize", "30"))
	f := repository.AlertFilter{Status: c.Query("status"), Severity: c.Query("severity"), Unmatched: c.Query("unmatched") == "1", Envs: envsParam(c)}
	if f.Status != "" && f.Status != "firing" && f.Status != "resolved" {
		f.Status = ""
	}
	out, err := h.Svc.ListAlerts(f, page, size)
	if err != nil {
		resp.Fail(c, resp.CodeInternalError, "加载失败")
		return
	}
	resp.OK(c, out)
}

// AlertsSummary godoc
// @Summary 活跃告警计数、待处置诊断单数、AI 诊断采纳率
// @Router  /alerts/summary [get]
func (h *Handler) AlertsSummary(c *gin.Context) {
	out, err := h.Svc.AlertsSummary()
	if err != nil {
		resp.Fail(c, resp.CodeInternalError, "加载失败")
		return
	}
	resp.OK(c, out)
}

// DiagnoseAlert godoc
// @Summary 对一条告警发起诊断(同实例 10 分钟内有未闭环的单子就收敛进去)
// @Router  /alerts/{id}/diagnose [post]
func (h *Handler) DiagnoseAlert(c *gin.Context) {
	id, ok := incidentID(c)
	if !ok {
		return
	}
	inc, err := h.Svc.DiagnoseAlert(middleware.CurrentUser(c), id)
	if err != nil {
		incidentFail(c, err)
		return
	}
	resp.OK(c, gin.H{"incidentId": inc})
}

// SilenceAlert godoc
// @Summary 静默告警 N 分钟(0 = 取消)
// @Router  /alerts/{id}/silence [post]
func (h *Handler) SilenceAlert(c *gin.Context) {
	id, ok := incidentID(c)
	if !ok {
		return
	}
	var req struct {
		Minutes int `json:"minutes"`
	}
	_ = c.ShouldBindJSON(&req)
	a, err := h.Svc.SilenceAlert(middleware.CurrentUser(c), id, req.Minutes)
	if err != nil {
		incidentFail(c, err)
		return
	}
	resp.OK(c, a)
}

// IncidentAlerts godoc
// @Summary 收敛进这张诊断单的告警
// @Router  /incidents/{id}/alerts [get]
func (h *Handler) IncidentAlerts(c *gin.Context) {
	id, ok := incidentID(c)
	if !ok {
		return
	}
	out, err := h.Svc.IncidentAlerts(id)
	if err != nil {
		incidentFail(c, err)
		return
	}
	resp.OK(c, out)
}

// UpdateCase godoc
// @Summary 编辑知识库案例:归档与否、人工根因、结论
// @Router  /incidents/{id}/case [put]
func (h *Handler) UpdateCase(c *gin.Context) {
	id, ok := incidentID(c)
	if !ok {
		return
	}
	var req struct {
		Archived  bool   `json:"archived"`
		RootCause string `json:"rootCause"`
		Note      string `json:"note"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.Fail(c, resp.CodeBadRequest, "请求体不合法")
		return
	}
	v, err := h.Svc.UpdateCase(middleware.CurrentUser(c), id, req.Archived, req.RootCause, req.Note)
	if err != nil {
		incidentFail(c, err)
		return
	}
	resp.OK(c, v)
}

// ListKB godoc
// @Summary 故障知识库:归档的案例
// @Router  /knowledge [get]
func (h *Handler) ListKB(c *gin.Context) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	size, _ := strconv.Atoi(c.DefaultQuery("pageSize", "20"))
	conn, _ := strconv.ParseInt(c.Query("instanceId"), 10, 64)
	out, err := h.Svc.ListKB(repository.KBFilter{RootCause: c.Query("rootCause"), ConnID: conn, Keyword: clip(c.Query("q"), 100), Envs: envsParam(c)}, page, size)
	if err != nil {
		resp.Fail(c, resp.CodeInternalError, "加载失败")
		return
	}
	resp.OK(c, out)
}

// LiveEvents godoc
// @Summary 实时推送(SSE):诊断单与告警的变化,只带类别、ID、状态
// @Router  /events [get]
func (h *Handler) LiveEvents(c *gin.Context) {
	ch, cancel := h.Svc.SubscribeEvents()
	defer cancel()
	w := c.Writer
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no") // 反向代理(nginx)别缓冲
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, ": connected\n\n")
	w.Flush()
	beat := time.NewTicker(25 * time.Second)
	defer beat.Stop()
	for {
		select {
		case <-c.Request.Context().Done():
			return
		case <-beat.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			w.Flush()
		case e := <-ch:
			b, _ := json.Marshal(e)
			if _, err := io.WriteString(w, "event: "+e.Kind+"\ndata: "+string(b)+"\n\n"); err != nil {
				return
			}
			w.Flush()
		}
	}
}
