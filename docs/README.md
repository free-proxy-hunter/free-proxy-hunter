# docs 索引

跨仓库架构与运维文档的唯一入口。新增文档按类别落 `docs/<类别>/`（plans / audits /
design / ops / guides / notes / archive），**不要平铺在 `docs/` 根**；每篇在这里
补一行索引。被取代的旧文档移入 `docs/archive/` 并保留索引条目。

## 规则与架构（长期有效，不要随实现漂移）

- [ARCHITECTURE.md](ARCHITECTURE.md) — 仓库规则（模块边界、门禁、判据唯一性等，机器可执行版是 `scripts/arch-check.sh`）。
- [ARCHITECTURE-MAP.md](ARCHITECTURE-MAP.md) — 逐模块落位图与归属表（每个新包必须在这里登记）。
- [SCALING.md](SCALING.md) — 单文件 400 行 / 单包 15 文件 / 单仓库 15 万行的规模约束与拆分流程。
- [adr/](adr/) — 架构决策记录（编号递增，含 `0006-process-supervision-one-way.md` 等）。
- [superpowers/](superpowers/) — 工作流技能包说明（非产品代码）。

## 部署与运维

- [vps-deployment.md](vps-deployment.md) — prod 部署形态与红线（含 aigchub-001 全量拆除记录）。
- [distributed-scanning.md](distributed-scanning.md) — 三节点分片扫描、`--cidr-tasks`/`--shard` 与节点接入。
- [scanner-ops-runbook.md](scanner-ops-runbook.md) — scanner 日常运维手册（启停、巡检、排障）。

## 判据与供给（本仓库最容易被误解的两条链路）

- [liveness-architecture.md](liveness-architecture.md) — 判据下沉 `shared/liveness` 的结构与「禁止第二套判据」门禁。
- [proxy-pool-supply-vs-verification.md](proxy-pool-supply-vs-verification.md) — 「池里无效 IP 多」到底是验证停了还是供给停了。

## scanner 评估与请求层

- [scanner-fingerprint-vs-throughput.md](scanner-fingerprint-vs-throughput.md) — 指纹 vs 吞吐的取舍结论与三个重开条件。
- [scanner-inventory.md](scanner-inventory.md) — scanner 现状盘点（代码量、开销、实测数字）。
- [scanner-rust-assessment.md](scanner-rust-assessment.md) — 重写为 Rust 的成本收益测算与推荐结论。
- [scanner-request-layer-inventory.md](scanner-request-layer-inventory.md) — 请求层盘点与可替换性分级。
- [scanner-rci-request-layer.md](scanner-rci-request-layer.md) — RCI（rust-curl-impersonate）落地形态与 `scan.download_backend` 开关。
- [scanner-rci-verification.md](scanner-rci-verification.md) — RCI Go 绑定的本机验证报告。
- [scanner-refactor-plan.md](scanner-refactor-plan.md) — 代码治理重构计划（进行中的长期项）。

## ops（按日期的实测与巡检记录）

