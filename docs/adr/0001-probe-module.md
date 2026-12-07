# ADR-0001 探活（probe）不独立成仓库，按「一域多包」放在 api-server 内

- 状态：已采纳（2026-12-04）
- 影响面：`free-proxy-hunter-api-server/internal/probe/`、scanner `validator`

## 背景

探活（判断一个代理此刻还能不能用、何时判死、何时复活）此前散在四处：
`internal/domain/availability`（判定）、`internal/poolcheck`（写回）、
`internal/proxytest`（判据）、`internal/worker/prober`（调度）。归属靠命名猜，
改一个阈值要翻四个目录。

## 决策

在 api-server 内建立 `internal/probe` 模块，**不独立成 git 仓库**，也**不揉成
一个大包**：

```
probe/           门面（外部只 import 这一个包）
  availability/  纯规则（零依赖：判死/复活/评分/退避）
  check/         写回（唯一，调 availability 得出 Outcome 后落库）
  verifier/      判据（唯一：经代理取回显 + 通用目标可达）
  batch/         批量探测（唯一：并发/超时/重试/panic 兜底）
  scheduler/     调度（DueProxies → batch → check）
```

依赖严格单向向上；`availability` 不 import gorm/gin（arch-check §6 锁定）。

## 理由

1. 含业务语义（知道「代理」「死/活」「评分」），不满足 shared 的三个收录条件
   （≥2 仓库、无业务语义、API 稳定）；
2. 只有 api-server 自己在用，独立仓库只增加发布与版本同步成本；
3. 合成一个大包会让「纯规则」与「网络探测」互相 import，失去可分测性。

## 后果

- 好处：阈值只改 `availability` 一处；批量探测的并发骨架只有一份
  （arch-check §8 禁止手写 sem+wg）；外部 keepalive（scanner）只能走
  「领队列 + 调 /scanner/probe + 回报」，判据不再分叉（arch-check §10）。
- 代价：模块内多一层子包跳转；跨仓库只能走 HTTP 契约，不能直接 import。

## 不做什么

- 不再把门禁外的「判活」逻辑塞进 scanner 的 validator——它服务于**发现准入**
  （宽判据），与事后保活（严判据，8s 与网关 5s 同量级）目标不同。
