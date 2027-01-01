package liveness

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/free-proxy-hunter/free-proxy-shared/ipcheck"
)

// fakeProxyMode 决定测试代理对请求的反应形态。
type fakeProxyMode int

const (
	modeEchoOK             fakeProxyMode = iota // 正常转发回显
	modeEcho429                                 // 所有回显站都回 429（回显站按 IP 限流）
	modeEchoJunk                                // 200 但正文没有可解析的 IP（CDN 错误页）
	modeConnectRefuse                           // 握手直接拒绝（上游不转发）
	modeForwardSlow                             // 正向拖 3s 后 502，隧道仍正常
	modeEchoBlackhole                           // 回显站请求永不响应（拖到客户端预算耗尽），通用目标正常回显
	modeEchoSlowOne                             // 第 1 个回显请求挂住，之后就正常（验证 general 仍有保底）
	modeBudgetStarve                            // 回显：正向慢 3.95s 后 502、隧道慢 3.5s 才回显；通用目标慢 0.7s 才回显
	modeEchoThenNoForward                       // 第 1 个回显站 429；第 2 个回显站正常给 IP；通用目标 200 但不回显 nonce
	modeGeneralRateLimited                      // 回显全部正常；通用目标回 429 且正文为空（ip-api 免费额度打满的真身）
)

// startFakeProxyMode 起一个行为可控的假代理：
//   - 正向请求（绝对 URI）按 mode 回响应；
//   - CONNECT 请求在 modeConnectRefuse 下回 403，其余模式建立隧道。
func startFakeProxyMode(t *testing.T, mode fakeProxyMode) (string, int) {
	t.Helper()
	if mode == modeEchoSlowOne {
		slowGC.reset()
	}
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

// slowGC 是 modeEchoSlowOne 的「只挂一次」计数器。
//
// 必须是包级且有 reset：同一测试里每次新建代理都会复用进程内的状态，
// 不重置的话第二次起的代理永远等不到「第一次」。
type slowGate struct {
	mu   sync.Mutex
	used bool
}

var slowGC slowGate

func (g *slowGate) slowOnce() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.used {
		return false
	}
	g.used = true
	return true
}

func (g *slowGate) reset() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.used = false
}

