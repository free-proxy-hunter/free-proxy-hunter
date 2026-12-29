# prod 验收与交付报告：指纹取舍 / 池质量 / 扫描吞吐 / vps-lax 节点（2026-12-29）

本报告对应四条诉求（A 指纹取舍、B 池质量、C 扫描吞吐与供给、D 洛杉矶生产机部署
scanner 节点），每条给出改动位置、prod 原始输出与验收结论，并附回滚章节。所有数字
来自 prod 主机 vps-lax（192.238.245.22）上的真实日志与数据库查询（2026-12-29 UTC）。

## A. 指纹不是瓶颈，取舍已定

结论：判定链目标**全是明文 `http://`**，TLS 指纹（rust-curl-impersonate，下称 RCI）
对判定结果没有影响；它只对「伪装成浏览器的下载类请求」有价值。完整论证见
[scanner-fingerprint-vs-throughput.md](../scanner-fingerprint-vs-throughput.md)。

- `shared/ipcheck/ipcheck.go:48` 的 `EchoURLs` 6 个回显站全为 `http://`（ident.me /
  ifconfig.me / ipinfo.io / ip.3322.net / myip.ipip.net / ip-api.com），validator 的
  判定目标也无 `https://`（唯一的 TLS 目标是本次新增的隧道能力探针）。
- prod 45 条 available 抽测：明文可用 38/45，隧道能力（CONNECT + 证书校验）仅
  5/45 通过、33 条被拒、7 条未探。
  ——瓶颈在**转发能力**，不在「指纹像不像浏览器」。
- RCI 保留为**下载类可选后端**：配置键 `scan.download_backend`（默认 `go`，
  `free-proxy-scanner/internal/config/config.go` 的 `DownloadBackend`），且 `rci`
  只在 `-tags rci` 构建里存在；三个重开条件已写死
  （判定目标需冒充 Chrome / 列表源 go 后端成功率跌破 50% 且 RCI 回升 ≥20 点 /
  客户端不再是长驻进程）。

## B. 池质量：判据只验明文 HTTP 是根因，且 prod 从未跑过新判据

真因有两条，第二条是在写本报告时核对 prod 才发现的：

1. **判据本身缺隧道能力项**（2026-12-28 prod 探测实测）：`available` 里存在大量
   不转发 CONNECT 的 http 代理，以及 socks 系被上游替换证书的条目——判据只验明文
   HTTP，对这两类一律给「活」。
2. **新判据根本没在 prod 生效**：`/opt/fph/api-server/api-server` 的 mtime 是
   2026-12-28 08:10 UTC、单元 `ExecMainStartTimestamp` 同为该时刻，即部署于 T1 期间、
   T2 判据改动之前。收到 T2 代码时 prod 跑的不是这个二进制，库表当时也没有 `tunnel_ok`
   列——「标成活却用不了」在生产上一直没被新判据纠正。

修复与回归（判据唯一，`scripts/arch-check.sh` §10 通过）：

- `shared/liveness/tunnel.go`：经候选用 `DialThroughProxy` 建隧道到 `example.com:443`，
  隧道内做真实 TLS 握手 + 证书链校验，产出三态 `TunnelOK *bool`（nil=没跑、
  false=没过、true=过）；只有「明文明判活」且预算够半次握手才跑，**不把没跑记成没过**。
- `shared/liveness/rawerrors.go`：新增 `tunnel-connect`（CONNECT 被拒 / SOCKS 握手失败）
  与 `tunnel-tls`（证书链不可验证 / 主机名不匹配），均不计入连续失败。
- `free-proxy-hunter-api-server/internal/model/proxy_domain.go:125` `TunnelOK *bool
  gorm:"index"`；`internal/model/proxy_check.go:43` 同名字段；
  `internal/probe/check/poolcheck.go:173` 回填 `tunnel_ok` / `tunnel_error`。
- 选池分层：`internal/pool/criteria.go:40` `VerifyTunnel`，`internal/pool/picker.go:161`
  的 `verifiedTwin` 阶段只取 `tunnel_ok=true`，耗尽退回旧阶段；网关在
  `internal/channel/serve.go:85` 对 `wantsTLS(r)` 自动开启。
- `internal/handler/keepalive.go:71` 外部上报可带 `tunnel_ok`，与内置探活同口径。

