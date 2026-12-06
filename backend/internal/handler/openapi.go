package handler

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/dto"
	"aegisdb/internal/gateway"
	"aegisdb/internal/middleware"
	"aegisdb/internal/model"
	"aegisdb/internal/service"
	"aegisdb/pkg/resp"
)

// 开放接口 —— 外部系统提交 SQL 升级单。
//
// Everything here runs behind middleware.APIClientAuth: the caller is an
// external SYSTEM holding a key/secret, acting as a service account. From the
// service layer down, the request is indistinguishable from a console one — same
// flow templates, same review rules, same approval chain, same execute-time
// re-judgement, same audit chain — which is the only way this door can exist
// without becoming the way people get around the console.

// maxOpenUploadBytes bounds a multipart script. It matches the inline bound the
// service layer enforces (15MB), so the two channels refuse at the same size
// rather than one of them dying inside the metadata database.
const maxOpenUploadBytes = service.MaxOpenScriptBytes

// maxOpenJSONBody bounds a JSON body on the two open endpoints that carry a
// script: 15MB of script as base64 is 20MB, plus room for the other fields. The
// decoded script itself is checked against the same 15MB in the service layer,
// so JSON and multipart refuse at the same script size; this outer cap only
// keeps a body nobody could legitimately send from being read into memory.
const maxOpenJSONBody = maxOpenUploadBytes/3*4 + 1<<20

// bindOpenJSON 读开放接口的 JSON 请求体,超过 maxOpenJSONBody 时以与 multipart
// 同一个码(40001)、点名 15MB 上限拒绝。ok=false 表示已经写了拒绝。
func bindOpenJSON(c *gin.Context, dst any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxOpenJSONBody)
	if err := c.ShouldBindJSON(dst); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			resp.Fail(c, resp.CodeBadRequest, "请求体过大:脚本超过 15MB 上限")
			return false
		}
		resp.FailErr(c, resp.CodeBadRequest, apimsg.Errorf("参数错误: %s", err))
		return false
	}
	return true
}

// OpenCreateRelease raises a release ticket from SQL or a script file.
//
// Two body shapes are accepted because both are what real callers send: JSON
// (an orchestrator posting a payload) and multipart/form-data (a CI job running
// `curl -F file=@upgrade.sql`).
func (h *Handler) OpenCreateRelease(c *gin.Context) {
	cl := middleware.CurrentAPIClient(c)
	u := middleware.CurrentUser(c)
	var req dto.OpenReleaseReq

	if strings.HasPrefix(c.ContentType(), "multipart/form-data") {
		req = dto.OpenReleaseReq{
			Title: c.PostForm("title"), ExternalRef: c.PostForm("externalRef"),
			Instance: c.PostForm("instance"), Database: c.PostForm("database"),
			Pipeline: c.PostForm("pipeline"), Reason: c.PostForm("reason"),
			SQL: c.PostForm("sql"), MfaCode: c.PostForm("mfaCode"),
			// 每个 JSON 字段在这里都要有对应读取:漏一个,multipart 调用方的声明
			// 就被静默忽略 —— changeType 曾经就是这样漏掉的。
			ChangeType: c.PostForm("changeType"),
		}
		if script, filename, ok := readOpenScriptFile(c); !ok {
			return // readOpenScriptFile already wrote the refusal
		} else if script != "" {
			req.Script, req.Filename = script, filename
		}
	} else if !bindOpenJSON(c, &req) {
		return
	}

	rel, err := h.Svc.CreateReleaseFromAPI(u, cl, req)
	if err != nil {
		slog.Warn("open api: create release rejected",
			"client", clientName(cl), "externalRef", req.ExternalRef, "err", err)
		openFail(c, err)
		return
	}
	slog.Info("open api: release created",
		"client", clientName(cl), "relNo", rel.RelNo, "externalRef", rel.ExternalRef,
		"instance", rel.Instance, "status", rel.Status)
	resp.OK(c, h.Svc.OpenReleaseResp(rel, false))
}

