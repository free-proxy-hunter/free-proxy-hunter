# 回显站限流治理：轮转取站 + 冷却 + 清单重排

日期：2026-12-30　关联任务：T3（回显站限流治理）　前序：[2026-12-30-liveness-budget-allocation.md](2026-12-30-liveness-budget-allocation.md)

## 1. 现象与取证

prod 池 `available` 抽 100 条，经判据端点（vps-lax，8s 预算）复验：

| 结论 | 条数 | 主导原因 |
|---|---|---|
| alive | 69 | — |
| inconclusive | 8 | 全部 `[echo-reject/egress/ipinfo.io]` |
| dead | 23 | 以 `connect/egress` 为主（真不可达） |

同期用同一批代理直接 `curl http://ipv4.icanhazip.com`：67/100 拿到 IP，显式拒绝仅 2 条。
把 31 条判死/无结论样本换用 `(ident.me, ipv4.icanhazip.com, checkip.amazonaws.com)` 重测，
**23/31 恢复判活**（典型：`161.35.70.249:80` 先撞 ipinfo 429×2，换站后 icanhazip 200）。

6 小时 journalctl 聚合（错误标签 `[errorKind/stage/echoHost]`）：

```
[echo-reject/general/ipinfo.io] ×1662
[connect/egress/ipinfo.io]      ×647
[connect/general/ipinfo.io]     ×295
[echo-reject/egress/ifconfig.me]×228
[echo-reject/egress/ipinfo.io]  ×226
```

即：**每判定必撞 ipinfo.io**，且撞上就整批记账。

### 回显站矩阵（vps-lax 经 20 条 available 代理，每站 20 次）

| 站点 | 成功 | 备注 |
|---|---|---|
| ipv4.icanhazip.com | 19/20 | p50 0.52s，最稳 |
| ident.me | 19/20 | 含 1 条挂死 |
| checkip.amazonaws.com | 17/20 | |
| api.ipify.org | 17/20 | |
| trackip.net | 16/20 | 未入清单 |
| ifconfig.co | 14/20 | 未入清单 |
| ip.3322.net | 12/20 | 403×2 |
| ip-api.com | 10/20 | 429×2 |
| ipinfo.io | 7/20 | **65% 非 2xx**，原清单第 3 位 |
| ifconfig.me | 7/20 | 35% |
| api.ipify… | — | 见清单注释 |

vps 直连 7 站全部 200（0.02~0.35s）→ 限流是**按代理出口 IP**，不是本站或全网故障。

## 2. 根因

1. **站点选择**：ipinfo.io 排第 3，单次判定只试前 3 站（`ipcheck.DefaultEchoAttempts=3`），
   而它经代理 65% 非 2xx → 几乎每次判定都要吃一次 echo-reject。
2. **无跨判定记忆**：每次判定都从 `EchoURLs[0]` 起，被限流的站被反复撞。
3. 预算结构另有缺陷（已由 [预算再分配](2026-12-30-liveness-budget-allocation.md) 修掉）。

排除项：vps 直连全 200（非全网故障）；git log 无近期回显站改动（非回归）；
scanner 预筛 `precheckEchoURLs=1` 且已轮转（非放大器）。

## 3. 改动

### 3.1 清单重排（`shared/ipcheck/ipcheck.go`）

`EchoURLs` 由 6 站扩为 9 站，把高可用站前置、高限流站后置：

```go
var EchoURLs = []string{
	"http://ident.me",
	"http://ipv4.icanhazip.com",
	"http://checkip.amazonaws.com",
	"http://api.ipify.org",
	"http://ifconfig.me/ip",
	"http://ipinfo.io/json",
	"http://ip.3322.net",
	"http://myip.ipip.net",
	"http://ip-api.com/json",
}
```

### 3.2 轮转 + 冷却（`shared/ipcheck/rotation.go`）

`EchoRotation`：`Pick(urls, n)` 从 `seq % len` 起环形取，跳过冷却中的站；某站返回空时
退回环形全取（宁可再撞一次也不判空）。每次 `Pick` 后 `seq++`。
`Reject(url)` 把该站放进 `DefaultEchoCooldown = 10 * time.Minute` 冷却。
`InCooldown` 供测试与统计。

### 3.3 判据接入（`shared/liveness/test.go`、`shared/liveness/rotation_shared.go`）

```go
picks := defaultEchoRotation().Pick(ipcheck.EchoURLs, echoURLsPerTest)
...
if ErrorKindOf(err) == ErrKindEchoReject {
	defaultEchoRotation().Reject(raw)
}
```

`defaultEchoRotation()` 是进程级单例（`rotation_shared.go`），批量判定共享同一份轮转/冷却状态；
`setEchoRotationForTest` 供单测换代，避免用例互相污染。

**只有 echo-reject 才冷却**。connect 超时/拒绝不是回显站的问题，不惩罚站点。

## 4. 语义保持

- 429/403/401/407/500/502/503/504 **仍不算成功**（`IsSuccessStatus`/`RawHasSuccessStatus` 为 false），
  不会把限流页面当成「拿到 IP」——即 T3 验收 #1 的语义锚点。
- echo-reject 仍归结为 `Inconclusive`（`test.go` `res.Inconclusive = worstKind == ErrKindEchoReject`），
  Inconclusive 不计 `consecutive_failures`，复查间隔走 `echoRejectRetryInterval=5min`。

## 5. 回归测试

| 用例 | 位置 | 断言 |
|---|---|---|
| `TestRateLimitSegregationIsSuccessStatus` | `shared/ipcheck/rotation_test.go:135` | 429/403/401/407/5xx 一律非成功；2xx 正文解析基线不变 |
| `TestEchoURLsIncludesUnlimitedSites` | `rotation_test.go:12` | 三站必须在列、ipinfo 不得占首、站数 ≥6 |
| `TestEchoRotationAdvancesStart` / `SkipsCooling` / `AllCooledFallsBack` / `Concurrent` | `rotation_test.go:40/57/93/105` | 起点前进、冷却跳过与到期回归、全冷却兜底、并发安全 |
| `TestEchoLimitDoesNotKillHealthyProxy` | `shared/liveness/echo_rotation_repro_test.go` | 只有一站可用时判活且 target 命中该站，第二次仍判活 |
| `TestEchoRejectionsAreRotatedAcrossTests` | 同上 | 单站可用时首判定打到该站，第二次首站不再是固定站 |

反证：把 `Pick` 回退成 `ipcheck.EchoURLs` → `TestEchoRejectionsAreRotatedAcrossTests` 红
（第二次判定又从头撞 `ident.me`）；把清单回退成旧 6 站 → `TestEchoLimitDoesNotKillHealthyProxy` 红
（`EchoURLs 缺少 ipv4.icanhazip.com`）。

验证命令：

```
cd shared/ipcheck && go test -count=1 ./...        # ok 0.009~/0.021s 连续 3 轮
cd shared/liveness && go test ./...                # ok 34s；-run 'TestEcho...' -count=3 -race ok
cd free-proxy-hunter-api-server && go build ./... && go test ./internal/probe/...
./scripts/arch-check.sh --strict                   # 无违规（ipcheck.go 395 行 / rotation.go 105 行）
```

## 6. 遗留

- 冷却只有进程内记忆，重启即丢（可接受：10 分钟内自然恢复）。
- `trackip.net`/`ifconfig.co` 矩阵表现不错但未入清单，留待下一轮观察是否增益。
- 上线后需在 prod 复测 `[echo-reject/...]` 频率是否随轮转下降（T6 端到端验收）。
