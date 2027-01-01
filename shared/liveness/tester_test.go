package liveness

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/free-proxy-hunter/free-proxy-shared/ipcheck"
)

// startFakeHTTPProxy 起一个最小的正向代理：接受 CONNECT 并双向转发。
// 用来验证 fetchEgress 真的经代理取回了应用层响应，而不是只拨通了连接。
func startFakeHTTPProxy(t *testing.T) (string, int) {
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
			go handleFakeProxyConn(conn)
		}
	}()

	addr := ln.Addr().(*net.TCPAddr)
	return "127.0.0.1", addr.Port
}

func handleFakeProxyConn(conn net.Conn) {
	defer conn.Close()
	br := bufio.NewReader(conn)

	line, err := br.ReadString('\n')
	if err != nil {
		return
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return
	}

	// 正向请求（绝对 URI GET）：直接回一个带出口 IP 的回显响应。
	if fields[0] != http.MethodConnect {
		body := "当前 IP：203.0.113.9  来自于：XX"
		io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: "+
			fmt.Sprintf("%d", len(body))+"\r\nConnection: close\r\n\r\n"+body)
		return
	}

	for {
		h, err := br.ReadString('\n')
		if err != nil {
			return
		}
		if h == "\r\n" || h == "\n" {
			break
		}
	}

	target, err := net.DialTimeout("tcp", fields[1], 2*time.Second)
	if err != nil {
		io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	defer target.Close()

	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	go io.Copy(target, br)
	io.Copy(conn, target)
}

func TestFetchEgressThroughHTTPProxy(t *testing.T) {
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "当前 IP：203.0.113.9  来自于：XX")
	}))
	defer echo.Close()

	proxyIP, proxyPort := startFakeHTTPProxy(t)
	p := Candidate{IP: proxyIP, Port: proxyPort, Protocol: "http"}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	got, err := fetchEgress(ctx, p, echo.URL+"/ip", 3*time.Second)
	if err != nil {
		t.Fatalf("fetchEgress: %v", err)
	}
	if got.IP != "203.0.113.9" {
		t.Fatalf("egress = %q, want 203.0.113.9", got)
	}
}

// 回显解析的正反例已下沉到 shared/ipcheck（两仓库共用），这里只锁
// 「坏响应不能被当成出口 IP」这条在本环境真实踩过的坑。
func TestFirstIPv4(t *testing.T) {
	cases := map[string]string{
		`{"origin":"1.2.3.4","x":"5.6.7.8"}`: "1.2.3.4",
		"当前 IP：9.8.7.6 来自于：某地":               "9.8.7.6",
		"no ip here":                         "",
	}
	for in, want := range cases {
		if got := ipcheck.ParseIPFromResponse(in); got != want {
			t.Errorf("ParseIPFromResponse(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestServerEgressIPFallsBackToEmpty 回显站全不可达时返回空串，
// 调用方应退化为「不比对出口」而不是把结果判死。
func TestServerEgressIPFallsBackToEmpty(t *testing.T) {
	oldURLs := ipcheck.EchoURLs
	oldIP, oldAt := egressIP, egressAt
	t.Cleanup(func() {
		ipcheck.EchoURLs = oldURLs
		egressIP, egressAt = oldIP, oldAt
	})
	ipcheck.EchoURLs = []string{"http://127.0.0.1:1/x"}
	egressIP, egressAt = "", time.Time{}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if got := ServerEgressIP(ctx); got != "" {
		t.Fatalf("ServerEgressIP = %q, want empty", got)
	}
}

// TestVerifyGeneralTargetRejectsFakeProxy 用真实网络验证假候选被拒。
// 依赖部署环境的透明代理（本机与生产节点一致），无网络时跳过。
func TestVerifyGeneralTargetRejectsFakeProxy(t *testing.T) {
	if testing.Short() {
		t.Skip("short 模式跳过真实网络用例")
	}
	// 不存在的 IP：修复前会因 TUN 代答而「成功」，修复后必须失败。
	for _, cand := range []struct {
		ip   string
		port int
	}{{"1.2.3.4", 80}, {"192.0.2.1", 80}} {
		p := Candidate{IP: cand.ip, Port: cand.port, Protocol: "http"}
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		err := verifyGeneralTarget(ctx, p, 10*time.Second)
		cancel()
		if err == nil {
			t.Fatalf("不存在的候选 %s:%d 通过了通用目标验证——TUN 代答问题复发", cand.ip, cand.port)
		}
		t.Logf("%s:%d 正确拒绝: %v", cand.ip, cand.port, err)
	}
}
