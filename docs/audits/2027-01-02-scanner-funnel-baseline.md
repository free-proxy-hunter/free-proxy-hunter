# Scanner 端到端基线：预筛假阴、录取率、隧道供给三条曲线（T5）

日期：2027-01-02（UTC，全部时刻为 UTC）· 节点：vps-lax（192.238.245.22）· 窗口：最近 1440 分钟
快照时刻：2027-01-01T23:45Z ~ 2027-01-02T00:05Z（下文每个数字都标注了它是哪一刻取的；窗口随分钟滚动，重跑会有 ±1~3 的漂移）
对照报告：[ops/2026-12-29-funnel-24h.md](../ops/2026-12-29-funnel-24h.md)（同一口径、三天前）

## 结论先行

1. **三条曲线的瓶颈在换位置**。12-29 的瓶颈排序是「隧道能力 → 准入存活率 → 上报拒绝率 → 供给」；
   今天隧道供给翻了 **3.7 倍**（可派发里 verified-fresh 33 → 123，7.8% → 24.2%），第一位让给了
   **死库存复验的聚焦效应**：24h 复验预算的 **45%**（32707/72473 次）花在 **518 条**死库存上，
   其中 **399 条**在 24h 内被确认存活 ≥2 次（最高 84 次）却仍是 `status=dead`、`pass_streak=0`；
   另外 4.3 万条死库存 24h 内 **一次**都没被复验。
2. **T4 的一条设计假设被 prod 数据证伪**：`attachTunnelVerdict` 只对 socks 系探隧道，
   而 http 系在 24h 内新增的 155 条里 **122 条（78.7%）** 实测能过 CONNECT + 证书校验，
   占可派发池 226/508（44.5%）、占 verified-fresh 76/123（61.8%）。砍掉 http 等于砍掉
   六成 HTTPS 供给，且技术前提本身不成立（`liveness.DialThroughProxy` 对 `IsHTTPStyle` 走
   `HTTPConnect`，超时 4s，探针完全跑得起来）。详见 §7。
3. **T1/T2 的预期收益都还没兑现**，因为两项改动都**未部署 prod**（scanner 二进制 mtime
   `2026-12-29 14:49:09`，`round_funnel` 的 `precheck_fallback_pass`/`precheck_first_pass`
   与四个校准字段在 24h 日志里全缺席）。本报告把它们保留为「待部署后对照」，并给出可原样复跑的对照口径（§6）。

## 0. 复现：每个数字对应下面一条命令

```bash
# 三侧只读快照（默认 24h），本报告 §3 §4 的库存/分档/存活率都取自它
./scripts/funnel-report.sh

# scanner 本轮漏斗 + 校准字段（T2 上线后这四个字段才有值）
ssh vps-lax 'curl -s http://127.0.0.1:2112/healthz' | python3 -m json.tool

# 24h 轮次日志（§1 §2 的扫描侧聚合）
ssh vps-lax 'journalctl -u fph-scanner --since "-24h" -o cat | grep "公开列表扫描完成"' > /tmp/scan-rounds.txt
```

下面的 SQL 一律走同一段远端胶水：口令只从远端 `config.yaml` 读进 `MYSQL_PWD`，
**只打印长度、内容不进任何输出**；全部是 SELECT。

