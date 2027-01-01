// 协议握手：SOCKS4/4a 与 SOCKS5（RFC 1928 / 1929）。
//
// 2026-12-28 从 api-server internal/upstream 下沉到 shared/liveness。

package liveness

import (
	"fmt"
	"io"
	"net"
	"strconv"
)

// ---- SOCKS ----
// SOCKS5Handshake 手写 SOCKS5 握手（RFC 1928）：
// greeting → 可选用户名/密码子协商（RFC 1929）→ CONNECT。
//
// 不用 x/net/proxy 的 dialer：我们的 raw 连接已经建立（为了统一超时与
// 错误信息），再让 dialer 自己拨一次会多一条连接，也拿不到同一套错误
// 语义。手写反而可控。
func SOCKS5Handshake(conn net.Conn, c Candidate, target string) error {
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		return fmt.Errorf("目标地址无效: %s: %w", target, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return fmt.Errorf("目标端口无效: %s", portStr)
	}

	needAuth := c.RequireAuth
	greeting := []byte{0x05, 0x01, 0x00} // 无认证
	if needAuth {
		// 同时给出「无认证」与「用户名/密码」，让代理自己选；
		// 很多免费 SOCKS5 代理声称要认证却直接回 0x00。
		greeting = []byte{0x05, 0x02, 0x00, 0x02}
	}
	if _, err := conn.Write(greeting); err != nil {
		return fmt.Errorf("SOCKS5 greeting 失败: %w", err)
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil {
		return fmt.Errorf("SOCKS5 greeting 响应失败: %w", err)
	}
	if reply[0] != 0x05 {
		return fmt.Errorf("非 SOCKS5 响应: %d", reply[0])
	}

	switch reply[1] {
	case 0x00:
		// 代理选了无认证：即便库存标记 require_auth 也照常继续。
	case 0x02:
		if err := socks5UserPass(conn, c.AuthUsername, c.AuthPassword); err != nil {
			return err
		}
	default:
		return fmt.Errorf("SOCKS5 无可用认证方式: %d", reply[1])
	}

	req := []byte{0x05, 0x01, 0x00, 0x00} // VER CMD RSV ATYP
	if ip := net.ParseIP(host); ip != nil && ip.To4() != nil {
		req[3] = 0x01
		req = append(req, ip.To4()...)
	} else if ip := net.ParseIP(host); ip != nil {
		req[3] = 0x04
		req = append(req, ip.To16()...)
	} else {
		if len(host) > 255 {
			return fmt.Errorf("目标域名过长: %s", host)
		}
		req[3] = 0x03
		req = append(req, byte(len(host)))
		req = append(req, []byte(host)...)
	}
	req = append(req, byte(port>>8), byte(port&0xff))
	if _, err := conn.Write(req); err != nil {
		return fmt.Errorf("SOCKS5 CONNECT 发送失败: %w", err)
	}

	resp := make([]byte, 4)
	if _, err := io.ReadFull(conn, resp); err != nil {
		return fmt.Errorf("SOCKS5 CONNECT 响应失败: %w", err)
	}
	if resp[0] != 0x05 {
		return fmt.Errorf("SOCKS5 CONNECT 非法版本: %d", resp[0])
	}
	if resp[1] != 0x00 {
		return fmt.Errorf("SOCKS5 连接被拒绝: code=%d", resp[1])
	}
	if err := socks5SkipBoundAddr(conn, resp[3]); err != nil {
		return err
	}
	return nil
}

// socks5UserPass 完成 RFC 1929 用户名/密码认证。
func socks5UserPass(conn net.Conn, user, pass string) error {
	if len(user) > 255 || len(pass) > 255 {
		return fmt.Errorf("SOCKS5 凭据过长")
	}
	req := []byte{0x01, byte(len(user))}
	req = append(req, []byte(user)...)
	req = append(req, byte(len(pass)))
	req = append(req, []byte(pass)...)
	if _, err := conn.Write(req); err != nil {
		return fmt.Errorf("SOCKS5 认证发送失败: %w", err)
	}
	rep := make([]byte, 2)
	if _, err := io.ReadFull(conn, rep); err != nil {
		return fmt.Errorf("SOCKS5 认证响应失败: %w", err)
	}
	if rep[1] != 0x00 {
		return fmt.Errorf("SOCKS5 认证失败: %d", rep[1])
	}
	return nil
}

// socks5SkipBoundAddr 读完 CONNECT 响应里的 BND.ADDR + BND.PORT，
// 否则残留字节会被当成隧道数据污染后续请求。
func socks5SkipBoundAddr(conn net.Conn, atyp byte) error {
	switch atyp {
	case 0x01, 0x04:
		// 4 或 16 字节地址 + 2 字节端口
		length := 4
		if atyp == 0x04 {
			length = 16
		}
		buf := make([]byte, length+2)
		if _, err := io.ReadFull(conn, buf); err != nil {
			return fmt.Errorf("SOCKS5 响应读取失败: %w", err)
		}
		return nil
	case 0x03:
		l := make([]byte, 1)
		if _, err := io.ReadFull(conn, l); err != nil {
			return fmt.Errorf("SOCKS5 响应读取失败: %w", err)
		}
		buf := make([]byte, int(l[0])+2)
		if _, err := io.ReadFull(conn, buf); err != nil {
			return fmt.Errorf("SOCKS5 响应读取失败: %w", err)
		}
		return nil
	}
	return fmt.Errorf("SOCKS5 响应 atyp 非法: %d", atyp)
}

// socks4PlaceholderUserid 是无凭据场景下 SOCKS4 请求携带的占位 userid。
//
// **userid 永远不能为空**。SOCKS4 请求在 IP 之后是一个变长的 userid 段 +
// NULL 终止符；「循环读 userid 直到 NULL」的服务端实现会把空 userid 的那个
// 孤独 0x00 当成 userid 内容的第一字节，于是继续等下一个字节，而客户端正在
// 等 8 字节握手响应 —— 双方互锁到超时。这类服务端本身可用，是报文把我们
// 送进了死胡同。scanner 的 validator 早就用同样的占位 userid 规避
// （post_validate_socks4.go:129），下沉到 shared 时这条约束漏了。
//
// **它值多少（2027-01-01 现场 A/B 实测）**：从 prod 取 60 条在役 socks4，
// 让「空 userid」与「占位 userid」两套报文各握手一次：
//
//	旧(空) 59/60 成功，新(占位) 59/60 成功，差异 0 条。
//
// 结论要照实记：这个互锁在本批真实代理群体里**没有被触发**，所以它不是
// prod socks4 误杀的主因（我曾据 93% 的恢复率这样归因，已被 A/B 证伪）。
// 修它仍然成立——它是确定的协议层缺陷，属对客网关的攻击面（畸形用户数据
// 不该让上游和服务端互锁），而且成本为零。但不能拿它解释误杀。
const socks4PlaceholderUserid = "u"

// socks4Userid 返回该候选应在 SOCKS4 请求里携带的 userid（必定非空）。
func socks4Userid(c Candidate) string {
	if c.RequireAuth && c.AuthUsername != "" {
		return c.AuthUsername
	}
	return socks4PlaceholderUserid
}

// buildSOCKS4Request 构造 SOCKS4/4a CONNECT 请求。
// ip != nil：纯 SOCKS4（目的地为 IPv4 字面量）。ip == nil：SOCKS4a（域名）。
// domain 非空时按 4a 布局追加域名。userid 由调用方保证非空（见常量注释）。
func buildSOCKS4Request(port int, ip net.IP, domain, userid string) []byte {
	req := []byte{0x04, 0x01, byte(port >> 8), byte(port & 0xff)}
	if ip4 := ip.To4(); ip4 != nil {
		req = append(req, ip4...)
	} else {
		// SOCKS4a marker：0.0.0.x（x != 0）
		req = append(req, 0x00, 0x00, 0x00, 0x01)
	}
	req = append(req, []byte(userid)...)
	req = append(req, 0x00)
	if domain != "" {
		req = append(req, []byte(domain)...)
		req = append(req, 0x00)
	}
	return req
}

// SOCKS4Handshake 手写 SOCKS4/4a 握手。
// 每字节目标走 4a（假 IP 0.0.0.x + 域名）；IPv4 字面量走 4。
func SOCKS4Handshake(conn net.Conn, c Candidate, target string) error {
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		return fmt.Errorf("目标地址无效: %s: %w", target, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return fmt.Errorf("目标端口无效: %s", portStr)
	}

	ip := net.ParseIP(host)
	domain := ""
	if ip == nil || ip.To4() == nil {
		domain = host
	}

	req := buildSOCKS4Request(port, ip, domain, socks4Userid(c))
	if _, err := conn.Write(req); err != nil {
		return fmt.Errorf("SOCKS4 请求发送失败: %w", err)
	}
	resp := make([]byte, 8)
	if _, err := io.ReadFull(conn, resp); err != nil {
		return fmt.Errorf("SOCKS4 响应失败: %w", err)
	}
	if resp[0] != 0x00 {
		return fmt.Errorf("SOCKS4 非法响应: 版本 %d", resp[0])
	}
	if resp[1] != 0x5a {
		return fmt.Errorf("SOCKS4 连接被拒绝: code=%d", resp[1])
	}
	return nil
}
