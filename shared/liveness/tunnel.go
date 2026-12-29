package liveness

// 判据的**隧道能力**部分：经候选建立到目标的 TCP 隧道（HTTP CONNECT /
// SOCKS4 / SOCKS5），并在隧道内做一次**真实 TLS 握手 + 证书校验**，
// 把「能转发明文 HTTP」与「用户真正打 HTTPS 时能不能用」区分开。
//
// ## 为什么必须加这一步（2026-12-29 prod 实测）
//
// 判据此前只做「经代理取明文 http:// 回显站出口 IP + 明文 nonce 回显」。
// 对最新 45 条 available 的本机实测（同一个出口机、同一批代理）：
//
//	按协议直连「明文 HTTP nonce 回显」：http 3/31、socks 16/16
//	经代理 CONNECT 到 https://example.com 并**真验证证书**：ok=3，证书失败 15
//
// 即：标为 available 的 socks 代理里，绝大多数是被上游中间人替换证书的
// 「伪 TLS」链路——客户端照常校验证书时直接失败。http 系代理则大量拒绝
// CONNECT（400/403/405/500/470），网关「HTTPS 流量」这条最常用路径根本走不通。
//
// 结果是用户拿到的池子「标记是活的、拿去打 HTTPS 全线失败」，与 prod 上
// 「经网关 30 次 HTTPS 严格校验 ok=2」的观测一致。
//
// ## 为什么在校验里容忍「自签但域名不同」之外的错误
//
// 只有证书链能验证通过才叫「可用隧道」。自签证书（x509.UnknownAuthorityError）、
// 主机名不匹配、握手被要求客户端证书……都记 ErrKindTunnelLegacy，并给出
// 结构化原因；它们**不构成判死证据**（代理本身没错，是它与目标的 TLS 层
// 有问题），但足以把它挡在「网关优先派发」之外。
//
// 本文件只定义**隧道能力探针**与分类；什么时候跑它（在 Test 的哪一步、
// 占多少预算）由 test.go 决定。

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

// tunnelProbeTarget 是隧道能力探针要打的目标（host:port）。
//
// 必须是**证书链可验证、又不挂 CDN** 的 https 站点。选择 example.com：
// IANA 维护、证书长期有效、内容稳定，且不会像回显站那样按 IP 限流。
const tunnelProbeTarget = "example.com:443"

// tunnelProbeTimeout 是隧道能力探针的单次预算。
//
// 取 3s：隧道握手（4s 上限）+ TLS 握手（1~2s 典型值），给一整个预算内能让
// 「健康但慢」的代理过关，又不至于让死代理把总判定 8s 吃光。
const tunnelProbeTimeout = 3 * time.Second

// verifyTunnelCapability 经候选建隧道到 tunnelProbeTarget，在隧道内做一次
// 真实 TLS 握手并要求证书链可验证。成功返回 nil。
//
// 返回的错误用「带分类的 Error」：
//   - 隧道建不起来（CONNECT 被拒 / SOCKS 握手失败）→ ErrKindTunnelConnect
//   - 隧道建起来但 TLS 层不能过（证书链、主机名、协议不匹配）→ ErrKindTunnelLegacy
//
// 有这两类之一都说明：**这条代理此刻不是「用户能拿来打 HTTPS」的代理**。
//
// 第三类是「探针没拿到结论」（握手中途超时/net.Pipe 被取消）：返回
// ErrKindTunnelTimeout，调用方（test.go）据此把 TunnelOK 留空而不是写 false。
func verifyTunnelCapability(ctx context.Context, c Candidate, timeout time.Duration) error {
	if timeout <= 0 || timeout > tunnelProbeTimeout {
		timeout = tunnelProbeTimeout
	}
	conn, err := DialThroughProxy(ctx, c, tunnelProbeTarget, timeout)
	if err != nil {
		if isDialTimeout(err) {
			return tunnelTimeoutErr("隧道探针超时（未拿到结论）: %v", err)
		}
		return tunnelErr("CONNECT 被拒或隧道未建立: %v", err)
	}
	defer conn.Close()

	// 隧道建立后清 deadline（DialThroughProxy 内部已清），这里重置成 TLS 预算。
	_ = conn.SetDeadline(time.Now().Add(timeout))

	tlsConn := tls.Client(conn, &tls.Config{
		ServerName: "example.com",
		MinVersion: tls.VersionTLS12,
	})
	defer tlsConn.Close()

	// 先做握手，再显式确认证书链：tls.Client 在 InsecureSkipVerify=false 时
	// 握手会由 VerifiedChains 建立，但这里仍显式检查连接状态，避免「别人把
	// VerifyPeerCertificate 覆盖成空实现」这类未来回归（特别是库模块）。
	if herr := tlsConn.HandshakeContext(ctx); herr != nil {
		// TLS 层超时同样「没结论」：慢代理的握手被 budget 砍断，不代表
		// 它证书不可验证（prod 上曾把这类记成 tunnel-tls，把慢代理永久
		// 挡在 HTTPS 池外）。
		if isTimeoutErr(herr) {
			return tunnelTimeoutErr("隧道内 TLS 握手超时（未拿到结论）: %v", herr)
		}
		return tlsErr("%s: %v", tunnelChainMarker, classifyTLS(herr))
	}
	state := tlsConn.ConnectionState()
	if len(state.VerifiedChains) == 0 {
		return tlsErr("%s: TLS 已握手但没有任何可验证的证书链（疑似中间人替换）", tunnelChainMarker)
	}
	return nil
}