prod 回归（2026-12-29 03:37 UTC 部署新 api-server，`AutoMigrate` 自动加列
`idx_proxies_tunnel_ok` / `idx_proxy_checks_tunnel_ok`；`systemctl is-active` → active、
`/health` → 200），首个回填窗口（03:40 UTC，`status=available` 的 495 条）：

| tunnel_ok=1 | tunnel_ok=0 | NULL（未被新判据探到） |
|---|---|---|
| 8 | 18 | 469 |

未通过原因的分布与 T2 定性完全一致（T2 的 45 条对照是 5/33/7）：CONNECT 被拒或隧道
未建立 14 条（EOF 6、400 2、403 1、非 HTTP 响应 1、其它 4）、隧道内证书校验失败 2 条
（证书已于 2021-06-20 过期）、其余并入 CONNECT 类。原始分布落在
`goal-evidence/t2-tunnel-backfill-2026-12-29.json`（仓库根下）。

## C. 扫描吞吐与供给

基线（改造前 prod published-lists 三轮，`goal-evidence/t3-before-rounds-2026-12-29.jsonl`）：

| 轮次 (UTC) | budget | scanned_ips | found_proxies | precheck 通过/失败 | queue_discarded | elapsed |
|---|---|---|---|---|---|---|
| 16:10 | 6479 | 6334 | 169 | 279 / 6055 | 46021 | 1954.6s |
| 16:55 | 6479 | 6372 | 190 | 321 / 6051 | 47301 | 2158.9s |
| 17:29 | 6479 | 6431 | 188 | 265 / 6166 | 46774 | 1628.3s |

口径：单候选均摊 3.04s ≈ 预筛预算 3s（96% 候选死在预筛超时），吞吐 ≈ 并发 ÷ 单候选
成本 = 12/3.04 ≈ 3.95 条/s，与实测吻合。瓶颈不是 CPU（1 vCPU 但 load 0.07）也不是守卫
（prod 无 proxy-scan-guard，SYN-SENT 稳态几十）。

改动（全部参数化，无魔数）：

- `scan.published_list_concurrency` 12 → 40（`free-proxy-scanner/internal/config/config.go`）。
- 新增 `scan.precheck_timeout`（默认 3s、硬上限 6s，`config.go:60`）与
  `scan.published_list_round_minutes`（默认 45，`config.go:64`），预筛预算由
  `NewIPScanner` 注入 `Validator.SetPrecheckTimeout`
  （`internal/scanner/ip_scanner_main.go`、`validator/ip_dialer.go` 的
  `effectivePrecheckTimeout`、`validator/admit_report.go`）。
- 预算公式参数化：`recheck.Budget(workers, precheckCost, roundDuration)`
  （`internal/scanner/recheck/recheck.go`），默认口径仍等价旧值（12 并发 → 6479、
  40 并发 → 21599，单测 `TestBudgetKeepsLegacyProdValue` 钉死）。
- 入队前按预算截断：`scanCandidates` 只取队头（`internal/scanner/ip_scanner_list.go`），
  不再逐条遍历再丢弃。

改造后 prod 全部 14 轮（2026-12-28 18:38 → 2026-12-29 03:12 UTC）：

| 指标 | 基线（3 轮均值） | 改造后（14 轮均值） | 变化 |
|---|---|---|---|
| budget | 6479 | 21599 | ×3.3 |
| scanned_ips | 6389 | 21208 | ×3.3 |
| queue_discarded | 46698 | **0** | -100% |
| found_proxies | 182 | 369（区间 271–608） | +103% |
| elapsed | 1848s | 1731s | -6% |

算账（同源一轮对照，18:38 UTC 首轮）：

- 每秒有效验证：3.95 → 11.53 条/s（2.9 倍）——`scanned_ips` 21596 / `elapsed` 1872.7s；
- **每小时有效验证数：14218 → 41517 条/h（+192%）**；
- 单轮 found_proxies：188 → 397（+111%）；
- queue_discarded：46774 → 0。

守卫约束：部署后 40 个 10s 窗口采样（`goal-evidence/t3-guard-samples-2026-12-29.txt`），
奇偶两列分别为 SYN-SENT 与 TIME-WAIT：SYN-SENT 均值 94.3 / 峰值 117（阈值 800），
TIME-WAIT 均值 126.2 / 峰值 426（阈值 15000）；`journalctl` 过滤 Killed/OOM/signal 9
= 0 行、`NRestarts=0`。

