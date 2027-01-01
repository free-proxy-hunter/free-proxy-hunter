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

// echoReply 是一次回显站尝试的原始结果：解析出的公网 IPv4 + 原始正文。
//
// 正文是必须带出来的：判据要拿它做形态校验（ipcheck.LooksLikeIPEcho），
// 否则被劫持成 HTML 错误页的 2xx 响应里那个 IP 会被当成出口。
type echoReply struct {
	IP   string // 响应体里解析出的公网 IPv4（形态是否合法由调用方校验）
	Body string // 原始响应正文
}

// fetchEgress 经代理取回显页，返回响应体里的公网 IPv4 与原始正文。
//
// 按协议分派：HTTP 代理先走正向（绝对 URI），失败再走隧道兜底——大量免费
// HTTP 代理只支持正向、不支持 CONNECT，全用隧道会把它们误判为死；SOCKS 系
// 直接走隧道（它们不认绝对 URI 请求行）。
func fetchEgress(ctx context.Context, c Candidate, rawURL string, timeout time.Duration) (echoReply, error) {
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

		rep, ferr := fetchForward(ctx, c, rawURL, timeout)
		if ferr == nil {
			return rep, nil
		}
		remain := time.Until(deadline)
		if remain <= 0 {
			return echoReply{}, ferr
		}
		rep, terr := fetchTunnel(ctx, c, rawURL, remain)
		if terr == nil {
			return rep, nil
		}
		return echoReply{}, &Error{
			Kind: combinedKind(ErrorKindOf(ferr), ErrorKindOf(terr)),
			Msg:  fmt.Sprintf("正向失败: %v；隧道失败: %v", ferr, terr),
		}
	default:
		return fetchTunnel(ctx, c, rawURL, timeout)
	}
}

// fetchForward 用标准库的 HTTP 代理客户端发正向请求，认证由 URL.User 处理。
func fetchForward(ctx context.Context, c Candidate, rawURL string, timeout time.Duration) (echoReply, error) {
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
		return echoReply{}, connectErr("构造请求失败: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return echoReply{}, connectErr("正向请求失败: %v", err)
	}
	defer resp.Body.Close()
	rep, err := readEchoBody(resp)
	if err != nil {
		return echoReply{}, err
	}
	return rep, nil
}

// fetchTunnel 经上游隧道（HTTP CONNECT / SOCKS4 / SOCKS5，由本包按
// 协议握手）连到回显站，手写一个最小 HTTP 请求。
func fetchTunnel(ctx context.Context, c Candidate, rawURL string, timeout time.Duration) (echoReply, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return echoReply{}, connectErr("回显地址无效: %v", err)
	}
	conn, err := DialThroughProxy(ctx, c, HostPort(u), timeout)
	if err != nil {
		// 隧道建不起来：连接/握手类失败（候选自己或它的上游拒连）。
		return echoReply{}, connectErr("建立隧道失败: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return echoReply{}, err
	}

	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: FreeProxyHunter/1.0\r\nAccept: */*\r\nConnection: close\r\n\r\n",
		u.RequestURI(), u.Host)
	if _, err := io.WriteString(conn, req); err != nil {
		return echoReply{}, connectErr("发送请求失败: %v", err)
	}

	br := bufio.NewReader(io.LimitReader(conn, maxBodyBytes))
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet, URL: u})
	if err != nil {
		return echoReply{}, connectErr("读取回显响应失败: %v", err)
	}
	defer resp.Body.Close()
	rep, err := readEchoBody(resp)
	if err != nil {
		return echoReply{}, err
	}
	return rep, nil
}

// readEchoBody 校验状态码、读取正文并提取公网 IPv4，同时带出正文供
// 调用方做形态校验（见 echoReply 的说明）。
func readEchoBody(resp *http.Response) (echoReply, error) {
	if !ipcheck.IsSuccessStatus(resp.StatusCode) {
		// 403/429/5xx 是回显站自己的态度（限流、CDN 拦截、站方故障）。
		// 把它记成候选的连接失败，会让「回显站今天不待见我们」变成整池判死，
		// 见 rawerrors.go 的背景说明。
		return echoReply{}, echoRejectErr("回显站返回 HTTP %d", resp.StatusCode)
	}
	body := ipcheck.ReadBody(resp, maxBodyBytes)
	ip := ipcheck.ParseIPFromResponse(body)
	if ip == "" {
		// 2xx 但没有可解析的出口 IP：这是回显站的内容问题（CDN 错误页、被
		// 改写），不是候选没转发——链路已通，结论不可用。
		return echoReply{}, echoRejectErr("回显响应中没有可解析的公网出口 IP")
	}
	// 形态校验（2027-01-02）：**解析出 IP 不等于拿到了回显**。prod 实测里
	// 回显站会回 2xx 的 HTML 错误页（nginx 500 / CDN 拦截页），页里恰好含
	// 一个公网 IPv4——只看状态码和正则就会把这个 IP 当成候选的出口，于是一条
	// 根本没被证明在转发的代理拿到「活」的证据（shared/ipcheck 包注释第
	// 8-13 行记录的正是这个漂移）。规则与 scanner 准入侧共用同一实现。
	if !ipcheck.LooksLikeIPEcho(body, ip) {
		return echoReply{}, echoRejectErr("回显响应形态不像 IP 回显（疑似劫持页，解析出 %s）", ip)
	}
	return echoReply{IP: ip, Body: body}, nil
}
