// Package ipcheck 是「从 HTTP 响应里判定 / 提取出口 IP」的唯一实现。
//
// 归属 shared 的理由（docs/ARCHITECTURE.md §3）：两个仓库在用
// （scanner 的准入判据 + api-server 的复验判据）、无业务语义（只知道
// 「IP」「HTTP 响应」）、API 稳定。
//
// 这件事以前在两边各写了一份，而且**已经漂移**：
//   - scanner 那份有「响应形态校验」（isPlausibleIPEcho）——扫描节点经透明
//     代理时回显站可能被劫持成 HTML 错误页，里面含任意公网 IP，不校验形态就
//     会把错误页里的 IP 当成出口 IP 永久缓存；
//   - api-server 那份直接用裸正则取第一个 IPv4，既没有形态校验，也不排除
//     内网地址（Result.EgressIP 可能是 10.x）。
//
// 判定转发是否成立的主证据（目标站回显 nonce）不在这里——它是业务判据，
// 两边各自保留。这里只收敛「怎么从一段响应里可靠地读出出口 IP」。
package ipcheck

import (
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
)

// EchoURLs 是回显站候选列表，顺序即尝试顺序。
//
// 选站标准要同时看**两个视角**，只看本机直连快慢会害了海外代理：
//
//   - 本机直连：国内站(myip.ipip.net / ip.3322.net) 0.1-0.2s 最快；
//   - 经海外代理：国内站反而要 3-4s（实测 192.252.220.89 经 socks5 到
//     myip.ipip.net 3.96s，到 ident.me 仅 1.1s）。免费代理绝大多数出口在
//     海外，把国内站放首位会让它们在前两个站就耗掉 8s 复验预算的大半。
//
// 因此顺序改为「海外可达且快」在前：
//   - ident.me / ifconfig.me/ip：纯文本，经海外代理 0.4-1.1s
//   - ipinfo.io/json：JSON("ip" 字段)，0.6s
//   - myip.ipip.net / ip.3322.net：国内快、海外慢，放中段兜底
//   - ip-api.com/json：JSON("query" 字段)，最慢约 3s，放最后
//
// 已移除的站点（不要加回来）：
//   - httpbin.org/ip：实测直连 5s 超时，作为首个站点会拖慢每一轮；
//   - api.ipify.org：本机只有 IPv6 可达，而判定只接受 IPv4；
//   - ip.sb：回显 IPv6。
//
// 多站冗余的意义：代理出口可能拦截个别站点或丢连接，单站失败不代表代理不
// 转发；站点越多，「取不到出口 IP」的误杀越少。
var EchoURLs = []string{
	"http://ident.me",
	"http://ifconfig.me/ip",
	"http://ipinfo.io/json",
	"http://ip.3322.net",
	"http://myip.ipip.net",
	"http://ip-api.com/json",
}

const (
	// DefaultEchoAttempts 是单次判定里最多试几个回显站。
	DefaultEchoAttempts = 3
	// MaxBodyBytes 是单次回显响应体的读取上限。
	MaxBodyBytes = 64 << 10
)

// IPv4Pattern 匹配响应体里出现的 IPv4 字面量（带词边界，避免把
// 1.2.3.4.5 这类版本号切出一个假地址）。
var IPv4Pattern = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)

// jsonFieldPatterns 是回显站返回 JSON 时的字段名。按顺序尝试：
// ip / origin 是 ipinfo、httpbin 的形态；query 是 ip-api 的形态；
// ipaddress / client_ip 是少数其它服务。
var jsonFieldPatterns = []*regexp.Regexp{
	regexp.MustCompile(`"ip"\s*:\s*"(\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3})`),
	regexp.MustCompile(`"origin"\s*:\s*"(\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3})`),
	regexp.MustCompile(`"query"\s*:\s*"(\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3})`),
	regexp.MustCompile(`"ipaddress"\s*:\s*"(\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3})`),
	regexp.MustCompile(`"client_ip"\s*:\s*"(\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3})`),
}

