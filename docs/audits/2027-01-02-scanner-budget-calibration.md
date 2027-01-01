# 扫描预算自校准（T2）落地记录

日期：2027-01-02　范围：`free-proxy-scanner`（scanner 公开列表轮次）　状态：**已落地、未部署 prod**

## 结论

把公开列表每轮验证条数从「按理论成本算死的 21599」改成「按上一轮实测吞吐推导」，并给出
三条独立保护。首轮仍走旧公式（冷启动不回退）；此后每轮按实测单候选串行成本把验证时长填到
目标时长的 85%，跑满之后自动收敛不再放大。预期吞吐 +20%~30%，判据（预筛 + 完整准入）
与单轮质量不变——变的只是「每轮验多少条」。

## 为什么原来会浪费预算

旧口径 `recheck.Budget = workers × roundMinutes ÷ (precheck + 500ms) × 0.7`，其中
`precheck + 500ms = 3.5s` 是**上限估计**：绝大多数候选死在预筛、耗尽的是失败超时。
prod 每轮 21599 条实际 22~29 分钟就扫空，换算回串行成本只有 2.5~2.8s：

```
实测串行成本 L = workers × elapsed ÷ candidates = 40 × 25min ÷ 21599 ≈ 2.78s
```

于是每轮留下 16~23 分钟验证器空转，再叠加 10 分钟冷却与一轮补扫的固定开销，总吞吐被摊薄
到约 11.5 条/秒。

## 新口径

```
实测串行成本 L = workers × elapsed ÷ candidates
本轮目标     = workers × roundMinutes ÷ L × CalibrationFill(0.85)
             = candidates × roundMinutes ÷ elapsed × 0.85        （约掉 workers）
```

两式恒等：前者就是要防止「涨过头」的那条上限式子（预算乘出来的轮次时长不得超过目标时长），
后者更好算。`elapsed` 取「首条入队 → 任务池收尾 → 上报 Flush 完成」的墙钟，
`candidates` 取任务池 `ScannedIPs`（预筛失败也计入，因为失败候选同样占满一个 worker 的
预筛预算，正是成本主体）。

## 五条保护

| 保护 | 触发条件 | 行为 | 日志 `budget_limited_by` |
|---|---|---|---|
| 冷启动 | 没有上一轮样本（首轮 / 进程重启） | 严格回落旧 `Budget()`，行为与改造前一致 | `cold` |
| 供给保护 | 本轮候选 < 预算 90%（供给不足 / ctx 取消 / 候选 <200） | 原样沿用上一轮预算，不放大也不缩小 | `supply` |
| 实测上限 | 任何放大路径 | 预算 ≤ `workers × round ÷ L × 0.85`（涨过头的物理约束） | — |
| 放大上限 | 实测支撑 >5% 增长 | 每轮最多 ×1.5 | `growth` / `measured` |
| 收敛死区 | 实测只能支撑 ≤5% 增长 | 预算停在上一轮，此后不再放大 | `converged` |
| 预算下限 | 实测极慢 | ≥200 条，与旧公式下限一致 | `floor` |

`shrink` 是「实测比上一轮慢、预算正常收缩」的默认说明项（不加额外限制：慢轮是真信号，
残缺轮已被供给保护拦下）。

## 改动点

- `internal/scanner/recheck/calibration.go`（新建）— `RoundSample` / `SerialCost` /
  `CalibratedBudget`（纯函数）/ `Calibrator`（跨轮存样本）。常量 `CalibrationFill=0.85`、
  `MaxCalibrationGain=1.5`、`CalibrationDeadband=0.05`、`MinCalibrationCandidates=200`、`MinBudget=200`。
- `internal/scanner/ip_scanner_main.go` — `IPScanner` 新增 `calibrator`，在 `NewIPScanner` 里初始化。
- `internal/scanner/ip_scanner_funnel.go` — 新增 `roundBudget(workers)`（`roundMinutes<=0`
  → 预算 0 + 零值口径，即补扫路径）。
- `internal/scanner/ip_scanner_list.go` — 预算改走 `roundBudget`；轮次收尾**只在 `budget>0`
  的列表轮次**记样本（补扫轮候选极少，拿它当吞吐样本会把下一轮预算打崩）；轮次日志与漏斗
  新增 `budget_limited_by` / `budget_measured_cost_s`。
- `internal/scanner/metrics/funnel.go` — `RoundFunnel` 新增 `budget_cold` /
  `budget_limited_by` / `budget_raw_target` / `budget_measured_cost_s`。