// ---- 三态分类（2026-12-29 T3）----
//
// 落库的 tunnel_error 是一段 255 字符文本。T3 要求三态**可查询**：
//   - 真不支持（CONNECT 被拒 / 读响应 EOF / 明文非 TLS）
//   - TLS 链不可验证（自签 / 主机名 / 过期 / TLS 层中断）
//   - 探针未拿到结论（超时）→ TunnelOK 留空（未知），下一轮重探
//
// 前两档是**决定性**结论（写 tunnel_ok=0），第三档不是。分类在错误产生处
// 定，落库时把 TunnelKind 前缀写进 tunnel_error，统计侧按前缀计数，不再
// 靠中文串猜（见 docs/design 与 scripts 里的查询口径）。

// tunnelChainMarker 是「TLS 链不可验证」错误文本的机器可读标记。
const tunnelChainMarker = "failed-chain"

// TunnelKind 是一次隧道探针的结论档位。
type TunnelKind string

const (
	// TunnelKindOK 探针通过（隧道建立且证书链可验证）。
	TunnelKindOK TunnelKind = "ok"
	// TunnelKindUnsupported 真不支持：代理拒绝 CONNECT / 隧道未建立。
	TunnelKindUnsupported TunnelKind = "unsupported"
	// TunnelKindFailedChain TLS 链不可验证（自签/主机名/过期/中间人替换）。
	TunnelKindFailedChain TunnelKind = "failed-chain"
	// TunnelKindUnknown 未拿到结论（超时 / 探针没跑）。
	TunnelKindUnknown TunnelKind = "unknown"
)

// classifyTunnelErr 把探针错误压成三态档位之一（err 为 nil 时是 ok）。
func classifyTunnelErr(err error) TunnelKind {
	if err == nil {
		return TunnelKindOK
	}
	switch ErrorKindOf(err) {
	case ErrKindTunnelLegacy:
		return TunnelKindFailedChain
	case ErrKindTunnelConnect:
		return TunnelKindUnsupported
	default:
		// 超时（ErrKindTunnelTimeout）与未分类都按「未知」：没拿到结论不是
		// 判死证据。**绝不能**默认落到 unsupported——那会把慢代理永久挡在
		// HTTPS 池外。
		return TunnelKindUnknown
	}
}

// ProbeTunnel 经候选跑一次隧道能力探针，返回三态档位与带前缀的原因文本。
//
// 这是**外部的唯一入口**（cmd/diag 的取池统计、未来的体检接口都用它）：
// 档位口径与判据内部完全一致，不允许调用方自己再写一份「猜分类」。
func ProbeTunnel(ctx context.Context, c Candidate, timeout time.Duration) (TunnelKind, string) {
	if err := verifyTunnelCapability(ctx, c, timeout); err != nil {
		return classifyTunnelErr(err), TunnelErrorText(err)
	}
	return TunnelKindOK, ""
}

// tunnelTimeoutErr 构造一条「探针没拿到结论」的失败（ErrKindTunnelTimeout）。
func tunnelTimeoutErr(format string, args ...interface{}) error {
	return &Error{Kind: ErrKindTunnelTimeout, Msg: fmt.Sprintf(format, args...)}
}

// isDialTimeout 报告拨号/握手是否因为**超时**失败（而不是被拒绝）。
//
// 同时认 net.Error.Timeout() 与 ctx deadline（DialThroughProxy 内部用
// WithTimeout，超时即 context.DeadlineExceeded）。EOF、连接被重置、
// 「拒绝 CONNECT」都不算超时。
func isDialTimeout(err error) bool { return isTimeoutErr(err) }

// isTimeoutErr 报告 err 是否是超时类错误。
func isTimeoutErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var nerr net.Error
	if errors.As(err, &nerr) && nerr.Timeout() {
		return true
	}
	// netdirect 用 os 层 deadline 时错误文本可能是 "i/o timeout"。
	return strings.Contains(err.Error(), "i/o timeout")
}

// TunnelErrorText 把一次探针错误格式化成落库文本：**前缀带档位**，
// 后面保留原有中文原因。成功时返回空串。
func TunnelErrorText(err error) string {
	if err == nil {
		return ""
	}
	return fmt.Sprintf("[%s] %s", classifyTunnelErr(err), err.Error())
}

// classifyTLS 把 tls 错误压成一行中文，保留底层错误文本。
func classifyTLS(err error) error {
	var unknown x509.UnknownAuthorityError
	if errors.As(err, &unknown) {
		return fmt.Errorf("证书链不可验证（自签或中间人替换）：%s", err.Error())
	}
	var host x509.HostnameError
	if errors.As(err, &host) {
		return fmt.Errorf("证书主机名不匹配：%s", err.Error())
	}
	var invalid x509.CertificateInvalidError
	if errors.As(err, &invalid) {
		return fmt.Errorf("证书内容无效（reason=%v）：%s", invalid.Reason, err.Error())
	}
	return err
}
