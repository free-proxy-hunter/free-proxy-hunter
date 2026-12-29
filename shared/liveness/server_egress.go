package liveness

// 服务器自身出口 IP（判据用来对比「出口是否变化」的参照），带 5 分钟缓存。
//
// 从 test.go 拆出来只是因为单文件行数上限（.scripts/arch-check.sh：非测试
// 文件 ≤400 行）；逻辑与判据主体无关。

import (
	"context"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/free-proxy-hunter/free-proxy-shared/ipcheck"
	"github.com/free-proxy-hunter/free-proxy-shared/netdirect"
)

var (
	egressMu   sync.Mutex
	egressIP   string
	egressAt   time.Time
	directHTTP = &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return netdirect.DialContext(ctx, network, addr, 3*time.Second)
			},
		},
	}
)

// ServerEgressIP 返回服务器自身直连回显站时的公网 IP，带 5 分钟缓存。
// 取不到时返回空串，调用方退化为「不比对出口」。
//
// 必须校验响应形态（ipcheck.LooksLikeIPEcho）：经透明代理时回显站可能被
// 劫持成含公网 IP 的 HTML 错误页，不校验就会把这个 IP 当自身出口永久缓存。
func ServerEgressIP(ctx context.Context) string {
	egressMu.Lock()
	defer egressMu.Unlock()

	if egressIP != "" && time.Since(egressAt) < egressCacheTTL {
		return egressIP
	}
	for i, raw := range ipcheck.EchoURLs {
		if i >= echoURLsPerTest {
			break
		}
		if ip := directEgress(ctx, raw); ip != "" {
			egressIP, egressAt = ip, time.Now()
			return ip
		}
	}
	return ""
}

func directEgress(ctx context.Context, rawURL string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return ""
	}
	resp, err := directHTTP.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	body := ipcheck.ReadBody(resp, maxBodyBytes)
	ip := ipcheck.ParseIPFromResponse(body)
	if ip == "" || !ipcheck.LooksLikeIPEcho(body, ip) {
		return ""
	}
	return ip
}
