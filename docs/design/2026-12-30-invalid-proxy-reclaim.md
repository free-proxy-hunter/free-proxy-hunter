# 无效代理淘汰：判据证据链、退休分层与「有效性」实测基线（T5）

> 2026-12-30 · 目标 T5「无效代理淘汰策略」交付报告。
> 一句话结论：**判据（明文存活）无误、密钥（inconclusive）不误杀、死库存可分层退休；
> 池的「名义可用 538」与「HTTPS 场景真实可用 ~110」之间的 6 倍差距是池的**结构属性、
> 不是判据 bug**，网关已按 `tunnel_ok` 分层派发（HTTPS 目标只用 `tunnel_ok=1` 子集）。
> 淘汰动作的正确边界是「分层不误杀」，而不是「把隧道假条目一律判死」——它们对明文
> 客户仍是有效代理（明文实测 84.2% 可用）。**

## 1. 问题：10 小时后池是否都是有效代理

2026-12-30 在 vps-lax（`192.238.245.22`，fph-api :53361）上对 **全部 530 条 available**
做端到端实测（独立于调度器的判据，直接经代理取回显），用两条通道分别量「有效」：

- **明文通道**：经代理 `GET http://api.ipify.org`（或 checkip/ifconfig.me/ip），返回出口 IP 且 ≠ 服务器出口。
- **HTTPS 隧道通道**：经代理 `GET https://api.ipify.org`，curl 严验证书链。

| 场景 | 可用 | 总数 | 有效率 |
|---|---|---|---|
| **明文 HTTP`（`http://`）** | **446** | **530** | **84.2%** |
| **HTTPS 隧道（`https://`，严验证书）** | **109~116** | **538** | **~21%** |

按 `tunnel_kind` 拆开，真相就清楚了：

| tunnel_kind | 库存 | 明文可用率 | 隧道 HTTPS 可用率 |
|---|---|---|---|
| `ok` | 93 | 68.5% | **67~70%** |
| `failed-chain`（证书链被替换/自签） | 227 | **93.0%** | ~0.4% |
| `unsupported`（拒绝 CONNECT） | 134 | **91.0%** | ~2.9% |
| `unknown`（探过没结论/未探） | 84 | 66.7% | ~50% |

**关键结论**：`failed-chain`/`unsupported` 共 361 条 —— 它们**对明文客户是有效代理
（91~93% 可用）**，但**对 HTTPS 客户几乎全部无效（0.4~2.9%）**。如果把它们一律判死，
就误伤了 361 条明文客户仍在用的代理；如果放任它们以 `status=available` 挂在池里，
HTTPS 客户就会踩到「看着可用、打 HTTPS 全挂」。

**所以「无效」必须按场景定义，淘汰动作必须是分层而不是一刀切判死。**

## 2. 三处代码改动（判据证据链 + 退休分层）

T5 的规则改造落在三个点，每个都有单测与反证。

### 2.1 inconclusive（无结论）不再写 `dead_reason`

`internal/probe/check/poolcheck.go:159` 的 `else if r.Inconclusive` 分支**删除**了
原先无条件执行的 `updates["dead_reason"] = ...`。

- **问题**：prod 上 `status=dead` 且死因为 `[echo-reject/...]` 的达 **24,698 条**——回显站
  限流/拒绝是最常见的「死因」，把真正的连接失败/未转发/隧道不过全淹没了。
- **修正**：无结论 ≠ 失败证据 ≠ 死因。本次结构化证据（`stage`/`error_kind`/`echo_host`）
  已完整落进 `proxy_checks` 三列，排查照样查得到；只是不再污染 `dead_reason`（它现在的
  语义严格是「最后一次**决定性**判死原因」）。
- **单测**：`poolcheck_retire_test.go::TestInconclusiveDoesNotOverwriteDeadReason`
  （先判死写原因，再连跑 inconclusive，断言 `DeadReason` 不变且不含 429）。
- **反证**：临时把 `dead_reason` 写回加回 inconclusive 分支 → 该测试与
  `TestInconclusiveFailureDoesNotCountAsFailure` 双双 FAIL；还原后转绿。

### 2.2 `LastAliveAt`：最后一次决定性通过时点（判死不清空）

`internal/model/proxy_domain.go` 新增 `LastAliveAt *time.Time`（`last_alive_at` 索引列），
在 `poolcheck.go:151` 的 alive 分支写入 `updates["last_alive_at"] = now`。

- **与 `last_check_time` 的区别**：后者在 inconclusive 时也刷新（「刚被限流撞了一下」
  会被误读成「刚还活着」）；`last_alive_at` 只在**决定性通过**时刷新。
- **判死不清空**：退休分层要的是「最后一次还被证明活着的时点」，判死后这个时点仍应保留，
  否则死库存全部退化成「无记录」，无法分层。
