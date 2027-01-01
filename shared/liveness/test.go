package liveness

// 判据主体：三步走（egress → nonce 回显 → 非 CDN 目标可达）。
//
// 判定原则与扫描器准入一致：连接成功不等于转发成功。本机出口存在透明代理
// （clash TUN + sniffer，会按请求行里的目标自行代答），所以「拿到了响应」
// 甚至「出口 IP 变了」都不足以证明候选在转发。
// 唯一可靠的证据是「目标站回显了我们随机下发的 nonce」。

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/free-proxy-hunter/free-proxy-shared/ipcheck"
	"github.com/free-proxy-hunter/free-proxy-shared/netdirect"
)

const (
	echoURLsPerTest = ipcheck.DefaultEchoAttempts
	egressCacheTTL  = 5 * time.Minute
	// tunnelPhaseCap 是隧道能力探针的预算上限（在通用目标 nonce 回显**之后**
	// 还有剩余预算时才跑）。总预算 8s，egress 上限 4s、general 典型 0.3~1.5s，
	// 剩下 2.5~3.7s 正好够一次健康的 CONNECT + TLS 握手。
	//
	// 实测依据（2026-12-29）：45 条 available 里 15 条隧道内的证书链不可验证、
	// 27 条 http 系直接拒绝 CONNECT——这两种「用户拿它打 HTTPS 必失败」的
	// 情况，此前判据完全看不到（判据只验明文）。
	tunnelPhaseCap = 3 * time.Second
	// egressPhaseCap 是「取回显」这一步的预算上限。总预算 8s，必须给后面的
	// verifyGeneralTarget（通用目标 nonce 回显）留足空间——那才是决定性证据。
	// 取一半 4s：足够一支健康的代理取回显（实测 0.4-1.3s），又不至于让慢站
	// 把预算吃光。
	egressPhaseCap = 4 * time.Second
	// generalReserve 是「通用目标 nonce 回显」这一步的**保底**预算，egress
	// 阶段不得借用它。总预算 8s：egress 上限 4s + general 保底 1s + 隧道上限
	// 3s 恰好用完，但任何一步都不会把下一步饿死。
	//
	// 背景（2026-12-30 池审计）：442 条全量实测中，egress 用满 4s 时 general
	// 只剩几百毫秒，出现大量 `stage=general` 的 dial timeout——其中 13/124
	// 抽样其实可用（重测即通）。给 general 留 1s（实测 p95=1.43s，p50=0.66s）
	// 能让绝大多数健康代理不被误判。
	generalReserve = 1 * time.Second
)

// egressBudgetFor 返回 egress 阶段可用预算：在「给 general 留保底」之外，
// 再受 egressPhaseCap 封顶。纯函数便于单测锁死语义。
func egressBudgetFor(remain time.Duration) time.Duration {
	b := remain - generalReserve
	if b > egressPhaseCap {
		b = egressPhaseCap
	}
	return b
}

// Result 是一次在线测试的结果。Alive=false 时 Error 给出原因。
type Result struct {
	Alive        bool   `json:"alive"`
	LatencyMS    int64  `json:"latency_ms"`
	EgressIP     string `json:"egress_ip,omitempty"`
	ServerEgress string `json:"server_egress_ip,omitempty"`
	Target       string `json:"target,omitempty"`
	Error        string `json:"error,omitempty"`
	// Inconclusive 表示「本次没拿到可用结论」：链路或回显站本身不配合
	// （回显站限流/拦截/无有效回显），既不能判活也不能判死。为 true 时
	// 写回路径**不计入连续失败**，只排短复查——见 rawerrors.go 的背景。
	//
	// 零值（false）语义是「决定性失败」，这是刻意的：宁可按失败处理
	// （15 分钟后就复查），也不要让一个没填字段的调用方静默放过真死的代理。
	Inconclusive bool `json:"inconclusive,omitempty"`
	// ErrorKind 是失败分类（connect / echo-reject / unspecified），供写回与
	// 统计使用，不靠字符串匹配。
	ErrorKind  ErrorKind `json:"-"`
	ErrorKindS string    `json:"error_kind,omitempty"`
	// Stage 是失败落在的步骤（egress=取回显失败，general=通用目标未回显）；
	// EchoHost 是最后一次尝试的回显站主机。两者一起构成「判死证据」，
	// 与 ErrorKind 一并写进复验历史（见 stage.go）。
	Stage    Stage  `json:"-"`
	StageS   string `json:"stage,omitempty"`
	EchoHost string `json:"echo_host,omitempty"`
	TestedAt string `json:"tested_at"`
	// TunnelOK 表示这条代理**通过隧道能力探针**：经它建 CONNECT/SOCKS 隧道到
	// 一个 https 站点、且隧道内的证书链真能验证通过。只对「明文判活」成功的
	// 结果有意义（Alive=false 时恒为 false）。
	//
	// 为什么单独一个字段（而不是并进 Alive）：它是「用户拿来打 HTTPS 能不能
	// 用」的能力标记，与「此刻能不能转发明文」是两个事实。池与网关据此分层，
	// 判死规则**不**因它变化（见 tunnel.go 的背景与 docs/liveness-architecture.md）。
	//
	// pointer 是有意的：nil = 没跑过（探针预算用尽/协议不支持），false =
	// 跑了且没过，true = 过了。写回侧把 nil 当「未知」而不是「不过」。
	TunnelOK  *bool  `json:"tunnel_ok,omitempty"`
	TunnelErr string `json:"tunnel_err,omitempty"`
}

