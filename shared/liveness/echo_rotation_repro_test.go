package liveness

// 复现 2026-12-30 T3：回显站按「代理出口 IP」限流，判据没有任何感知。
//
// prod 取证（vps-lax，2026-12-30）：
//   - 100 条 available 抽样经判据复验：69 alive、8 inconclusive（全部
//     [echo-reject/egress/ipinfo.io]）、23 判死；同期直接用 curl 经同一批
//     代理取 http://ipv4.icanhazip.com 是 67/100 有 IP。
//   - 6 个回显站经代理的各站限流率：ipinfo.io 429/502 合计 65%（7/20 成功）、
//     ip.3322.net 403+超时 60%、ifconfig.me 35%，而 ipv4.icanhazip.com
//     19/20 成功、checkip.amazonaws.com 17/20、api.ipify.org 17/20。
//   - 判据固定从第 1 站开始试前 3 站（ident.me / ifconfig.me / ipinfo.io），
//     于是每一次判定都会命中 ipinfo.io 的限流；池里每次复验都在为「回显站
//     不待见我们」付 inconclusive，健康代理永远拿不到复活所需的连续通过。
//
// 这里用策略代理把上述事实做小：除白名单主机外一律回 429。

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/free-proxy-hunter/free-proxy-shared/ipcheck"
)

// echoPolicyProxy 是「按主机名限流」的假代理：白名单里的回显站正常回显，
// 其余一律 429；通用目标（路径是 /json/<16 位 nonce>）照常回显 nonce。
//
// 它同时记录每次回显请求打到的主机，供断言「多次判定不得反复撞同一站」。
type echoPolicyProxy struct {
	mu    sync.Mutex
	hosts []string
	allow map[string]bool
}

func (p *echoPolicyProxy) record(host string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hosts = append(p.hosts, host)
}

// since 返回第 idx 条之后记录到的回显主机。
func (p *echoPolicyProxy) since(idx int) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if idx > len(p.hosts) {
		idx = len(p.hosts)
	}
	return append([]string(nil), p.hosts[idx:]...)
}

func (p *echoPolicyProxy) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.hosts)
}

func startEchoPolicyProxy(t *testing.T, allow map[string]bool) (*echoPolicyProxy, string, int) {
	t.Helper()
	px := &echoPolicyProxy{allow: allow}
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
			go px.handle(conn)
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	return px, "127.0.0.1", addr.Port
}

func (p *echoPolicyProxy) handle(conn net.Conn) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	line, err := br.ReadString('\n')
	if err != nil {
		return
	}
	all := line
	for !strings.Contains(all, "\r\n\r\n") {
		h, err := br.ReadString('\n')
		if err != nil {
			return
		}
		all += h
	}
	writeResp := func(status, body string) {
		fmt.Fprintf(conn, "HTTP/1.1 %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
			status, len(body), body)
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return
	}
	// 隧道统一回 405：本用例只验「取回显」这一步，隧道建立不参与。
	if fields[0] == "CONNECT" {
		writeResp("405 Method Not Allowed", "")
		return
	}
	raw := fields[1]
	u, err := url.Parse(raw)
	if err != nil {
		writeResp("400 Bad Request", "")
		return
	}
	// 通用目标：路径是 /json/<16 位十六进制 nonce>（判据要求正文回显它）。
	if nonce := generalNonceOf(u.Path); nonce != "" {
		writeResp("200 OK", `{"query":"203.0.113.9","nonce":"`+nonce+`"}`)
		return
	}
	host := u.Hostname()
	p.record(host)
	if p.allow[host] {
		writeResp("200 OK", "203.0.113.9")
		return
	}
	writeResp("429 Too Many Requests", "")
}

// generalNonceOf 从路径里取出 /json/<16 位 hex> 的 nonce；不是通用目标返回空。
func generalNonceOf(path string) string {
	i := strings.LastIndex(path, "/json/")
	if i < 0 {
		return ""
	}
	tok := path[i+len("/json/"):]
	if len(tok) != 16 {
		return ""
	}
	for _, ch := range tok {
		if !strings.ContainsRune("0123456789abcdef", ch) {
			return ""
		}
	}
	return tok
}

// freshRotation 换一代全新的轮转策略：同一个包内各用例共享策略，上一个
// 用例「用过哪些站」的状态不能漏到这里。
func freshRotation(t *testing.T) {
	t.Helper()
	setEchoRotationForTest(ipcheck.NewEchoRotation(0, ipcheck.DefaultEchoCooldown))
	t.Cleanup(func() { setEchoRotationForTest(ipcheck.NewEchoRotation(0, ipcheck.DefaultEchoCooldown)) })
}