// OpenGetRelease is the status poll: where the run is, and what each stage said.
func (h *Handler) OpenGetRelease(c *gin.Context) {
	v, err := h.Svc.ReleaseStatusForClient(
		middleware.CurrentUser(c), middleware.CurrentAPIClient(c), c.Param("relNo"))
	if err != nil {
		// 两种拒绝分开说:不存在 → 40001;存在但不是本凭据提交的 → 40300(对接文档 §六)。
		msg := "升级单不存在"
		if errors.Is(err, service.ErrForbidden) {
			msg = "不是本服务账号名下凭据提交的升级单,无权查看"
		}
		resp.Fail(c, openErrCode(err), msg)
		return
	}
	resp.OK(c, h.Svc.OpenReleaseResp(&v.Release, true))
}

// OpenAbortRelease cancels a ticket the caller's own system raised.
func (h *Handler) OpenAbortRelease(c *gin.Context) {
	err := h.Svc.AbortReleaseForClient(
		middleware.CurrentUser(c), middleware.CurrentAPIClient(c), c.Param("relNo"))
	if err != nil {
		openFail(c, err)
		return
	}
	resp.OK(c, gin.H{"ok": true})
}

// OpenDecideRelease 是外部审批系统替审批链上的某个人通过 / 驳回发布单当前的审批阶段。
// 规则见 service.DecideReleaseForClient。
func (h *Handler) OpenDecideRelease(c *gin.Context) {
	var req dto.OpenDecideReq
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.Fail(c, resp.CodeBadRequest, "参数错误")
		return
	}
	out, err := h.Svc.DecideReleaseForClient(
		middleware.CurrentUser(c), middleware.CurrentAPIClient(c), c.Param("relNo"), req)
	var refusal *service.DecideRefusal
	switch {
	case err == nil:
		resp.OK(c, out)
	case errors.As(err, &refusal):
		// 不在审批链上 / 是发起人本人:原因照实说,两件事要找的人不一样。
		resp.FailErr(c, resp.CodeForbidden, refusal)
	case errors.Is(err, service.ErrForbidden):
		resp.Fail(c, resp.CodeForbidden, "该服务账号的实例范围不包含这张发布单的实例")
	case errors.Is(err, service.ErrNotFound):
		resp.Fail(c, resp.CodeBadRequest, "发布单不存在")
	case errors.Is(err, service.ErrChainUnreadable):
		resp.FailErr(c, resp.CodeInternalError, err)
	default:
		resp.FailErr(c, resp.CodeBadRequest, err)
	}
}

// OpenConfirmRelease 是外部平台替确认人放行发布单此刻停着的人工闸。
// 规则见 service.ConfirmReleaseForClient。
func (h *Handler) OpenConfirmRelease(c *gin.Context) {
	var req dto.OpenConfirmReq
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.Fail(c, resp.CodeBadRequest, "参数错误")
		return
	}
	out, err := h.Svc.ConfirmReleaseForClient(
		middleware.CurrentUser(c), middleware.CurrentAPIClient(c), c.Param("relNo"), req)
	switch {
	case err == nil:
		resp.OK(c, out)
	case errors.Is(err, service.ErrConfirmNotAllowed):
		resp.FailErr(c, resp.CodeForbidden, err)
	case errors.Is(err, service.ErrForbidden):
		resp.Fail(c, resp.CodeForbidden, "该服务账号的实例范围不包含这张发布单的实例")
	case errors.Is(err, service.ErrNotFound):
		resp.Fail(c, resp.CodeBadRequest, "发布单不存在")
	default:
		resp.FailErr(c, resp.CodeBadRequest, err)
	}
}

