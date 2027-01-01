// SOCKS4 userid 回归测试（2027-01-01）。
//
// 背景：`RequireAuth` 为 false 时旧实现发送**空 userid**（一个孤立的 0x00
// 终止符），而「循环读 userid 直到 NULL」的服务端会把这个 NULL 当成「还没
// 读到 userid 内容」继续等下一个字节，客户端同时在等 8 字节响应 —— 双方
// 互锁到超时。scanner 的 validator 早已用「非空占位 userid（'u'+NULL）」
// 规避这类服务端（free-proxy-scanner/internal/scanner/validator/
// post_validate_socks4.go:129），shared/liveness 这份下沉实现没有跟着改。
//
// **这次修复值多少（现场 A/B 实测，2027-01-01，vps-lax）**：从 prod 取 60 条
// 在役 socks4，空 userid 与占位 userid 两套报文各握手一次 ——
// 旧 59/60 成功、新 59/60 成功、差异 0 条。即该互锁在本批真实代理里没有被
// 触发，所以它是协议正确性问题与对客网关攻击面，**不是 prod 误杀的主因**。
// 不要拿它当误杀解释引用。

package liveness

import (
	"io"
	"net"
	"testing"
	"time"
)

// socks4PlaceholderUserid 必须非空：空了就会触发上面说的互锁。
const socks4TestPlaceholder = "u"

// TestSOCKS4RequestCarriesNonEmptyUserid 锁死「生产环境发出的 SOCKS4 请求里
// userid 段非空」这条语义：空 userid 是上面互锁的唯一触发条件。
func TestSOCKS4RequestCarriesNonEmptyUserid(t *testing.T) {
	cases := []struct {
		name    string
		c       Candidate
		wantHas bool
	}{
		{"无认证（prod 绝大多数 socks4 免费代理）", Candidate{Protocol: "socks4"}, true},
		{"标记要认证但用户名为空", Candidate{Protocol: "socks4", RequireAuth: true}, true},
		{"要认证且有用户名", Candidate{Protocol: "socks4", RequireAuth: true, AuthUsername: "alice"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := buildSOCKS4Request(80, net.ParseIP("93.184.216.34"), "", socks4Userid(tc.c))
			// 纯 SOCKS4（IPv4 目的地）请求布局：
			//   [0]=VER [1]=CMD [2:4]=PORT [4:8]=IP [8:]=userid [0x00]
			if len(req) < 10 {
				t.Fatalf("请求过短：%d 字节", len(req))
			}
			uid := req[8 : len(req)-1] // 去掉终止符
			if tc.wantHas && len(uid) == 0 {
				t.Errorf("userid 为空（只剩终止符）——会与循环读 userid 的服务端互锁")
			}
			if req[len(req)-1] != 0x00 {
				t.Errorf("userid 后缺少 NULL 终止符")
			}
		})
	}
}

// TestSOCKS4HandshakeAgainstLoopUseridServer 端到端复现互锁。
//
// 假服务端刻意按「先跳过第一个字节，再循环读到 NULL」的写法实现——
// 这正是会与空 userid 互锁的那类实现。修复前这个用例会一直卡到 deadline
// （表现为 connect 类失败），修复后应立刻握手成功。
func TestSOCKS4HandshakeAgainstLoopUseridServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	defer ln.Close()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				// 1) 读 8 字节固定头（VER/CMD/PORT/IP）
				hdr := make([]byte, 8)
				if _, err := io.ReadFull(c, hdr); err != nil {
					return
				}
				// 2) 跳过收到的第一个 userid 字节（空 userid 时这就是那个 0x00，
				//    服务端把它当成「内容」而不是终止符）
				if _, err := c.Read(make([]byte, 1)); err != nil {
					return
				}
				// 3) 继续读直到遇到 NULL；空 userid 时永远等不到
				b := make([]byte, 1)
				for {
					if _, err := c.Read(b); err != nil {
						return
					}
					if b[0] == 0x00 {
						break
					}
				}
				// 4) 回 SOCKS4 成功
				_, _ = c.Write([]byte{0x00, 0x5a, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00})
			}(conn)
		}
	}()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("连接假服务端失败: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))

	if err := SOCKS4Handshake(conn, Candidate{Protocol: "socks4"}, "93.184.216.34:80"); err != nil {
		t.Fatalf("SOCKS4 握手失败（空 userid 与服务端互锁）: %v", err)
	}
}