// useFixedServerEgress 固定「服务器自身出口」，避免用例依赖真实网络。
func useFixedServerEgress(t *testing.T) {
	t.Helper()
	oldIP, oldAt := egressIP, egressAt
	egressIP, egressAt = "198.51.100.1", time.Now()
	t.Cleanup(func() { egressIP, egressAt = oldIP, oldAt })
}

// TestEchoLimitDoesNotKillHealthyProxy 是本轮的主复现：只有 ipv4.icanhazip.com
// 肯回显的健康代理，在真实 EchoURLs（前 3 站 ident.me / ifconfig.me /
// ipinfo.io 全部 429）下被判成「拿不到结论」，判据没有任何绕开限流的手段。
//
// 期望：判据应在这 6 站里再找肯回显的站（icanhazip 在候选池里的成功率
// 19/20），最终判活；而不是把「回显站限流」当成这条代理的问题。
func TestEchoLimitDoesNotKillHealthyProxy(t *testing.T) {
	useFixedServerEgress(t)
	freshRotation(t)
	if !hasHost(ipcheck.EchoURLs, "ipv4.icanhazip.com") {
		t.Fatalf("EchoURLs 缺少 ipv4.icanhazip.com（限流实测里它 19/20 可用）")
	}
	// 第一个判定让 icanhazip 成功；第二个判定换一个起点头（ident.me 与
	// ipv4.icanhazip 都拒绝），必须仍能在本批 3 站里绕到 icanhazip。
	px, ip, port := startEchoPolicyProxy(t, map[string]bool{"ipv4.icanhazip.com": true})
	p := Candidate{IP: ip, Port: port, Protocol: "http"}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	res := Test(ctx, p, 8*time.Second)
	if !res.Alive {
		t.Fatalf("仅 ipv4.icanhazip.com 肯回显的转发代理应判活；实际 alive=false stage=%s kind=%s echo=%s err=%s（打到的站：%v）",
			res.StageS, res.ErrorKindS, res.EchoHost, res.Error, px.since(0))
	}
	if res.Target == "" || !hasHost([]string{res.Target}, "ipv4.icanhazip.com") {
		t.Fatalf("判活应经 ipv4.icanhazip.com 取到出口，实际 target=%q", res.Target)
	}
	// 第二判定（起点轮到 ipv4.icanhazip.com 之后）也要判活。
	mark := px.count()
	res2 := Test(ctx, p, 8*time.Second)
	if !res2.Alive {
		t.Fatalf("第二次判定应仍然判活（轮转改了起点）；实际 %s（打到 %v）", res2.Error, px.since(mark))
	}
}

// TestEchoRejectionsAreRotatedAcrossTests：同一进程内的多次判定都从第 1 站
// 开始时，限流站会被反复撞。期望第二次判定的取站起点前进到下一个站。
func TestEchoRejectionsAreRotatedAcrossTests(t *testing.T) {
	useFixedServerEgress(t)
	freshRotation(t)
	// 只让 checkip.amazonaws.com 回显：轮转起点第 1 次是 ident.me，让它是
	// 唯一「肯回显」的站，断言就与「起点顺序」绑定，不会因别的站也成功而虚过。
	px, ip, port := startEchoPolicyProxy(t, map[string]bool{"checkip.amazonaws.com": true})
	p := Candidate{IP: ip, Port: port, Protocol: "http"}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	first := Test(ctx, p, 8*time.Second)
	if !first.Alive {
		t.Fatalf("checkip.amazonaws.com 肯回显时应判活，实际：%s", first.Error)
	}
	seen1 := px.since(0)
	if len(seen1) < 3 || seen1[0] != "ident.me" || seen1[1] != "ipv4.icanhazip.com" {
		t.Fatalf("第一次判定应按 EchoURLs 顺序试前几站，实际打到 %v", seen1)
	}
	if first.Target == "" || !hasHost([]string{first.Target}, "checkip.amazonaws.com") {
		t.Fatalf("判活应经 checkip.amazonaws.com 取到出口，实际 target=%q", first.Target)
	}
	mark := px.count()
	if second := Test(ctx, p, 8*time.Second); !second.Alive {
		t.Fatalf("第二次判定也应判活（轮转后仍能找到肯回显的站），实际：%s", second.Error)
	}
	seen2 := px.since(mark)
	if len(seen2) == 0 || seen2[0] == "ident.me" {
		t.Fatalf("第二次判定又从头开始撞 ident.me（打到 %v）；取站起点应随轮次前进", seen2)
	}
}

func hasHost(urls []string, host string) bool {
	for _, u := range urls {
		if strings.Contains(u, host) {
			return true
		}
	}
	return false
}
