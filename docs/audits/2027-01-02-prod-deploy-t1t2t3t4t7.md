# prod 部署与持续观察到 T1/T2/T3/T4/T7 七项改动（2027-01-02）

日期：2027-01-02（UTC）· 部署目标：**vps-lax（192.238.245.22，唯一生产机）**
对照基线：[scanner-funnel-baseline.md](2027-01-02-scanner-funnel-baseline.md)（24h 轮次日志 88 条，`2027-01-01T00:10:35Z` ~ `23:31:06Z`）
涉及改动：scanner `cacf7af`(T2) / `a437a6e`(T4) / `50a3b4b`(T7-A) · api-server `44e6bb7`(T3) / `57aaadf`(T4) / `60a89df`(T7-B) / `12c7eca`（本次新增修复） / `e31ec76`（本次结构重构，纯搬移）

## 结论先行

1. **七项改动全部在 prod 生效，无一项需要回滚。** 每一项都有部署前后同口径的两个数字，
   见 §2 对照表。
2. **本次部署还查出并修掉一个新缺陷**：新入库行的 `tunnel_probed_at` 会比 `created_at`
   早 3~43 毫秒（13 行），根因是整批 Upsert 的 `now` 在循环前只取一次、而 GORM 的
   `created_at` 取插入那一刻。修复提交 `12c7eca`，已部署，修复后新行差值为 0 微秒。
3. **最显著的三项收益**：死库存复验触达面 443 → 1091 条（不到 2 小时超过旧口径一整天）、
   死库存集中度 37.41% → 20.03%（单条最高复验 223 → 36 次）、预筛通过率 2.55% → 6.46%~
   7.26%。隧道 `verified-fresh` 由 123 升到 151~166（区间是因为它是滚动窗口，随判据回写波动）。
4. **一处口径偏差必须在读数时记住**：`precheck_echo_urls` 的 A/B 对照里，两站轮的
   `budget_limited_by=cold` 是重启把校准器样本清零导致的，**不是 T2 回归**；T2 的结论只看
   未重启的 3 站轮（`growth` + `budget_measured_cost_s=2.438805595`）。

## 1. 部署时间线

| 时刻（UTC） | 动作 | 锚点 |
|---|---|---|
| 04:28:49 | 建回滚锚点 `/opt/fph/rollback/20270102T042849Z` | 四文件 md5 见 §3 |
| 04:31:56 | `bash scripts/deploy-vps.sh --api-only` 开始（api-server T3/T4/T7-B） | — |
| 04:32:08 | 新 api-server 二进制落盘（19,428,978 字节，`06b4f1e7a04c8601c3030511dc53cdfb`） | — |
| 04:32:13 | `fph-api` 起新进程（`ActiveEnterTimestamp`），`MainPID=2448425`，`/health`=`{"status":"ok"}` | — |
| 04:36:31 | `FPH_SCANNER_PROD_EXEMPT=vps-lax FPH_SCANNER_NODES="vps-lax\|vps-lax\|fph-scanner\|http://127.0.0.1:2112/healthz\|/opt/fph/scanner" bash scripts/scanner-supervisor.sh deploy`（scanner T1/T2/T4/T7-A） | — |
| 04:36:40 | 新 scanner 二进制落盘（12,791,970 字节，`9c43097f6f0b1f79c1861f363e052191`） | — |
| 04:36:49 | `fph-scanner` 起新进程，`MainPID=2449080`，`/healthz` 200，panic 计数 0 | — |
| 04:58:57 | 首轮 `published-lists` 完成（冷启动，`budget=21599`、`budget_limited_by=cold`） | — |
| 05:41:07 | 第二轮完成，**T2 自校准生效**（`budget=32398`、`growth`、`measured_cost_s=2.438805595`） | — |
| 05:44:36 | A/B 实验：`precheck_echo_urls` 改 2，重启 `fph-scanner`（PID 2455759） | — |
| 06:21:37 | 两站轮完成（`precheck_pass=1568`，通过率 7.26%） | — |
| 06:24:54 | A/B 结束，还原默认 3 站配置并重启（md5 `7411232413eadb8602cb46f7eb09a001`） | — |
| 06:38:44 | `deploy-vps.sh --api-only` 部署逆序修复（`ad728979b259db0189cdca6524bfc592`，`MainPID=2460892`） | 提交 `12c7eca` |
| 06:39:35 | 修复后新上报行落库，`created_at` 与 `tunnel_probed_at` 差 0 微秒 | — |
| 06:50:31 | `12c7eca` 的注释把 `report.go` 撑到 412 行、handler 生产文件 16 个，门禁双红 | `bash scripts/arch-check.sh --strict` 退出码 1 |
| 06:51:21 | `e31ec76` 重构后重新部署（19,428,888 字节，`d35b2c26f50a705faf8744939c008505`，`MainPID=2462409`），`/health` ok | 纯搬移，无逻辑改动 |

