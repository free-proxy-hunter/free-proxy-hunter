// 经上游代理建立隧道：协议握手（HTTP CONNECT / SOCKS4/4a / SOCKS5）与拨号。
//
// 与业务无关的传输层能力，2026-12-28 从 api-server 的 internal/upstream 下沉
// 到这里，因为 api-server 的在线测试（probe）与 scanner 的本地判活
// （keepalive --mode=local）需要**同一份**隧道实现。
//
// 握手细节出错的表现是「大量 502 且难定位」，集中在一处才能统一加回归测试。

package liveness

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/free-proxy-hunter/free-proxy-shared/netdirect"
)

// CallTimeout 是**单次尝试**（拨号 + 握手，共用同一个 deadline）的上限。
//
// 关键区别：不是「拨号一个上限、握手又一个」。一次尝试只有一个总 deadline，
// 拨号与握手从中共同扣减，所以单次最坏就是 5s。早期版本给两者各设一个
// 上限，导致单次尝试最坏 2×5s=10s，3 次重试 30s，客户端 10~12s 早已放弃
// ——那是 SOCKS5 成功率只有 55% 的真正原因（不是池子问题）。
//
// 4s 的依据：**短尝试 × 多轮**比「长尝试 × 几轮」更容易命中活代理。
const CallTimeout = 4 * time.Second

// Socks5CallTimeout 是 SOCKS5 单次尝试的上限。
//
// SOCKS5 握手比 HTTP CONNECT 多一到两次往返（greeting 协商 + 可选认证 +
// CONNECT 请求/应答），慢代理更容易在这里超时。实测同样代理下 SOCKS5
// 入口成功率比 CONNECT 低 10~15 个百分点，主要来自这一步被更短的 deadline
// 砍断。取值与 CallTimeout 相同而不是更大：单次尝试越长，给定预算里能试的
// 代理就越少。
const Socks5CallTimeout = 4 * time.Second

// DialThroughProxy 建立一条经 c 到 target(host:port) 的已就绪隧道连接。
// 返回的连接可以直接当「到目标的 socket」使用，调用方负责 Close。
func DialThroughProxy(ctx context.Context, c Candidate, target string, timeout time.Duration) (net.Conn, error) {
	// **一次尝试只用一个 deadline**：拨号与握手共用，不能各给一个上限。
	// ctx 也带同一个 deadline，保证整次尝试严格封顶在 CallTimeout。
	dialTO, err := callTimeoutFor(c.Protocol)
	if err != nil {
		return nil, err
	}
	attemptCtx, cancel := context.WithTimeout(ctx, dialTO)
	defer cancel()
	deadline := time.Now().Add(dialTO)
	raw, err := dialTCP(attemptCtx, c.Addr(), dialTO)
	if err != nil {
		return nil, fmt.Errorf("连接上游代理 %s 失败: %w", c.Addr(), err)
	}
	if err := handshake(raw, c, target, deadline); err != nil {
		raw.Close()
		return nil, err
	}
	// 握手阶段用的是短 deadline，隧道建立后必须清掉，否则长传输会被截断。
	_ = raw.SetDeadline(time.Time{})
	return raw, nil
}

// callTimeoutFor 返回该协议单次尝试的超时；不支持的协议直接报错。
//
// 早于拨号就拒绝未知协议：否则会先白拨一次 TCP 再在握手阶段失败。
func callTimeoutFor(protocol string) (time.Duration, error) {
	switch {
	case IsHTTPStyle(protocol):
		return CallTimeout, nil
	case protocol == "socks5":
		return Socks5CallTimeout, nil
	case protocol == "socks4", protocol == "socks4a":
		return CallTimeout, nil
	default:
		return 0, fmt.Errorf("不支持的上游协议: %s", protocol)
	}
}

// handshake 按协议完成到 target 的隧道建立。
// deadline 是**绝对时间点**：拨号已经用掉了一部分，握手只能用剩下的。
func handshake(conn net.Conn, c Candidate, target string, deadline time.Time) error {
	_ = conn.SetDeadline(deadline)
	switch {
	case IsHTTPStyle(c.Protocol):
		return HTTPConnect(conn, c, target)
	case c.Protocol == "socks5":
		return SOCKS5Handshake(conn, c, target)
	case c.Protocol == "socks4", c.Protocol == "socks4a":
		return SOCKS4Handshake(conn, c, target)
	default:
		return fmt.Errorf("不支持的上游协议: %s", c.Protocol)
	}
}

// dialTCP 拨号封装（带 ctx 取消与超时）。
//
// **必须走 netdirect 绕 TUN**：本机 clash TUN 会把 `not from all iif lo`
// 的流量劫持进表 2022，裸 net.Dial 到任意公网 IP 都会「连上」——但那连上的
// 是 clash，不是候选代理。实测（2026-12-01）同一批 SOCKS4 代理：
//   - 裸拨号：got SOCKS4 响应失败: EOF（握手写给 clash，clash 当 HTTP 关了）
//   - 绑定物理网卡源地址拨号：SOCKS4 握手成功、出口 IP = 代理 IP
//
// 复验（probe）早就用了 netdirect，所以库里的 state 是真的；但网关
// 转发这一跳没绕 TUN，导致「库里活、派发必败」。这是整条链路最大的隐藏缺陷。
func dialTCP(ctx context.Context, addr string, timeout time.Duration) (net.Conn, error) {
	// 不能因为没有旧的 ctx 就无限等：timeout 是硬上限。
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return netdirect.DialContext(ctx, "tcp", addr, timeout)
}