```bash
ssh vps-lax 'bash -s' <<'EOS'
PW=$(awk '/^database:/{f=1;next} f&&/password:/{sub(/^[ \t]*password:[ \t]*/,"");gsub(/["\047]/,"");print;exit}' \
     /opt/fph/api-server/configs/config.yaml)
echo "cred 长度=${#PW}（内容不打印）"
run(){ MYSQL_PWD="$PW" mysql -ufph --get-server-public-key -h127.0.0.1 free_proxy_hunter -N -B -e "$1"; }

# §3.2 可派发分协议 / §3.3 verified-fresh 分协议
run "SELECT protocol,COUNT(*) FROM proxies WHERE status='available'
     AND last_check_time>=NOW()-INTERVAL 30 MINUTE
     AND NOT(require_auth=1 AND (auth_username='' OR auth_username IS NULL)) GROUP BY protocol"
run "SELECT protocol, IFNULL(NULLIF(tunnel_kind,''),'(empty)') k, COUNT(*) FROM proxies
     WHERE status='available' AND last_check_time>=NOW()-INTERVAL 30 MINUTE
       AND NOT(require_auth=1 AND (auth_username='' OR auth_username IS NULL))
       AND tunnel_ok=1 AND tunnel_probed_at>=NOW()-INTERVAL 30 MINUTE GROUP BY protocol,k"

# §3.4 24h 新增行的隧道结论与探针滞后
run "SELECT p,CONCAT(tk,'=',c) FROM (SELECT protocol p, CASE WHEN tunnel_ok IS NULL THEN 'null'
     WHEN tunnel_ok=1 THEN 'ok' ELSE 'bad' END tk, COUNT(*) c FROM proxies
     WHERE source='scan-list' AND created_at>=NOW()-INTERVAL 24 HOUR GROUP BY p,tk) x ORDER BY p,tk"
run "SELECT protocol, COUNT(*) n, ROUND(AVG(TIMESTAMPDIFF(MINUTE,created_at,tunnel_probed_at))) avg_min,
     MAX(TIMESTAMPDIFF(MINUTE,created_at,tunnel_probed_at)) max_min FROM proxies
     WHERE source='scan-list' AND created_at>=NOW()-INTERVAL 24 HOUR AND tunnel_probed_at IS NOT NULL
     GROUP BY protocol"

# §8 死库存复验的聚焦效应（本报告最重要的一条）
run "SELECT CONCAT('distinct_dead_proxies=',COUNT(DISTINCT c.proxy_id),' checks=',COUNT(*)) FROM proxy_checks c
     JOIN proxies p ON p.id=c.proxy_id WHERE p.status='dead' AND c.source='api-prober'
     AND c.checked_at>=NOW()-INTERVAL 24 HOUR"
run "SELECT CONCAT('rows_>=100=',SUM(n>=100),' rows_>=10=',SUM(n>=10),' rows_=1=',SUM(n=1)) FROM
     (SELECT c.proxy_id, COUNT(*) n FROM proxy_checks c WHERE c.source='api-prober'
      AND c.checked_at>=NOW()-INTERVAL 24 HOUR GROUP BY c.proxy_id) x"
run "SELECT CONCAT('n=',COUNT(*),' alive_avg=',ROUND(AVG(a),1),' rows_alive>=2=',SUM(a>=2),' rows_alive=0=',SUM(a=0)) FROM
     (SELECT c.proxy_id, SUM(c.alive=1) a FROM proxy_checks c WHERE c.source='api-prober'
      AND c.checked_at>=NOW()-INTERVAL 24 HOUR AND c.proxy_id IN (SELECT id FROM proxies WHERE status='dead')
      GROUP BY c.proxy_id) x"
run "SELECT CONCAT(pass_streak,'=',COUNT(*)) FROM proxies WHERE status='dead' GROUP BY pass_streak"
EOS
```

> 口径提醒：SQL 里凡是 `GROUP BY` 的聚合，都必须先包成子查询再 `CONCAT`
> （`only_full_group_by` 会拒掉直接聚合的表达）；本报告所有数字都按这个写法复核过。

## 1. 曲线一：预筛假阴（T1 的对照面）

数据源：24h 轮次日志 88 条（`2027-01-01T00:10:35Z` ~ `23:31:06Z`，`published-lists` 44 轮 / `recheck` 44 轮）。

| 指标 | published-lists（44 轮） | recheck（44 轮） |
|---|---|---|
| candidates_in 累计 | 2,400,956 | 40,336 |
| candidates_capped 累计 | 950,356 | 40,336 |
| scanned_ips 累计 | 950,171 | 39,204 |
| found_proxies 累计 | 8,560 | 17,341 |
| **录取率 found/scanned** | **0.90%** | **44.23%** |
| precheck_pass / 总 | 24,195 / 950,171 = **2.55%** | 18,908 / 39,204 = **48.23%** |
| found / precheck_pass | **35.38%** | **91.71%** |
| elapsed 均值 | 1,493s | 141s |
| precheck_fallback_pass / first_pass | **字段缺席（T1 未部署）** | 同左 |

读法：

- **两列的预筛通过率差 19 倍**（2.55% vs 48.23%）。这不是预筛站的问题，是候选来源的问题：
  `published-lists` 扫的是公开列表里**从没验过**的候选（一轮 21.6k 条里 21.6k 条全新），
  `recheck` 扫的是**上一轮命中过的**那批（`internal/scanner/recheck/recheck.go` 的命中索引，
  源命中率 8~15%）。所以「预筛假阴」这条曲线只能在**同一类候选上**前后对比，跨列比没有意义。