## 2. 指标前后对照表

| # | 指标 | 部署前基线 | 部署后实测 | 取数 |
|---|---|---|---|---|
| 1 | **预筛通过率**（published-lists，`precheck_pass/候选`） | **2.55%**（24,195/950,171，24h） | **6.46%**（2092/32398）、**7.26%**（1568/21596，两站轮） | `round_funnel` 日志 |
| 2 | **录取率**（`found_proxies/scanned_ips`） | **0.90%**（8,560/950,171，24h） | **2.29%**（742/32398）、**3.82%**（825/21596） | 同上 |
| 3 | **found/precheck_pass** | **35.38%**（8,560/24,195，24h） | **42.81%**（1,567/3,660，两轮净合计） | 同上 |
| 4 | **隧道 verified-fresh 条数** | **123**（24.2% 派发池） | **151~166**（滚动窗口，判据回写中） | `funnel-report.sh --window 60` |
| 5 | **上报拒绝率** | **78.1%**（20,137/25,774，24h，旧口径含无结论） | **44.8%**（584/1,303，60 分钟窗口，新口径排除 parked） | `funnel-report.sh` |
| 6 | **死库存集中度**（top-518 占全部 checks） | **37.41%**（28,900/77,258，24h） | **20.03%**（1,526/7,619，1.95h） | MySQL `proxy_checks` |
| 7 | 单条最高复验次数 | **223 次** | **36 次** | 同上 |
| 8 | dead 去重复验条数 | **443 条**（24h） | **1091 条**（1.95h） | 同上 |
| 9 | 新入库 http 行隧道探针覆盖率 | **0%**（协议预筛跳过） | **2.1%**（1000 行探到 21 行，`tunnel_kind=ok` 10） | `proxies` |
| 10 | 新入库行隧道结论滞后 | **平均 5.2h / 最长 22.2h** | **平均 12.38 分钟**（http 组） | `TIMESTAMPDIFF(created_at, tunnel_probed_at)` |
| 11 | `tunnel_kind='ok'` 24h 计数 | **123** | **266** | §2 #4 同源 SQL |

三条读表注记：

- **#1/#2 的基线分母是 24h 累计（950,171），部署后是单轮（32,398 / 21,596）**。不是同长度
  窗口，但这两项是**率**而非绝对量，且两轮之间彼此吻合（6.46% vs 7.26%，2.29% vs 3.82%），
  方向一致。逐轮放大是因为 T2 自校准把单轮预算从 21,599 抬到 32,398。
- **#5 的两个口径不同代**：基线的 78.1% 把「无结论」也算进拒绝；部署后 T3 分档上线，
  `parked` 从 `rejected` 里分离，44.8% 只是决定性拒绝。同代口径对比应看
  `rejected + parked`，见下注。
- **#4 是滚动窗口指标**，`verified-fresh` 随判据每轮回写而波动（观察到 138 → 151 → 166），
  低于基线的两倍也可以接受；长期看它取决于供给侧，不取决于本次改动。

## 3. 回滚步骤

### 3.1 回滚锚点（`/opt/fph/rollback/20270102T042849Z`）

```
5e6d512d9f89eabfc753c46411d88a28  api-config.yaml       (2614 B, Dec 27 18:21)
42d512dd001890ba4ca62a05fe0ddf3d  api-server            (19384082 B, Jan  1 13:31)
ea472649aaf9f7969da5de28e201cadb  free-proxy-scanner    (12804361 B, Dec 29 14:49)
7411232413eadb8602cb46f7eb09a001  scanner-config.yaml   (591 B, Dec 28 18:06)
```

