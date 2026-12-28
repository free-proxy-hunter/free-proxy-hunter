// 批量判活执行器：并发度、单次超时、一轮内重试只在这里定义一次。
//
// 为什么放在 shared：判据在 shared/liveness，而「测一批候选」的并发骨架
// 也必须只有一份——api-server 的 internal/probe/batch 用它，scanner 的
// `keepalive --mode=local` 也用它。此前五份手写 `sem + wg + 循环重试`
// （上报复验 50、批量导入 200、池体检 12、调度 8+重试、网关补货 4）的
// 后果是重试策略只在一处生效，另外四处「一次失败就判死」。
//
// 重试规则（次数、退避、何时放弃）默认与 api-server 的 availability 包
// 同值；需要不同口径的调用方（如面向用户的即时体检）把 Retry 关掉。

package liveness

import (
	"context"
	"fmt"
	"sync"
	"time"
)

const (
	// DefaultTimeout 是单个候选的判定超时（与网关单次尝试 4~5s 同量级）。
	DefaultTimeout = 8 * time.Second
	// DefaultConcurrency 是未指定并发时的默认值。
	DefaultConcurrency = 8
	// RetryAttempts 是单轮内最多尝试次数（含首次）。取 3：能过滤偶发
	// 抖动，又不至于为一轮花 5 次 × 8s 太多时间和流量。
	RetryAttempts = 3
	// retryBackoffBase 是首次失败后的等待。
	retryBackoffBase = 1 * time.Second
	// retryBackoffMax 是退避的上限。
	retryBackoffMax = 5 * time.Second
)

// RetryBackoff 返回第 attempt 次失败后的等待时间（attempt 从 1 开始）。
//
// 为什么不固定 400ms：免费代理的抖动常常持续数十秒（TCP 握手在抖动期是
// 整体超时，不是单包偶发），同一时刻重复采样三次得到的结论与采样一次没有
// 区别。随次数递增（1s → 2s → 4s，封顶 5s）后 3 次尝试分布在约 30 秒的
// 窗口上，能跨过「一次抖动周期」。
func RetryBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := retryBackoffBase
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= retryBackoffMax {
			return retryBackoffMax
		}
	}
	if d > retryBackoffMax {
		d = retryBackoffMax
	}
	return d
}

// ShouldGiveUp 报告单轮内是否已用完重试次数。
func ShouldGiveUp(attempts int) bool { return attempts >= RetryAttempts }

// RunnerOptions 控制一次批量判活。
type RunnerOptions struct {
	// Timeout 是单个候选的判定超时（<=0 用 DefaultTimeout）。
	Timeout time.Duration
	// Concurrency 是并发数（<=0 用 DefaultConcurrency）。
	Concurrency int
	// Retry 为 true 时，一次失败会在本轮内重试到 RetryAttempts 次
	// （一次成功即止）。后台复验应开启；面向用户的即时体检应关闭。
	Retry bool
	// Test 是判据实现（nil 用 TestFn，即读取测试钩子的当前实现）。
	Test func(ctx context.Context, c Candidate, timeout time.Duration) Result
	// Backoff 是两次尝试之间的等待；nil 用 RetryBackoff。
	Backoff func(attempt int) time.Duration
}

// Outcome 是一条候选的判定结果。顺序与输入一致，调用方可按下标对齐。
type Outcome struct {
	Candidate Candidate
	Result    Result
	Attempts  int
}

// RunBatch 并发判活一批候选，按输入顺序返回结果。
//
// 每个候选用独立的 context（超时 = Timeout + 2s，多留 2s 给收尾）：
// 单个慢候选不会拖住整批，调用方的 ctx 取消仍会传递下去。
func RunBatch(ctx context.Context, cands []Candidate, opt RunnerOptions) []Outcome {
	if len(cands) == 0 {
		return nil
	}
	timeout := opt.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	concurrency := opt.Concurrency
	if concurrency <= 0 {
		concurrency = DefaultConcurrency
	}
	test := opt.Test
	if test == nil {
		test = TestFn
	}
	backoff := opt.Backoff
	if backoff == nil {
		backoff = RetryBackoff
	}

	out := make([]Outcome, len(cands))
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for i, c := range cands {
		i, c := i, c
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			attempts := 0
			var res Result
			for {
				attempts++
				actx, cancel := context.WithTimeout(ctx, timeout+2*time.Second)
				panicked := false
				func() {
					// 判定对象是对客可控的代理数据，判据实现里的一个 panic
					// 不能带崩整个进程（这些 goroutine 不在 net/http 的
					// recover 之下）。
					defer func() {
						if r := recover(); r != nil {
							panicked = true
							res = Result{Error: fmt.Sprintf("判据 panic: %v", r)}
						}
					}()
					res = test(actx, c, timeout)
				}()
				cancel()
				if panicked || res.Alive || !opt.Retry || ShouldGiveUp(attempts) {
					break
				}
				// 结论不可用（回显站限流/拦截）：重试只会再撞同一堵墙，
				// 白白多花两次超时的预算。直接返回本次结果，写回路径会把它
				// 记成「探过但无结论」并排短复查。
				if res.Inconclusive {
					out[i] = Outcome{Candidate: c, Result: res, Attempts: attempts}
					return
				}
				select {
				case <-ctx.Done():
					// 调用方已取消：不再重试，返回本次失败结果。
					out[i] = Outcome{Candidate: c, Result: res, Attempts: attempts}
					return
				case <-time.After(backoff(attempts)):
				}
			}
			out[i] = Outcome{Candidate: c, Result: res, Attempts: attempts}
		}()
	}
	wg.Wait()
	return out
}

// BatchSummary 是一次批量判活的汇总。
type BatchSummary struct {
	Total   int
	Alive   int
	Rate    float64
	Elapsed time.Duration
}

// SummarizeBatch 统计一次批量判活的存活情况。
func SummarizeBatch(outcomes []Outcome, elapsed time.Duration) BatchSummary {
	s := BatchSummary{Total: len(outcomes), Elapsed: elapsed}
	for _, o := range outcomes {
		if o.Result.Alive {
			s.Alive++
		}
	}
	if s.Total > 0 {
		s.Rate = float64(s.Alive) / float64(s.Total) * 100
	}
	return s
}