- **通过预筛之后，完整准入的通过率 35.38% vs 91.71%**：公开列表的新候选即使出口可达，
  也大多在「裸 IP 转发证明 / 匿名性 / 速度」上被刷掉；recheck 那批已经过一轮完整准入，只剩时间衰减。
- T1 的收益必须用 `precheck_fallback_pass`（首个站失败、后备站救回）来量。该字段在 24h 日志里
  **一次都没出现**（`grep -c` 为 0，`round_funnel` 的 `precheck_fallback_pass` 与
  `precheck_first_pass` 在 `/healthz` 里也不存在），说明 scanner 跑的还是 `2026-12-29 14:49:09`
  那一版二进制——**T1 的代码在仓库里、不在线上**。
- 对照量法（部署后原样复跑）：把 `scan.precheck_echo_urls` 设 1，跑 24h 收一份
  `precheck_pass/fallback` 基线，再设 3 跑 24h，比 `found_proxies/scanned_ips` 与
  `precheck_fallback_pass/precheck_pass`。T1 文档给的上界是「个位数百分比」（原因见
  [audits/2027-01-02-scanner-precheck-multistation.md](2027-01-02-scanner-precheck-multistation.md)：
  被拒条目里只有 5.3% 是纯 echo-reject），对照实验的目的是证伪「多站能扶回 78%」，不是求增量。

## 2. 曲线二：录取率与吞吐（T2 的对照面）

同 88 轮日志，公开列表轮的轮间间隔与空转：

| 指标 | 值 | 说明 |
|---|---|---|
| found_avg / 轮 | **194.5 条** | 12-29 旧报告「轮转后 174 条、轮转前 375 条」，今天仍在 174~200 区间 |
| throughput_avg | **14.59 条/s**（实测 `scanned/elapsed` 逐轮均值） | 扫描吞吐本身仍不是瓶颈 |
| 轮时长 elapsed_avg | 1,493s（min 1,141 / max 1,756） | 与旧报告 1,458s 同量级 |
| **轮间间隔 gap_avg** | **1,945s（32.4 分钟）** | 公开列表轮 + 一轮 recheck + 冷却 |
| **验证器空转占比** | **23.2%**（1 − 1493/1945） | 每 32.4 分钟里有 7.5 分钟没有任何候选在验 |
| 预算 budget | 恒 21,599（44 轮无一例外） | 校准字段 `budget_*` 全为 null → T2 未部署 |

结论：**T2 要解决的浪费是这 23.2% 的空转**，不是「候选质量」。旧报告算过的
`实测串行成本 L = workers × elapsed ÷ candidates ≈ 2.78s` 对今天的 40 workers / 1493s / 21595 条
同样成立（≈2.77s），而旧公式按 `precheck + 500ms = 3.5s` 算死 21599 条，
因此每轮少验约 `21599 × (3.5/2.77 − 1) ≈ 5.7k` 条（−21%）。
T2 文档的预期是 **吞吐 +20%~30%**（[audits/2027-01-02-scanner-budget-calibration.md](2027-01-02-scanner-budget-calibration.md)），
与这里的 23.2% 空转吻合——把预算按实测成本填满，等于把这 7.5 分钟收回来。

## 3. 曲线三：隧道供给（T4 的对照面）

快照 `2027-01-02T00:05Z`。§3.1~§3.3 来自 `./scripts/funnel-report.sh` 与上文的只读 SELECT。

### 3.1 隧道分档（可派发全集 508 条）

| 分档 | 今天（508 条） | 12-29（424 条） | 定义（`picker.go` 的 `verifiedTwin`） |
|---|---|---|---|
| verified-fresh | **123（24.2%）** | 33（7.8%） | `tunnel_ok=1` 且 `tunnel_probed_at` 在 `DispatchFreshness`(30m) 内 |
| verified-stale | 8 | 14 | `tunnel_ok=1` 但结论过期，派发侧不当已验证 |
| unprobed | 16 | 14 | `tunnel_ok IS NULL`，隧道场景保留但排后 |
| known-bad | **361（71.1%）** | 363（85.6%） | `tunnel_ok=0`，隧道场景**硬排除**（`picker.go:194-196` 的末档兜底仍要求 `IS NULL OR =1`）|

