// Package netdirect 提供「绕开透明代理 TUN」的 TCP 拨号。
//
// 背景（2026-11-25 排查，详见 internal/scanner/validator/forward_proof_real.go
// 文件头与 goal-evidence/http-proxy-false-positive-root-cause.md 的续篇）：
// 扫描节点跑着 clash TUN，`ip rule` 把 `not from all iif lo` 的流量推进
// 表 2022（默认路由 dev Meta）。于是进程 connect(任意公网 IP:80) 时，内核
// 并不把 SYN 发到那个地址，而是送进 TUN，由 clash 接管。
//
// clash 开着 sniffer，会从 HTTP 请求行解析出真实目标，**自己**代为转发，
// 与被 connect 的候选地址无关。结果就是「经候选访问目标、看响应是否回显
// nonce」这类判据在本环境下恒真——实测把不存在的 1.2.3.4:80 喂进去也能
// 拿到 httpbin 的真实回显。这是 http 代理误报的根本原因。
//
// 绕开它的办法是**源地址绑定**：把 socket 的源 IP 固定为物理网卡地址后，
// 路由查找会走 main 表（物理网卡）而不再命中 `iif lo lookup 2022`，SYN 就
// 真的发到候选地址了。实测源绑定后：真目标仍回显 nonce，Cloudflare 边缘
// 回 403 且不含 nonce，不存在的 IP 直接超时——判据恢复区分力。
//
// 只在目标是公网地址时绑定：回环目标（单元测试注入的本地回显）不经过 TUN，
// 绑定到物理网卡反而会让 connect 失败。
package netdirect

// 共享库版本：扫描器与 api-server 共用这一份实现。
// 收录标准见仓库根 docs/ARCHITECTURE.md §3。

import (
	"bufio"
	"context"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/proxy"
)

var (
	mu         sync.Mutex
	srcIP      net.IP
	forceIface string
	detected   bool
)

// SetInterface 显式指定绕 TUN 时使用的物理网卡名（如 enp5s0、eno2）。
// 传空字符串表示回到自动探测。自动探测对生产节点成立，一般无需调用。
func SetInterface(name string) {
	mu.Lock()
	defer mu.Unlock()
	forceIface = name
	detected = false
	srcIP = nil
}

// SourceIP 返回当前用于绕 TUN 的源地址（nil 表示未启用，退回普通拨号）。
func SourceIP() net.IP {
	mu.Lock()
	defer mu.Unlock()
	if !detected {
		detected = true
		srcIP = detectSourceLocked()
	}
	return srcIP
}

func detectSourceLocked() net.IP {
	name := forceIface
	if name == "" {
		name = defaultRouteInterface()
	}
	if name == "" || !isPhysicalIface(name) {
		return nil
	}
	ifi, err := net.InterfaceByName(name)
	if err != nil {
		return nil
	}
	addrs, err := ifi.Addrs()
	if err != nil {
		return nil
	}
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok {
			if ip4 := ipn.IP.To4(); ip4 != nil {
				return ip4
			}
		}
	}
	return nil
}

// isPhysicalIface 排除回环、TUN、VPN 等不适合绑定的网卡。
func isPhysicalIface(name string) bool {
	low := strings.ToLower(name)
	for _, bad := range []string{"lo", "tun", "tap", "meta", "utun", "wg", "ppp", "dummy"} {
		if low == bad {
			return false
		}
	}
	return true
}

