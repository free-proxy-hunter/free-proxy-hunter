# Scanner 预筛多站容错落地（2027-01-02 T1）

## 结论

预筛（`validator.PrecheckEgress`，廉价出口预筛）原先只对**一个**回显站发一次
请求——站点由轮转序号选定。9 个回显站里有 3~4 个对数据中心/代理出口大面积非
2xx（最严重的一站恒 403、0.08s 返回），于是「候选正好轮到故障站」就被判成
「不转发」，这是一条确定性假阴性路径，概率 1/9~4/9。

本轮改为**并行打 n 站、共用一个预算、先到先得**（默认 3 站，上限 5，配置项
`scan.precheck_echo_urls`），并把「首个站失败、后备站救回」的次数落到轮次日志
与 `/healthz` 的 `round_funnel`，作为判断站数该不该继续调的唯一数据来源。

**必须说明的口径修正**：prod 24h 数据并不支持「多站能把 78% 的拒绝扶回来」。
被上报复验拒绝的 20273 条里，只有 1075 条（192 个批次，占 5.3%）是「该批次全部
失败都是 echo-reject」——其余 94.7% 的条目至少经历过一次决定性失败（connect
超时、转发证明失败等）。所以这项改动的期望收益是**个位数百分比**的候选挽回，
不是数量级；它的真正价值是把一条确定性假阴性路径拆掉，并让它可观测、可调参。

## 改动点

| 文件 | 改动 |
| --- | --- |
| `free-proxy-scanner/internal/scanner/validator/ip_dialer.go` | 并行 n 站取出口 IP、共享一个 `precheckTimeout` 预算、按「轮转起点位置」区分 first/fallback 记账；`rotateURLs` 原地轮转（去掉每次都分配的 `append` 拼接） |
| `.../validator/ip_verifier.go` | `IPVerifier` 新增 `precheckEchoURLs` 与三个计数字段；`Metrics()` 暴露快照 |
| `.../validator/admit_report.go` | 新增 `Validator.SetPrecheckEchoURLs` / `Validator.PrecheckStats` |
| `free-proxy-scanner/internal/config/config.go` | `scan.precheck_echo_urls`（默认 3） |
| `.../scanner/ip_scanner_main.go` | 启动时注入配置 |
| `.../scanner/metrics/funnel.go` | `RoundFunnel` 新增 `precheck_fallback_pass` / `precheck_first_pass` |
| `.../scanner/ip_scanner_list.go` | 轮内差值、日志字段、漏斗字段 |
| `.../scanner/ip_scanner_funnel.go` | 新增「预筛记账累计」轮首快照；`monitor.go` 进度打印并入此文件（守住单包 15 文件上限） |

判据链没有放松：多站只是「同一个候选多一个拿到回显的机会」，准入
（`AdmitForReport` 的裸 IP 转发证明）完全未动。

## 为什么是并行而不是顺序重试

顺序重试会把单候选成本从 1 次 HTTP 变成最多 n 次；死代理的成本是超时，顺序
试 n 站 = n×timeout，吞吐直接砍到 1/n。并行时死代理仍只等一个预算（默认 3s），
活代理取最快返回的那一个——单候选成本不变，只是瞬时连接数乘 n。连接预算：
n=3 × 40 并发 = 120 个并发求值连接，远低于本机 SYN-SENT 800 的守卫阈值。

## 记账口径与它的一个已知偏差

- `precheck_first_pass`：由轮转起点那一站给出出口 IP 的次数。
- `precheck_fallback_pass`：由后续并行站给出出口 IP 的次数。
- 两者之和 == 本轮预筛通过数（`precheck_pass`），所以
  `fallback / pass` 就是「换站才拿到答案」的比例。

按**站的位置**而不是**到达顺序**判定，是因为到达顺序受网络抖动影响、不可复现；
而「轮转起点站能不能用」才是调参关心的变量。代价：起点站只是慢一点、本来也能
给出 IP 时，这次仍记为 fallback（高估救回量）。长期看
`precheck_fallback_pass / precheck_pass` 偏高一点点，不会掩盖真实故障站的存在
——故障站表现为「起点是它的候选 fallback 率显著更高」，仍可从轮转序列表反推。

## 验证证据

单测（`go test ./internal/scanner/... ./internal/scanner/validator/... `，
连续两轮全绿）：

- `validator/precheck_multistation_test.go`
  - `TestPrecheckFallbackPassesWhenFirstStationFails`：起点站恒 403、后备站 120ms
    给 `203.0.113.60` → 通过且 `Fallback=true`，记账 `fallback=1 first=0`。
  - `TestPrecheckFirstPassWhenFirstAnswerHasIP`：单站直接给 IP → `first=1`、
    不标 fallback。
  - `TestPrecheckMultiStationStillRejectsAllFailure`：全 403 → 拒绝且
    `no_echo_fail=1`；150ms 预算 + 400ms 慢站 → 拒绝且 `timeout_fail=1`、耗时
    ≤400ms。
  - `TestPrecheckMultiStationBudgetShared`：3 个 400ms 慢站在 150ms 预算下一起
    超时（证明共享一个预算，不是串行累加）。
  - `TestPrecheckEchoURLsCapAndDefaults`：默认 3、上限 5、站点不足收缩。
- `validator/precheck_rotate_test.go`
  - `TestRotateURLs`：start=0..4 与越界/负值的等价性。
  - `TestPrecheckEchoURLsControlsParallelism`：配置 1/2/3 站时真实发出的回显
    请求数正好是 1/2/3（1 站 = 改造前行为，可作 A/B 基线）。
- `scanner/funnel_precheck_fallback_test.go`
  - `TestFunnelExposesPrecheckFallbackPass`：跑完整一轮公开列表扫描，断言轮次日志
    `公开列表扫描完成` 带 `precheck_fallback_pass > 0` 与 `precheck_first_pass`，
    漏斗快照同值，且 `fallback + first == precheck_pass`。

门禁 `bash scripts/arch-check.sh --strict` 输出「✅ 无违规」（§2 单包生产文件
15、§11 回显站清单唯一均通过）。

## 遗留与下一步

1. **未部署**。prod `fph-scanner.service` 仍跑旧二进制（不含本次改动）。
   部署后需看两条曲线：`precheck_fallback_pass / precheck_pass` 的稳态值，以及
   预筛通过率是否从 1.3%~3.9% 抬升。
2. **真正的大头不在这里**。预筛通过率与补扫候选 45% 差一个数量级，主因更可能是
   候选整体变差（公共列表里的死代理占比），多站只解决「站故障」这一层。下一步
   应把「预筛失败」与「准入失败」分开计量再做决定。
3. T2（预算自校准）依赖本轮新增的 `elapsed` 口径；T3（上报复验分档）需要
   `docs/audits/2027-01-02-t6-liveness-rules-e2e.md` 的重放器做反事实对照。