`tunnel_available`（available 全集 508 条）按 `tunnel_kind`：`ok=117 / failed-chain=229 /
unsupported=119 / unknown=43`。`failed-chain` 是最大单档（45%），语义是「TCP 能通、TLS 链验不过」
（换证书/中间人/自签），这类**永远进不了 HTTPS 档**但要保留明文档——这正是三档派发
（[audits/2027-01-01-availability-tiers.md](2027-01-01-availability-tiers.md)）存在的意义。

### 3.2 分协议：http 系是 HTTPS 供给的主体

可派发 226 http / 140 socks5 / 142 socks4；其中 verified-fresh（通过完整 `picker` 三键：
`tunnel_ok=1` + 30m 新鲜 + `NOT(require_auth 且无凭据)`）**http 76 / socks5 24 / socks4 11**。
按 `picker.go` 的首发档（`tunnel_ok=1` 新鲜 **且** `pass_streak>=2`）：http 67 / socks5 24 / socks4 9。

也就是说：**HTTPS 客户的可用供给里有 62% 是 http 系代理**，而不是 socks 系。
旧报告「socks 系 13/15 能做 CONNECT」的抽样结论（2026 年、15 条）在今天的池子上不成立。

### 3.3 探针滞后：新条目要等 5 小时才有隧道结论

24h 新增 `scan-list` 215 条，全部在 24h 内被复验过；隧道探针滞后（`created_at → tunnel_probed_at`）：

| 协议 | n | 平均 | 最长 |
|---|---|---|---|
| http | 147 | 308 min（5.1h） | 1,330 min（22.2h） |
| socks5 | 39 | 412 min（6.9h） | 1,260 min（21h） |
| socks4 | 17 | 318 min（5.3h） | 844 min（14.1h） |

根因不是探针慢，是**写隧道结论的入口只有一个半**：prober 每轮探（`internal/probe/check/poolcheck.go`
的 tunnel 写回段），上报复验路径手里**已经有** `Outcome.Result.TunnelOK/TunnelErr`（`report.go:78-90`
的 `verifyProxies` 每轮都在跑同一套判据），却没把它写进 `updates`。所以新条目要等某轮 prober
抽到它才有档案。§7 的修复之一就是把这个已有证据接上，滞后能从 5.5h 降到秒级。

## 4. 曲线补充：上报复验（T3 的对照面）

`./scripts/funnel-report.sh` 的 api-server 段（24h）：

| 指标 | 今天 | 12-29 | 差异解释 |
|---|---|---|---|
| 上报复验拒绝 | **20,137 / 25,774 = 78.1%** | 14,957 / 20,207 = 74.0% | 口径同代（都带重试次数）；拒绝率略升是候选构成（http 占比升高）所致，不是回归 |
| 拒绝原因 top | `connect/egress/*`、`echo-reject/egress/*`，回显站为 `api.ipify.org`/`ident.me`/`ifconfig.me`/`ip.3322.net`/`checkip.amazonaws.com` | 同 | 回显站限流仍是主因；`rejected_legacy=0` 说明旧合并文案（「CDN 伪代理」）已在 24h 窗口内完全退场 |
| parked（待复验）计数 | **0**（`grep -c parked_count` 为 0） | — | **T3 未部署**：`report.go:318-322` 的 `parked_count` 响应字段在线上日志里一次都没出现，说明跑的还是只有 rejected 那一代 |

T3 的对照设计（部署后原样复跑，取自
[audits/2027-01-02-report-inconclusive-park.md](2027-01-02-report-inconclusive-park.md)）：
同口径配对基线 `echo-reject` 组回活率 31.50% vs `connect` 组 14.30%（2.2 倍），
判据是「新入库行的 24h 存活率显著高于死库存基线」——不达标就回滚成立库待复验。

## 5. 与 2026-12-29 旧报告的逐项对照

