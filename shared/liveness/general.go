// 通用目标（非 CDN 的 nonce 回显目标）与取正文的传输层实现。
//
// 2027-01-01 从 test.go 抽出（该文件当时 407 行，越过仓库门禁的单文件 400 行上限，
// 见 docs/ARCHITECTURE.md 与 scripts/arch-check.sh 第 1 项）。只搬位置，不改行为。

package liveness

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/free-proxy-hunter/free-proxy-shared/netdirect"
)

// generalTarget 是非 Cloudflare 的通用目标，用来识别「只在回显站上碰巧
// 可用」的伪代理；nonce 随路径下发，目标站必须把它回显回来才算数。
//
// 为什么必须用 nonce 而不是「能拿到一个 IP」：
//   - 部署机器上跑着 clash TUN + sniffer，它会从请求行解析出目标并**替我们**
//     转发。此时即便候选根本不是代理（甚至是不存在的 IP），也能拿到目标的
//     真实响应。2026-11-25 实测：经不存在的 1.2.3.4:80 请求 ip-api 照样成功。
//   - 「能拿到 IP」只是「有东西去访问了目标」，证明不了「候选转发了」。
//     只有目标站回显了我们随机下发的串，才说明这条请求真的穿过了候选。
//
// ip-api 把非法 query 回在 "query" 字段里，正好可用于此。
const (
	generalTargetIP   = "208.95.112.1"
	generalTargetHost = "ip-api.com"
)

func verifyGeneralTarget(ctx context.Context, c Candidate, timeout time.Duration) error {
	if timeout <= 0 {
		return fmt.Errorf("测试超时")
	}
	nonce, err := randomNonce()
	if err != nil {
		return fmt.Errorf("生成探测标记失败: %w", err)
	}
	rawURL := "http://" + net.JoinHostPort(generalTargetIP, "80") + "/json/" + nonce
	// **必须按协议分派**：fetchBody 走的是「HTTP 正向代理」语义
	// （绝对 URI 请求行发给候选）。socks4/5 上游不认这种请求行，
	// 会直接 reset —— 2026-11-29 实测：所有 socks 代理由此被判死
	// （「出口 IP 有了，但通用目标不可达: connection reset by peer」），
	// 库存里 socks 系一条都复验不新鲜。
	var body string
	var status int
	var ferr error
	switch strings.ToLower(c.Protocol) {
	case "http", "https", "http_proxy", "http-proxy":
		status, body, ferr = fetchBody(ctx, c, rawURL, generalTargetHost, timeout)
	default:
		status, body, ferr = fetchBodyViaTunnel(ctx, c, rawURL, generalTargetHost, timeout)
	}
	if ferr != nil {
		return ferr
	}
	return generalVerdict(status, body, nonce)
}

// targetRejected 判断通用目标站的状态码是不是「站方自己的态度」。
//
// 通用目标是 ip-api.com 的**免费额度**（实测同一出口 60 次请求第 7 次就 429，
// 且 429 的响应体为空）。这类状态码与「候选没转发」是两件事：前者说明请求
// 确实穿过了候选抵达目标站，只是站方不待见我们。
func targetRejected(status int) bool {
	return status == http.StatusTooManyRequests ||
		status == http.StatusForbidden ||
		status >= 500
}

// generalVerdict 把「通用目标的状态码 + 正文」翻译成判定结论。纯函数。
//
// 判定顺序（2027-01-01 prod 实测驱动）：
//  1. 正文含 nonce → 判活。这是唯一的决定性正向证据。
//  2. 状态码属于站方拒绝 → **没结论**（echo-reject）。请求已经到了目标站，
//     只是被限流/拦截；把它记成候选的连接失败，会让 ip-api 的免费额度窗口
//     变成整池判死（24h 里 `general/*` 占失败总量 18%，其中三成在 30 分钟内
//     又观测到活）。
//  3. 其余（200 但没有 nonce、3xx 落到别的页面）→ 候选没转发，决定性失败。
func generalVerdict(status int, body, nonce string) error {
	if strings.Contains(body, nonce) {
		return nil
	}
	if targetRejected(status) {
		return echoRejectErr("通用目标站返回 HTTP %d（站方限流/拦截，非候选不可达）", status)
	}
	return connectErr("目标未回显下发标记（候选可能没有真的转发）")
}

// fetchBodyViaTunnel 对 socks 系候选：先经它建隧道到目标，再在隧道内发
// 相对请求行（等价于直连目标）。这与 gateway 对 socks 上游的转发方式一致。
//
// 返回状态码与正文：状态码是「目标站自己的态度」的证据，判定见 generalVerdict。
func fetchBodyViaTunnel(ctx context.Context, c Candidate, rawURL, hostHeader string, timeout time.Duration) (int, string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0, "", fmt.Errorf("目标地址无效: %w", err)
	}
	conn, err := DialThroughProxy(ctx, c, HostPort(u), timeout)
	if err != nil {
		return 0, "", err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return 0, "", err
	}
	host := hostHeader
	if host == "" {
		host = u.Host
	}
	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: FreeProxyHunter/1.0\r\nAccept: */*\r\nConnection: close\r\n\r\n",
		u.RequestURI(), host)
	if _, err := io.WriteString(conn, req); err != nil {
		return 0, "", fmt.Errorf("发送请求失败: %w", err)
	}
	br := bufio.NewReader(io.LimitReader(conn, maxBodyBytes))
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet, URL: u})
	if err != nil {
		return 0, "", fmt.Errorf("读取响应失败: %w", err)
	}
	defer resp.Body.Close()
	body, err := readBodyText(resp)
	return resp.StatusCode, body, err
}

// fetchBody 经候选取回目标响应（状态码 + 正文；不解析 IP，供内容判据使用）。
func fetchBody(ctx context.Context, c Candidate, rawURL, hostHeader string, timeout time.Duration) (int, string, error) {
	proxyURL := &url.URL{Scheme: "http", Host: c.Addr()}
	if c.RequireAuth {
		proxyURL.User = url.UserPassword(c.AuthUsername, c.AuthPassword)
	}
	tr := &http.Transport{
		Proxy:             http.ProxyURL(proxyURL),
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return netdirect.DialContext(ctx, network, addr, timeout)
		},
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: timeout}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, "", err
	}
	if hostHeader != "" {
		req.Host = hostHeader
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	body, err := readBodyText(resp)
	return resp.StatusCode, body, err
}

// readBodyText 读取响应正文，不做 IP 解析。
func readBodyText(resp *http.Response) (string, error) {
	// 不看状态码：判据是「正文含 nonce」。ip-api 对非法 query 回 200 + status:"fail"，
	// 偶发 429 也可能带目标真实响应，由调用方的 nonce 判断兜住。
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return "", fmt.Errorf("读取响应体失败: %w", err)
	}
	return string(b), nil
}