- `internal/health/server_test.go` — `/healthz` 的 `round_funnel` 断言补上校准口径字段。
- `scripts/funnel-report.sh`（装配仓）— scanner 快照的白名单 key 补上四个校准字段，否则
  线上报告读不到「预算为什么变了」。

## 证据

```
$ go test ./internal/scanner/recheck/ -run 'TestCalibratedBudget|TestSerialCost|TestCalibratorRecordAndNext' -v
--- PASS: TestCalibratedBudgetColdStartFallsBackToBudget       # 冷启动 == 旧公式 21599
--- PASS: TestCalibratedBudgetGrowsFromMeasuredThroughput      # 21599 → ×1.5 上限 32398（L=2.78s）
--- PASS: TestCalibratedBudgetNeverExceedsMeasuredCeiling      # 4 组实测成本都不越过上限式
--- PASS: TestCalibratedBudgetConvergesWhenTargetFilled        # L=5.73s（填满 38.25min）→ 预算不动
--- PASS: TestCalibratedBudgetShrinksWhenRoundOverruns         # 整轮跑满 45min → 收窄到 18360
--- PASS: TestCalibratedBudgetDeadbandStopsMicroGrowth         # 3.1% 余量不放大
--- PASS: TestCalibratedBudgetIgnoresUnfilledRounds            # 候选 0/100/50%/80% 均沿用上一轮
--- PASS: TestCalibratedBudgetFloorsOnVerySlowRounds           # 极慢轮不低于 200
--- PASS: TestSerialCost                                       # workers×elapsed÷candidates
--- PASS: TestCalibratorRecordAndNext                          # nil 校准器=冷启动；快照是副本

$ go test ./internal/scanner/ -run TestBudgetCalibration -v
--- PASS: TestBudgetCalibrationWiresAcrossRounds   # 首轮 budget_cold=true 4319，第二轮 6478（growth，L=1.12ms）
--- PASS: TestBudgetCalibrationIgnoresRecheckRounds # 补扫轮（budget=0）不覆盖样本
```

两轮接线测试的日志实测值（同一份 6000 条列表）：

```
首轮: budget=4319 budget_cold=true  budget_raw_target=0   elapsed=0.607s
次轮: budget=6478 budget_limited_by=growth budget_raw_target=16321538 budget_measured_cost_s=0.00112
```

首轮冷启动、次轮放大到 4319×1.5=6478（实测余量远超 ×1.5，被放大上限夹住），证明
「样本 → 校准器 → 下一轮预算」三段全部接通。

其余：`go test ./internal/scanner/...`（全包绿，scanner 46s）、`go test -race` 校准子集绿、
`go vet ./internal/scanner/...` 干净、装配仓 `bash scripts/arch-check.sh --strict` → 「✅ 无违规」
（`ip_scanner_list.go` 389 行、`internal/scanner` 生产文件 15 个、`recheck` 4 个）。

## 口径陷阱

1. **收敛点是 0.85×45min = 38.25min，不是 45min**。把「跑满 45min」当成收敛点会误判：
   跑满整个目标时长说明这轮已比理论慢，正确反应是**收缩**预算（`TestCalibratedBudgetShrinksWhenRoundOverruns`）。
2. **`elapsed` 不是纯验证耗时**，含拉取聚合（1~3min）与上报 Flush。所以 0.85 的填充比例
   是「留 15% 给固定开销」的余量；若以后拉取阶段变慢，要连带调这个比例，不能只改预算公式。
3. **零候选轮不是冷启动**。上一轮预算有效但 `candidates=0` 属于「这一轮没东西可验」，
   走供给保护沿用上一轮；按冷启动回落理论公式会把已经校准上去的预算打回原形。
4. **预算只影响轮次时长，不影响瞬时并发**。并发恒为 `scan.published_list_concurrency`，
   SYN-SENT 红线不受影响；这也是「调大预算不会触发 proxy-scan-guard」的原因。
5. **补扫轮不记样本**：它 `budget=0`、候选 ≤2000，若参与校准会算出极低的「成本」并把
   下一轮预算推到 ×1.5 上限，属系统性误放大。

## 遗留

- **未部署 prod**：本轮未获部署授权，线上 scanner 仍是旧二进制，实际吞吐增益需部署后用
  `scripts/funnel-report.sh` 观察 `budget_limited_by` 的分布（预期 `cold` → `growth` →
  `converged`）与 `elapsed_s` 逼近 38 分钟来验证。
- **放大后每轮验证条数上升**，上报量随之上升；api-server 侧的上报复验拒绝率（prod 基线
  78.4%）是否随候选构成变化，需要部署后对照。
- 校准器只在内存：进程重启回落冷启动一轮，属预期（不落盘的理由是它只是调度提示）。