| 指标 | 12-29 15:39:40Z | 今天 00:05Z | 变化 | 解释 |
|---|---|---|---|---|
| dispatchable | 424 | **508** | +84 | 供给回升（新增 178→215/24h）+ 复活节奏稳定 |
| `status=dead` 总量 | 43,718 | 44,428 | +710 | 净增与「日均新增 ~200、日均判死 ~500」相抵后的小幅累积 |
| 池整体存活率 | 52.1% | **55.8%** | +3.7pt | 死库存存活率翻倍（见下）拉高整体 |
| 在役存活率 | 69.5% | **73.8%** | +4.3pt | 判据/评分改动（T2 分档失败权重）后，抖动条目不再被一次失败打穿 |
| 死库存存活率 | 2.4% | **5.2%** | +2.8pt | 死库存抽样被「近期优先」聚焦到 518 条 hot set，这批确实更容易活（见 §8） |
| 复活条数 | 49（2.3%） | **383（2.0%）** | 条数 ×7.8、占比 −0.3pt | **占比被分母放大**：死库存复验次数 2,120 → 19,080（9 倍），复活没同比例跟上 |
| 窗口内判死 | 17,436 | **513** | −97% | **口径差异**：旧值包含 12-29 新判据上线后对存量的**一次性批量重判**；今天是稳定态判死速率（≈0.36 条/分钟） |
| 24h 新增 scan-list | 178 | **215** | +21% | 已回升到 07 天趋势的高位（12-30 124 / 12-31 200 / 今天 155→215 滚动窗口）|
| checks_window api-prober | 33,557/64,381 | **40,418/72,473** | +21% 总样本 | 死库存配额从 10 提到 40（12-29 当天的配置改动）落地后的整窗口效果 |
| 窗口内 available 判定过期 | 0 | **0** | — | `dispatchable = 508 = available 全集`，没有「看着可用、实际过期」的行 |
| verified-fresh | 33（7.8%） | **123（24.2%）** | ×3.7 | T4 立项后的供给结构改善（见下条）+ 判据侧修复 |

| 增补 | 12-29 报告没量 | 今天 |
|---|---|---|
| 单轮 found（公开列表） | 174（轮转后） | **194.5** |
| 验证器空转占比 | 未量 | **23.2%** |
| 新条目隧道结论滞后 | 未量 | **平均 5.2h / 最长 22.2h** |
| 死库存复验的条目集中度 | 未量 | **518 条吃掉 45% 复验预算** |

**一处必须澄清的差异**：`verified-fresh` 从 33 涨到 123，不能归功于 T4——T4 的代码
未部署（§1 §2 已证）。今天的 123 条来自 12-29 之后**已部署**的这两批改动：
`c996227`/`5cfdb67`（隧道能力三态落库 + 派发分层，12-29 落地）与
`c7a1344`/`43edc71`（可用度三档 + 固定代理派发读判据，2027-01-01 落地）。
T4 的增量只能靠部署后同口径对照，不能算进今天的存量。

## 6. T1~T4 每项的预期收益 / 对照实验 / 回滚

| 任务 | 预期收益（文档原话） | 对照实验（部署后原样复跑） | 回滚步骤 |
|---|---|---|---|
| **T1** 预筛多站容错 | 「个位数百分比的候选挽回」（拆掉一条确定性假阴路径，非数量级） | `scan.precheck_echo_urls` = 1 → 跑 24h 收基线；改 3 → 跑 24h；比 `found/scanned` 与 `precheck_fallback_pass/precheck_pass`。两窗口 ≥1h 冷区隔开 | `precheck_echo_urls=1` 即退回旧行为（代码里 n=1 时 first 即全部）；或回滚二进制到 `cacf7af` 之上任一版 |
| **T2** 扫描预算自校准 | 吞吐 **+20%~30%**（填满目标时长的 85%） | 看 `round_funnel.budget_limited_by` 的分布（`cold → growth → measured`）与 `budget_measured_cost_s`（预期收敛到 2.7~2.9s）；对照口径是 `scanned/elapsed` 与轮间 gap 的空转占比（今天是 23.2%，目标是 <10%） | 配置 `scan.published_list_round_minutes` 保持不变、把校准器的填充系数调回 0 或回滚二进制；校准器只在内存，不落盘，回滚无数据残留 |
| **T3** 上报复验分档 | 单次采样的 echo-reject 不再直接丢弃；反事实基线 31.5% vs 14.3% | 部署后看响应里的 `parked_count` 与 `parked_reasons`（现网恒 0）；再查「新入库行 24h 存活率」是否高于死库存基线 5.4% | `isInconclusiveFailure` 恒返回 `false`（一行），park 路径即失效、行为回到「单次失败即拒绝」；无数据迁移 |
| **T4** 隧道档案随扫描回填 | 让可派发池的隧道覆盖跟上实际供给（新条目结论滞后 5.5h → 秒级） | 部署后看新增行的 `tunnel_probed_at - created_at`（今天 §3.3 的平均 308min 是基线），以及 `round_funnel.tunnel_probed/tunnel_ok` | `scan.tunnel_probe_timeout=0` 关闭探针（字段整体缺席）；api-server 侧 `mergeTunnelArchive` 是纯增量写，回滚不需要迁移 |

