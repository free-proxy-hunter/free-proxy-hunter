package liveness

// 判据侧共享的回显站轮转策略（见 ipcheck.EchoRotation 的说明）。

import (
	"sync"

	"github.com/free-proxy-hunter/free-proxy-shared/ipcheck"
)

var (
	rotationMu sync.Mutex
	rotation   *ipcheck.EchoRotation
)

// defaultEchoRotation 返回进程内共享的轮转策略。
//
// 共享是必须的：每条候选的判据各建一个策略，起点又会回到第一站——正是
// 要被修掉的「一批代理反复撞同一处限流」。策略只存「从哪站起、谁在冷却」，
// 换 EchoURLs 时按传入的清单取站，不持有站点拷贝（测试可替换清单）。
func defaultEchoRotation() *ipcheck.EchoRotation {
	rotationMu.Lock()
	defer rotationMu.Unlock()
	if rotation == nil {
		rotation = ipcheck.NewEchoRotation(0, ipcheck.DefaultEchoCooldown)
	}
	return rotation
}

// setEchoRotationForTest 换一代全新的轮转策略；仅供同包测试使用（避免上一个
// 用例「用过哪些站/谁在冷却」的状态漏到下一个用例）。加锁是为了与并发中
// 的判据 goroutine 不产生数据竞争。
func setEchoRotationForTest(r *ipcheck.EchoRotation) {
	rotationMu.Lock()
	rotation = r
	rotationMu.Unlock()
}