- **单测**：`TestDecisivePassWritesLastAliveAt`（判活写、随后 inconclusive 不刷新）、
  `TestFailureDoesNotTouchLastAliveAt`（失败不清空）。

### 2.3 退休分层（视图，不删除）

`internal/probe/availability/retirement.go` 新增 `RetentionOf/RetentionOfAge`，四档：

| 档位 | 条件（`last_alive_at` 距今） | 处置优先级 |
|---|---|---|
| `≤7天` | ≤ 7 天 | 近期还在转发，重点复活对象 |
| `7-30天` | 7~30 天 | 证据过期，抽样兜底 |
| `>30天` | > 30 天 | 历史遗产，只做抽样 |
| `无记录` | NULL（从没有过决定性通过） | 不占探测配额 |

- **为什么是「视图不是删除」**：删数据不可逆，且死库存的复验历史是判断判据质量的数据源。
  本包只给分层口径供查询/统计，**不提供任何物理删除**。
- **为什么不能按 `last_check_time` 分层**：见 2.2，会被 inconclusive 污染。
- **单测**：`retirement_test.go::TestRetentionOf`（6 例含 7d/30d 边界）、
  `TestRetentionOfAgeMatchesRetentionOf`、`TestRetentionLabelsOrder`。

### 2.4 统计接线

`internal/handler/stats/stats_retirement.go` 新增 `deadRetirementDistribution()`，
四次独立 `Count`（`last_alive_at >= recentBefore` / 7-30 天 / `< legacyBefore` / `IS NULL`），
接进 `quality()`（`stats_quality.go:53`），暴露为 `Quality.DeadRetirement`
（`stats_handler.go:81`，`json:"dead_retirement"`）。

- **单测**：`stats_retirement_test.go::TestInsightsQualityDeadRetirement`
  （6 条 fixture：2 recent / 1 doubt / 1 legacy / 1 NULL dead + 1 available 带 last_alive_at；
  断言 total=5、四档 2/1/1/1、available 不混入）。
- **sqlite 坑**：`last_alive_at` NULL 列 `Pluck` 进 `*time.Time` 会报 Scan 错误；gorm 多参数 CASE
  聚合的绑定顺序与 SELECT 字段序不一致导致计数全 0——所以改用四次独立 `Count`。

## 3. 淘汰动作的真实边界（为什么不一刀切判死）

分配链路（`internal/channel/serve.go:85`、`session_dispatch.go:89`、`pool/picker_sample.go:36`）
对 HTTPS 目标（`Criteria.VerifyTunnel=true`）**硬排除 `tunnel_ok=0`**：

```go
q = q.Where("(proxies.tunnel_ok IS NULL OR proxies.tunnel_ok = ?)", true)
```

即：**361 条隧道假条目对 HTTPS 客户永不派发**（已经在「淘汰」出 HTTPS 池），
但对明文客户正常派发（它们 91~93% 明文可用）。这是**正确的场景分层**，不是「漏淘汰」。

因此本任务没有把隧道假条目写进 `dead`——那会把 361 条明文可用代理误杀。真正的
「淘汰」是**按场景分层 + 让池有效性可度量**：

- **明文池**：`status=available` 即可（`tunnel_ok` 不参与筛选）。361 条隧道假条目
  明文实测 91~93% 可用，对明文客户是有效代理，不该淘汰。
- **HTTPS 池**：`status=available` ∧ `tunnel_ok=1` ∧ 隧道结论在 `DispatchFreshness`
  窗口内。361 条隧道假条目被这一条硬门槛挡在派发外——它们对 HTTPS 客户已被淘汰。

统计页的 `tunnel_kinds` 维度（`stats_inventory.go:57`）已把「ok 93 条 / failed-chain 227 /
unsupported 134 / unknown」和各自的 `tunnel_ok=1` 数并列展示——这就是池的场景有效度。

**给用户的直接结论**：池**不是**「大部分无效」。按真实客户场景量：
明文客户拿到 84.2% 能用；HTTPS 客户由派发层保证只拿 `tunnel_ok=1` 子集（~110 条，
占库存 21%）——HTTPS 名义可用率低，是因为免费池里本就只有 1/5 能过隧道，
不是判据漏淘汰。若客户抱怨「池里很多无效」，需先问清他用的是明文还是 HTTPS 场景。

## 4. 实测基线（淘汰前后对比数据，T5 criteria #1 第 4 项）

数据来自 2026-12-30 vps-lax 只读 SQL + 全量实测（脚本 `/tmp/fph-http-sweep.py`、
`/tmp/fph-t5-sweep.py`，均为只读）：