// defaultRouteInterface 从 /proc/net/route 取 main 表里默认路由（目标与掩码
// 均为 0、带 RTF_UP|RTF_GATEWAY）中 metric 最小的网卡名。
//
// 该文件只反映 main 路由表，TUN 的路由在表 2022，天然被排除。
// 每行格式：Iface Destination Gateway Flags RefCnt Use Metric Mask MTU Window IRTT
func defaultRouteInterface() string {
	f, err := os.Open("/proc/net/route")
	if err != nil {
		return ""
	}
	defer f.Close()

	best, bestMetric := "", -1
	sc := bufio.NewScanner(f)
	first := true
	for sc.Scan() {
		if first {
			first = false
			continue
		}
		fields := strings.Fields(sc.Text())
		if len(fields) < 8 || fields[1] != "00000000" || fields[7] != "00000000" {
			continue
		}
		flags, ferr := strconv.ParseUint(fields[3], 16, 32)
		if ferr != nil || flags&0x3 != 0x3 { // RTF_UP | RTF_GATEWAY
			continue
		}
		metric, merr := strconv.Atoi(fields[6])
		if merr != nil {
			metric = 0
		}
		if bestMetric < 0 || metric < bestMetric {
			best, bestMetric = fields[0], metric
		}
	}
	return best
}

// Dial 与 net.DialTimeout 等价，但在目标为公网地址且已解析到物理网卡
// 源地址时绑定源 IP，从而绕开 TUN 透明代理。
func Dial(network, address string, timeout time.Duration) (net.Conn, error) {
	src := SourceIP()
	if src == nil || isLoopbackAddr(address) || isIPv6Addr(address) {
		return net.DialTimeout(network, address, timeout)
	}

	d := &net.Dialer{Timeout: timeout}
	switch network {
	case "tcp", "tcp4", "":
		d.LocalAddr = &net.TCPAddr{IP: src}
		network = "tcp"
	case "udp", "udp4":
		d.LocalAddr = &net.UDPAddr{IP: src}
	default:
		return net.DialTimeout(network, address, timeout)
	}
	return d.Dial(network, address)
}

// DialContext 是 Dial 的 context 版本，供 http.Transport 使用。
func DialContext(ctx context.Context, network, address string, timeout time.Duration) (net.Conn, error) {
	src := SourceIP()
	if src == nil || isLoopbackAddr(address) || isIPv6Addr(address) {
		d := &net.Dialer{Timeout: timeout}
		return d.DialContext(ctx, network, address)
	}

	d := &net.Dialer{Timeout: timeout}
	switch network {
	case "tcp", "tcp4", "":
		d.LocalAddr = &net.TCPAddr{IP: src}
		network = "tcp"
	case "udp", "udp4":
		d.LocalAddr = &net.UDPAddr{IP: src}
	default:
		return d.DialContext(ctx, network, address)
	}
	return d.DialContext(ctx, network, address)
}

// isIPv6Addr 判断 host:port 里的 host 是否是 IPv6 字面量。
//
// 源地址是 IPv4，绑定后向 IPv6 目标拨号会因地址族不匹配而失败；这类连接
// 退回普通拨号（IPv6 目标在扫描场景里极罕见，且不经过 IPv4 TUN 规则）。
func isIPv6Addr(address string) bool {
	host := address
	if h, _, err := net.SplitHostPort(address); err == nil {
		host = h
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.To4() == nil
}

// isLoopbackAddr 判断 host:port 里的 host 是否回环地址。
func isLoopbackAddr(address string) bool {
	host := address
	if h, _, err := net.SplitHostPort(address); err == nil {
		host = h
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// DefaultDirectForward 返回一个走「绕 TUN 拨号」的 SOCKS 链式 Dialer。
//
// 供 x/net/proxy 的 SOCKS5 客户端使用：`proxy.SOCKS5("tcp", addr, nil, d)`。
// scanner 用它做「经候选 SOCKS5 取回显站」的证明；api-server 的网关走
// 自己更完整的 upstream.DialThroughProxy，不需要这个便捷包装。
func DefaultDirectForward(timeout time.Duration) proxy.Dialer {
	return directDialer{timeout: timeout}
}

type directDialer struct{ timeout time.Duration }

func (d directDialer) Dial(network, address string) (net.Conn, error) {
	return Dial(network, address, d.timeout)
}

func (d directDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return DialContext(ctx, network, address, d.timeout)
}
