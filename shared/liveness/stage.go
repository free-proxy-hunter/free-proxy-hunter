// 「失败发生在哪一步」的结构化标记（2026-12-26，2026-12-28 下沉 shared）。
//
// T2 解决了「回显站拒绝不判死」，但判死原因仍然只有一段 255 字符的文本：
// 线上 24 小时里 410 种不同文本，统计只能靠 strings.Contains 猜类别，
// 猜出来的「上游拒绝 CONNECT」桶里混着回显站 403/429、EOF、超时。
//
// 这里把「哪一步失败」与「哪个回显站」也变成结构化字段，与 ErrorKind
// （连接类 / 回显站拒绝类）一起写进复验历史，判死原因可回溯到具体证据。

package liveness

import "net/url"

// Stage 是一次判定中失败落在的步骤。
type Stage int

const (
	// StageUnspecified 未标注（历史数据、外部上报没带语义）。
	StageUnspecified Stage = iota
	// StageEgress 第 1 步：经代理取回显站的出口 IP 失败（egress.go）。
	StageEgress
	// StageGeneral 第 2 步：取到出口 IP，但通用目标的 nonce 没有回显。
	// 这一步失败才是「候选可能没真的转发」的决定性证据。
	StageGeneral
)

func (s Stage) String() string {
	switch s {
	case StageEgress:
		return "egress"
	case StageGeneral:
		return "general"
	default:
		return "unspecified"
	}
}

// EchoHostOf 从回显站 URL 取主机名（写进复验历史，便于回答「是哪个站拒绝了」）。
func EchoHostOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}