## D. vps-lax scanner 节点持续化

- 单元 `/etc/systemd/system/fph-scanner.service`：`Restart=always`、`RestartSec=10`、
  `TimeoutStopSec=30`、`WantedBy=multi-user.target`；实测 `is-enabled → enabled`、
  `is-active → active`、`NRestarts=0`。
- 二进制 sha256 `06a230039a4d7fb013047de83be469fed1594eeace937635e191c7d460c38c00`
  （本地构建与 prod 一致）；部署流程为备份 `.old` → install → mv → restart；健康端点
  `/healthz`（注意不是 `/health`）。
- 供给：连续 14 轮 published-lists 每轮 21k+ 验证，中间穿插 recheck（802 候选 /
  723 验证 / 302 found / 75.4s，02:18 UTC 与 03:18 UTC 各一次）。DB 对照（prod
  `free_proxy_hunter`）：部署前 `proxies` 44047 行、2 小时内复验 13 行；现在 44133 行
  （+86）、2 小时内复验 **2100** 行、`source=scan-list` 43808 行。
- 日志上限：`/etc/logrotate.d/fph-scanner`（daily、rotate 7、maxsize 50M、compress、
  copytruncate）；实测强制轮转后 `scanner.log` 9.5MB → 0 且 20 秒内恢复写入、进程
  `/healthz` 仍 200；journald `SystemMaxUse=300M`、`MaxRetentionSec=7day`。
- 巡检：`scripts/scanner-supervisor.sh check` + `FPH_SCANNER_PROD_EXEMPT=vps-lax`
  → `vps-lax-scanner OK (exempt)`；`scripts/arch-check.sh --strict` →「✅ 无违规。」

## 回滚

1. **判据改动（隧道能力项）**：`git revert` 对应 `shared/liveness` 与
   `free-proxy-hunter-api-server` 的提交；库表 `tunnel_ok` / `tunnel_error` 是新增可空
   列，不回滚也不影响旧逻辑（选池只在 `VerifyTunnel` 阶段读它）。只关选池分层不动判据：
   移除 `internal/channel/serve.go` 的 `plan.criteria.VerifyTunnel = true` 一行即可。
2. **api-server 版本回滚**（本次新增，2026-12-29 03:37 UTC 部署）：
   `sudo cp -a /opt/fph/api-server/api-server.bak-t2-20261229 /opt/fph/api-server/api-server
   && sudo systemctl restart fph-api.service`（旧件 sha256
   `5824f1a998062aeead8a86903ecac9763109e446d11c92871c367de561d8f4e5`）。保留新增列无碍。
3. **scanner 版本回滚**（2026-12-28 18:05 UTC 部署）：`sudo cp -a
   /opt/fph/scanner/free-proxy-scanner.old /tmp/sp && sudo install -m 755 /tmp/sp
   /opt/fph/scanner/free-proxy-scanner && sudo systemctl restart fph-scanner`；配置同步
   `config.yaml.bak-t3`（12 并发、缺新键时回退默认 3s/45min）。回滚后吞吐回到约 4 条/s、
   每轮 6479 预算。
4. **systemd / 日志回滚**：删 `/etc/logrotate.d/fph-scanner` 即恢复无轮转（不建议，
   日志会无限增长）。两个单元本身的 `Restart=` 属性未改动；如误改先
   `sudo systemctl daemon-reload` 再 `restart`。

## 复核命令（可逐条重跑）

```bash
ssh vps-lax 'systemctl is-enabled fph-scanner fph-api.service; systemctl show -p Restart -p NRestarts fph-scanner'
ssh vps-lax 'sudo sha256sum /opt/fph/scanner/free-proxy-scanner /opt/fph/api-server/api-server'
ssh vps-lax 'sudo grep -h "\"name\":\"published-lists\"" /opt/fph/logs/scanner.log | tail -3'
ssh vps-lax 'sudo grep -n "published_list_round_minutes\|precheck_timeout\|published_list_concurrency" /opt/fph/scanner/config.yaml'
bash scripts/arch-check.sh --strict
```
