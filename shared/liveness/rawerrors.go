// 「这一轮到底是谁的错」的结构化判定（2026-12-26，2026-12-28 下沉 shared）。
//
// 背景：线上 24h 判死原因里持续出现「回显站返回 HTTP 403/429」与
// 「正向失败: Get http://ident.me: context deadline exceeded」混在一起。
// 前者是回显站按 IP 限流 / CDN 拦 UA（打的是回显站自己的脸），后者才可能是
// 候选不转发。把它们一律算成失败，会让一批还在正常转发的代理因为「回显站
// 今天不待见我们」连续失败 3 次被踢进死库存——而复活又要连续两次通过，
// 这就是「池子只降不升」的一条暗流。
//
// 本文件只做**分类**，不碰网络；调用方（egress.go / test.go）负责在错误
// 产生处用这些构造函数把语义带上，写回路径据此决定「算不算一次失败」。

package liveness

import (
	"errors"
	"fmt"
)

// ErrorKind 是一类失败的性质。取值只回答「该怎么记这一次结果」。
type ErrorKind int

const (
	// ErrKindUnspecified 未分类（历史错误、或调用方没给语义）。按连接类处理：
	// 宁可多记一次失败（下次 15 分钟就会复查），也不要静默放过一个真死的代理。
	ErrKindUnspecified ErrorKind = iota
	// ErrKindConnect 连接/传输类：dial 失败、超时、EOF、reset、握手被拒。
	// 这类失败确实说明「候选此刻没能把请求送出去」，计入连续失败。
	ErrKindConnect
	// ErrKindEchoReject 回显站类：拿到的是回显站自己的拒绝（403/429/5xx）
	// 或 200 但正文里没有可解析的出口 IP。链路是通的，结论不可用——
	// 不计入连续失败，按短间隔复查。
	ErrKindEchoReject
	// ErrKindTunnelConnect 隧道能力类：明文转发没问题，但这条代理**拒绝
	// 建立到目标的 TCP 隧道**（CONNECT 400/403/405/500/470、SOCKS 握手失败）。
	// 用户打 HTTPS 时必经这一步，所以它是「不能当 HTTPS 代理用」的决定性证据。
	// **不计入连续失败**：代理本身仍在转发明文，判死会抹掉真实可用的资产。
	ErrKindTunnelConnect
	// ErrKindTunnelLegacy 隧道能建起来，但隧道内的 TLS 证书链不能通过校验
	// （自签、中间人替换证书、主机名不匹配、证书过期）。同样是「不能当
	// HTTPS 代理用」，但原因在 TLS 层，不是代理拒绝转发。
	//
	// 字符串值为 "tunnel-tls"（历史值，报表与库里已有文本依赖它）；
	// T3（2026-12-29）引入的机器可读前缀 **failed-chain** 附加在这类错误的
	// 文本开头，见 tunnel.go 的 tunnelChainMarker——分类口径不变，只是让
	// 「TLS 链不可验证」这一档在落库字段里可以被精确查询/计数。
	ErrKindTunnelLegacy
	// ErrKindTunnelTimeout 隧道探针**没拿到可用结论**（握手中途超时）。
	//
	// 既不是「代理拒绝隧道」，也不是「证书不可验证」——它可能只是慢。
	// 这一类**不构成判死证据**，写回侧把 TunnelOK 留空（未知），由下一轮
	// 重新探测（见 tunnel.go 的 classifyTunnelErr）。
	ErrKindTunnelTimeout
)

func (k ErrorKind) String() string {
	switch k {
	case ErrKindConnect:
		return "connect"
	case ErrKindEchoReject:
		return "echo-reject"
	case ErrKindTunnelConnect:
		return "tunnel-connect"
	case ErrKindTunnelLegacy:
		return "tunnel-tls"
	case ErrKindTunnelTimeout:
		return "tunnel-timeout"
	default:
		return "unspecified"
	}
}

// Error 是带分类的判定失败原因（实现 error 接口，可以直接当 error 用）。
type Error struct {
	Kind ErrorKind
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

// connectErr 构造一条「连接/传输类」失败。
func connectErr(format string, args ...interface{}) error {
	return &Error{Kind: ErrKindConnect, Msg: fmt.Sprintf(format, args...)}
}

// echoRejectErr 构造一条「回显站拒绝/结论不可用」的失败。
func echoRejectErr(format string, args ...interface{}) error {
	return &Error{Kind: ErrKindEchoReject, Msg: fmt.Sprintf(format, args...)}
}

// tunnelErr 构造一条「隧道能力类」失败（默认隧道建不起来那一类）。
//
// 分类在错误产生处就定：tunnel.go 的「CONNECT 被拒」与「证书校验失败」
// 是两类不同的东西，后者在测试里要说得出「是自签还是主机名错」。
func tunnelErr(format string, args ...interface{}) error {
	return &Error{Kind: ErrKindTunnelConnect, Msg: fmt.Sprintf(format, args...)}
}

// tlsErr 构造一条「隧道能建但 TLS 层不可用」的失败（ErrKindTunnelLegacy）。
func tlsErr(format string, args ...interface{}) error {
	return &Error{Kind: ErrKindTunnelLegacy, Msg: fmt.Sprintf(format, args...)}
}

// combinedKind 合并同一代理「正向」与「隧道」两条路径的失败分类。
//
// 原则：**只要有一条路径走到了回显站并被它拒绝，本次结论就是不可用**——
// 链路已通，只是回显站不待见我们（限流/拦截）。两条路径都停在连接阶段，
// 才算候选自己的连接类失败。
func combinedKind(a, b ErrorKind) ErrorKind {
	if a == ErrKindEchoReject || b == ErrKindEchoReject {
		return ErrKindEchoReject
	}
	// 隧道类不会与回显类同时出现（判据是先取回显、再验隧道），但保留
	// 「连接类优先」的既有顺序：连接失败说明候选根本没把请求送出去。
	if a == ErrKindConnect || b == ErrKindConnect {
		return ErrKindConnect
	}
	if a == ErrKindTunnelConnect || b == ErrKindTunnelConnect {
		return ErrKindTunnelConnect
	}
	if a == ErrKindTunnelLegacy || b == ErrKindTunnelLegacy {
		return ErrKindTunnelLegacy
	}
	if a == ErrKindTunnelTimeout || b == ErrKindTunnelTimeout {
		// 超时是「没有结论」，不能压过任何决定性分类；但它也高于
		// Unspecified（至少说明走到了探针这一步）。
		return ErrKindTunnelTimeout
	}
	return ErrKindUnspecified
}

// ErrorKindOf 读取一条错误的分类；没有携带分类的按未分类处理。
func ErrorKindOf(err error) ErrorKind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return ErrKindUnspecified
}
