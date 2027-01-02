// Package liveness 是「代理此刻还能不能用」的**唯一判据实现**。
//
// ## 为什么在 shared/
//
// 判据必须只有一份（否则「这边说活、网关超时」的代理会长期占位，2026-11-29
// 实测）。但「只有一份」不等于「只能在 api-server 里跑」：判据放在
// api-server 的 internal/ 下时，scanner 根本无法 import，只能用 RPC 请
// api-server 代跑，扫描节点的网络位置（境外出口、干净拨号路径）完全用不上。
//
// 因此把判据与它依赖的传输层下沉到这里：**规则唯一**不变，**执行位置**
// 可以在 api-server 内置 prober，也可以在 scanner 的 `keepalive --mode=local`。
// 背景见装配仓库 docs/liveness-architecture.md。
//
// ## 判据是什么
//
// 三步走，与 scanner 的「发现准入」判据刻意不同（那套是宽判据，10s，含
// 匿名度分类，用在保活上会与网关 5s 打架）：
//
//  1. egress（egress.go）：经代理取回显站，拿它的出口 IP；
//  2. nonce 回显（test.go 的 verifyGeneralTarget）：经代理向一个不挂 CDN 的
//     通用目标下发随机 nonce，目标站必须把它回显回来；
//  3. 两步都过才 Alive。
//
// **唯一可靠证据是「目标站回显了我们随机下发的 nonce」**：本机出口跑着
// clash TUN + sniffer，它会按请求行里的目标自行代答，连不存在的 IP 都能
// 「转发成功」（2026-11-25 实测经不存在的 1.2.3.4:80 请求 ip-api 照样成功）。
//
// ## 依赖方向
//
//	本包只依赖 shared/ipcheck、shared/netdirect 与标准库；
//	**不得** import 任何子仓库的 internal 包（Candidate 就是为此存在的
//	最小入参：shared 看不到 model.Proxy）。
//
// ## 收录标准
//
// 与 shared/ipcheck、shared/netdirect 同属「≥2 个仓库在用 + 有测试」的共享
// 底层能力（见装配仓库 docs/ARCHITECTURE.md §3）。
package liveness

import (
	"net"
	"strconv"
)

// Candidate 是一个待判定的代理候选。
//
// 与 api-server 的 model.Proxy 解耦：判据与传输层真正需要的只有这 6 个字段。
// 调用方做一行映射即可（`Candidate{IP: p.IP, Port: p.Port, ...}`），
// scanner 侧从领取到的任务直接构造，不引入任何 api-server 依赖。
type Candidate struct {
	IP           string
	Port         int
	Protocol     string
	RequireAuth  bool
	AuthUsername string
	AuthPassword string
}

// Addr 返回候选的 host:port（**拨号**用：IPv6/域名必须带方括号）。
func (c Candidate) Addr() string {
	return net.JoinHostPort(c.IP, strconv.Itoa(c.Port))
}

// Key 返回候选的进程内唯一键（**日志 / 健康记忆 / 去重**用）。
//
// 与 Addr 的区别：Addr 是拨号形态（net.JoinHostPort，IPv6 带方括号）；
// Key 是身份形态（`ip:port` 字面拼接），因为健康记忆、选池 hot-skip、
// 已试集合都按它做 map 键，且历史上就是 `ip:port` 拼接——改成 JoinHostPort
// 会让 IPv6 代理的键在不同位置不一致。
func (c Candidate) Key() string {
	return c.IP + ":" + strconv.Itoa(c.Port)
}

// TunnelCapableProtocols 是「按协议语义**保证**能做到 TCP 隧道」的集合，
// 用于选池优先序（哪些协议可以无条件排进隧道档），**不是探针准入判据**。
//
// 不包含 http/https：免费 HTTP 代理里有相当一部分会把 CONNECT 关掉或回 5xx，
// 所以不能把它们「保证」进隧道档。但这只是保证集，不代表其余协议不能探：
// HTTP 代理本来就有 CONNECT 语义（DialThroughProxy 对 IsHTTPStyle 走 HTTPConnect），
// 能不能过要由真实拨号说了算——2027-01-02 prod 实测，新入库的 http 条目
// 78.7%（122/155）能过 CONNECT + 证书校验，与 socks 系（72%~77%）同档。
// 把这张表当探针过滤器会把六成 HTTPS 供给挡在档案外
// （取证见 docs/audits/2027-01-02-scanner-funnel-baseline.md §7）。
var TunnelCapableProtocols = []string{"socks5", "socks4", "socks4a"}

// IsHTTPStyle 报告该协议是否属于「HTTP 代理语义」（支持 CONNECT 与正向转发）。
//
// https 只是「上游代理自身用 TLS 接收入口」的历史标记，免费代理库存里
// 实际全是明文；按 HTTP 语义处理即可。
func IsHTTPStyle(protocol string) bool {
	switch protocol {
	case "http", "https", "http_proxy", "http-proxy":
		return true
	}
	return false
}
