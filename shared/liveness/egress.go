// 判据的第 1 步：经代理取回显站，拿到它的出口 IP。
//
// 这里只负责「怎么取」（正向 / 隧道 / SOCKS4 / 回显站轮转与重试），
// 「响应里的 IP 怎么解析、怎么判断像不像回显」在 shared/ipcheck，
// 与 scanner 的准入判据共用同一份实现（见该包注释）。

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

	"github.com/free-proxy-hunter/free-proxy-shared/ipcheck"
	"github.com/free-proxy-hunter/free-proxy-shared/netdirect"
)

const (
	maxBodyBytes = ipcheck.MaxBodyBytes
	// egressVerifyAttempts 是一次判定里把全部回显站试完的轮数。代理丢连接
	// 是常态：一轮里每个回显站各试一次，三轮都拿不到公网 IP 才放弃。
	egressVerifyAttempts = 3
)

// fetchEgress 经代理取回显页，返回响应体里的公网 IPv4。
//
// 按协议分派：HTTP 代理先走正向（绝对 URI），失败再走隧道兜底——大量免费
// HTTP 代理只支持正向、不支持 CONNECT，全用隧道会把它们误判为死；SOCKS 系
// 直接走隧道（它们不认绝对 URI 请求行）。
func fetchEgress(ctx context.Context, c Candidate, rawURL string, timeout time.Duration) (string, error) {
	switch strings.ToLower(c.Protocol) {
	case "http", "https", "http_proxy", "http-proxy":
		// 正向与隧道兜底**共享同一个 deadline**（调用方给 timeout 就是这一
		// 次尝试的全部额度）。早期写成「正向 timeout + 隧道再 timeout」，
		// 单次 egress 最坏 2×timeout，把判据总预算吃光：egress 用满后 general
		// 一个毫秒都没有，健康代理被 stage=egress 或 general 的 timeout 误杀
		// （2026-12-30 池审计：124 条抽样里 13 条可用被判死，6 条恰是此类）。
		// 现在用 context deadline 约束整步：正向失败后，只有剩余时间够一次
		// 短隧道尝试才继续，否则如实返回「额度用尽」而不是把总预算拖穿。
		deadline := time.Now().Add(timeout)
		ctx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()

		ip, ferr := fetchForward(ctx, c, rawURL, timeout)
		if ferr == nil {
			return ip, nil
		}
		remain := time.Until(deadline)
		if remain <= 0 {
			return "", ferr
		}
		ip, terr := fetchTunnel(ctx, c, rawURL, remain)
		if terr == nil {
			return ip, nil
		}
		return "", &Error{
			Kind: combinedKind(ErrorKindOf(ferr), ErrorKindOf(terr)),
			Msg:  fmt.Sprintf("正向失败: %v；隧道失败: %v", ferr, terr),
		}
	default:
		return fetchTunnel(ctx, c, rawURL, timeout)
	}
}

// fetchForward 用标准库的 HTTP 代理客户端发正向请求，认证由 URL.User 处理。
func fetchForward(ctx context.Context, c Candidate, rawURL string, timeout time.Duration) (string, error) {
	proxyURL := &url.URL{Scheme: "http", Host: c.Addr()}
	if c.RequireAuth {
		proxyURL.User = url.UserPassword(c.AuthUsername, c.AuthPassword)
	}
	tr := &http.Transport{
		Proxy:             http.ProxyURL(proxyURL),
		DisableKeepAlives: true,
		// 绕开 TUN：本机 clash 的 sniffer 会按请求行里的目标自行代答，
		// 不绕开的话连不存在的 IP 都能「转发成功」（见 shared/netdirect）。
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return netdirect.DialContext(ctx, network, addr, timeout)
		},
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{Transport: tr, Timeout: timeout}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", connectErr("构造请求失败: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", connectErr("正向请求失败: %v", err)
	}
	defer resp.Body.Close()
	return readEchoBody(resp)
}

// fetchTunnel 经上游隧道（HTTP CONNECT / SOCKS4 / SOCKS5，由本包按
// 协议握手）连到回显站，手写一个最小 HTTP 请求。
func fetchTunnel(ctx context.Context, c Candidate, rawURL string, timeout time.Duration) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", connectErr("回显地址无效: %v", err)
	}
	conn, err := DialThroughProxy(ctx, c, HostPort(u), timeout)
	if err != nil {
		// 隧道建不起来：连接/握手类失败（候选自己或它的上游拒连）。
		return "", connectErr("建立隧道失败: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return "", err
	}

	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: FreeProxyHunter/1.0\r\nAccept: */*\r\nConnection: close\r\n\r\n",
		u.RequestURI(), u.Host)
	if _, err := io.WriteString(conn, req); err != nil {
		return "", connectErr("发送请求失败: %v", err)
	}

	br := bufio.NewReader(io.LimitReader(conn, maxBodyBytes))
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet, URL: u})
	if err != nil {
		return "", connectErr("读取回显响应失败: %v", err)
	}
	defer resp.Body.Close()
	return readEchoBody(resp)
}

// readEchoBody 校验状态码、读取正文并提取公网 IPv4。
func readEchoBody(resp *http.Response) (string, error) {
	if !ipcheck.IsSuccessStatus(resp.StatusCode) {
		// 403/429/5xx 是回显站自己的态度（限流、CDN 拦截、站方故障）。
		// 把它记成候选的连接失败，会让「回显站今天不待见我们」变成整池判死，
		// 见 rawerrors.go 的背景说明。
		return "", echoRejectErr("回显站返回 HTTP %d", resp.StatusCode)
	}
	body := ipcheck.ReadBody(resp, maxBodyBytes)
	if ip := ipcheck.ParseIPFromResponse(body); ip != "" {
		return ip, nil
	}
	// 2xx 但没有可解析的出口 IP：这是回显站的内容问题（CDN 错误页、被
	// 改写），不是候选没转发——链路已通，结论不可用。
	return "", echoRejectErr("回显响应中没有可解析的公网出口 IP")
}