// OpenReviewCheck runs the 规范审查 without raising anything — the gate a CI job
// wants before it decides whether to create a change at all.
func (h *Handler) OpenReviewCheck(c *gin.Context) {
	var req dto.OpenReviewReq
	if strings.HasPrefix(c.ContentType(), "multipart/form-data") {
		req = dto.OpenReviewReq{
			Instance: c.PostForm("instance"), Dialect: c.PostForm("dialect"), SQL: c.PostForm("sql"),
			ChangeType: c.PostForm("changeType"), AI: c.PostForm("ai") == "true",
		}
		// Same reader, same bound, same refusal as the create endpoint. This
		// branch used to swallow an oversized file and then answer "请提供 sql 或
		// script" — an error naming a field the caller did fill in.
		if script, filename, ok := readOpenScriptFile(c); !ok {
			return
		} else if script != "" {
			req.Script, req.Filename = script, filename
		}
	} else if !bindOpenJSON(c, &req) {
		return
	}
	res, err := h.Svc.CheckSQLForClient(middleware.CurrentUser(c), middleware.CurrentAPIClient(c), req)
	if err != nil {
		openFail(c, err)
		return
	}
	resp.OK(c, res)
}

// OpenListInstances tells an integrator which instances this credential may
// target, by the names the create call accepts. Without it, wiring up a new
// integration is a guessing game against a 400.
func (h *Handler) OpenListInstances(c *gin.Context) {
	u := middleware.CurrentUser(c)
	conns, _ := h.Svc.AccessibleConnections(u)
	out := make([]gin.H, 0, len(conns))
	for _, cn := range conns {
		out = append(out, gin.H{
			"instance": cn.Name, "env": cn.Env, "engine": cn.Engine,
			"database": cn.Database, "status": cn.Status,
		})
	}
	resp.OK(c, out)
}

// OpenListPipelines lists the flows a ticket may name.
func (h *Handler) OpenListPipelines(c *gin.Context) {
	flows := h.Svc.ListPipelines()
	out := make([]gin.H, 0, len(flows))
	for _, p := range flows {
		if !p.Enabled {
			continue
		}
		types := make([]string, 0, len(p.Stages))
		for _, st := range p.Stages {
			types = append(types, st.Type)
		}
		out = append(out, gin.H{
			"pipeline": p.Name, "tier": p.TierCode, "isDefault": p.IsDefault, "stages": types,
		})
	}
	resp.OK(c, out)
}

// ---------------------------------------------------------------- 服务账号(控制台)

// ListServiceAccounts returns the machine principals the credential UI binds to.
func (h *Handler) ListServiceAccounts(c *gin.Context) {
	resp.OK(c, h.Svc.ListServiceAccounts())
}

// CreateServiceAccount mints a machine principal (kind=service): roles + tags,
// no password, no console login — its only door is an API credential.
func (h *Handler) CreateServiceAccount(c *gin.Context) {
	var req dto.ServiceAccountReq
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.Fail(c, resp.CodeBadRequest, "参数错误")
		return
	}
	u, err := h.Svc.CreateServiceAccount(middleware.CurrentUser(c), req)
	if err != nil {
		resp.FailErr(c, resp.CodeBadRequest, err)
		return
	}
	slog.Info("service account created", "name", u.Name, "email", u.Email,
		"by", middleware.CurrentUser(c).Name)
	resp.OK(c, u)
}

// ---------------------------------------------------------------- 凭据管理(控制台)

// ListAPIClients returns the credentials. There is no secret in the payload —
// the table stores only a bcrypt hash, so there is nothing to leak here even by
// accident.
func (h *Handler) ListAPIClients(c *gin.Context) {
	resp.OK(c, h.Svc.ListAPIClients())
}

// CreateAPIClient issues a credential and returns its ONLY plaintext copy.
func (h *Handler) CreateAPIClient(c *gin.Context) {
	var req dto.APIClientReq
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.Fail(c, resp.CodeBadRequest, "参数错误")
		return
	}
	cl, token, err := h.Svc.CreateAPIClient(middleware.CurrentUser(c), req)
	if err != nil {
		resp.FailErr(c, resp.CodeBadRequest, err)
		return
	}
	slog.Info("api client created", "name", cl.Name, "key", cl.Key,
		"serviceAccount", cl.UserName, "by", middleware.CurrentUser(c).Name)
	resp.OK(c, dto.APIClientCreated{Client: *cl, Token: token})
}