// Test 经代理请求回显站，按应用层响应判定可用性。
func Test(ctx context.Context, c Candidate, timeout time.Duration) Result {
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	res := Result{
		ServerEgress: ServerEgressIP(ctx),
		TestedAt:     time.Now().Format(time.RFC3339),
	}

	deadline := time.Now().Add(timeout)
	lastErr := ""
	// 本轮各失败分类的「最好情况」：只要任一尝试被回显站拒绝过就记它。
	// 初始为未分类；每次失败用 combinedKind 合并。
	worstKind := ErrKindUnspecified
	worstStage := StageUnspecified
	lastEchoHost := ""
	attempts := 0
	// 取站走轮转：起点按次前进、被限流的站进冷却。判据若固定从
	// EchoURLs[0] 起试前 3 站，一批共用出口的代理会反复撞同一处按 IP
	// 的限流（2026-12-30 线上取证，见 ipcheck.EchoRotation 与
	// docs/design/2026-12-30-echo-rate-limit.md）。
	picks := defaultEchoRotation().Pick(ipcheck.EchoURLs, echoURLsPerTest)
	for _, raw := range picks {
		if time.Now().After(deadline) {
			break
		}
		remain := time.Until(deadline)
		if remain <= 0 {
			break
		}

		start := time.Now()
		// 给取回显这一步设上限：不能把它交给全部剩余预算。否则一个慢回显站
		// （经海外代理到国内站可达 4s）会把 8s 预算吃掉大半，紧接着的
		// verifyGeneralTarget 只剩近乎 0 的时间，被误判「通用目标不可达」。
		// 实测 2026-12-07：4 条真转发 socks5 全因此被判死（curl 经它们到
		// ip-api 只用 0.7-1.3s）。
		// 2026-12-30 起再留出 generalReserve：egress 最多用 remain - generalReserve，
		// 保证决定性证据那一步始终有 1s 可用。
		egressBudget := egressBudgetFor(remain)
		if egressBudget <= 0 {
			break
		}
		attempts++
		lastEchoHost = EchoHostOf(raw)
		ip, err := fetchEgress(ctx, c, raw, egressBudget)
		if err != nil {
			// 只有「回显站自己的拒绝」才让该站退出轮转：它是站方按出口 IP
			// 的限流，换别的站大概率还能取到。连接类失败是候选自己的问题
			// （丢连接/慢），与选哪个站无关，让站冷却反而会误伤好站。
			if ErrorKindOf(err) == ErrKindEchoReject {
				defaultEchoRotation().Reject(raw)
			}
			lastErr = err.Error()
			worstKind = combinedKind(worstKind, ErrorKindOf(err))
			worstStage = StageEgress
			continue
		}
		res.Target = raw
		res.EgressIP = ip
		res.LatencyMS = time.Since(start).Milliseconds()
		// 「出口 IP ≠ 服务器 IP」**不能**作为转发证据，这里以前正是这么判的。
		//
		// 两个理由：
		//  1. 本机网络里跑着 clash TUN，任何「经候选」的流量都会被接管，
		//     出口必然变化——它证明的是「本机有透明代理」，不是「候选在转发」；
		//  2. 部署在同一台机器/NAT 后面的真代理，出口本来就等于本机 IP，
		//     用这条判据会把它们全判死（2026-11-25 实测：本机真转发代理
		//     7890 被判不转发）。
		//
		// 决定性证据换成一个与出口无关的事实：候选能不能真的把请求送到
		// 一个不挂 CDN 的通用目标。CDN 边缘伪代理、不转发的死代理都过不了
		// （它们只会回固定错误页，连不到我们指定的目标）。
		if gerr := verifyGeneralTarget(ctx, c, time.Until(deadline)); gerr != nil {
			lastErr = fmt.Sprintf("出口 IP %s，但通用目标不可达: %v", ip, gerr)
			// 分类**照实沿用** general 阶段的错误（2027-01-01 修正）：
			// 目标站自己限流/拦截时是 echo-reject（没结论），只有候选连不上
			// 或没转发才是 connect。此处曾写死成 ErrKindConnect——ip-api 免费
			// 额度（实测 6~45 次/分钟）一满，整池就被判决定性失败。
			worstKind = combinedKind(worstKind, ErrorKindOf(gerr))
			worstStage = StageGeneral
			continue
		}
		res.Alive = true
		// 隧道能力探针：明文明判活之后，看它能不能被拿来打 HTTPS。
		// **不消耗判活预算的前置条件**：剩余预算够一次 TLS 握手才跑；
		// 不够就标 nil（未知），由写回侧按「未探测」处理——绝不把「没跑」
		// 记成「不过」。
		if remain := time.Until(deadline); remain >= tunnelPhaseCap/2 {
			tunnelTimeout := remain
			if tunnelTimeout > tunnelPhaseCap {
				tunnelTimeout = tunnelPhaseCap
			}
			// 三态（2026-12-29 T3）：只有**拿到决定性结论**才写 TunnelOK。
			// 探针超时（ErrKindTunnelTimeout）说明「没测出来」，写 false 会把
			// 慢代理永久挡在 HTTPS 池外、且下一轮再也不会重试——所以留空
			// （未知），原因照实记（带 [unknown] 前缀）。
			if terr := verifyTunnelCapability(ctx, c, tunnelTimeout); terr != nil {
				res.TunnelErr = TunnelErrorText(terr)
				if classifyTunnelErr(terr) != TunnelKindUnknown {
					ok := false
					res.TunnelOK = &ok
				}
			} else {
				ok := true
				res.TunnelOK = &ok
			}
		}
		return res
	}

	if lastErr == "" {
		lastErr = "所有回显站均不可达"
		if attempts == 0 {
			// 一个都没尝试（预算耗尽/全部被跳过）：既是不可达也谈不上证据。
			worstKind = ErrKindUnspecified
		}
	}
	res.Error = lastErr
	res.ErrorKind = worstKind
	res.ErrorKindS = worstKind.String()
	res.Stage = worstStage
	res.StageS = worstStage.String()
	res.EchoHost = lastEchoHost
	// 结论不可用：没有任何一次尝试走到「连接成功但被回显站拒绝」以外的证据。
	// 回显站拒绝（限流/拦截/无有效回显）不构成判死证据。
	res.Inconclusive = worstKind == ErrKindEchoReject
	return res
}