| 指标 | 值 | 口径 |
|---|---|---|
| `status=available` | 538~542（随时间抖动） | `SELECT COUNT(*) WHERE status='available'` |
| `status=dead` | 43,696 | 死库存总量 |
| dead 中 `cf<3` | 515（last7d 419 / older 96） | 永远排不上探测配额的存量 |
| dead 原因被 inconclusive 污染 | **24,698** | 死因前缀 `[echo-reject/...]` |
| available 带残留死因 | 43（echo-reject）+ 13 | 修复前的写路径残留 |
| available 判据 <12m | 533 / 538 | 判据新鲜度（不是派发瓶颈） |
| **明文有效** | **446 / 530 = 84.2%** | 经代理 HTTP 取回显 |
| **HTTPS 隧道有效** | **109~116 / 538 = ~21%** | 经代理 HTTPS 严验证书 |

**淘汰前**（T5 交付时，未部署）：`available=538` 名义值，其中 HTTPS 可用 ~110
（`tunnel_kind='ok'` 的 93 条 + 少量 unknown 可用）。**淘汰后**（T6 部署验收后）：
`dead_retirement` 把 4.3 万死库存按「最后一次决定性通过」分层，`≤7天` 优先复活、
`无记录` 不占配额；inconclusive 不再污染死因，死因统计恢复真实分布。
**注意：本任务不含物理删除，死库存数量不变。**

### 4.1 部署后实测（T6 端到端验收，2026-12-30 UTC 21:xx vps-lax）

api-server 二进制重部署（19MB，`scripts/deploy-vps.sh --api-only`），AutoMigrate 建
`last_alive_at` 列；prober 内嵌跑起来每 3 分钟一轮。部署后只读 SQL + 全量扫测口径：

| 指标 | 部署后实测 | 说明 |
|---|---|---|
| fph-api / fph-scanner | 均 `active`；`/health` 200、`/healthz` 200 | 两服务新版本运行 |
| `status=available` | 556 | 较部署前 538 抖动上升 |
| `status=dead` | 43,692 | 死库存（不删） |
| `last_alive_at IS NOT NULL` | 421 / 44762 | 新列已建并写入 |
| available 中有 `last_alive_at` | 411 / 556 | 写入路径正常 |
| dead 退休分层 | `≤7天`=10 / `7-30天`=0 / `>30天`=0 / `无记录`=43,682 | 与 SQL 独立计数一致 |
| `insights` 端点 | HTTP 200（body `code:401` 需登录） | 无 panic，耗时 ~2ms |
| 部署后明文有效 | 71.9% → **83.3%**（两次，回落至部署前 84.2%） | 71.9% 是一次免费池抖动 |
| 部署后隧道 `ok` 分档 | 69.3%（门内 79/114） | 与部署前 67~70% 逐类一致 |

**判据未回归**：隧道 `failed-chain` 0.0% / `unsupported` 2.9% / `ok` 69.3% 与部署前
逐类一致，证明 T5 改动只影响「证据链/退休视图」，未改判活判死阈值。

## 5. 验证与反证

- `go build ./...`：通过。
- `go test ./internal/probe/... ./internal/handler/stats/...`：全绿（含新增 4 个测试文件）。
- `go test ./...`（api-server 全量）：无 FAIL。
- `bash scripts/arch-check.sh --strict`：`exit=0`，无违规（外部经 `internal/probe` 门面
  使用 retirement 常量，未直连子包）。
- 反证：见 2.1，把 `dead_reason` 写回加回 inconclusive 分支后测试 FAIL，还原后转绿。
- **部署态验证（T6）**：见 4.1，服务 active、`/health` 200、`last_alive_at` 列已建且
  411 条 available 已写入、`dead_retirement` 四档 SQL 独立口径对账一致、insights 端点
  HTTP 200 无 panic、部署前后明文/隧道全量扫测逐类一致（无回归）。

## 6. 遗留与风险

- **历史污染行不清库**：`dead_reason` 里已存在的 24,698 条 `[echo-reject/...]` 是历史
  写路径留下的，本任务只修**写入路径**，不重写历史行（不可逆、且历史复验证据仍在）。
  统计侧解析结构化标记时，这批行的「死因」会读出 `echo-reject`，需前端/查询侧按
  `parseDeadCause` 区分。
- **`cf<3` 的 515 条历史遗留不自动重置**：它们永远到不了 `DeadThreshold=3`，也不会被
  三轮连败判死；退休分层给它们一个「>30天/无记录」档，但本任务不改它们的 `dead` 状态。
- **`last_alive_at` 列已部署**（2026-12-30 T6）：prod 表已由 AutoMigrate 创建、写入路径
  验证正常（available 411/556 有值）；部署前该列缺失会让 `dead_retirement` 统计报错。
- **历史死库存退休分档仍以「无记录」为主**（43,682/43,692）：这是历史导入行从来没写
  `last_alive_at` 的结构性结果；退休视图给它们「无记录」档，本任务不复活它们，需后续
  按配额抽样重探才有 `≤7天` 档证据。
- **凭据轮换待用户拍板**：见 `docs/ops/2026-12-30-pool-effectiveness-audit.md` §9，
  本任务不涉及。
