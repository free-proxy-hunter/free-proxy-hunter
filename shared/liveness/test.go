package liveness

// 判据主体：三步走（egress → nonce 回显 → 非 CDN 目标可达）。
//
// 判定原则与扫描器准入一致：连接成功不等于转发成功。本机出口存在透明代理
// （clash TUN + sniffer，会按请求行里的目标自行代答），所以「拿到了响应」
// 甚至「出口 IP 变了」都不足以证明候选在转发。
// 唯一可靠的证据是「目标站回显了我们随机下发的 nonce」。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/free-proxy-hunter/free-proxy-shared/ipcheck"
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
	// EchoChecks 是交叉确认里每个回显站的记账（判活路径上至少两站；判死
	// 路径上只在拿到过形态合法出口之后才有）。只用于复核，不参与判定。
	EchoChecks []EchoCheck `json:"echo_checks,omitempty"`
	// EchoAgree 表示两个以上回显站给出的出口 IP 是否一致。nil = 只有一站
	// 给出合法出口（无从比对）。**不一致不影响判活**：prod 实测两站一致率
	// 100%，一致性没有区分力，只作为「出口是否稳定」的记账项。
	EchoAgree *bool `json:"echo_agree,omitempty"`
}

// EchoCheck 是一次回显站尝试的记账。
type EchoCheck struct {
	Host string `json:"host"`
	// IP 是该站解析出的公网 IPv4；只有通过形态校验（LooksLikeIPEcho）的
	// 才非空——被劫持的 HTML 错误页里那个 IP 不得记进来。
	IP string `json:"ip,omitempty"`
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
	for i, raw := range picks {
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
		rep, err := fetchEgress(ctx, c, raw, egressBudget)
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
		ip := rep.IP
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
		// 首站的合法回显记为交叉确认的第一站；隧道探针之后再取第二站（见
		// confirm.go：单站成功无法区分「候选真转发」与「这一站被劫持」）。
		recordFirstEcho(&res, raw, ip)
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
		// 交叉确认放在隧道探针之后：判活已定，此时才有富余预算，且不抢
		// generalReserve（见 confirm.go 的说明）。
		crossConfirm(ctx, c, picks[i+1:], deadline, &res)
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
