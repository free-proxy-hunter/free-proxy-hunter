package liveness

// T1：回显交叉确认 + 形态校验（2027-01-02）。
//
// 背景（prod 实测，goal-evidence/2027-01-01-two-site-agreement.txt）：60 条
// available 分层抽样经候选分别打 ident.me 与 ipv4.icanhazip.com，45 条两站
// 都取到出口的候选 IP 一致率 100.0%——「两站 IP 必须相等才判活」这条门槛
// 没有区分力。有区分力的是另一件事：判据取回显只用 ParseIPFromResponse
// 抓第一个公网 IPv4，从不校验响应形态；回显站被劫持成 HTML 错误页（nginx
// 500 / CDN 拦截页）时，页里那个公网 IP 会被当成出口直接判活（shared/ipcheck
// 包注释第 8-13 行记录的正是这个漂移：scanner 侧有 isPlausibleIPEcho，
// api-server 侧没有）。
//
// 规则（T1）：
//  1. 取回显必须过 ipcheck.LooksLikeIPEcho；HTML / 多 IP / 解析不出形态一律
//     记 echo-reject，不判活；
//  2. 首站拿到形态合法的出口后，预算允许时再取第二个回显站交叉确认；
//     任一站的合法回显即足以判活（不做「两站 IP 必须相等」的硬门槛）；
//  3. 交叉确认的各站结果进 Result（主机、出口 IP、是否一致），两站 IP 不
//     一致只记账、不改变「活」的结论。

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/free-proxy-hunter/free-proxy-shared/ipcheck"
)

// hijackPage 是 prod 里真实出现过的回显站坏响应形态：2xx、正文是 HTML 错误
// 页、页里恰好含一个公网 IPv4（nginx 500 页的 upstream 注释）。
const hijackPage = "<html><head><title>500 Internal Server Error</title></head>" +
	"<body><center><h1>500 Internal Server Error</h1></center>" +
	"<hr><center>nginx/1.22.0</center>" +
	"<!-- upstream 203.0.113.77 --></body></html>"

// TestEchoHTMLWithPublicIPNotTrusted：回显站回 200 + HTML 错误页、页里有
// 一个公网 IPv4 时，readEchoBody 必须判 echo-reject，不能把页里的 IP 当出口。
//
// 修复前：ParseIPFromResponse 直接取出 203.0.113.77 并返回成功——候选
// 「取到出口」的证据是假的，它到底能不能转发根本没被证明。
func TestEchoHTMLWithPublicIPNotTrusted(t *testing.T) {
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 2xx：状态码这一关拦不住它，只有形态校验能拦。
		_, _ = w.Write([]byte(hijackPage))
	}))
	defer echo.Close()

	resp, err := http.Get(echo.URL + "/ip")
	if err != nil {
		t.Fatalf("请求假回显站失败: %v", err)
	}
	defer resp.Body.Close()

	got, err := readEchoBody(resp)
	if err == nil {
		t.Fatalf("HTML 错误页里的 %s 被当成出口 IP（形态校验缺失），应判 echo-reject", got.IP)
	}
	if k := ErrorKindOf(err); k != ErrKindEchoReject {
		t.Fatalf("形态不合法应记 echo-reject（站方内容问题，非候选失败），得到 %v（错误：%v）", k, err)
	}
}

// TestAllEchoStationsHijackedIsInconclusive：所有回显站都回 HTML 坏页时，
// 判据拿不到任何形态合法的出口，只能给「没结论」，且绝不能判活。
//
// 修复前这条代理会被判活：出口取的是劫持页里的 203.0.113.77，通用目标
// 又是真的通了（假代理确实在转发），于是「活」的证据链从一开始就被污染。
func TestAllEchoStationsHijackedIsInconclusive(t *testing.T) {
	useFixedServerEgress(t)
	freshRotation(t)
	oldURLs := ipcheck.EchoURLs
	t.Cleanup(func() { ipcheck.EchoURLs = oldURLs })
	ipcheck.EchoURLs = []string{"http://echo.test/a", "http://echo.test/b"}

	px, proxyIP, proxyPort := startScriptedProxy(t, map[string]scriptedReply{
		"echo.test": {status: "200 OK", body: hijackPage},
	})
	p := Candidate{IP: proxyIP, Port: proxyPort, Protocol: "http"}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	res := Test(ctx, p, 8*time.Second)
	if res.Alive {
		t.Fatalf("所有回显站都只回 HTML 坏页，不可能判活（把页里 %s 当出口了）", res.EgressIP)
	}
	if !res.Inconclusive {
		t.Fatalf("回显站内容不可用应判「没结论」，实际判死：kind=%s stage=%s err=%s（打到 %v）",
			res.ErrorKindS, res.StageS, res.Error, px.seen())
	}
}