- [ops/2026-12-29-funnel-24h.md](ops/2026-12-29-funnel-24h.md) — 漏斗 24 小时实测（scanner round_funnel / prober 存活与复活 / 上报复验 / 可派发与隧道分档），含每条数字的复现命令与瓶颈排序。
- [ops/2026-12-30-pool-effectiveness-audit.md](ops/2026-12-30-pool-effectiveness-audit.md) — 代理池有效性审计：442 条 available 三通道全量实测（84.8% 明文可用 / 12.7% HTTPS 可用 / 6.3% 真无效），首轮判死 70% 是抖动、现有判据 precision 80.6%。
- [audits/2026-12-31-prod-pool-sample-effectiveness.md](audits/2026-12-31-prod-pool-sample-effectiveness.md) — prod 池抽样有效率（131 条分层抽样，两轮收敛 73.3% / 单次 51.1% / 活样本隧道率 22.9%），含与 12-30 全量审计的口径差异与 protocol 映射坑。
- [audits/2027-01-01-liveness-error-baseline.md](audits/2027-01-01-liveness-error-baseline.md) — 探活错误率基线（单次判死误杀 45.0% / 3 轮收敛 24.6% / 判活可靠性 84.6%）、Inconclusive 标签混用导致 26.6% 失败被漏记、死库存 24h 只捞 1.2%，含付费可用度阈值（L2 稳定档仅 40 条）与只读复跑脚本。
- [audits/2027-01-01-liveness-verdict-repair.md](audits/2027-01-01-liveness-verdict-repair.md) — 判据口径修复与同批样本重测：判死误杀 33.4%→30.0%（-3.4pt）、兼顾填补 62 条「真死被漏记」；含 ip-api 免费额度实测（第 7 次请求即 429）、判死阈值扫描反例（K=4 反而更差）、socks4 空 userid 死锁的现场 A/B 证伪（60 条差异 0），并明列 5 条被否假设。
- [audits/2027-01-01-availability-tiers.md](audits/2027-01-01-availability-tiers.md) — 付费可用度分层（plain/stable/tunnel 三档 + 逐级派发）：HTTPS 客户首发命中隧道可用从 15.2%→100%、明文首发 75.3%→84.7%；含 prod 553 条重算、档位×tunnel_kind 交叉验证、补货与选池刻意不同口径的原因，以及「网关无请求级失败表」这一关联指标缺口说明。
- [audits/2027-01-02-scanner-precheck-multistation.md](audits/2027-01-02-scanner-precheck-multistation.md) — 扫描器预筛多站容错落地（T1）：预筛由「只打 1 站」改为「并行 n 站共用一个预算、先到先得」，默认 3/上限 5，新增 round_funnel 的 precheck_fallback_pass 与 precheck_first_pass；含口径修正（被拒条目里只有 5.3% 是纯 echo-reject，期望收益是个位数百分比而非数量级）与 7 个单测证据。
- [audits/2027-01-02-scanner-budget-calibration.md](audits/2027-01-02-scanner-budget-calibration.md) — 扫描预算自校准（T2）：把按理论成本算死的 21599 改成按上一轮实测吞吐填满目标时长（0.85 填充 / 单轮 ×1.5 放大上限 / 供给保护 / 收敛死区 / 200 下限），冷启动严格回落旧公式；含 prod 实测串行成本 2.78s vs 理论 3.5s 的算账、round_funnel 四个校准字段与 6 条口径陷阱。
- [audits/2027-01-02-t6-liveness-rules-e2e.md](audits/2027-01-02-t6-liveness-rules-e2e.md) — T6 规则落地端到端回归（同批 492 条 / 21 万观测）：首发成功率决策 92.9%→97.1%、评估 91.2%→94.4%，判活率与误杀率不变；含顺序表 + leave-one-out + 反事实（echo-reject 计判死则判死 +144%）三重归因、T2/T3 为何为 0 的三重根因，以及「档位段已在窗口期上线故不入表」等 6 条口径局限与一条命令复现。
- [audits/2027-01-02-report-inconclusive-park.md](audits/2027-01-02-report-inconclusive-park.md) — 上报复验按重试次数分档（T3）：attempts=1 的 echo-reject 改为入库待复验（新行 dead 起步 + `next_probe_at=now+5m`，5m<ClaimLease 8m 保证入库即到期可领；排序必须用 `ClaimOrderRecent` 否则被 4.4 万条积压埋掉），connect/tunnel 仍拒绝；含反事实配对基线（echo 组 31.5% 回活 vs connect 组 14.3%）、现网 54 条只读复验仅 1 条可用、5.4% 基线无出处的口径说明。
- [audits/2027-01-02-tunnel-archive-backfill.md](audits/2027-01-02-tunnel-archive-backfill.md) — 隧道档案随扫描上报回填（T4）：scanner 准入通过后顺手跑 `shared/liveness.ProbeTunnel`（默认 4s、`<=0` 关），上报体加三态 `tunnel_ok/tunnel_error/tunnel_kind`；api-server 按「只收本轮实测 / 30 分钟窗口内不覆盖 / unknown 永不写成 false」合并，漏斗增 `tunnel_probed`/`tunnel_ok` 轮内差值；含 8+3+4+1 条单测证据、400 行门禁下的接线位置，以及**「http 系不探」假设已被 prod 证伪**（24h 新增 http 78.7% 能过 CONNECT，详见 `2027-01-02-scanner-funnel-baseline.md` §7）。
- [audits/2027-01-02-scanner-funnel-baseline.md](audits/2027-01-02-scanner-funnel-baseline.md) — 扫描器端到端基线与 T1~T4 期望值（T5）：预筛通过率 2.55%、公开列表录取率 0.90%、验证器空转 23.2%、隧道 verified-fresh 33→123、24h 新增 http 78.7% 能过 CONNECT（证伪 T4 的「http 不探」）、死库存 518 条吃掉 45% 复验预算的聚焦效应（`last_check_time` 被自身写回刷新），含每条数字的取数命令/窗口、与 12-29 旧报告的逐项差异解释、四项改动的对照实验与回滚。
- [audits/2027-01-02-prod-deploy-t1t2t3t4t7.md](audits/2027-01-02-prod-deploy-t1t2t3t4t7.md) — prod 部署与持续观察（T1/T2/T3/T4/T7 七项改动上 vps-lax）：部署时间线、11 项指标前后对照（预筛通过率 2.55%→6.46~7.26%、录取率 0.90%→2.3~3.8%、死库存集中度 37.41%→20.03%、单条最高复验 223→36 次、触达 443→1091 条、`verified-fresh` 123→151~166）、`precheck_echo_urls` A/B（多站价值在救回第一站失败的候选）、回滚锚点与判据，另含本次查出并修掉的「`tunnel_probed_at` 早于 `created_at` 13 行」缺陷（`12c7eca`）。
- [audits/2027-01-02-tunnel-probe-protocol-and-dead-backfill-fix.md](audits/2027-01-02-tunnel-probe-protocol-and-dead-backfill-fix.md) — 两处修复（T7）：删掉隧道探针的协议预筛（http 系同等探测，依据换成真实拨号结果）、死库存补货窗口从 `last_check_time` 换成 `last_alive_at`（三处同口径 + NULL 组仍按 `last_check_time` 以免 park 行被积压埋掉），含反转/新增回归用例、全量测试与门禁证据、部署后对照口径与回滚。
- [audits/2027-01-01-liveness-overall-report.md](audits/2027-01-01-liveness-overall-report.md) — 探活优化总报告（T1~T4 汇总）：单次判死误杀 45.0 个百分点 → 30.0、网关端到端首发 0/20 → 59/70（84.3 个百分点），含误判率对比总表、四处固定代理缺陷（真因是「判据早就知道，消费侧没问」）、复现与回滚命令，以及决定能否封装付费产品的 5 条已知限制。

