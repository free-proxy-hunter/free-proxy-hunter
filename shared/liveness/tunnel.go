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
func verifyTunnelCapability(ctx context.Context, c Candidate, timeout time.Duration) error {
	if timeout <= 0 || timeout > tunnelProbeTimeout {
		timeout = tunnelProbeTimeout
	}
	conn, err := DialThroughProxy(ctx, c, tunnelProbeTarget, timeout)
	if err != nil {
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
		return tlsErr("隧道内 TLS 握手/证书校验失败: %v", classifyTLS(herr))
	}
	state := tlsConn.ConnectionState()
	if len(state.VerifiedChains) == 0 {
		return tlsErr("TLS 已握手但没有任何可验证的证书链（疑似中间人替换）")
	}
	return nil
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

