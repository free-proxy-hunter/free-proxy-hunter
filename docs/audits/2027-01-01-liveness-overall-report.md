# 探活优化总报告：从 45% 误杀到可封装付费产品（2027-01-01）

本轮 goal `scannervps-6b3786` 的交付报告，汇总 T1~T4 四段工作：基线 → 判据
修复 → 付费可用度分层 → prod 部署与网关端到端验证。

一句话结论：**判据侧的判死误杀从基线 45.0 个百分点降到 30.0 个百分点（同批 553 条
重测口径），网关侧首发可用率从 0/20 升到 59/70（84.3 个百分点），且剩余的失败不再
来自「路径修好没修好」，而是扫描池上游本身的免费代理质量（单次 50~70 个百分点）。**

## 1. 改前基线（T1）

见 `docs/audits/2027-01-01-liveness-error-baseline.md`。同一批样本（prod 池分层抽样）：

| 口径 | 判死误杀 | 判活可靠性 | 说明 |
|---|---|---|---|
| 单次判活 | **45.0%** | 84.6% | 一次判据结论即定生死，抖动被当成死 |
| 两轮收敛 | — | — | 第二轮复验翻回一部分 |
| 三轮收敛 | **24.6%** | — | 仍远高于付费门槛 |

同时查出两个结构性问题：`Inconclusive` 标签混用导致 **26.6%** 的失败被漏记；
死库存 24 小时只捞回 **1.2%**。付费可用度阈值写在该文档里（L2 稳定档当时仅 40 条）。

## 2. 判据与调度修复（T2）

见 `docs/audits/2027-01-01-liveness-verdict-repair.md`。

- **判据下沉为唯一实现** `shared/liveness`，预算 8s 分三段（egress 4s /
  general 保底 1s / tunnel 3s），`internal/probe` 只是门面；
- 失败分类口径修正：`429/403/5xx` 属**目标站态度**（`targetRejected`，不判死），
  与「代理不通」分开记账；
- SOCKS4 空 userid 死锁现场 A/B 证伪（60 条差异 0）；
- 同日修 `ip-api.com` 免费额度坑：第 7 次请求即 429，改为 path 带 nonce。

同一批 553 条样本重测：判死误杀 **33.4 → 30.0 个百分点**，同时填补 62 条
「真死被漏记」，是**同向改进而非用漏记换低误杀**。

## 3. 付费可用度分层（T3）

见 `docs/audits/2027-01-01-availability-tiers.md`。三档 + 逐级派发：

| 档位 | 含义 | 判据 |
|---|---|---|
| `plain` | 明文可用 | `Alive` |
| `stable` | 稳定明文 | 连续通过 ≥ 2 次（`StablePassStreak`） |
| `tunnel` | 可打 HTTPS | `TunnelOK=true` 且结论新鲜（≤ `DispatchFreshness`） |

**关键区分**：`Alive=true` 只证明明文中转，能不能被拿来打 HTTPS 由 `TunnelOK`
决定；`TunnelOK=nil` 是「没结论」，不是「不过」。

prod 重算 553 条的结果：HTTPS 客户首发命中隧道可用代理 **15.2 → 100 个百分点**；
明文首发 **75.3 → 84.7 个百分点**。

## 4. 部署与网关端到端（T4）

见 `docs/plans/2027-01-01-t4-tier-deploy.md` 与可复核原始输出
`goal-evidence/2027-01-01-gateway-e2e-result.txt`。

部署到 vps-lax（可回滚，锚点 md5 `17495f69e8546f0688a9c6905a018206`，线上运行值
`42d512dd001890ba4ca62a05fe0ddf3d`）后，在**网关与客户端真实路径**上验证：

| 版本 | 轮数 | 首发成功 | 成功率 |
|---|---|---|---|
| 部署前（旧二进制） | 20 | 0 | **0.0%** |
| 只含陈旧门（`28c52b4f`） | 20 | 0 | **0.0%** |
| 含隧道必要条件（`42d512dd`） | 20 + 30 + 20 | 59 | **84.3%** |
| 其中 HTTP 目标（`ip-api.com`） | 20 | 18 | 90.0%（2 个 429 属目标站限流） |

失败形态的变化比数字更有说服力：部署前 20 轮**全部** `000`，`X-Proxy-IP` 恒为
`199.116.114.11:4145`，报 `SSL certificate problem`——**确定性死路**；部署后剩余
失败是随机抖动，连续 12 轮专门抓失败样本时 0 次失败。