// generalTarget 是非 Cloudflare 的通用目标，用来识别「只在回显站上碰巧
// 可用」的伪代理；nonce 随路径下发，目标站必须把它回显回来才算数。
//
// 为什么必须用 nonce 而不是「能拿到一个 IP」：
//   - 部署机器上跑着 clash TUN + sniffer，它会从请求行解析出目标并**替我们**
//     转发。此时即便候选根本不是代理（甚至是不存在的 IP），也能拿到目标的
//     真实响应。2026-11-25 实测：经不存在的 1.2.3.4:80 请求 ip-api 照样成功。
//   - 「能拿到 IP」只是「有东西去访问了目标」，证明不了「候选转发了」。
//     只有目标站回显了我们随机下发的串，才说明这条请求真的穿过了候选。
//
// ip-api 把非法 query 回在 "query" 字段里，正好可用于此。
const (
	generalTargetIP   = "208.95.112.1"
	generalTargetHost = "ip-api.com"
)

func verifyGeneralTarget(ctx context.Context, c Candidate, timeout time.Duration) error {
	if timeout <= 0 {
		return fmt.Errorf("测试超时")
	}
	nonce, err := randomNonce()
	if err != nil {
		return fmt.Errorf("生成探测标记失败: %w", err)
	}
	rawURL := "http://" + net.JoinHostPort(generalTargetIP, "80") + "/json/" + nonce
	// **必须按协议分派**：fetchBody 走的是「HTTP 正向代理」语义
	// （绝对 URI 请求行发给候选）。socks4/5 上游不认这种请求行，
	// 会直接 reset —— 2026-11-29 实测：所有 socks 代理由此被判死
	// （「出口 IP 有了，但通用目标不可达: connection reset by peer」），
	// 库存里 socks 系一条都复验不新鲜。
	var body string
	var status int
	var ferr error
	switch strings.ToLower(c.Protocol) {
	case "http", "https", "http_proxy", "http-proxy":
		status, body, ferr = fetchBody(ctx, c, rawURL, generalTargetHost, timeout)
	default:
		status, body, ferr = fetchBodyViaTunnel(ctx, c, rawURL, generalTargetHost, timeout)
	}
	if ferr != nil {
		return ferr
	}
	return generalVerdict(status, body, nonce)
}