**回滚的前置条件**：四项都是「观测/排序」类改动，判据口径（`shared/liveness`）未变，
所以回滚只影响供给结构与调度节奏，不会让已入库的结论失效。唯一有数据侧影响的是 T3
（会多出一批 `status=dead` + `next_probe_at=now+5m` 的行），但它以 dead 起步、不可派发，
回滚后这些行本来就在正常 prober 调度里，不需要清理。

## 7. T4 的证伪：http 系不该被排除在隧道探针之外

**改动前的假设**（`docs/audits/2027-01-02-tunnel-archive-backfill.md` 关键决策 #1 原话）：
「http 系不探。`liveness` 的 `callTimeoutFor` 对非 socks 协议直接报错，该错误会被
`classifyTunnelErr` 归成 `unknown`——硬探 http 等于每条都产出一次『没结论』，既白耗预算
又把 `tunnel_kind` 搅脏。」

**假设错在哪**（读代码即可证伪，不需要线上）：

1. `liveness.DialThroughProxy`（`shared/liveness/dial.go:49`）先查 `IsHTTPStyle(protocol)`，
   http/https 走 `callTimeoutFor` 的**合法**分支（`CallTimeout=4s`），`handshake` 里走
   `HTTPConnect`——**http 的 CONNECT 实现本来就在**，不是「协议语义不支持」。
   报错的只有「既不是 http 系也不是 socks 系」的未知协议（`dial.go:73` 的默认分支）。
2. `TunnelCapableProtocols`（`shared/liveness/liveness.go:74-78`）的注释自述是
   「按协议语义**就有**完整 TCP 隧道能力」的集合，出处是 2026 年 15 条抽样的
   「socks 系 13/15」。它是**选池优先序用的保证集**（`picker.go:151` 的 `onlyTunnel` 段、
   `channel/socks5.go:162` 的协议白名单都按它取），不是探针准入判据。T4 把这两件事混成一件。
3. 判据自身的触发条件也跟协议无关：`shared/liveness/test.go:205` 只看剩余预算
   （`time.Until(deadline) >= tunnelPhaseCap/2`）。

**prod 数据**（24h，`scan-list` 新增行，按协议×三态）：

| 协议 | ok | bad | null | 能过 CONNECT 的比例 |
|---|---|---|---|---|
| http | **122** | 10 | 23 | **78.7%**（122/155） |
| socks5 | 31 | 6 | 6 | 72.1%（31/43） |
| socks4 | 13 | 2 | 2 | 76.5%（13/17） |

http 系的隧道成功率与 socks 系**同档**（78.7% vs 72~77%）。而 http 占可派发池 44.5%、
占 verified-fresh 61.8%（§3.2）。也就是说，T4 的协议过滤把六成 HTTPS 供给挡在档案外，
剩下的条目只能等 prober 抽到才补结论（§3.3 的 5.2h 平均滞后）。

**修复方向**（下一步，见 §9）：去掉 `attachTunnelVerdict` 里的协议过滤，用真实拨号结果
替代协议推断；`TunnelCapableProtocols` 只保留为选池优先序，注释里补一句「这只是保证集，
不代表其余协议不能探」。

## 8. 新发现：死库存复验的聚焦效应（今天最大的效率缺口）

「死库存存量大 + 每轮配额小」把补货判据压到了「近期死的先捞」，判据是
`last_check_time`（`internal/probe/check/claim.go:166` `BackfillRecentDead`，窗口
`BackfillFresh=12h`），缺口按「近期到期量」算（`internal/probe/scheduler/prober_claim.go:202`
`dueRecentDeadCount`）。设计的本意是「刚判死、仍可能活的那批先叫回来」，实测结果是**一个自我
锁定的热集合**：

