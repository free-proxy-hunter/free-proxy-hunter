package liveness

// 回显交叉确认（T1，2027-01-02）。
//
// 为什么需要它（prod 实测，goal-evidence/2027-01-01-two-site-agreement.txt）：
// 60 条 available 分层抽样经候选分别打 ident.me 与 ipv4.icanhazip.com，45 条
// 两站都取到出口的候选 IP 一致率 100.0%——「两站 IP 必须相等才判活」这条
// 门槛没有区分力，只会白花一半 egress 预算。因此这里的交叉确认**不改变判活
// 结论**，只做两件事：
//
//  1. 让第二个独立回显站参与：单站成功无法区分「候选真转发」与「这一站被
//     劫持/串了别人的回显」；
//  2. 把每个站的出口 IP 与一致性记进 Result，供事后复核「这条代理的出口
//     稳不稳」（两站不一致只记账，不否决）。
//
// 位置刻意放在隧道探针**之后**：此时判活结论已定，剩余预算才有富余；
// 放在 general 之前会和决定性证据抢预算（2026-12-30 审计里正是这类
// 预算抢占把健康代理判死）。预算不够就整步跳过，绝不占用 generalReserve。

import (
	"context"
	"time"
)

// crossCheckBudget 是交叉确认里单站取回显的预算上限。真实回显经代理的
// p50≈0.4s、p95≈1.3s，2s 足够一次健康尝试，又不会把总预算拖穿。
const crossCheckBudget = 2 * time.Second

// crossConfirm 在首站已拿到形态合法出口之后，再取一个不同回显站做交叉确认。
// 它从不改变判活结论：第二站被限流/回坏页/连不上都只记账，不构成否决。
//
// 第二站**从本轮已选的那批站里、首站之后尚未试过的站里取**（remaining）：
// 不另外再调一次轮转——轮转每调一次 seq 就前进一格，一条候选吃两格会把
// 下一批判定的起点推过头（2027-01-02 实测 TestEchoLimitDoesNotKillHealthyProxy
// 的第二判定因此从 ipv4.icanhazip.com 被推到 checkip.amazonaws.com，三站全
// 429）；也不重试本轮已经失败过的站（失败的站不进 remaining）。
func crossConfirm(ctx context.Context, c Candidate, remaining []string, deadline time.Time, res *Result) {
	if time.Until(deadline) < generalReserve+crossCheckBudget {
		return
	}
	raw := nextEchoStation(remaining)
	if raw == "" {
		return
	}
	// 预算用剩余额度去掉 generalReserve 后的值，但封顶在 crossCheckBudget。
	// 注意这里**不能**复用 egressBudgetFor：它还会套上 egressPhaseCap(4s)，
	// 而交叉确认自己已经有了更严的 2s 上限。
	budget := time.Until(deadline) - generalReserve
	if budget > crossCheckBudget {
		budget = crossCheckBudget
	}
	if budget <= 0 {
		return
	}
	rep, err := fetchEgress(ctx, c, raw, budget)
	if err != nil {
		// 与首站同一套退出规则：只有站方拒绝才让该站进冷却。
		if ErrorKindOf(err) == ErrKindEchoReject {
			defaultEchoRotation().Reject(raw)
		}
		res.EchoChecks = append(res.EchoChecks, EchoCheck{Host: EchoHostOf(raw)})
		return
	}
	res.EchoChecks = append(res.EchoChecks, EchoCheck{Host: EchoHostOf(raw), IP: rep.IP})
	markEchoAgreement(res)
}

// recordFirstEcho 记账首站的成功回显（交叉确认的第一站）。
//
// 与 crossConfirm 的记账放在一起：`EchoChecks` 的写入规则只在这一处，
// 免得判据主体与确认步骤各写一半、字段顺序/形态不一致。
func recordFirstEcho(res *Result, raw, ip string) {
	res.EchoChecks = append(res.EchoChecks, EchoCheck{Host: EchoHostOf(raw), IP: ip})
}

// nextEchoStation 取下一个尚未试过的回显站；remaining 为空时返回空串
// （本轮只剩一站，交叉确认自动跳过——绝不复用首站）。
func nextEchoStation(remaining []string) string {
	if len(remaining) == 0 {
		return ""
	}
	return remaining[0]
}

// markEchoAgreement 按已记录的各站出口刷新一致性标记：不足两站给出合法
// 出口时留 nil（无从比对）。
func markEchoAgreement(res *Result) {
	ips := make([]string, 0, len(res.EchoChecks))
	for _, ch := range res.EchoChecks {
		if ch.IP != "" {
			ips = append(ips, ch.IP)
		}
	}
	if len(ips) < 2 {
		return
	}
	agree := true
	for _, ip := range ips[1:] {
		if ip != ips[0] {
			agree = false
			break
		}
	}
	res.EchoAgree = &agree
}
