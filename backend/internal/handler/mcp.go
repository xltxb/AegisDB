package handler

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"aegisdb/internal/middleware"
)

// OpenMCP 是只读 MCP 服务(Streamable HTTP,无状态;ADR 0025)。鉴权在开放接口的中间件里做完了,
// 这里按请求的服务账号建一个 Server:无状态模式下每个请求本来就是独立的会话。
//
// 不开 SDK 的"仅限本机"保护:网关通常在反向代理后面,Host 不是 localhost;调用方已经过 API 客户端鉴权。
func (h *Handler) OpenMCP(c *gin.Context) {
	srv := h.Svc.MCPServer(middleware.CurrentUser(c), middleware.CurrentAPIClient(c))
	mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, DisableLocalhostProtection: true,
	}).ServeHTTP(c.Writer, c.Request)
}