// noForwardLimited 判断本次请求打的是不是「被限流的那一站」。
//
// 按站点路径判定而不是按连接序号：线上限流是站方按**出口 IP** 算的，
// 与候选走正向还是隧道无关，所以同一个站的两条路径必须一起 429。
// 站点路径由用例里的 EchoURLs 决定（见 modeEchoThenNoForward）。
func noForwardLimited(all string) bool {
	return strings.Contains(all, "/limited")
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
	// modeForwardSlow：正向请求故意拖 3s 再回 502（不转发），模拟慢代理
	// 把 egress 预算吃满——用于验证隧道兜底只拿剩余额度，而不是再给一份。
	if mode == modeForwardSlow && fields[0] != http.MethodConnect {
		time.Sleep(3 * time.Second)
		writeResp("502 Bad Gateway", "")
		return
	}
	// 先读完整组请求头：正向请求行是绝对 URI，隧道内请求的 Host 头才是目标。
	all := line
	for {
		if strings.Contains(all, "\r\n\r\n") || strings.HasSuffix(all, "\n\n") {
			break
		}
		h, err := br.ReadString('\n')
		if err != nil {
			return
		}
		all += h
	}
	// 正向绝对 URI 含 generalTargetIP；隧道内请求靠 Host 头（generalTargetHost）。
	// ip-api 都会带 /json/，用它区分「回显站」与「通用目标」最稳。
	isGeneral := strings.Contains(all, "/json/")
	if mode == modeEchoBlackhole || mode == modeEchoSlowOne {
		switch {
		case isGeneral:
			// 通用目标：把路径里的 nonce 原样回显（判据要求正文含 nonce）。
			idx := strings.LastIndex(all, "/json/")
			nonce := strings.Fields(all[idx+len("/json/"):])[0]
			writeResp("200 OK", `{"query":"203.0.113.9","nonce":"`+nonce+`"}`)
		case mode == modeEchoBlackhole || slowGC.slowOnce():
			// 挂住不回，等客户端自己的 deadline 到期断开。
			_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
			_, _ = io.Copy(io.Discard, br)
		default:
			writeResp("200 OK", "当前 IP：203.0.113.9  来自于：XX")
		}
		return
	}
	// modeGeneralRateLimited：回显全好，但通用目标站（ip-api 免费额度）回
	// 429 且正文为空。这是 prod 24h 里 `general/*` 失败的主形态之一：
	// 候选明明能转发，被判成「通用目标不可达」。
	if mode == modeGeneralRateLimited {
		if isGeneral {
			writeResp("429 Too Many Requests", "")
			return
		}
		writeResp("200 OK", "当前 IP：203.0.113.9  来自于：XX")
		return
	}
	// modeEchoThenNoForward：还原 prod 里 `stage=general, error_kind=echo-reject`
	// 的真身——第 1 个回显站 429（站方按出口 IP 限流），第 2 个回显站正常给 IP，
	// 进 general 阶段后目标 200 却**不回显 nonce**（候选根本没转发，决定性失败）。
	//
	// 修复前 combinedKind 让 echo-reject 压过一切 → 这条记录被写成「没结论」，
	// 真失败被吞掉、5 分钟后回炉烧配额（2027-01-01 基线：24h 里这类 233 条）。
	if mode == modeEchoThenNoForward {
		switch {
		case isGeneral:
			// 通用目标：200 但正文不含 nonce（判据要求正文含下发的串）。
			writeResp("200 OK", `{"status":"fail"}`)
		case noForwardLimited(all):
			// 被限流的站：正向与隧道两条路径都 429（同一出口 IP 一起限流）。
			writeResp("429 Too Many Requests", "")
		default:
			writeResp("200 OK", "当前 IP：203.0.113.9  来自于：XX")
		}
		return
	}
	// modeBudgetStarve：还原审计里「egress 吃穿总预算、general 只剩几百
	// 毫秒」的真身——正向慢到 3.95s 才 502，隧道兜底又慢 3.5s 才回显。
	// 修复前这一步串行拿两份额度（≈7.45s 才拿到出口），通用目标只剩
	// 0.55s，而真实 general 阶段 p50=0.66s，于是健康代理被判 stage=general
	// 超时；修复后连接与隧道共享同一 deadline，首轮 4s 内收尾，第二轮
	// 秒回，general 仍有 3s 以上。
	if mode == modeBudgetStarve {
		switch {
		case isGeneral:
			time.Sleep(700 * time.Millisecond)
			idx := strings.LastIndex(all, "/json/")
			nonce := strings.Fields(all[idx+len("/json/"):])[0]
			writeResp("200 OK", `{"query":"203.0.113.9","nonce":"`+nonce+`"}`)
			return
		case fields[0] == http.MethodConnect:
			var tb strings.Builder
			tb.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
			io.WriteString(conn, tb.String())
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			for {
				h, err := br.ReadString('\n')
				if err != nil {
					return
				}
				if h == "\r\n" || h == "\n" {
					break
				}
			}
			time.Sleep(3500 * time.Millisecond)
			writeResp("200 OK", "当前 IP：203.0.113.9  来自于：XX")
			return
		case strings.Contains(all, "/slow"):
			time.Sleep(3950 * time.Millisecond)
			writeResp("502 Bad Gateway", "")
			return
		}
	}
	if fields[0] == http.MethodConnect {
		if mode == modeConnectRefuse {
			io.WriteString(conn, "HTTP/1.1 403 Forbidden\r\n\r\n")
			return
		}
		// CONNECT 的请求头已在上面整组读掉，这里不能再等一轮——客户端要
		// 看到 200 才会写 GET，两边互等就死锁到 deadline。
		//
		// 先回 200 表示隧道建立，再等客户端把真正的请求写进来才回显：
		// 客户端的 HTTPConnect 用一个 4096 字节的 bufio.Reader 读状态行，
		// 读完就丢；若 200 与后面的响应挤在同一 TCP 段被一并读进那个缓冲，
		// 响应字节就丢了，客户端只会看到 unexpected EOF。小睡一下让 200
		// 先单独成段（真实代理要转发到上游，天然不会这样）。
		time.Sleep(80 * time.Millisecond)
		io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		for {
			h, err := br.ReadString('\n')
			if err != nil {
				return
			}
			if h == "\r\n" || h == "\n" {
				break
			}
		}
		_ = conn.SetReadDeadline(time.Time{})
		switch mode {
		case modeEcho429:
			io.WriteString(conn, "HTTP/1.1 429 Too Many Requests\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		case modeEchoJunk:
			io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 15\r\nConnection: close\r\n\r\n<html>blocked!</html>")
		default:
			body := "当前 IP：203.0.113.9  来自于：XX"
			io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: "+fmt.Sprint(len(body))+"\r\nConnection: close\r\n\r\n"+body)
		}
		// 隧道建立后客户端会紧接着再写一个 GET。若读完 200 就 return，
		// defer conn.Close() 触发时 socket 里还有未读数据 → 内核回 RST，
		// 客户端把已收到的字节判成 unexpected EOF。所以这里等对端先关。
		_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		_, _ = io.Copy(io.Discard, br)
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

// TestTestVerdictGeneralTargetRateLimitIsInconclusive：通用目标站自己限流
// （429 + 空正文）时，判定必须是「没结论」，不能判死候选。
//
// 背景（2027-01-01 prod 实测）：通用目标是 ip-api.com 免费额度，同一出口
// 60 次请求第 7 次就 429、且正文为空；readBodyText 故意不看状态码，于是
// 空正文 → 不含 nonce → 一律记 ErrKindConnect（决定性失败）。
// 24h 里 `general/*` 占失败总量 18%，这批代理三成在 30 分钟内又观测到活。
func TestTestVerdictGeneralTargetRateLimitIsInconclusive(t *testing.T) {
	useFixedServerEgress(t)
	freshRotation(t)
	oldURLs := ipcheck.EchoURLs
	t.Cleanup(func() { ipcheck.EchoURLs = oldURLs })
	ipcheck.EchoURLs = []string{"http://echo.test/ok"}

	proxyIP, proxyPort := startFakeProxyMode(t, modeGeneralRateLimited)
	p := Candidate{IP: proxyIP, Port: proxyPort, Protocol: "http"}

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	res := Test(ctx, p, 8*time.Second)

	if res.Alive {
		t.Fatalf("通用目标没回显 nonce 不可能是 Alive")
	}
	if !res.Inconclusive {
		t.Fatalf("目标站限流（429 空正文）应判「没结论」，实际按决定性失败处理：kind=%s stage=%s err=%s",
			res.ErrorKindS, res.StageS, res.Error)
	}
	if res.ErrorKind != ErrKindEchoReject {
		t.Fatalf("分类应为 echo-reject（站方态度），得到 %v", res.ErrorKind)
	}
	if res.Stage != StageGeneral {
		t.Fatalf("失败阶段应为 general，得到 %v", res.Stage)
	}
}

// TestTestVerdictGeneralDecisiveFailureNotInconclusive：回显站限流之后拿到了
// 出口 IP、但通用目标没回显 nonce——这是**决定性失败**，不是「没结论」。
//
// 背景（2027-01-01 prod 24h 基线）：`stage=general, error_kind=echo-reject`
// 出现 4180 次，涉及代理 233 条、其中 230 条其实活着但 24h 内另有 general
// 阶段的决定性失败。根因是 combinedKind 让 echo-reject 压过 connect，而
// Test 的 `Inconclusive = (worstKind == echo-reject)` 于是把真失败写成
// 「没结论」——不记失败、不判死、5 分钟回炉烧配额，死代理永远淘汰不掉。
//
// 修复后规则：决定性失败优先；只有全部路径都停在回显站拒绝才算没结论。
func TestTestVerdictGeneralDecisiveFailureNotInconclusive(t *testing.T) {
	useFixedServerEgress(t)
	freshRotation(t)
	oldURLs := ipcheck.EchoURLs
	t.Cleanup(func() { ipcheck.EchoURLs = oldURLs })
	// 第 1 站按出口 IP 限流（429），第 2 站肯回显——还原 prod 的真实序列。
	ipcheck.EchoURLs = []string{"http://echo.test/limited", "http://echo.test/ok"}

	proxyIP, proxyPort := startFakeProxyMode(t, modeEchoThenNoForward)
	p := Candidate{IP: proxyIP, Port: proxyPort, Protocol: "http"}

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	res := Test(ctx, p, 8*time.Second)

	if res.Alive {
		t.Fatalf("通用目标没回显 nonce 不可能是 Alive")
	}
	if res.Inconclusive {
		// 修复前这里会命中：标签被写成 echo-reject，24h 里 4180 次。
		t.Fatalf("通用目标决定性失败被写成「没结论」（Inconclusive=true）：kind=%s stage=%s err=%s",
			res.ErrorKindS, res.StageS, res.Error)
	}
	if res.ErrorKind != ErrKindConnect {
		t.Fatalf("失败的分类应为 connect（决定性），得到 %v（错误：%s）", res.ErrorKind, res.Error)
	}
	// 判死证据的结构化字段：落在 general 阶段、报的是最后打的那一站。
	if res.Stage != StageGeneral {
		t.Fatalf("失败阶段应为 general，得到 %v", res.Stage)
	}
	if res.EchoHost != "echo.test" {
		t.Fatalf("回显站主机应为 echo.test，得到 %q", res.EchoHost)
	}
	// 出口 IP 仍应被记下（这是「链路通、候选没转发」的证据链）。
	if res.EgressIP == "" {
		t.Fatalf("第 2 站肯回显，EgressIP 不应为空")
	}
}

// TestFetchEgressTunnelSharesBudget：正向慢（3s）且失败后，隧道兜底只能用
// 剩余额度，整次 fetchEgress 严格封顶在传入的 timeout 上。
//
// 背景（2026-12-30 池审计）：早期实现「正向 timeout + 隧道再 timeout」，
// 单次 egress 最坏 2×timeout，把判据总预算吃穿，健康代理被 stage=egress
// 的 timeout 误判为死。这里锁死「一次尝试 = 一个 deadline」。
func TestFetchEgressTunnelSharesBudget(t *testing.T) {
	proxyIP, proxyPort := startFakeProxyMode(t, modeForwardSlow)
	p := Candidate{IP: proxyIP, Port: proxyPort, Protocol: "http"}

	const budget = 4500 * time.Millisecond // 正向 3s + 隧道要能落在同一 4.5s 内
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()

	start := time.Now()
	_, err := fetchEgress(ctx, p, "http://127.0.0.1:1/x", budget)
	elapsed := time.Since(start)
	// 隧道兜底应成功拿到出口（假代理 CONNECT 后回正文）。
	if err != nil {
		t.Fatalf("正向慢但隧道可用，应取回出口；实际失败：%v（耗时 %v）", err, elapsed)
	}
	if elapsed > budget {
		t.Fatalf("fetchEgress 耗时 %v 超出单次额度 %v——正向与隧道又各算了一份预算", elapsed, budget)
	}
}

// TestEgressBudgetLeavesGeneralReserve：egress 阶段不得借用 general 的
// 保底预算；总预算 8s 时单次 egress 最多 7s（4s 上限仍生效，这里只锁
// 「不小于 generalReserve」的语义：即使 timeout 极小，general 也不会被
// 饿成 0）。
func TestEgressBudgetLeavesGeneralReserve(t *testing.T) {
	// 纯函数式断言：budget 取 min(remain-reserve, cap)。
	cases := []struct{ remain, want time.Duration }{
		{8 * time.Second, egressPhaseCap},  // 4s
		{5 * time.Second, 4 * time.Second}, // 4s 上限
		{2 * time.Second, 1 * time.Second}, // 2s-1s=1s
		{1500 * time.Millisecond, 500 * time.Millisecond},
	}
	for _, c := range cases {
		got := egressBudgetFor(c.remain)
		if got != c.want {
			t.Errorf("egressBudgetFor(%v) = %v, want %v", c.remain, got, c.want)
		}
	}
	if generalReserve != time.Second {
		t.Fatalf("generalReserve = %v, 常数被改动了？", generalReserve)
	}
}

// TestTestVerdictGeneralGetsBudgetAfterSlowEgress：egress 阶段被慢回显站
// 拖到贴近上限时，general 阶段仍拿到保底预算并判活——这是 T2 的核心验收。
//
// 构造：EchoURLs 第一站是 /slow（挂住不响应），第二站正常回显；总预算 8s
// 下 egress 上限 4s。修复前 egress 会吃满 4s 且 general 只剩 0~几百毫秒，
// 通用目标来不及回显 → stage=general 判死；修复后 egress 结束于 4s，
// 仍有 ≥1s 给 general，判定 Alive。
func TestTestVerdictGeneralGetsBudgetAfterSlowEgress(t *testing.T) {
	oldURLs := ipcheck.EchoURLs
	t.Cleanup(func() { ipcheck.EchoURLs = oldURLs })
	ipcheck.EchoURLs = []string{"http://echo.test/slow", "http://echo.test/ok"}

	proxyIP, proxyPort := startFakeProxyMode(t, modeBudgetStarve)
	p := Candidate{IP: proxyIP, Port: proxyPort, Protocol: "http"}

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	start := time.Now()
	res := Test(ctx, p, 8*time.Second)
	elapsed := time.Since(start)

	if !res.Alive {
		t.Fatalf("首个回显站慢但通用目标可达，应判活；实际 stage=%s kind=%s err=%s（耗时 %v）",
			res.StageS, res.ErrorKindS, res.Error, elapsed)
	}
	if res.StageS != "" {
		t.Fatalf("判活时不应带失败阶段，得到 stage=%s", res.StageS)
	}
	// 慢站吃掉约 3s（egress 上限 4s 内），general 与隧道探针仍在总预算内完成。
	if elapsed > 9*time.Second {
		t.Fatalf("总耗时 %v 明显超出 8s 总预算——某一步又各算了一份额度", elapsed)
	}
}

// TestTestEgressStopsBeforeGeneralReserve：总预算 4.5s（小于 egress 上限
// 4s+1s）时，egress 只能在 3.5s 处收手，把 ≥1s 留给 general。
//
// 用「回显站永不响应」的假代理把 egress 拖满：修复前 egress 拿
// min(4.5s, 4s)=4s，返回时刻 ≈4.05s；修复后拿 4.5s-1s=3.5s，返回时刻
// ≈3.55s。判死结论相同（回显站不响应本来就拿不到结论），这里锁的是
// 「egress 不许用光最后 1 秒」的时序事实。
func TestTestEgressStopsBeforeGeneralReserve(t *testing.T) {
	oldURLs := ipcheck.EchoURLs
	t.Cleanup(func() { ipcheck.EchoURLs = oldURLs })
	ipcheck.EchoURLs = []string{"http://echo.test/hang"}

	proxyIP, proxyPort := startFakeProxyMode(t, modeEchoBlackhole)
	p := Candidate{IP: proxyIP, Port: proxyPort, Protocol: "http"}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const total = 4500 * time.Millisecond
	start := time.Now()
	res := Test(ctx, p, total)
	elapsed := time.Since(start)

	if res.Alive {
		t.Fatalf("回显站永不响应不可能是 Alive")
	}
	if elapsed > 3900*time.Millisecond { // 3.5s 收手 + 少量调度抖动；4s 就说明吃穿了 reserve
		t.Fatalf("egress 阶段耗时 %v，已越过 remain-1s 的止损线——generalReserve 没有生效", elapsed)
	}
}
