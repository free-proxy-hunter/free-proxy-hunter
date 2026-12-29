package liveness

// 隧道能力探针的单元测试。
//
// 只验证**分类正确性**，不依赖外网：
//   - 本机起最小代理，CONNECT 后在**同一条连接**上做自签 TLS 服务端握手
//     → 必须落 ErrKindTunnelLegacy（自签 = 中间人替换的典型形态）；
//   - 代理直接回 405 拒绝 CONNECT → 必须落 ErrKindTunnelConnect；
//   - 预算耗尽（候选不可达）时 Test 仍要返回判活结论，TunnelOK 为未知
//     （nil），而不是把「没跑」当成「不过」。
//
// 真实站点上的表现（example.com 可验证、socks 中间人链路证书失败）在
// prod 实测里记录，见 docs/liveness-architecture.md 的本轮更新。

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// selfSignedCertForTest 生成一张自签证书（主机名 example.com）。
func selfSignedCertForTest(t *testing.T) tls.Certificate {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成密钥: %v", err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "example.com"},
		DNSNames:     []string{"example.com"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("签发证书: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
}

// startRawProxyListener 起一个监听，交给 handler 处理每条连接。
func startRawProxyListener(t *testing.T, handler func(net.Conn)) (string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go handler(conn)
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	return "127.0.0.1", addr.Port
}

// readConnectHead 读完 CONNECT 的请求头，返回首行。
func readConnectHead(t *testing.T, conn net.Conn) string {
	t.Helper()
	br := bufio.NewReader(conn)
	line, err := br.ReadString('\n')
	if err != nil {
		return ""
	}
	for {
		h, err := br.ReadString('\n')
		if err != nil || h == "\r\n" || h == "\n" {
			break
		}
	}
	return line
}

// TestVerifyTunnelCapabilityClassifiesSelfSigned 自签证书必须落 TunnelLegacy。
func TestVerifyTunnelCapabilityClassifiesSelfSigned(t *testing.T) {
	cert := selfSignedCertForTest(t)
	host, port := startRawProxyListener(t, func(conn net.Conn) {
		defer conn.Close()
		if !strings.HasPrefix(readConnectHead(t, conn), http.MethodConnect+" ") {
			return
		}
		io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
		// 同一条连接上扮演 TLS 服务端：客户端会在收到 200 后立刻发 ClientHello。
		tc := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{cert}})
		_ = tc.Handshake()
	})
	c := Candidate{IP: host, Port: port, Protocol: "http"}
	err := verifyTunnelCapability(context.Background(), c, 2*time.Second)
	if err == nil {
		t.Fatalf("自签证书链路被当成可用隧道")
	}
	if got := ErrorKindOf(err); got != ErrKindTunnelLegacy {
		t.Fatalf("分类 = %v, want tunnel-tls（错误: %v）", got, err)
	}
}

// TestVerifyTunnelCapabilityClassifiesConnectRejected 拒绝 CONNECT 落 TunnelConnect。
func TestVerifyTunnelCapabilityClassifiesConnectRejected(t *testing.T) {
	host, port := startRawProxyListener(t, func(conn net.Conn) {
		defer conn.Close()
		readConnectHead(t, conn)
		io.WriteString(conn, "HTTP/1.1 405 Method Not Allowed\r\n\r\n")
	})
	c := Candidate{IP: host, Port: port, Protocol: "http"}
	err := verifyTunnelCapability(context.Background(), c, 2*time.Second)
	if err == nil {
		t.Fatalf("CONNECT 405 被当成可用隧道")
	}
	if got := ErrorKindOf(err); got != ErrKindTunnelConnect {
		t.Fatalf("分类 = %v, want tunnel-connect（错误: %v）", got, err)
	}
}

// TestTunnelProbeSkippedLeavesUnknown 没跑探针时 TunnelOK 必须是 nil（未知）。
//
// 这条守的是「没跑 ≠ 不过」：把「预算不够」写成 false 会让池里所有慢代理
// 被挡在 HTTPS 池外，等于用缺省值制造伪证据。
func TestTunnelProbeSkippedLeavesUnknown(t *testing.T) {
	got := Test(context.Background(), Candidate{IP: "127.0.0.1", Port: 1, Protocol: "http"}, time.Millisecond)
	if got.Alive {
		t.Fatalf("不可达候选被判活")
	}
	if got.TunnelOK != nil {
		t.Fatalf("没跑探针却给出结论 %v（必须是未知 nil）", *got.TunnelOK)
	}
}