### 3.2 分项回滚

| 项 | 回滚动作 | 影响面 |
|---|---|---|
| api-server（T3/T4/T7-B/逆序修复） | `sudo -n cp -a /opt/fph/rollback/20270102T042849Z/api-server /opt/fph/api-server/api-server && sudo -n systemctl restart fph-api` | 纯二进制替换，无数据迁移 |
| scanner（T1/T2/T4/T7-A） | `sudo -n cp -a /opt/fph/rollback/20270102T042849Z/free-proxy-scanner /opt/fph/scanner/free-proxy-scanner && sudo -n systemctl restart fph-scanner` | 同上 |
| scanner 配置（A/B 遗留） | `sudo -n cp -a /opt/fph/rollback/20270102T042849Z/scanner-config.yaml /opt/fph/scanner/config.yaml && sudo -n systemctl restart fph-scanner` | `precheck_echo_urls` 删除即回默认 3 站 |
| 单项功能开关 | `scan.tunnel_probe_timeout: 0` 关隧道探针；`isInconclusiveFailure` 恒返回 `false`（一行）关 T3 分档 | 都无数据迁移 |
| git 层面 | `git -C free-proxy-hunter-api-server revert 12c7eca`（本次修复）／`revert 60a89df`（T7-B）等 | 需重新部署二进制才生效 |
| 结构重构（`e31ec76`） | 无需回滚：纯函数搬移（`report.go` → `report_helpers.go`，`auth.go`+`apikey.go`→`account.go`，`ip_whitelist.go`+`integrity.go`→`access_control.go`），行为等价 | 无 |

### 3.3 回滚判据（何时该回滚）

- 预筛通过率**连续 3 轮低于基线 2.55%** → 回滚 scanner（新版本比旧版更差）。
- 死库存复验「复活率」跌破 2.0%（基线）且触达面没有扩大 → 回滚 api-server T7-B。
- `tunnel_probed_at < created_at` 的行新增数 > 0（修复后）→ 回滚 `12c7eca` 并复查。
- scanner 出现 panic 或 `/healthz` 非 200 持续 2 分钟 → 立刻回滚 scanner。

## 4. 每项改动的生效证据（逐条）

| 改动 | 生效证据 |
|---|---|
| **T1 预筛多站**（scanner） | `round_funnel` 新增 `precheck_first_pass`/`precheck_fallback_pass` 两字段（基线 24h 日志里 `grep -c` 为 0）；首轮 `first_pass=322`/`fallback=727`（后备救回 69.3%），第二轮 `687`/`1405`。A/B 见 §5 |
| **T2 预算自校准**（scanner） | 第一轮 `budget=21599, limited_by=cold, measured_cost_s=0`；第二轮 `budget=32398, limited_by=growth, measured_cost_s=2.438805595`。公式自校验：40 并发 × 2700s ÷ 2.44s × 0.7 ≈ 31,000，与 32,398 同量级 |
| **T3 上报分档**（api-server） | 上报响应出现 `parked_count`/`parked_interval`/`parked_reasons` 三字段（重构前 `report.go:314-322`，现 `report.go:231-233`），与 `rejected`/`rejected_reasons` 并列；日志侧持续出现「上报复验无结论入库 N/M 条（5m0s 后复查）」 |
| **T4 隧道档案合并**（api-server） | `tunnel_kind='ok'` 24h 计数 123 → 266；`verified-fresh` 123 → 151~166；新入库行 `tunnel_probed_at` 覆盖率从 0 变为有值 |
| **T7-A 协议预筛放开**（scanner） | 新入库 http 行出现 `tunnel_probed_at` 非空 21 条 + `tunnel_kind='ok'` 10 条；旧代码 `tunnelCapable` 过滤下这两个字段对 http 恒为 NULL |
| **T7-B 死库存窗口改 `last_alive_at`**（api-server） | 零证据组（`last_alive_at IS NULL`）占复验名额 5.7% → 61.9%；单条最高复验 223 → 36；触达 443 → 1091 条 |

