# 候选轮转：让每轮公开列表验不同的候选

日期：2026-12-29　归属：`free-proxy-scanner/internal/scanner/recheck/rotation.go`

## 问题（实测证据）

vps-lax 上公开列表每轮聚合 48821~54595 条候选，预算 21599 条
（`recheck.Budget(40, 3s, 45m)`）。源级窗口偏移
（`internal/scanner/source/proxy_source.go` 的 `windowOffsets`）确实在跨轮推进，
**但**聚合后的候选按源序拼接，`scanCandidates` 又直接取队头 budget 条
（`ip_scanner_list.go` 的 `cands = cands[:budget]`）。

结果：到达顺序靠前的约十个源长期占满预算，其余源的窗口虽然轮转了，却一次也
排不进队头。同一批约 2.2 万个地址每 30 分钟被重复验证，剩余的一半候选从未
被验证过。

prod 日志证据（2026-12-29，`journalctl -u fph-scanner`）：

```
03:18:44  公开列表扫描完成  budget=21599 candidates_in=54350 candidates_capped=21599
03:47:19  公开列表扫描完成  budget=21599 candidates_in=54350 candidates_capped=21599
04:28:02  公开列表扫描完成  budget=21599 candidates_in=54595 candidates_capped=21599
05:11:00  公开列表扫描完成  budget=21599 candidates_in=52840 candidates_capped=21599
```

每轮候选总量在变（源站有增删），`candidates_capped` 恒为 21599——队头恒等于预算，
尾部永远进不了队列。

## 方案

`recheck.Rotation`（同包，内存 + JSON 持久化）：

- 按 `协议|IP|端口` 记录「最近一次入队时间」与全局单调序号（`Seq`，区分同秒内
  的多轮）；
- 每轮 `Pick(cands, budget)`：**冷却窗口外（含从未见过）的候选优先**，不够预算时
  按「最久未入队」补齐——预算永远打满，吞吐不因轮转下降；
- 状态原子写 `~/.free-proxy-hunter/scanner_rotation.json`（先写 `.tmp` 再 `rename`），
  重启与轮次之间都生效；
- 记录上一轮入队的 key，用来算「与上一轮重叠率」（验收指标）。

接入点：`scanCandidates` 在预算截断处调用 `s.rotate.Pick`，替换原来的
`cands[:budget]`；轮次摘要新增 `rotation_unseen` / `rotation_reused` /
`rotation_overlap_prev` / `rotation_overlap_rate` 四个日志字段。

## 配置

| 键 | 默认 | 含义 |
|---|---|---|
| `scan.candidate_rotation_cooldown` | `3h` | 同一候选两次入队的最小间隔。一轮 30~45 分钟，3h ≈ 4~6 轮不重复。 |
| `scan.candidate_rotation_file` | 空 → `~/.free-proxy-hunter/scanner_rotation.json` | 状态文件路径，必须放持久目录。 |

预算语义不变：`scan.published_list_concurrency`（40）× `scan.precheck_timeout`（3s）×
`scan.published_list_round_minutes`（45）× 0.7 → 21599 条/轮。

## 验收

单测（`internal/scanner/recheck/rotation_test.go`）：

- `TestRotationThreeRoundsDisjoint`：54350 候选 × 预算 18000 连跑 3 轮，两两不重叠，
  并集 ≥ 2.5 倍单轮预算；
- `TestRotationProdBudgetTwoRoundsDisjoint`：prod 预算 21599 下前两轮不重叠，第 3 轮
  未见候选耗尽（11152 条）后按最久未入队复用（10447 条）仍打满预算；
- `TestRotationPersistsAcrossRestart`：重建实例（=重启）后状态仍生效；
- `TestRotationCorruptFileFallsBack`：状态文件损坏不阻断扫描。

集成（`internal/scanner/ip_scanner_list_rotation_test.go`）：真实 `ScanPublishedList`
链路连跑 3 轮，第 2/3 轮与第 1 轮零重叠、并集 ≥ 2.5 倍预算。

prod 实测：部署后连续 2 轮日志 `candidates_capped` 仍为 21599，
`rotation_unseen=21599`（或接近）、`rotation_overlap_rate` < 0.5。

## 回滚

把 `scan.candidate_rotation_cooldown` 设成极小值不会关闭轮转，只会让冷却失效；
要退回旧行为，直接回滚 scanner 二进制即可（轮转状态文件保留无副作用，下次开启时
会按已有记录继续冷却）。
