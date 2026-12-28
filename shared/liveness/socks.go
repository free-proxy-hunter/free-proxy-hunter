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

	user := ""
	if c.RequireAuth {
		user = c.AuthUsername
	}

	req := []byte{0x04, 0x01, byte(port >> 8), byte(port & 0xff)}
	ip := net.ParseIP(host)
	use4a := ip == nil || ip.To4() == nil
	if use4a {
		req = append(req, 0x00, 0x00, 0x00, 0x01)
	} else {
		req = append(req, ip.To4()...)
	}
	req = append(req, []byte(user)...)
	req = append(req, 0x00)
	if use4a {
		req = append(req, []byte(host)...)
		req = append(req, 0x00)
	}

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
