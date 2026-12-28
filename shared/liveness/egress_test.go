package liveness

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/free-proxy-hunter/free-proxy-shared/ipcheck"
)

// fakeProxyMode 决定测试代理对请求的反应形态。
type fakeProxyMode int

const (
	modeEchoOK        fakeProxyMode = iota // 正常转发回显
	modeEcho429                            // 所有回显站都回 429（回显站按 IP 限流）
	modeEchoJunk                           // 200 但正文没有可解析的 IP（CDN 错误页）
	modeConnectRefuse                      // 握手直接拒绝（上游不转发）
)

// startFakeProxyMode 起一个行为可控的假代理：
//   - 正向请求（绝对 URI）按 mode 回响应；
//   - CONNECT 请求在 modeConnectRefuse 下回 403，其余模式建立隧道。
func startFakeProxyMode(t *testing.T, mode fakeProxyMode) (string, int) {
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
			go handleModeProxyConn(conn, mode)
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	return "127.0.0.1", addr.Port
}

func handleModeProxyConn(conn net.Conn, mode fakeProxyMode) {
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
	writeResp := func(status string, body string) {
		io.WriteString(conn, "HTTP/1.1 "+status+"\r\nContent-Type: text/plain\r\nContent-Length: "+
			fmt.Sprint(len(body))+"\r\nConnection: close\r\n\r\n"+body)
	}
	if fields[0] == http.MethodConnect {
		if mode == modeConnectRefuse {
			io.WriteString(conn, "HTTP/1.1 403 Forbidden\r\n\r\n")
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
		// CONNECT 隧道：回一份「成功取到出口」的正文，供 fetchTunnel 路径用。
		io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
		switch mode {
		case modeEcho429:
			io.WriteString(conn, "HTTP/1.1 429 Too Many Requests\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		case modeEchoJunk:
			io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 15\r\nConnection: close\r\n\r\n<html>blocked!</html>")
		default:
			body := "当前 IP：203.0.113.9  来自于：XX"
			io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: "+fmt.Sprint(len(body))+"\r\nConnection: close\r\n\r\n"+body)
		}
		return
	}
	// 正向请求
	switch mode {
	case modeEcho429:
		writeResp("429 Too Many Requests", "")
	case modeEchoJunk:
		writeResp("200 OK", "<html>blocked by cdn</html>")
	default:
		writeResp("200 OK", "当前 IP：203.0.113.9  来自于：XX")
	}
}

// TestFetchEgressClassifiesEchoRejection 回显站的拒绝必须带 echo-reject
// 分类（不计入连续失败），而不是一律记为连接失败。
func TestFetchEgressClassifiesEchoRejection(t *testing.T) {
	for name, mode := range map[string]fakeProxyMode{
		"429 限流":    modeEcho429,
		"200 但无 IP": modeEchoJunk,
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("NOPE", "")
			proxyIP, proxyPort := startFakeProxyMode(t, mode)
			p := Candidate{IP: proxyIP, Port: proxyPort, Protocol: "http"}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, err := fetchEgress(ctx, p, "http://127.0.0.1:1/x", time.Second)
			if err == nil {
				t.Fatalf("%s：期望失败", name)
			}
			if k := ErrorKindOf(err); k != ErrKindEchoReject {
				t.Fatalf("%s：分类 = %v, want echo-reject（错误：%v）", name, k, err)
			}
		})
	}
}

// TestFetchEgressClassifiesConnectFailure 连不上候选本身必须是 connect 类。
func TestFetchEgressClassifiesConnectFailure(t *testing.T) {
	p := Candidate{IP: "127.0.0.1", Port: 1, Protocol: "socks5"} // 端口无监听
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := fetchEgress(ctx, p, "http://127.0.0.1:1/x", time.Second)
	if err == nil {
		t.Fatalf("期望失败")
	}
	if k := ErrorKindOf(err); k != ErrKindConnect {
		t.Fatalf("分类 = %v, want connect（错误：%v）", k, err)
	}
}

// TestTestVerdictEchoRejectionNotConclusive：所有回显站都在限流（429）时，
// Test 必须给出「结论不可用」（Conclusive=false），而不是 Alive=false 的
// 判死结论——否则回显站今天不待见我们，整池就会被连环判死。
func TestTestVerdictEchoRejectionNotConclusive(t *testing.T) {
	oldURLs := ipcheck.EchoURLs
	t.Cleanup(func() { ipcheck.EchoURLs = oldURLs })
	// 让全部回显站都指向假代理：假代理对所有上行（正向/CONNECT）一律回 429。
	ipcheck.EchoURLs = []string{"http://echo.test/a", "http://echo.test/b", "http://echo.test/c"}

	proxyIP, proxyPort := startFakeProxyMode(t, modeEcho429)
	p := Candidate{IP: proxyIP, Port: proxyPort, Protocol: "http"}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	res := Test(ctx, p, 8*time.Second)
	if res.Alive {
		t.Fatalf("回显站全部 429 不可能是 Alive")
	}
	if !res.Inconclusive {
		t.Fatalf("回显站全部 429 时结论应不可用（Inconclusive=true），实际判死：%s", res.Error)
	}
	if res.ErrorKind != ErrKindEchoReject {
		t.Fatalf("失败的分类应为 echo-reject，得到 %v（错误：%s）", res.ErrorKind, res.Error)
	}
	// 结构化证据：失败落在 egress 阶段、打的是最后一个回显站。
	if res.Stage != StageEgress {
		t.Fatalf("失败阶段应为 egress，得到 %v", res.Stage)
	}
	if res.EchoHost != "echo.test" {
		t.Fatalf("回显站主机应为 echo.test，得到 %q", res.EchoHost)
	}
}
