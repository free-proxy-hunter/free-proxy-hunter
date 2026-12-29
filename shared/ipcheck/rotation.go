package ipcheck

// 回显站的取站策略（从哪几站开始试、被限流的站何时回归）。
//
// 判据侧的用法见 shared/liveness/test.go；这里是纯逻辑、零网络，便于单测
// 锁死「不反复撞同一处限流」的语义（详见 EchoRotation 的说明）。

import (
	"sync"
	"time"
)

// DefaultEchoCooldown 是被回显站拒绝后，该站退出取站轮转的时长。
// 取 10 分钟：限流窗口通常是分钟级（prod 观测到的 429 持续数分钟），
// 太短来不及躲开窗口，太长会让一个偶发的 5xx 把好站关掉一整批判定。
// 冷却期内仍有别的站可用（EchoURLs 9 站、单次最多试 3 站）。
const DefaultEchoCooldown = 10 * time.Minute

// EchoRotation 是一次判定对回显站的取站策略：起点按轮次前进，被限流/拒
// 绝的站点进入短冷却，短冷却内的站不参与本批取站。
//
// 为什么需要它（2026-12-30 线上取证）：限流是按**代理出口 IP**的，
// 一批代理常常共用同一个出口（同机房/同 NAT），判据若每次都从
// EchoURLs[0] 开始试前 3 站，整批判定就会反复撞同一处限流窗口——
// 100 条 available 抽样里 8 条落到 inconclusive，原因全是同一个站
// (ipinfo.io)，另有 23 条被判死（其中 23/31 用不按 IP 限流的站重测即恢复）。
//
// 纯逻辑、零网络：并发安全（判据在多 goroutine 并发跑），冷却按站点记录。
// 零值不可用，必须用 NewEchoRotation 构造。
type EchoRotation struct {
	mu       sync.Mutex
	seq      uint64
	cool     map[string]time.Time
	cooldown time.Duration
	size     int
}

// NewEchoRotation 构造取站策略。size<=0 时用 len(EchoURLs)，cooldown<=0
// 时用 DefaultEchoCooldown。站点清单由调用方在 Pick 时传入（判据可能替换
// EchoURLs，策略不持有站点拷贝）。
func NewEchoRotation(size int, cooldown time.Duration) *EchoRotation {
	if size <= 0 {
		size = len(EchoURLs)
	}
	if cooldown <= 0 {
		cooldown = DefaultEchoCooldown
	}
	return &EchoRotation{size: size, cool: make(map[string]time.Time), cooldown: cooldown}
}

// Pick 返回本批判定要试的站点（最多 n 个）：从第 seq 个站起环形取，
// 跳过仍在冷却期的站；如果冷却把可用站滤空，退回不滤冷却的环形取站
// （宁可再撞一次限流，也不能「所有站都不可用」）。每调用一次 seq 前进
// 一格，下一次判定自然从下一个站起头。
func (r *EchoRotation) Pick(urls []string, n int) []string {
	if n <= 0 || len(urls) == 0 {
		return nil
	}
	r.mu.Lock()
	start := int(r.seq % uint64(len(urls)))
	r.seq++
	now := time.Now()
	active := make([]string, 0, len(urls))
	for i := 0; i < len(urls); i++ {
		u := urls[(start+i)%len(urls)]
		if until, ok := r.cool[u]; ok && now.Before(until) {
			continue
		}
		active = append(active, u)
	}
	r.mu.Unlock()
	if len(active) == 0 {
		active = make([]string, 0, len(urls))
		for i := 0; i < len(urls); i++ {
			active = append(active, urls[(start+i)%len(urls)])
		}
	}
	if n > len(active) {
		n = len(active)
	}
	return active[:n]
}

// Reject 把被回显站拒绝（4xx/5xx、2xx 但无有效 IP）的站放进冷却期。
// 冷却只影响「从哪开始试」，不改变判定结论：拒绝仍是 echo-reject，
// 不计入连续失败。
func (r *EchoRotation) Reject(url string) {
	if r == nil || url == "" {
		return
	}
	r.mu.Lock()
	r.cool[url] = time.Now().Add(r.cooldown)
	r.mu.Unlock()
}

// InCooldown 报告某站是否仍在冷却期（供测试与统计）。
func (r *EchoRotation) InCooldown(url string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	until, ok := r.cool[url]
	return ok && time.Now().Before(until)
}
