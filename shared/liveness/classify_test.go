package liveness

import (
	"testing"
)

// TestCombinedKindEchoRejectIsUnknown 单一回显站拒绝是「没结论」，可以判成 echo-reject。
func TestCombinedKindEchoRejectIsUnknown(t *testing.T) {
	if got := combinedKind(ErrKindUnspecified, ErrKindEchoReject); got != ErrKindEchoReject {
		t.Fatalf("= %v, want echo-reject", got)
	}
}

// TestGeneralVerdictKeepsTargetRejectionInconclusive：通用目标站自己回 429/5xx
// 或给了一眼就能认出的限流页时，**不能**记成「候选不可达」。
//
// 背景（2027-01-01 prod 实测）：通用目标是 ip-api.com 的免费额度，实测同一出口
// 60 次请求第 7 次就 429，且 429 的响应体是**空的**。readBodyText 故意不看状态码
// （注释说「偶发 429 也可能带目标真实响应」），于是空正文 → 不含 nonce →
// verifyGeneralTarget 一律返回「目标未回显下发标记」，Test 又把它写死成
// ErrKindConnect。结果：**目标站在限流 → 候选被判决定性失败**。
// 24h 里这类 `general/*` 占失败总量 18%，其中 30 分钟内又观测到活的达 60~70%。
//
// 期望：这类「目标站拒绝/空正文」必须落到 echo-reject（不可用结论），
// 与「候选连不上目标」（connect）区分开。
func TestGeneralVerdictKeepsTargetRejectionInconclusive(t *testing.T) {
	const nonce = "NONCE"
	cases := []struct {
		name   string
		status int
		body   string
		alive  bool
		want   ErrorKind
	}{
		{"目标站 429 且正文为空（prod 实测的 ip-api 限流形态）", 429, "", false, ErrKindEchoReject},
		{"目标站 429 带限流正文", 429, `{"status":"fail","message":"Rate limited"}`, false, ErrKindEchoReject},
		{"目标站 503", 503, "", false, ErrKindEchoReject},
		{"目标站 200 但正文不含 nonce（候选没转发）", 200, `{"status":"fail"}`, false, ErrKindConnect},
		{"目标站 200 且回显 nonce（判活）", 200, `{"query":"x","nonce":"NONCE"}`, true, ErrKindUnspecified},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := generalVerdict(c.status, c.body, nonce)
			if c.alive {
				if err != nil {
					t.Fatalf("回显了 nonce 应判活，实际失败：%v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("期望失败")
			}
			if k := ErrorKindOf(err); k != c.want {
				t.Fatalf("分类 = %v, want %v（错误：%v）", k, c.want, err)
			}
		})
	}
}

// TestGeneralVerdictReadsStatusCode 锁住「目标站拒绝」的边界：429/5xx/403 是
// 站方态度，200 与 3xx 不是。纯函数，便于复算。
func TestGeneralVerdictReadsStatusCode(t *testing.T) {
	if !targetRejected(429) || !targetRejected(503) || !targetRejected(403) {
		t.Fatalf("429/503/403 应视为目标站拒绝")
	}
	if targetRejected(200) || targetRejected(302) {
		t.Fatalf("200/302 不应视为目标站拒绝")
	}
}

// TestCombinedKindGeneralFailureNotMaskedByEchoReject 决定性失败不能被
// 前面那一次回显站拒绝吞掉。
//
// 背景（2027-01-01 T1 基线，prod 24h）：34299 次失败里 4180 次记成
// general/echo-reject，其中 92.7% 的代理同一窗口也出现过 egress/echo-reject
// —— 说明这些标签是把「前一个站被限流」和「后一个站拿到 IP、通用目标不可达」
// 合并出来的。旧规则 echo-reject 优先（rawerrors.go combinedKind），结果：
//
//	Test 的 Inconclusive = (worstKind == echo-reject) 恒真，
//	general 阶段的决定性失败被当成「没结论」，既不记失败也不判死。
//
// 新规则：**决定性的失败（general 阶段的不可达 / 隧道类）识别=> 不是 Inconclusive**；
// 只有「每一轮失败都停在回显站拒绝」时才算没结论。
func TestCombinedKindGeneralFailureNotMaskedByEchoReject(t *testing.T) {
	cases := []struct {
		name string
		a, b ErrorKind
		want ErrorKind
	}{
		{"egress 回显站拒绝 + general 不可达", ErrKindEchoReject, ErrKindConnect, ErrKindConnect},
		{"general 不可达 + egress 回显站拒绝（顺序反过来也一样）", ErrKindConnect, ErrKindEchoReject, ErrKindConnect},
		{"两次都是回显站拒绝", ErrKindEchoReject, ErrKindEchoReject, ErrKindEchoReject},
		{"隧道建不起来 + 回显站拒绝", ErrKindTunnelConnect, ErrKindEchoReject, ErrKindTunnelConnect},
		{"隧道 TLS 不可用 + 回显站拒绝", ErrKindTunnelLegacy, ErrKindEchoReject, ErrKindTunnelLegacy},
		{"连接失败 + 回显站拒绝", ErrKindConnect, ErrKindEchoReject, ErrKindConnect},
		{"未分类 + 回显站拒绝", ErrKindUnspecified, ErrKindEchoReject, ErrKindEchoReject},
	}
	for _, c := range cases {
		if got := combinedKind(c.a, c.b); got != c.want {
			t.Errorf("%s: combinedKind(%v,%v) = %v, want %v", c.name, c.a, c.b, got, c.want)
		}
	}
}