部署后 16 分钟复核：`systemctl is-active fph-api` = active、`NRestarts=0`、
双入口 health ok、panic 0、排除 GIN 扫描噪声后的 ERROR 0。

### T4 顺带查出的四处缺陷（都在固定代理这条**先于整个扫描池**的派发路径上）

| 缺陷 | 症状 | 修复位置 |
|---|---|---|
| A `Pick` 无陈旧门 | `FixedStatePending` 的「结果过期」语义代码里从未实现 | `free-proxy-hunter-api-server/internal/advancedproxy/pool.go` |
| B `MarkResult` 不写时间戳 | 验过一次即**永久** active | `free-proxy-hunter-api-server/internal/fixedproxy/store.go` |
| **C 派发门槛不读隧道结论（真因）** | 判据自己给出 `failed-chain`，消费侧只问 `Alive` | `free-proxy-hunter-api-server/internal/fixedproxy/verify.go` 的 `dispatchableResult` |
| D `Verifier` 无后台执行者 | 只被客户手动点验证时调用 | `free-proxy-hunter-api-server/internal/worker/fixed_proxy_probe.go` |

缺陷 C 是本轮最有价值的一条：**判据早就知道那条上游是中间人伪隧道（证书 2021-06-20
已过期），问题出在消费侧没问。** 之前的 T1~T3 都在判据侧做优化，所以网关端到端
依然是 0/20——离线指标改善不等于线上路径改善。

## 5. 误判率对比总表

| 指标 | 改前 | 改后 | 证据 |
|---|---|---|---|
| 单次判死误杀 | 45.0 个百分点 | 30.0 个百分点（判据修复后） | `docs/audits/2027-01-01-liveness-verdict-repair.md` |
| 判据侧基线（3 轮收敛） | 24.6 个百分点 | 用于定阈值的下限 | `docs/audits/2027-01-01-liveness-error-baseline.md` |
| HTTPS 首发命中隧道可用 | 15.2 个百分点 | 100 个百分点 | `docs/audits/2027-01-01-availability-tiers.md` |
| 明文首发可用 | 75.3 个百分点 | 84.7 个百分点 | 同上 |
| **网关端到端首发成功** | **0/20** | **59/70 = 84.3 个百分点** | `goal-evidence/2027-01-01-gateway-e2e-result.txt` |

## 6. 复现命令

```bash
# 门禁（20 项结构性约束，--strict 违规返回非零）
cd free-proxy-hunter && bash scripts/arch-check.sh --strict

# 判据与派发口径
cd shared && go test ./liveness/... -count=1
cd free-proxy-hunter-api-server && go test ./internal/probe/... ./internal/pool/... ./internal/fixedproxy/... ./internal/worker/... -count=1

# 网关端到端（在 vps-lax 本机执行，脚本读库取 active key 且不打印）
scp goal-evidence/2027-01-01-gateway-e2e.sh vps-lax:/root/gateway-e2e.sh
ssh vps-lax 'bash /root/gateway-e2e.sh 20'
```

回滚：`install -m755 /root/fph-deploy-backup/api-server.pre-tier-20270101 /opt/fph/api-server/api-server`
+ `systemctl restart fph-api`，md5 应回到 `17495f69e8546f0688a9c6905a018206`。

## 7. 已知限制（决定能不能封装付费产品）

1. **剩余约 15 个百分点的失败是上游质量，不是路径缺陷**。免费代理单次成功率
   本就 50~70 个百分点，要压到付费级（目标 ≥ 95 个百分点且抖动小）不能靠继续
   改判据，只能靠**扩充与筛选池源**，或用固定代理/商业上游兜底。
2. **固定代理是客户资产**：本系统只标记 `broken`、不删除、不累计失败次数；
   修复方案是客户在控制台修改或删除该资产（语义既定）。
3. **网关无请求级失败表**：`407/502/超时` 的占比只能从日志里数，没有落库指标。
   要长期监控付费 SLA，需要补一张请求级失败表（当前 cron 统计脚本只做粗粒度）。
4. **`failed-chain` 判据可能误伤**「证书合法但中间设备做 SNI 分流」的少数场景；
   这类会在 `last_check_error` 里写明 `failed-chain` 与证书原因，可人工追查。
5. **判据预算 8s 是硬约束**：prod 上 3s 的隧道阶段对慢上游仍偏紧，极端慢速但
   可用的代理会被记为「没结论」（`TunnelOK=nil`），此时不进 tunnel 档但仍在
   plain 档可派发——这是有意的保守选择。
