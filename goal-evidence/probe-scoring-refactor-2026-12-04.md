# 探活组件优化：评分制 + 单轮重试 + 指数退避（2026-12-04）

## 设计（对应用户 2026-12-04 的设想）

旧：available 条目一律 TTL 4h 复验，连续失败 3 次判死，dead 12h 复验。
问题：稳定代理和摇摇欲坠的代理探得一样勤，浪费探测次数/流量；活/死是布尔。

新：
1. **可用度评分** Score ∈ [0,100]（成功 +15、失败 -25，初始 70）。
2. **指数退避调度**：按评分算「下次探测间隔」，写入 `next_probe_at`；
   调度按到期挑（`DueProxies`），不再一律 TTL。
   - 0~20 分 → 1 小时（在恶化，盯紧，但不超过一小时一次）
   - 每高 10 分间隔翻倍，封顶 30 天（长期稳定 → 几乎不探，就靠长周期兜底发现）
   - 实测：70 分→32h、85 分→64h、45 分→4h
3. **单轮内重试**：一次成功即止；一直失败才连试 3 次（`RetryAttempts=3`），
   全失败才认定本轮不可用，避免偶发一次抖动误判、也不死磕。
4. **判死靠连续失败**（沿用 availability.DeadThreshold=3），不是一次失败；
   判死后 `next_probe_at` 推到 24h 兜底，复活要连续通过 2 次。

## 落地文件

- `internal/domain/availability/score.go`：纯函数评分/退避/重试规则（含单测）。
- `internal/model/proxy_domain.go`：新增 `availability_score / next_probe_at / pass_streak`。
- `internal/poolcheck/poolcheck.go`：写回时更新评分/PassStreak/NextProbeAt；新增 `DueProxies`。
- `internal/worker/prober/prober.go`：改用 `DueProxies` + 单轮内重试。
- `cmd/server/bootstrap_data.go`：存量 `availability_score=0` 幂等回填 70。
- 池列表接口返回 `avg_score`，前端池卡片显示「健康度」chip。

## 实测（生产库，手动跑一轮）

```
跑前 next_probe_at 有值: 0
跑后评分分布:
  score=85 count=71 interval=64h0m0s   ← 探测成功的，下次 64h 后
  score=70 count=157 interval=32h0m0s  ← 还没轮到/初始分
  score=45 count=2  interval=4h0m0s    ← 失败降分的，4h 后再盯
跑后 next_probe_at 有值: 73
池列表: socks5 健康度75 / http 73 / socks4 75
```

## 验证

- `go test ./...` 全绿、`./scripts/check.sh` 门禁通过、前端 `tsc`+`build` 通过。
- 新增测试：`score_test.go`（评分单调退避/边界/重试阈值）、
  `TestBatchReportUpdatesScoreAndNextProbe`、`TestDueProxiesOnlyReturnsDue`。

## 遗留/可调

- 间隔曲线参数（min 1h / max 30d / 每 10 分翻倍）都在 score.go 常量里，可按需调。
- 想更省：把最高档上限从 30 天拉长（如 90/180 天），或调低成功加分使高分更快封顶。
- dead 兜底 24h 现在也走 next_probe_at，可另行配置。