// TestJudgeAliveCrossChecksSecondEchoHost：判活路径必须让第二个回显站参与，
// 单站成功不能立刻收手。
//
// 单站判定无法区分「候选真转发」与「这一站被劫持/串了别人的回显」；两个
// 独立站点各给出形态合法的出口才算交叉确认（prod 45/45 两站都能取到，
// 说明第二站不是空想，成本可控）。
func TestJudgeAliveCrossChecksSecondEchoHost(t *testing.T) {
	useFixedServerEgress(t)
	freshRotation(t)
	oldURLs := ipcheck.EchoURLs
	t.Cleanup(func() { ipcheck.EchoURLs = oldURLs })
	ipcheck.EchoURLs = []string{"http://echo.test/a", "http://echo.test/b", "http://echo.test/c"}

	const ipA, ipB = "203.0.113.9", "203.0.113.9"
	px, proxyIP, proxyPort := startScriptedProxy(t, map[string]scriptedReply{
		"echo.test": {status: "200 OK", body: ipA},
	})
	p := Candidate{IP: proxyIP, Port: proxyPort, Protocol: "http"}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	res := Test(ctx, p, 8*time.Second)
	if !res.Alive {
		t.Fatalf("三站全部肯回显，应判活；实际 stage=%s kind=%s err=%s",
			res.StageS, res.ErrorKindS, res.Error)
	}
	// 同主机不同路径：靠计数断言「取了不止一次」。
	if n := px.count(); n < 2 {
		t.Fatalf("判活路径只取了 %d 次回显（应至少两次交叉确认），打到 %v", n, px.seen())
	}
	// 交叉确认结果必须可复核：两站的出口 IP 与一致性都要进结果。
	if len(res.EchoChecks) < 2 {
		t.Fatalf("EchoChecks 只记了 %d 站（应记下交叉确认的两个站）：%+v", len(res.EchoChecks), res.EchoChecks)
	}
	if res.EchoAgree == nil || !*res.EchoAgree {
		t.Fatalf("两站出口都是 %s，EchoAgree 应为 true，实际 %v", ipB, res.EchoAgree)
	}
	if each := res.EchoChecks[1].IP; each == "" {
		t.Fatalf("第二站的出口 IP 未记录：%+v", res.EchoChecks[1])
	}
}

// TestJudgeAliveCrossCheckDisagreementStillAlive：两个回显站给出的出口 IP
// 不一致时，判活结论不变（只记账）。这条是对 prod 实测的直接回应：两站
// IP 一致率 100%，一致性不能当门槛用，但它是「候选出口是否稳定」的记账项。
func TestJudgeAliveCrossCheckDisagreementStillAlive(t *testing.T) {
	useFixedServerEgress(t)
	freshRotation(t)
	oldURLs := ipcheck.EchoURLs
	t.Cleanup(func() { ipcheck.EchoURLs = oldURLs })
	ipcheck.EchoURLs = []string{"http://echo.test/a", "http://echo.test/b"}

	// 两站各自回不同出口：只有按主机名分派才做得到。
	px, proxyIP, proxyPort := startScriptedProxyPerHost(t, map[string]scriptedReply{
		"a.echo.test": {status: "200 OK", body: "203.0.113.9"},
		"b.echo.test": {status: "200 OK", body: "198.51.100.7"},
	})
	ipcheck.EchoURLs = []string{"http://a.echo.test/x", "http://b.echo.test/x"}
	p := Candidate{IP: proxyIP, Port: proxyPort, Protocol: "http"}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	res := Test(ctx, p, 8*time.Second)
	if !res.Alive {
		t.Fatalf("两站都给形态合法出口，IP 不一致也不影响判活；实际 stage=%s kind=%s err=%s",
			res.StageS, res.ErrorKindS, res.Error)
	}
	if len(res.EchoChecks) < 2 {
		t.Fatalf("EchoChecks 应记下两个站，实际 %+v（打到 %v）", res.EchoChecks, px.seen())
	}
	if res.EchoAgree == nil || *res.EchoAgree {
		t.Fatalf("两站出口不同，EchoAgree 应为 false，实际 %v（checks=%+v）", res.EchoAgree, res.EchoChecks)
	}
}

