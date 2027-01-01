# T3：上报复验按重试次数分档（单次采样的回显失败不再直接丢弃）

**日期：** 2027-01-02
**结论先行：** api-server 的入库前复验原先对**每一次**失败都按「死」处理，一条资产只要碰上回显站限流/拦截一次（`echo-reject`，链路其实是通的）就会被丢掉这一次采样；现在改为**只对「单次采样且无结论」的条目进待复验**——以 `status=dead` 起步、`next_probe_at = now + 5 分钟`，让 prober 在 5 分钟内领回复验，而不是被 24h 兜底埋掉；`attempts≥2` 与 `connect`/`tunnel-*` 决定性失败**照旧拒绝并保留结构化原因**。

「不是把死代理塞进可用池」这一点由三层结构共同保证：新行以 `dead` 起步不可派发、复活需要 `ReviveThreshold=2` 次连续通过、现网 54 条真实被拒条目只读复验仅 1 条当下可用。反事实比对用**同口径配对基线**（死库存「上一次失败 → 下一次观测」）：`echo-reject` 组 31.50% 回活 vs `connect` 组 14.30%，2.2 倍差距在两个独立新鲜度窗口方向一致。

---

## 一、验收标准 #1：落库为待复验，且 N≤10 分钟内能被 prober 领到

### 1.1 落库三态语义（`internal/probe/check/inconclusive.go:91` `parkOne`）

| 库存现状 | 写回动作 | 不动的东西 |
| --- | --- | --- |
| **不存在此行**（新候选） | 新建 `status=dead`、`auth_state=none`、`availability_score=ScoreInitial`、`consecutive_failures=0`、`source=上报来源`；随后写 `last_check_time=now`、`next_probe_at=now+5m` | — |
| **已是 dead** | 只推进 `last_check_time=now`、`next_probe_at=now+5m` | status / 评分 / pass_streak / last_alive_at / **dead_reason**（无结论不是死因，写它会顶掉真正的判死原因） |
| **已是 available** | 同上，只推进两个时间戳，**status 保持 available** | 同上 |
| `auth_required` | **直接跳过**（确认是代理、只是没凭据，复验不该改它） | 整行不动 |

三态都会写一条 `alive=false` 的 `proxy_checks`，`source="report-park"`，带 `stage` / `error_kind` / `echo_host`（截断 64 字节），所以「为什么这次没结论」在观测流里可查（`inconclusive.go:156`）。

### 1.2 N=5 分钟 < ClaimLease=8 分钟：「入库即到期即可领」

`InconclusiveParkInterval = availability.EchoRejectRetryInterval()`（`inconclusive.go:40`，5 分钟，`var` 便于测试注入）。预占租约是 8 分钟，5 < 8 保证条目写回并到期时不会卡在别人的租约里。

### 1.3 排序口径才是成败关键（这是本任务最容易踩的坑）

scheduler 默认 `DeadClaimOrder: ClaimOrderRecent`，第 3 键是 `tieBreakOrder`：`CASE WHEN last_check_time IS NULL THEN 1 ELSE 0 END ASC, last_check_time DESC, next_probe_at ASC`（`internal/probe/check/claim.go:207` / `:260`）。**刚写 `last_check_time=now` 的 park 行天然排在最前**；若用「到期先后」口径（`ClaimDueStatus`，`next_probe_at ASC`），一条 20 小时前就到期、但一直没被领的历史存量会永远压在 park 行前面。

这一点在单测里正反两面都钉住了：

```
$ go test ./internal/probe/check/ -run ParkInconclusive -count=1 -v
--- PASS: TestParkInconclusive_NewRowEntersAsDeadAndSchedulesRetry
--- PASS: TestParkInconclusive_DeadRowOnlyAdvancesNextProbe
--- PASS: TestParkInconclusive_AvailableRowKeepsStatus
--- PASS: TestParkInconclusive_SkipsAuthRequired
--- PASS: TestParkInconclusive_ClaimedWithinInterval
--- PASS: TestParkInconclusive_BeatsBacklogUnderRecentOrder
ok  .../internal/probe/check  0.018s
```

`BeatsBacklogUnderRecentOrder`（`inconclusive_test.go:283`）造一条 `last_check_time=-20h / next_probe_at=-1min` 的存量 + 一条 park 行，额度 1 条：**Recent 口径领到 park 行**；另造一组独立行再断言**旧口径领到的不是 park 行**——反证「换排序口径」不是可选项而是前提。

### 1.4 配额算术：不会把 prober 的死库存名额吃光

上报侧稳态新增量按 prod 实测约 1.2 条/分钟，5 分钟窗口内 ≈ **6 条稳态在场**；prober 每轮（约 3 分钟）死库存名额是 **40 条**（`本轮 135 条 = 在役 95 + 死库存 40（配额 40，待确认 0，补货 40）`）。另外 `reviveBackfill` 只挑 `next_probe_at IS NULL` 的历史存量，与 park 行的 5 分钟排期互不抢占。

---

## 二、验收标准 #2：决定性失败仍拒绝并保留结构化原因

