package ai

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"syscall"
	"time"
)

// maxResponseBody:模型回答的上限。审查 / 判定的回答只有几 KB,4MB 已经很宽。
const maxResponseBody = 4 << 20

// nat64 是 64:ff9b::/96:把 IPv4 包在 IPv6 里绕过地址检查的老办法。
var nat64 = &net.IPNet{IP: net.ParseIP("64:ff9b::"), Mask: net.CIDRMask(96, 128)}

// NewHTTPClient 是和模型服务说话的客户端:
//
//   - 不跟随跳转:接口地址是管理员配的,一个 30x 只可能是配错,或者有人想把带着密钥的请求引到别处。
//   - 拨号时拒绝链路本地、未指定与组播地址(169.254.169.254 云元数据就在其中),也看穿 NAT64 包装。
//     内网与本机地址放行:自建模型部署在内网是常态。在拨号时检查,DNS 换绑也绕不过。
//   - 代理按环境变量(HTTPS_PROXY 等):网关在内网,出网常要经代理。
//   - 响应体限 4MB。
func NewHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("ai: redirects from the model endpoint are not followed")
		},
		Transport: limitBody{&http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout: 10 * time.Second,
				Control: func(_, address string, _ syscall.RawConn) error { return checkDial(address) },
			}).DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
			ForceAttemptHTTP2:   true,
		}},
	}
}

func checkDial(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return nil
	}
	if ip16 := ip.To16(); ip16 != nil && nat64.Contains(ip16) {
		ip = net.IPv4(ip16[12], ip16[13], ip16[14], ip16[15])
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
		return fmt.Errorf("ai: blocked connection to %s (link-local / metadata)", host)
	}
	return nil
}

type limitBody struct{ rt http.RoundTripper }

func (l limitBody) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := l.rt.RoundTrip(r)
	if err == nil && res.Body != nil {
		res.Body = struct {
			io.Reader
			io.Closer
		}{io.LimitReader(res.Body, maxResponseBody), res.Body}
	}
	return res, err
}