// targetRejected 判断通用目标站的状态码是不是「站方自己的态度」。
//
// 通用目标是 ip-api.com 的**免费额度**（实测同一出口 60 次请求第 7 次就 429，
// 且 429 的响应体为空）。这类状态码与「候选没转发」是两件事：前者说明请求
// 确实穿过了候选抵达目标站，只是站方不待见我们。
func targetRejected(status int) bool {
	return status == http.StatusTooManyRequests ||
		status == http.StatusForbidden ||
		status >= 500
}

// generalVerdict 把「通用目标的状态码 + 正文」翻译成判定结论。纯函数。
//
// 判定顺序（2027-01-01 prod 实测驱动）：
//  1. 正文含 nonce → 判活。这是唯一的决定性正向证据。
//  2. 状态码属于站方拒绝 → **没结论**（echo-reject）。请求已经到了目标站，
//     只是被限流/拦截；把它记成候选的连接失败，会让 ip-api 的免费额度窗口
//     变成整池判死（24h 里 `general/*` 占失败总量 18%，其中三成在 30 分钟内
//     又观测到活）。
//  3. 其余（200 但没有 nonce、3xx 落到别的页面）→ 候选没转发，决定性失败。
func generalVerdict(status int, body, nonce string) error {
	if strings.Contains(body, nonce) {
		return nil
	}
	if targetRejected(status) {
		return echoRejectErr("通用目标站返回 HTTP %d（站方限流/拦截，非候选不可达）", status)
	}
	return connectErr("目标未回显下发标记（候选可能没有真的转发）")
}

// fetchBodyViaTunnel 对 socks 系候选：先经它建隧道到目标，再在隧道内发
// 相对请求行（等价于直连目标）。这与 gateway 对 socks 上游的转发方式一致。
//
// 返回状态码与正文：状态码是「目标站自己的态度」的证据，判定见 generalVerdict。
func fetchBodyViaTunnel(ctx context.Context, c Candidate, rawURL, hostHeader string, timeout time.Duration) (int, string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0, "", fmt.Errorf("目标地址无效: %w", err)
	}
	conn, err := DialThroughProxy(ctx, c, HostPort(u), timeout)
	if err != nil {
		return 0, "", err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return 0, "", err
	}
	host := hostHeader
	if host == "" {
		host = u.Host
	}
	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: FreeProxyHunter/1.0\r\nAccept: */*\r\nConnection: close\r\n\r\n",
		u.RequestURI(), host)
	if _, err := io.WriteString(conn, req); err != nil {
		return 0, "", fmt.Errorf("发送请求失败: %w", err)
	}
	br := bufio.NewReader(io.LimitReader(conn, maxBodyBytes))
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet, URL: u})
	if err != nil {
		return 0, "", fmt.Errorf("读取响应失败: %w", err)
	}
	defer resp.Body.Close()
	body, err := readBodyText(resp)
	return resp.StatusCode, body, err
}

// fetchBody 经候选取回目标响应（状态码 + 正文；不解析 IP，供内容判据使用）。
func fetchBody(ctx context.Context, c Candidate, rawURL, hostHeader string, timeout time.Duration) (int, string, error) {
	proxyURL := &url.URL{Scheme: "http", Host: c.Addr()}
	if c.RequireAuth {
		proxyURL.User = url.UserPassword(c.AuthUsername, c.AuthPassword)
	}
	tr := &http.Transport{
		Proxy:             http.ProxyURL(proxyURL),
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return netdirect.DialContext(ctx, network, addr, timeout)
		},
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: timeout}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, "", err
	}
	if hostHeader != "" {
		req.Host = hostHeader
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	body, err := readBodyText(resp)
	return resp.StatusCode, body, err
}

// readBodyText 读取响应正文，不做 IP 解析。
func readBodyText(resp *http.Response) (string, error) {
	// 不看状态码：判据是「正文含 nonce」。ip-api 对非法 query 回 200 + status:"fail"，
	// 偶发 429 也可能带目标真实响应，由调用方的 nonce 判断兜住。
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return "", fmt.Errorf("读取响应体失败: %w", err)
	}
	return string(b), nil
}

// randomNonce 生成一次探测用的随机标记。
func randomNonce() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// TestFn 返回当前生效的判据实现（测试可替换 TestHook）。
//
// **必须每次调用时读取 TestHook**，不能写成包级别名 `var x = Test`：
// 那会在包初始化时复制函数值，测试替换 TestHook 后仍指向旧实现
// （2026-11-29 实测：桩不生效，handler 用例全部变成网络依赖）。
var TestHook = Test

// TestFn 返回当前生效的判据实现。
func TestFn(ctx context.Context, c Candidate, timeout time.Duration) Result {
	return TestHook(ctx, c, timeout)
}