## plans（按日期的部署/改动计划与结果）

- [plans/2027-01-01-t4-tier-deploy.md](plans/2027-01-01-t4-tier-deploy.md) — 档位派发 + 固定代理派发门上 prod：查出并修掉三处缺陷（`Pick` 无陈旧门 / `MarkResult` 从不写 `last_check_at` / **派发门槛没读判据的隧道结论**），网关端到端首发成功 0/20 → 59/70（84.3%），含回滚锚点 md5、旧口径结论作废的数据迁移步骤与触发条件。

## design 与 archive（按日期归档的设计、交付与历史验收记录）

- [design/2026-12-29-prod-acceptance-and-rollback.md](design/2026-12-29-prod-acceptance-and-rollback.md) — 2026-12-29 prod 验收与交付报告（指纹取舍 / 池质量 / 扫描吞吐 / vps-lax 节点）与回滚步骤。
- [design/2026-12-29-scanner-candidate-rotation.md](design/2026-12-29-scanner-candidate-rotation.md) — 候选轮转：每轮公开列表验不同候选（冷却 3h、状态持久化、重叠率验收）。
- [design/2026-12-29-dead-revive-pipeline.md](design/2026-12-29-dead-revive-pipeline.md) — 死库存复活链路：24h 兜底排期锁死、缺口按近期到期量算，线上 revive 从恒 0 到按轮兑现。
- [design/2026-12-29-tunnel-capability-tristate.md](design/2026-12-29-tunnel-capability-tristate.md) — 隧道能力三态（ok/unsupported/failed-chain/unknown）、`tunnel_kind`/`tunnel_probed_at` 字段与 `diag` 验收工具。
- [design/2026-12-30-liveness-budget-allocation.md](design/2026-12-30-liveness-budget-allocation.md) — 判据预算再分配：egress 不再借用 general 保底（`generalReserve=1s`）、正向与隧道兜底共享同一 deadline；含两处反证用例。
- [design/2026-12-30-echo-rate-limit.md](design/2026-12-30-echo-rate-limit.md) — 回显站限流治理：ipinfo.io 65% 非 2xx 导致每判定必撞，改为 9 站清单重排 + 轮转取站 + 10 分钟冷却（仅 echo-reject 触发）；含站点矩阵与反证结果。
- [design/2026-12-30-tunnel-dispatch-visibility.md](design/2026-12-30-tunnel-dispatch-visibility.md) — 隧道能力分级：四档落库口径（unknown 不写 tunnel_ok）、派发硬约束（HTTPS 目标永不用 tunnel_ok=0，NULL 保留）与统计页 `tunnel_kinds` 维度；含 prod 实测分布 75/505 可过隧道。
- [design/2026-12-30-invalid-proxy-reclaim.md](design/2026-12-30-invalid-proxy-reclaim.md) — 无效代理淘汰：inconclusive 不写死因（修 24,698 条污染）、`last_alive_at` 与退休四档分层、场景分层的淘汰边界（明文 84.2% / HTTPS ~21%，61~110 条 ok 子集）；含 530 条全量实测基线与反证，以及 T6 部署后端到端验收（明文 83.3%、隧道 ok 69.3% 逐类无回归）。
- [design/2027-01-02-liveness-rule-complexity.md](design/2027-01-02-liveness-rule-complexity.md) — 探活规则复杂化（T1~T4）：回显形态校验（两站 IP 相等实测 100% 一致 → 否决该规则）、失败按 `error_kind` 六档权重、延迟四档评分进选池定序（含 keyset 游标必须与 ORDER BY 同构的漏行缺陷）、明文×`tunnel_kind` 一致性矩阵（failed-chain 5m / unknown 10m，死库存不套短周期）。
- [design/2027-01-02-t4-tunnel-archive-backfill.md](design/2027-01-02-t4-tunnel-archive-backfill.md) — 隧道档案回填设计（T4）：三态上报语义、30 分钟冲突窗口的取舍（与固定代理 2h 档位刻意不同口径）、`MergeScanTunnel` 规则表与「先读现值再 upsert」的必要性。
- [archive/2026-09-29-scan-launch-acceptance.md](archive/2026-09-29-scan-launch-acceptance.md) — 2026-09-29 上线验收标准（已被后续判据与节点形态取代，仅作历史基线）。
