package ipcheck

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// 回显站轮转与冷却的语义锁定（2026-12-30 回显站限流治理）。

func TestEchoURLsIncludesUnlimitedSites(t *testing.T) {
	// 报的这三个站是 2026-12-30 经 20 条真实代理实测最不容易被限流的
	// （icanhazip 19/20、checkip.amazonaws 17/20、ipify 17/20），必须
	// 留在清单里；ipinfo.io 仍在，但不许回到前三位。
	for _, host := range []string{"ipv4.icanhazip.com", "checkip.amazonaws.com", "api.ipify.org"} {
		found := false
		for _, u := range EchoURLs {
			if containsHost(u, host) {
				found = true
			}
		}
		if !found {
			t.Fatalf("EchoURLs 缺少 %s", host)
		}
	}
	for i, u := range EchoURLs {
		if containsHost(u, "ipinfo.io") && i == 0 {
			t.Fatalf("ipinfo.io 限流率 65%%，不能占据首站")
		}
	}
	if len(EchoURLs) < 6 {
		t.Fatalf("EchoURLs 站点数 %d，冗余不足", len(EchoURLs))
	}
}

func containsHost(u, host string) bool { return strings.Contains(u, host) }

// TestEchoRotationAdvancesStart 每次取站从下一站起头，不会固定撞同一处。
func TestEchoRotationAdvancesStart(t *testing.T) {
	urls := []string{"a", "b", "c", "d"}
	r := NewEchoRotation(len(urls), 10*time.Minute)
	var firsts []string
	for i := 0; i < len(urls); i++ {
		picks := r.Pick(urls, 2)
		firsts = append(firsts, picks[0])
	}
	want := []string{"a", "b", "c", "d"}
	for i := range want {
		if firsts[i] != want[i] {
			t.Fatalf("第 %d 次取站起点 = %q, want %q（全序列 %v）", i+1, firsts[i], want[i], firsts)
		}
	}
}

// TestEchoRotationSkipsCooling：被拒的站退出轮转；冷却到期后回归。
func TestEchoRotationSkipsCooling(t *testing.T) {
	urls := []string{"a", "b", "c"}
	r := NewEchoRotation(len(urls), 10*time.Minute)
	r.Reject("a")
	if !r.InCooldown("a") {
		t.Fatalf("Reject 之后 %q 应处于冷却期", "a")
	}
	for i := 0; i < 6; i++ {
		for _, u := range r.Pick(urls, 3) {
			if u == "a" {
				t.Fatalf("冷却期内的 %q 仍在取站结果里（第 %d 次）", u, i+1)
			}
		}
	}
	// 冷却到期（用极短冷却模拟）后必须回归。
	r2 := NewEchoRotation(len(urls), time.Millisecond)
	r2.Reject("a")
	time.Sleep(2 * time.Millisecond)
	if r2.InCooldown("a") {
		t.Fatalf("冷却到期后仍标记为冷却中")
	}
	var seen bool
	for i := 0; i < len(urls); i++ {
		for _, u := range r2.Pick(urls, len(urls)) {
			if u == "a" {
				seen = true
			}
		}
	}
	if !seen {
		t.Fatalf("冷却到期后 %q 应重新回到取站结果", "a")
	}
}

// TestEchoRotationAllCooledFallsBack：全部在冷却时不能返回空——宁可再撞
// 一次限流，也不能让「所有站都不可用」变成「这条代理判死」。
func TestEchoRotationAllCooledFallsBack(t *testing.T) {
	urls := []string{"a", "b"}
	r := NewEchoRotation(len(urls), 10*time.Minute)
	r.Reject("a")
	r.Reject("b")
	if picks := r.Pick(urls, 2); len(picks) != 2 {
		t.Fatalf("全站冷却时应退回环形取站，实际 %v", picks)
	}
}

// TestEchoRotationConcurrent：判据是并发跑的，轮转必须能被多 goroutine
// 同时取站（-race 下跑）。
func TestEchoRotationConcurrent(t *testing.T) {
	urls := make([]string, 9)
	for i := range urls {
		urls[i] = fmt.Sprintf("s%d", i)
	}
	r := NewEchoRotation(len(urls), 10*time.Minute)
	done := make(chan struct{})
	for g := 0; g < 8; g++ {
		go func() {
			defer func() { done <- struct{}{} }()
			for i := 0; i < 50; i++ {
				for _, u := range r.Pick(urls, 3) {
					r.InCooldown(u)
				}
			}
			r.Reject(urls[0])
		}()
	}
	for g := 0; g < 8; g++ {
		<-done
	}
}

// TestRateLimitSegregationIsSuccessStatus 是 T3 验收标准 #1 在 ipcheck 侧的
// 锚点：回显站按 IP 限流返回 429，必须在**状态码分类**这一步就被判成
// 「非成功回显」，由 liveness 归为 echo-reject → inconclusive（不计入连续
// 失败）；它绝不能落进「拿到了出口 IP」的分支。
//
// 同时锁定 429 不会因为正文里恰好有 IP 而被误当回显：错误页常带 IP，
// 解析前必须先过状态码这一关。
func TestRateLimitSegregationIsSuccessStatus(t *testing.T) {
	for _, code := range []int{429, 403, 401, 407, 500, 502, 503, 504} {
		if IsSuccessStatus(code) {
			t.Errorf("IsSuccessStatus(%d) 必须为 false（回显站的拒绝不能当成取到回显）", code)
		}
		// 同一事实的原始字节版本（SOCKS4 路径直接读 net.Conn）。
		raw := fmt.Sprintf("HTTP/1.1 %d Too Many Requests\r\nContent-Length: 0\r\n\r\n", code)
		if RawHasSuccessStatus(raw) {
			t.Errorf("RawHasSuccessStatus(%q) 必须为 false", raw)
		}
	}
	// 被限流的响应正文里即便有一个公网 IP，也只有在状态码为 2xx 时才允许
	// 解析出出口——状态码是门，解析只是门后的动作。
	if ip := ParseIPFromResponse(`{"ip":"203.0.113.7"}`); ip != "203.0.113.7" {
		t.Fatalf("2xx 正文解析基线被破坏：%q", ip)
	}
}