// UpdateAPIClient edits name / scopes / IP allowlist / enabled.
func (h *Handler) UpdateAPIClient(c *gin.Context) {
	var req dto.APIClientReq
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.Fail(c, resp.CodeBadRequest, "参数错误")
		return
	}
	cl, err := h.Svc.UpdateAPIClient(middleware.CurrentUser(c), pathID(c), req)
	if err != nil {
		resp.FailErr(c, openErrCode(err), err)
		return
	}
	resp.OK(c, cl)
}

// DeleteAPIClient revokes a credential outright.
func (h *Handler) DeleteAPIClient(c *gin.Context) {
	if err := h.Svc.DeleteAPIClient(middleware.CurrentUser(c), pathID(c)); err != nil {
		resp.Fail(c, openErrCode(err), "删除失败")
		return
	}
	resp.OK(c, gin.H{"ok": true})
}

// readOpenScriptFile reads the optional multipart `file` part under the shared
// 15MB bound. ok=false means a refusal was already written to the response; a
// missing file part is ("", "", true) — the part is optional on both callers.
func readOpenScriptFile(c *gin.Context) (script, filename string, ok bool) {
	fh, err := c.FormFile("file")
	if err != nil {
		return "", "", true // no file part — inline sql/script may still be present
	}
	if fh.Size > maxOpenUploadBytes {
		resp.Fail(c, resp.CodeBadRequest, "脚本超过 15MB 上限")
		return "", "", false
	}
	f, oerr := fh.Open()
	if oerr != nil {
		resp.Fail(c, resp.CodeBadRequest, "脚本读取失败")
		return "", "", false
	}
	defer f.Close()
	// io.ReadAll under an explicit cap — trusting fh.Size and sizing a buffer
	// from it lets a lying Content-Length allocate what it likes.
	body, rerr := io.ReadAll(io.LimitReader(f, maxOpenUploadBytes+1))
	if rerr != nil || len(body) > maxOpenUploadBytes {
		resp.Fail(c, resp.CodeBadRequest, "脚本读取失败或超过 15MB 上限")
		return "", "", false
	}
	return string(body), fh.Filename, true
}

// clientName is the log label for a credential (nil-safe: an unauthenticated
// request never reaches these handlers, but a log line must never panic).
func clientName(cl *model.APIClient) string {
	if cl == nil {
		return "?"
	}
	return cl.Name
}

func openErrCode(err error) int {
	switch {
	case gateway.IsFeatureErr(err):
		return resp.CodeEngineUnsupported
	case errors.Is(err, service.ErrForbidden):
		return resp.CodeForbidden
	case errors.Is(err, service.ErrMFARequired), errors.Is(err, service.ErrMFAInvalid):
		return resp.CodeMFARequired
	case errors.Is(err, service.ErrScriptPathUnset):
		return resp.CodeScriptPathUnset
	case errors.Is(err, service.ErrNotFound):
		return resp.CodeBadRequest
	default:
		return resp.CodeBadRequest
	}
}

// openFail writes a service error for an open-API caller. When the message is the
// service's own (openErrMsg passes it through) it keeps the error's msgRef too.
func openFail(c *gin.Context, err error) {
	if msg := openErrMsg(err); msg != err.Error() {
		resp.Fail(c, openErrCode(err), msg)
		return
	}
	resp.FailErr(c, openErrCode(err), err)
}

// openErrMsg passes the service's own wording through: these messages name the
// actual problem ("实例不存在: order-clstr", "该变更命中…需审批,请选择包含审批阶段的
// 发布流程") and an integrator can act on every one of them. Flattening them into
// "创建失败" is what turns an integration into a support ticket.
func openErrMsg(err error) string {
	switch {
	case errors.Is(err, service.ErrForbidden):
		return "该服务账号无权对目标实例执行此变更"
	case errors.Is(err, service.ErrMFARequired), errors.Is(err, service.ErrMFAInvalid):
		return "目标实例要求二次验证,请在请求中提供 mfaCode"
	case errors.Is(err, service.ErrScriptPathUnset):
		return "网关尚未配置脚本保存路径,无法接收脚本文件"
	default:
		return err.Error()
	}
}