// TestJudgeAliveCrossCheckBadFormSecondStation：首站形态合法、第二站回 HTML
// 坏页时，坏页只记账不作数，判活结论仍成立（已有一站给出合法出口）。
func TestJudgeAliveCrossCheckBadFormSecondStation(t *testing.T) {
	useFixedServerEgress(t)
	freshRotation(t)
	oldURLs := ipcheck.EchoURLs
	t.Cleanup(func() { ipcheck.EchoURLs = oldURLs })

	px, proxyIP, proxyPort := startScriptedProxyPerHost(t, map[string]scriptedReply{
		"a.echo.test": {status: "200 OK", body: "203.0.113.9"},
		"b.echo.test": {status: "200 OK", body: hijackPage},
	})
	ipcheck.EchoURLs = []string{"http://a.echo.test/x", "http://b.echo.test/x"}
	p := Candidate{IP: proxyIP, Port: proxyPort, Protocol: "http"}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	res := Test(ctx, p, 8*time.Second)
	if !res.Alive {
		t.Fatalf("首站已给出形态合法出口，第二站坏页不构成否决；实际 stage=%s kind=%s err=%s（打到 %v）",
			res.StageS, res.ErrorKindS, res.Error, px.seen())
	}
	if res.EgressIP != "203.0.113.9" {
		t.Fatalf("EgressIP = %q, want 首站的 203.0.113.9（不能采用坏页里的 203.0.113.77）", res.EgressIP)
	}
	for _, ch := range res.EchoChecks {
		if ch.Host == "b.echo.test" && ch.IP != "" {
			t.Fatalf("坏页里的 IP 不得记进 EchoChecks：%+v", ch)
		}
	}
}

// scriptedReply 是一个回显站主机在假代理里的回答形态。
type scriptedReply struct {
	status string // 完整状态行文本，如 "200 OK"
	body   string
}

// scriptedProxy 是「按回显主机返回指定正文」的假代理：
//   - 回显请求（正向绝对 URI 或隧道内 Host 头）按 site 按主机名回答；
//   - 通用目标（路径含 /json/<16 位 nonce>）照常回显 nonce；
//   - 不在 site 里的主机一律 429（站方限流）。
//
// 它同时记录每次回显请求打到的主机，供断言「取了几个站」。
type scriptedProxy struct {
	mu    sync.Mutex
	hosts []string
	site  map[string]scriptedReply
}

func (p *scriptedProxy) record(host string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hosts = append(p.hosts, host)
}

func (p *scriptedProxy) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.hosts)
}

func (p *scriptedProxy) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.hosts...)
}

// startScriptedProxy 起「整站同一形态」的假代理（所有回显主机共用一份回答）。
func startScriptedProxy(t *testing.T, site map[string]scriptedReply) (*scriptedProxy, string, int) {
	t.Helper()
	return startScriptedProxyWith(t, nil, site)
}

// startScriptedProxyPerHost 起「按主机名分派形态」的假代理（默认字典优先）。
func startScriptedProxyPerHost(t *testing.T, perHost map[string]scriptedReply) (*scriptedProxy, string, int) {
	t.Helper()
	return startScriptedProxyWith(t, perHost, nil)
}

func startScriptedProxyWith(t *testing.T, perHost, site map[string]scriptedReply) (*scriptedProxy, string, int) {
	t.Helper()
	merged := map[string]scriptedReply{}
	for k, v := range site {
		merged[k] = v
	}
	for k, v := range perHost {
		merged[k] = v
	}
	px := &scriptedProxy{site: merged}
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

func (p *scriptedProxy) handle(conn net.Conn) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	line, err := br.ReadString('\n')
	if err != nil {
		return
	}
	head := line
	for !strings.Contains(head, "\r\n\r\n") {
		h, err := br.ReadString('\n')
		if err != nil {
			return
		}
		head += h
	}
	writeResp := func(status, body string) {
		fmt.Fprintf(conn, "HTTP/1.1 %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
			status, len(body), body)
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return
	}
	if fields[0] == http.MethodConnect {
		// 隧道：先 200，再读隧道内那条 GET，按它的 Host 头回答。
		fmt.Fprintf(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		req := ""
		for {
			h, err := br.ReadString('\n')
			if err != nil {
				return
			}
			req += h
			if h == "\r\n" || h == "\n" {
				break
			}
		}
		rf := strings.Fields(req)
		if len(rf) < 2 {
			return
		}
		host := headerValue(req, "Host")
		p.serveEcho(writeResp, host, rf[1], false)
		_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		return
	}
	// 正向：请求行是绝对 URI，主机名在 URI 里。
	p.serveEcho(writeResp, "", fields[1], true)
}

// headerValue 取请求头里的字段值（大小写不敏感，找不到返回空）。
func headerValue(head, name string) string {
	for _, ln := range strings.Split(head, "\n") {
		kv := strings.SplitN(strings.TrimSpace(ln), ":", 2)
		if len(kv) == 2 && strings.EqualFold(strings.TrimSpace(kv[0]), name) {
			return strings.TrimSpace(kv[1])
		}
	}
	return ""
}

func (p *scriptedProxy) serveEcho(writeResp func(status, body string), hostHint, target string, absolute bool) {
	host, path := hostHint, target
	if absolute {
		if u, err := url.Parse(target); err == nil {
			host, path = u.Hostname(), u.Path
		}
	}
	if nonce := generalNonceOf(path); nonce != "" {
		writeResp("200 OK", `{"query":"203.0.113.9","nonce":"`+nonce+`"}`)
		return
	}
	p.record(host)
	if rep, ok := p.site[host]; ok {
		writeResp(rep.status, rep.body)
		return
	}
	writeResp("429 Too Many Requests", "")
}
