# 判据预算再分配：egress 不再饿死 general

日期：2026-12-30　范围：`shared/liveness`（判据唯一实现，prober / api-server / gateway 共用）

## 1. 问题（来自 12-30 池有效性审计的实测）

`docs/ops/2026-12-30-pool-effectiveness-audit.md` 对 442 条 available 做了三通道
实测，并拿 124 条做判据对照：**precision 80.6% / recall 86.5%**，其中 13 条
真可用被现有判据判死。把这 13 条按阶段拆开，失败并不是代理的问题，而是**预算
被前一步借走**：

| 现象 | 真因 |
| --- | --- |
| `stage=general`、`error_kind=connect`（Get … context deadline exceeded） | egress 阶段把总预算吃满，`verifyGeneralTarget` 只剩几百毫秒，p50 就要 0.66s → 必超时 |
| 单次 egress 最坏 2×timeout | `fetchEgress` 对 http 系是「正向 timeout + 隧道再 timeout」**串行各给一份**，慢代理上 2×4s 直接击穿 8s 总预算 |

阶段耗时实测（同批数据）：egress p50=2.21s / p90=5.20s（注：p90 超过 4s 上限
的部分来自隧道兜底那份重复预算），general p50=0.66s / p95=1.43s，tunnel
p50=1.29s / p90=2.16s。

## 2. 改动

两处，都在「一次判定 = 一份预算」这个原则上：

1. `test.go`：新增 `generalReserve = 1s` 与纯函数 `egressBudgetFor(remain)`。
   egress 阶段预算从 `min(remain, 4s)` 改为 `min(remain - 1s, 4s)`，`<=0` 即
   不再尝试 egress。语义锁在单测里，改常数会被测试拦下。
2. `egress.go`：`fetchEgress` 的 http 分支改为**正向与隧道兜底共享同一个
   `context.Deadline`**。正向失败后只有剩余时间才继续走隧道，否则如实返回
   「额度用尽」，不把总预算拖穿。

总预算 8s 的分配现在是：egress ≤4s → general 保底 ≥1s → tunnel ≤3s，
任何一步都不会让下一步没时间。

## 3. 验证

- `TestEgressBudgetLeavesGeneralReserve`：纯函数表驱动，锁 `min(remain-1s, 4s)`
  与 `generalReserve == 1s`。
- `TestFetchEgressTunnelSharesBudget`：正向慢 3s + 隧道可用，断言整次
  `fetchEgress` 耗时 ≤ 传入的 timeout（反证：回退共享 deadline 即超时失败）。
- `TestTestVerdictGeneralGetsBudgetAfterSlowEgress`：端到端。假代理正向 3.95s
  才 502、隧道 3.5s 才回显、通用目标 0.7s 才回显 nonce。
  **两处修复都回退时**该用例失败（`stage=general`、`context deadline exceeded`，
  恰好复现审计里的失败形态）；保留任一修复即通过。
- `TestTestEgressStopsBeforeGeneralReserve`：总预算 4.5s 时 egress 必须在
  3.5s（= remain-1s）处收手。反证：去掉 reserve 后耗时 4.02s，测试失败。

`cd shared/liveness && go test ./...` 全绿（含既有回显站拒绝分类、隧道三态、
socks 判据等用例）。

## 4. 边界与遗留

- `generalReserve` 只保证「有时间」，不保证「够用」：general p95 是 1.43s，
  在 egress 用满 4s 的极端情形下仍有约 1/3 的健康代理可能摸到 1s 上限。真正
  的解法是 egress 更快结束（回显站轮转/退避，见 T3），而不是把 reserve 越调越大。
- 隧道探针仍要 `remain >= tunnelPhaseCap/2` 才跑，预算是「剩下多少给多少」，
  所以 egress 快 = 隧道探针更常跑，方向一致。
- 假代理桩在 CONNECT 分支上加了 80ms 小睡：`HTTPConnect` 用 4096 字节的
  `bufio.Reader` 读状态行，读完即弃；若 200 与隧道响应挤在同一 TCP 段被一并
  读进那个缓冲，响应字节就丢了，客户端只会看到 `unexpected EOF`。这是桩的
  问题，不是生产代码的行为（真实代理要转发到上游，天然分段）。