// ---- HTTP CONNECT ----

// maxResponseLineLen 是单行响应头的长度上限。
//
// 为什么必须设：`bufio.Reader.ReadString('\n')` 没有长度上限——一个恶意或
// 畸形上游只要发一条永不换行的超长数据流，就能让我们无限分配内存。
// 这是对客网关攻击面里最容易被忽略的一条（上游不可信）。
const maxResponseLineLen = 8 << 10 // 8KB

// maxConnectTargetLen 是 CONNECT 目标地址的长度上限（RFC 允许的合理上限）。
const maxConnectTargetLen = 2 << 10

// HTTPConnect 向 HTTP 代理发送 CONNECT，读出状态行与响应头。
//
// 判定标准是状态码**首位字节为 '2'**，而不是解析整行：
// 免费代理的响应行五花八门（`HTTP/1.0 200 Connection established`、
// `HTTP/1.1 200 OK`、甚至在状态行后面多打一个空格），只要状态码是 2xx
// 就说明隧道已建立。此前用 `statusLine[9]=='2'` 是位置敏感的，
// 一个空格差异就会把可用代理判死。
func HTTPConnect(conn net.Conn, c Candidate, target string) error {
	if len(target) > maxConnectTargetLen {
		return fmt.Errorf("目标地址过长: %d 字节", len(target))
	}
	var sb strings.Builder
	sb.WriteString("CONNECT ")
	sb.WriteString(target)
	sb.WriteString(" HTTP/1.1\r\nHost: ")
	sb.WriteString(target)
	sb.WriteString("\r\n")
	if c.RequireAuth {
		sb.WriteString("Proxy-Authorization: Basic ")
		sb.WriteString(BasicAuth(c.AuthUsername, c.AuthPassword))
		sb.WriteString("\r\n")
	}
	sb.WriteString("\r\n")

	if _, err := io.WriteString(conn, sb.String()); err != nil {
		return fmt.Errorf("发送 CONNECT 失败: %w", err)
	}

	// 用带长度上限的 reader：任何一行超过 maxResponseLineLen 即报错，
	// 不让畸形上游拖垮内存（见常量注释）。
	br := bufio.NewReaderSize(conn, 4096)
	statusLine, err := readBoundedLine(br, maxResponseLineLen)
	if err != nil {
		return fmt.Errorf("读取 CONNECT 响应失败: %w", err)
	}
	code, ok := parseStatusCode(statusLine)
	if !ok {
		return fmt.Errorf("上游返回非 HTTP 响应: %q", strings.TrimSpace(statusLine))
	}
	// 消费剩余响应头。某些代理省略了结束空行或直接紧接隧道数据，
	// 所以「读到非头行」也要停：非头行可能是隧道里第一个数据块的一部分，
	// 丢掉它会让后续 TLS 握手失败。这里按有限的读缓冲处理，
	// 遇空行或非 "名字: 值" 形态即停，不修改任何状态。
	for i := 0; i < 40; i++ {
		line, err := readBoundedLine(br, maxResponseLineLen)
		if err != nil {
			return fmt.Errorf("读取 CONNECT 响应头失败: %w", err)
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			break
		}
		if !strings.Contains(trimmed, ":") {
			break
		}
	}
	if code/100 != 2 {
		return fmt.Errorf("上游代理拒绝 CONNECT: %s", strings.TrimSpace(statusLine))
	}
	return nil
}

// readBoundedLine 读一行（含换行），超过 max 字节即返回错误。
//
// 为了防「上游发永不换行的超长流」导致无限分配内存，这里用
// 逐字节读 + 计数，超限立即报错返回，不会继续读。
//
// 不用 ReadString 是因为它没有长度上限；不用 ReadSlice 是因为它在缓冲区
// 满时返回 ErrBufferFull，与 net.Pipe 这类同步连接配合容易读不满而卡住。
func readBoundedLine(br *bufio.Reader, max int) (string, error) {
	var out strings.Builder
	for out.Len() <= max {
		b, err := br.ReadByte()
		if err != nil {
			return out.String(), err
		}
		_ = out.WriteByte(b)
		if b == '\n' {
			return out.String(), nil
		}
	}
	return "", fmt.Errorf("响应行超过 %d 字节上限", max)
}

// parseStatusCode 从状态行解析三位状态码。
func parseStatusCode(line string) (int, bool) {
	fields := strings.Fields(strings.TrimSpace(line))
	if len(fields) < 2 || !strings.HasPrefix(fields[0], "HTTP/") {
		return 0, false
	}
	code, err := strconv.Atoi(fields[1])
	if err != nil || code < 100 || code > 599 {
		return 0, false
	}
	return code, true
}

// BasicAuth 计算 Basic 认证串。
func BasicAuth(user, pass string) string {
	return base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
}

// HostPort 从 URL 取 host:port（缺省端口 80），供隧道目标使用。
func HostPort(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = "80"
	}
	return net.JoinHostPort(u.Hostname(), port)
}