`isInconclusiveFailure`（`internal/handler/report.go:182`）：

```go
if re.attempts > 1 { return false }              // 重试用满（1s/2s 退避都过了）→ 仍拒绝
return re.result.Inconclusive || re.result.ErrorKindS == "echo-reject"
```

`connect` / `tunnel-connect` / `tunnel-tls` / `tunnel-timeout` 里的决定性项一律 `verdict.rejected`，响应里带 `rejected_reasons`（结构化 `stage` / `error_kind` / `echo_host`）。`TestReportHandler_RejectsDecisiveFailureOnSingleAttempt`（`report_park_test.go:106`）与 `TestReportHandler_MixedBatchSplitsVerdicts`（同文件 `:146`）分别覆盖「单次 connect 仍拒绝」与「同批两条走两条路」。

`parkInconclusive` 失败**不阻断上报**：记一行日志 `上报复验无结论入库 N/M 条（5m0s 后复查）原因 …`，响应里仍返回 `parked_count` / `parked_reasons` / `parked_interval`（`report.go:337-339`）。

---

## 三、验收标准 #3：反事实对照——新增入库行的后续存活率

### 3.0 先说口径问题：验收原文的「5.4%」在 `docs/` 查无出处

`docs/` 全库检索不到 5.4% 这个基线。可查的只有两条：`docs/ops/2026-12-29-funnel-24h.md:88`「死库存存活率 2.4%（50/2120）」与 `docs/audits/2027-01-01-liveness-error-baseline.md:104`「死库存每轮固定只捞 40 条、存活率 0~5%」。所以下文改用**可比性最好的同口径基线**，并把 0~5% / 2.4% 作为抽查口径参照。

### 3.1 为什么不能直接比「新增行的存活率」

prober 只探**已在 `proxies` 表里**的行。新口径下真正会被新建的是**表里没有行**的候选——本批 182 条候选里 **158 条（86.8%）**属于这一类，它们在改动前后都不会进队列（改动前是被丢掉，改动后是排进 5 分钟复查）。所以「新增行的后续存活率」**没有历史观测可比**，拿它直接对标基线是伪对比。已在库的 24 条（11 available + 13 dead）旧口径只是丢掉这一次采样、资产仍在，会按原有调度继续被探。

### 3.2 样本侧旁证：这批样本本身不是「死库存」

日志时刻之后确实又被探过的 15 条里 **14 条任一次 alive（93.3%）**；分母是全部 182 条时是 7.69%（大量候选根本没进队列，这就是 3.1 说的可比性缺口）。注意其中最先出现的 4 条 `first_lag ≤ 0.4min` 是**同一次探测**的两条审计记录（`checked_at` 与日志时刻相差约 11s），已核对 `echo_obs_near` 里 `|t-t0| ≤ 120s` 的 6 行**没有一行 echo_host 等于候选自己的 IP**，不作为独立复查证据；真正的独立复查观测都在 3 分钟之后（`8.208.98.106` 唯一一条完全没活过来、`188.191.165.159` 6.2 分钟后回活）。

### 3.3 同口径配对基线（唯一可比的对照）

死库存「上一次失败 → 下一次观测」的配对统计（`goal-evidence/2027-01-02-t3-reject-survival/measure.py`，30 天全量观测 + 只算 2026-12-29 之后开始的配对两个窗口）：

| 组 | C1 全量 | C1 ≤30min | C2 12-29 起 | C2 ≤30min |
| --- | --- | --- | --- | --- |
| dead **echo-reject** | 8513/27025 = **31.50%** | 8474/26508 = **31.97%** | 6701/21160 = **31.67%** | 6680/21135 = **31.61%** |
| dead **connect** | 10718/74937 = **14.30%** | 9778/73756 = **13.26%** | 8783/71474 = **12.29%** | 8153/70734 = **11.53%** |
| dead 合计 | 21051/171471 = 12.28% | 19027/101576 = 18.73% | 15546/92873 = 16.74% | 14893/92106 = 16.17% |
| available echo-reject | 4752/12575 = 37.79% | 4735/12550 = 37.73% | 4283/10074 = 42.52% | 4271/10062 = 42.45% |

**echo 组是 connect 组的 2.2~2.5 倍**，两个独立窗口、含 ≤30 分钟子窗口共 6 个口径方向全部一致——这正是「按失败类型分档」值得做的量化依据，也是验收原文「显著高于死库存基线」的正面回答（相对 connect 组显著，相对 0~5% 抽查口径高一个数量级）。

### 3.4 现网只读复验：不会把一批死代理塞进池

对 prod 现存的 54 条真实被拒 `echo-reject` 候选做只读复验（`/tmp/t3rep/probe_rejects.sh` → `127.0.0.1:53361/scanner/probe`）：

```
(False, 'connect')     19
(False, 'echo-reject') 34
(True,  'ok')           1
total                   54
```