// IsPublicIPv4 判断字符串是否为可用的公网 IPv4。
//
// 排除私有（RFC1918）、回环、未指定、链路本地（169.254/16）。
// 注意 TEST-NET 网段（192.0.2.0/24、198.51.100.0/24、203.0.113.0/24）
// 不算私有，允许返回——测试与文档示例大量使用它们。
func IsPublicIPv4(s string) bool {
	ip := net.ParseIP(s)
	if ip == nil {
		return false
	}
	v4 := ip.To4()
	if v4 == nil {
		return false
	}
	if ip.IsPrivate() || ip.IsLoopback() || ip.IsUnspecified() {
		return false
	}
	if v4[0] == 169 && v4[1] == 254 {
		return false
	}
	return true
}

// FindFirstPublicIPv4 返回文本里第一个公网 IPv4（没有返回空串）。
func FindFirstPublicIPv4(s string) string {
	for _, m := range IPv4Pattern.FindAllString(s, -1) {
		if IsPublicIPv4(m) {
			return m
		}
	}
	return ""
}

// ParseIPFromResponse 从回显响应体里提取出口 IP。
//
// 先按 JSON 字段精确匹配（避免把正文里无关的 IP 当出口），失败再回退到
// 「第一个公网 IPv4」。两者都要求公网地址，内网 IP 不回显。
func ParseIPFromResponse(body string) string {
	for _, re := range jsonFieldPatterns {
		if m := re.FindStringSubmatch(body); len(m) > 1 && IsPublicIPv4(m[1]) {
			return m[1]
		}
	}
	return FindFirstPublicIPv4(body)
}

// LooksLikeIPEcho 判断响应体像不像「IP 回显」，而不是被劫持的 HTML 错误页。
//
// 规则：
//   - 含 HTML 标签 → 不认（CDN 错误页、登录页等劫持形态）；
//   - 含已知 JSON 字段名 → 认（ParseIPFromResponse 已校验公网地址）；
//   - 去空白后就是该 IP 本身 → 认（ident.me / ifconfig.me/ip 的形态）；
//   - 短文本（<512B）里恰好一个公网 IP → 认（myip.ipip.net / ip.3322.net 的形态）。
//
// 为什么必须校验形态：扫描节点经透明代理时，回显站可能被劫持回一段 HTML，
// 里面恰好含某个公网 IP。不校验就会把错误页里的 IP 当成「自身出口」永久缓存，
// 之后所有出口比对都失真。
func LooksLikeIPEcho(body, ip string) bool {
	low := strings.ToLower(body)
	if strings.Contains(low, "<html") || strings.Contains(low, "<!doctype") ||
		strings.Contains(low, "<head") || strings.Contains(low, "<script") {
		return false
	}
	if strings.Contains(low, `"ip"`) || strings.Contains(low, `"origin"`) ||
		strings.Contains(low, `"query"`) || strings.Contains(low, `"ipaddress"`) ||
		strings.Contains(low, `"client_ip"`) {
		return true
	}
	trimmed := strings.TrimSpace(body)
	if trimmed == ip {
		return true
	}
	if len(trimmed) < 512 {
		matches := IPv4Pattern.FindAllString(body, -1)
		if len(matches) == 1 {
			return IsPublicIPv4(matches[0])
		}
	}
	return false
}

// IsSuccessStatus 报告 HTTP 状态码是否算「成功取到回显」（2xx）。
// 错误页也可能含 IP，所以解析正文前必须先过这一关。
func IsSuccessStatus(code int) bool {
	return code >= http.StatusOK && code < http.StatusMultipleChoices
}

// RawHasSuccessStatus 检查原始 HTTP 响应文本的状态行是否 2xx。
//
// SOCKS4 路径直接读 net.Conn，拿到的是一段原始字节，不能交给 http.Client
// 过滤 4xx/5xx，因此需要这个版本。
func RawHasSuccessStatus(raw string) bool {
	lineEnd := strings.IndexByte(raw, '\n')
	if lineEnd < 0 {
		return false
	}
	fields := strings.Fields(raw[:lineEnd])
	if len(fields) < 2 || !strings.HasPrefix(fields[0], "HTTP/") {
		return false
	}
	code := 0
	for _, ch := range fields[1] {
		if ch < '0' || ch > '9' {
			return false
		}
		code = code*10 + int(ch-'0')
	}
	return IsSuccessStatus(code)
}

// ReadBody 读取响应体（限长），失败返回已读到的部分。
func ReadBody(resp *http.Response, limit int64) string {
	if resp == nil || resp.Body == nil {
		return ""
	}
	if limit <= 0 {
		limit = MaxBodyBytes
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, limit))
	return string(b)
}