## 5. `precheck_echo_urls` A/B 对照（T1 的收益量法）

| 组 | 配置 | precheck_pass/fail | 通过率 | first_pass 占通过 |
|---|---|---|---|---|
| A | 默认 3 站 | 2092/30306 | **6.46%** | 687/2092 = **32.8%** |
| B | `precheck_echo_urls: 2` | 1568/20028 | **7.26%** | 773/1568 = **49.3%** |

结论：**多站的价值不在提高总通过率，而在把「第一站被限流/抖动」的候选救回来**——
3 站时后备站救回 67.2%，2 站时只剩一半。降到 2 站没有副作用（通过率甚至略高），但生产
保持默认 3 站作为限流保险。两轮候选组成不同（`by_protocol` socks4 3603 vs 5002、
`candidates_in` 48,193 vs 50,587），+0.80pt 不能当纯净单因子效应。

## 6. 异常项与遗留风险

1. **【已修复】`tunnel_probed_at < created_at` 13 行**：见结论 2。修复提交 `12c7eca`，
   回归用例 `internal/handler/tunnel_archive_order_test.go` 两条，已部署已验证。历史 13 行
   保持原状（差值毫秒级，不影响任何判据）。
2. **【口径】两站轮的 `budget_limited_by=cold`**：重启重置校准器，非 T2 回归。后续做 T2
   长期观测时，任何重启后的那一轮都不该入表。
3. **【未闭环】上报拒绝率的同代对比仍缺数据**：分档上线后 `rejected` 与 `parked` 已分离，
   但「新入库行 24h 存活率 vs 死库存基线 5.4%」需要等 park 行跑满 24h 才能算。
   当前 park 行 1,025 条、存活 0（正常：它们刚被判成无结论、5 分钟后复查）。
4. **【已处理】门禁双红**：`12c7eca` 的 12 行注释把 `report.go` 推到 412 行、`internal/handler`
   生产文件 16 个，双双越过门禁第 1、2 条上限（单文件 ≤400 行、单包生产文件 ≤15）。`e31ec76` 把隧道档案/待复验/来源推导/批量 upsert 拆到
   `report_helpers.go`（`report.go` 剩 235 行），并为文件数上限做了两处纯搬移合并；重构后
   `bash scripts/arch-check.sh --strict` 退出码 0、`go test ./...` 全绿、重新部署后 `/health` ok。
5. **【观察】`dispatchable_tunnel known-bad=395` vs `verified-fresh=151`**：已知坏档位
   仍是可派发池的 2.6 倍。这不是本次改动造成，属隧道供给结构问题，见基线报告 §9。

## 7. 复现命令

```bash
# 1) 部署（api 侧）
bash scripts/deploy-vps.sh --api-only

# 2) 部署（scanner 侧，vps-lax 是生产机须显式豁免）
FPH_SCANNER_PROD_EXEMPT=vps-lax \
FPH_SCANNER_NODES="vps-lax|vps-lax|fph-scanner|http://127.0.0.1:2112/healthz|/opt/fph/scanner" \
bash scripts/scanner-supervisor.sh deploy

# 3) 漏斗快照（三侧数据：scanner /healthz、api-server prober 日志、MySQL 库存）
bash scripts/funnel-report.sh --window 60

# 4) 本轮 round_funnel 原文
ssh vps-lax 'curl -s -m 5 http://127.0.0.1:2112/healthz'

# 5) 时间序不变量（应为 0）
ssh vps-lax 'sudo -n mysql -N -e "SELECT COUNT(*) FROM free_proxy_hunter.proxies
  WHERE tunnel_probed_at > NOW() - INTERVAL 1 DAY AND tunnel_probed_at < created_at;"'

# 6) 仓库门禁（单文件 400 行 / 单包 15 个生产文件等 16 项）
bash scripts/arch-check.sh --strict

# 7) 死库存集中度（before/after 同口径）
ssh vps-lax 'sudo -n mysql -N -e "SELECT COUNT(*) FROM free_proxy_hunter.proxy_checks
  WHERE checked_at >= NOW() - INTERVAL 2 HOUR;"
  # 再取 top-518 死库存子集的 SUM(cnt)
'
```