**当下 alive 只 1/54（1.9%）**，53 条仍不可用（34 条还是 echo-reject、19 条已转成 connect）。这批「当下」确实大多是死代理——但它们被新口径放行后**不会进可用池**：新行 `status=dead` 不可派发，旧行只推进时间戳不动 status，而复活必须 `ReviveThreshold=2` 次连续通过（`poolcheck.go:134-170` 的 `consecutivePasses` + `LastPassFresh`）。最坏情况等价于「死行被多验几次」，占用的是死库存配额而非可用池。

### 3.5 prod 侧现状快照（只读，2027-01-01T22:48:24Z）

```
dead_due=43911  dead_due_pass1=0  dead_total=44435  avail_due=93
checks 552660 / 30 天 551524 / available 494 / dead 44424（22:16Z）
prober 日志：本轮 135 条 = 在役 95 + 死库存 40（配额 40，待确认 0，补货 40）
            复验 81/135 存活（死库存 40 条里 1 条存活），写回 135 条，复活 0 条
```

死库存待领 4.4 万条、每轮只捞 40 条——这解释了为什么「不能沿用 24h 兜底等它自然排到」：一条今天扫到的资产在 4.4 万条积压面前几乎排不上号。

---

## 四、验收标准 #4：单测覆盖两条分支与写入字段

| 用例 | 文件:行 | 断言 |
| --- | --- | --- |
| `NewRowEntersAsDeadAndSchedulesRetry` | `internal/probe/check/inconclusive_test.go:73` | 新行 `status=dead`、`consecutive_failures=0`、`next_probe_at=now+5m`、`proxy_checks(src=report-park)` |
| `DeadRowOnlyAdvancesNextProbe` | 同 `:118` | dead 行 status/评分/`dead_reason` **不变**，只推进两个时间戳 |
| `AvailableRowKeepsStatus` | 同 `:162` | available 行 **status 保持 available** |
| `SkipsAuthRequired` | 同 `:195` | `auth_required` 整行不动、返回未落库 |
| `ClaimedWithinInterval` | 同 `:227` | 时钟推到 `next_probe_at`，`ClaimDueStatusOrdered(..., ClaimLease, StatusDead, ClaimOrderRecent)` 能领到 |
| `BeatsBacklogUnderRecentOrder` | 同 `:283` | Recent 口径压过 20h 前到期的存量；旧口径反证领不到 park 行 |
| `ParksInconclusiveAfterSingleAttempt` | `internal/handler/report_park_test.go:45` | `attempts=1` + echo-reject → `parked_count=1`、`rejected=0` |
| `RejectsDecisiveFailureOnSingleAttempt` | 同 `:106` | `attempts=1` + connect → 仍拒绝、原因结构完整 |
| `MixedBatchSplitsVerdicts` | 同 `:146` | 同批两条分别进停车与拒绝 |
| `ParkingKeepsAvailableRow` | 同 `:194` | available 行停车后仍 available |

运行：`go test ./internal/probe/check/ -run ParkInconclusive -count=1 -v` → 6 PASS；`go test ./internal/handler/ -count=1` 全绿。

---

## 五、验证与复现

```bash
# 门禁 + 全量测试（在 free-proxy-hunter-api-server/ 内执行，不要在装配仓根）
cd free-proxy-hunter/free-proxy-hunter-api-server
bash scripts/arch-check.sh --strict            # MAX_LINES=400 / MAX_FILES=15 / 门面约束，退出码 0
go test -count=1 ./internal/handler/... ./internal/probe/...   # 连续两轮通过
go test -count=1 ./cmd/replay/...                              # [no test files]

# 反事实配对基线（需先导出 /tmp/t3b 候选库存+观测、/tmp/t6c 全量观测流）
python3 -I goal-evidence/2027-01-02-t3-reject-survival/measure.py

# prod 只读复验（54 条真实 echo-reject 候选）
ssh vps-lax '...'  # 见 /tmp/t3rep/probe_rejects.sh，只打 127.0.0.1:53361
```

**回滚口径**：`InconclusiveParkInterval` 调小会加重配额压力；要整体停用只需把 `isInconclusiveFailure` 恒返回 `false`（一行），park 路径即失效、行为回到「单次失败即拒绝」。数据侧无迁移，已落库的 dead 行本来就在正常调度里。

---

## 六、已知限制与口径陷阱

1. **新增行的存活率无法直接测量**：候选必须先入池才被 prober 探到，而 158/182 是新行——比对只能靠同口径配对基线（§3.3）与样本旁证（§3.2），不能声称「新增行存活 X%」。
2. **`proxy_checks` 里同一次探测会有多条审计记录**（正向/隧道分别打回显站），按 `checked_at` 去重时会把「同一次探测」误当独立复查（§3.2 已按 `|t-t0| ≤ 120s` + `echo_host ≠ 自身 IP` 剔除）。
3. **`error_kind` 会漂移**：54 条里 19 条从 echo-reject 转成 connect，说明「同一条候选的失败类型不是恒定的」——分档判据只承诺「不因单次无结论丢资产」，不承诺「回显站限流下必然能确认存活」。
4. **prod 尚未部署**：本任务只有本地测试与只读现网观测，`dead_due=43911` 的积压说明上线后仍需观察 park 行的实际领取时延。