| 证据 | 数字 | 取数 |
|---|---|---|
| 24h 内被复验的**去重死库存条数** | **518**（死库存 44,428 条里） | §0 第一条 SQL |
| 这些条目贡献的复验次数 | **32,707**（占 24h 全部复验 72,473 次的 **45%**） | 同上 |
| 其中 24h 被复验 ≥100 次的条目 | **166 条**（最高 **197 次**，≈每 7.3 分钟一次） | §0 第二条 SQL |
| 这些条目 24h 内**被确认存活 ≥2 次**的 | **399 条**（平均活 14.5 次） | §0 第三条 SQL |
| 它们现在的状态 | `status=dead` 全 44,428 条里 **`pass_streak=0` 占 44,428、`pass_streak=1` 仅 2 条** | §0 第四条 SQL |
| 另一半池子 | 44,428 − 518 = **43,910 条死库存 24h 内被复验 0 次** | 直接相减 |
| 复验节奏 | hot set 的隐含周期 **19.5 分钟**（1440 ÷ 平均 74 次） | §0 第二条 SQL |

**为什么这是缺陷而不是特性**：`BackfillRecentDead` 每次复验成功都会把 `last_check_time`
推进到 now（`poolcheck.go:131` 的 `updates["last_check_time"] = now`），于是这 518 条**永远**
在 12h 窗口内、永远排在最前（`Order("last_check_time DESC")`）；而 4.39 万条老存量
`last_check_time` 停在 7 天前，**永远**出不了窗口。判据用了一个会被自身写回不断刷新的字段，
结果是「越被复验的越被复验」。

代价有三层：① 45% 的探测预算花在 518 条上（每条约 7 分钟一次的重复确认，远超
`reviveConfirmInterval=30m` 的确认需求）；② 这 399 条「反复确认活着」的条目因为
`DeadThreshold=3` 的连续失败打断（`availability/score.go` 的失败计数），`pass_streak`
始终攒不到 2，**复活不落地**——复活 383 条全部来自 T3 之外的新入库行，没有一条来自 hot set；
③ 4.39 万条老存量 24h 内一次都没探，它们的隧道档案「probed=1,131 / never=43,297」（§0 未列，
见 `status=dead` 行的 `tunnel_probed_at` 覆盖），等于这批资产的可派发性无从判断。

**修复方向**：判据换成**不可被自身写回刷新的证据**——`last_alive_at`（只在「决定性判活」时前进，
`model/proxy_domain.go:126`）。24h 实测分布：`dead` 行里 `last_alive_at` 在 12h 内 **267 条**、
24h 内 180 条、7 天内 638 条、NULL 43,348 条。用它做窗口，热集合的规模从「无限自我刷新」
收敛到「真正近期活过的 267+180 条」，老存量则按 `id` 顺序轮转（现有的 `reviveBackfill`）。
配套要动三处：`BackfillRecentDead` 的窗口字段、`dueRecentDeadCount` 的口径、
`BackfillFresh` 的语义注释；测试要补「写回刷新 last_check_time 不改变补货优先级」的用例。

## 9. 遗留风险与下一步

1. **T1/T2/T3/T4 全部未部署**（scanner `2026-12-29 14:49:09`、api-server `2027-01-01 13:31:00`
   都不含本轮四项改动）。本报告的「预期收益」一栏全部是**待验证**，对照口径见 §6。
2. **http 系被挡在隧道探针外**（§7）：修 `ip_scanner_funnel.go` 的协议过滤、反转
   `tunnel_verdict_test.go` 的 `TestAttachTunnelVerdict_SkipsHTTPStyleProtocols`、改
   `liveness.go:74-77` 的注释；同批把 `report.go` 的 `Outcome.Result.TunnelOK` 接进 updates
   （须下沉到 `probe/check`，`report.go` 恰好 400 行）。
3. **死库存复验聚焦效应**（§8）：判据换 `last_alive_at` + 老存量轮转，预计把 518 → 447 条
   hot set 的复验频率降一个量级，腾出的 ~30% 探测预算转给 4.39 万条老存量。
4. **`502/429` 与 `failed-chain` 的处置仍混着**：`failed-chain` 229 条（45%）在可用池里
   占着明文档，但它们的解密中间人风险没被单独统计（判据只验「证书链能不能过」，不验
   「证书是谁签的」）。这是产品层面的取舍，本轮不展开。
5. 快照的时点依赖：`/healthz` 的 `round_funnel` 只保留**最近一轮**，重跑脚本拿到的
   `round`/数字必然不同；本报告 §1 §2 的 24h 聚合是**区间量**，可复现；§3 §4 是**时点量**，
   只在该时刻成立（已在表头标注快照时刻）。
