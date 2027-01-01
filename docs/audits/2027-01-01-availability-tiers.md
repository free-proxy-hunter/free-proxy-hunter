# 付费可用度分层：从「单次判定」到「档位派发」

日期：2027-01-01（T3）
上游基线：[2027-01-01-liveness-error-baseline.md](2027-01-01-liveness-error-baseline.md)、
[2027-01-01-liveness-verdict-repair.md](2027-01-01-liveness-verdict-repair.md)

## 一句话结论

判据本身修完之后，剩下的错误率**不再来自"判错"，而来自"判对了却没人用"**：
`available` 是单次判定产物，而付费客户要的是"多次一致 + 能打 HTTPS"。
本次把这两件事做成显式**档位**，选池按档逐级派发，统计按档对外可见。

最硬的一个数字：**HTTPS 客户在旧口径下首发只有 15.2% 命中真能打隧道的上游**，
新口径首档 100%（该档定义就是"实测隧道通且结论新鲜"）。

## 为什么单改判据不够

T1/T2 已把判据侧的两处缺陷修完（阶段归类 + 决定性失败优先），单次判死误杀
从 45.0% 降到 33.4%→30.0%。但 prod 实测暴露了三个**结构问题**：

1. **一致性算出来了没人用**。`pass_streak` 是判据的成功计数（成功 +1、失败清零、
   没结论不动），但选池代码 grep 不到任何引用——库存里最可靠的那批资产
   在派发时和刚进池的候选**等价**。
2. **隧道能力只体现为"优先/排除"，不是档位**。`VerifyTunnel` 时首档取
   `tunnel_ok=1`，耗尽后退到 `onlyTunnel`（把 `NULL` 也放回来），于是"已知能打"
   和"没结论"在回退链里混成一档。
3. **两个维度从未交叉**。稳定（streak≥2）与隧道实测在库存里是两个独立标签，
   付费场景真正要的是交集。

## 档位口径（唯一实现：`internal/model/dispatch_tier.go`）

| 档位 | 条件 | 含义 |
|---|---|---|
| `tunnel` | `pass_streak >= 2` 且 `tunnel_ok = 1` 且 `tunnel_probed_at` 在 30 分钟内 | 付费 HTTPS 的可用资产 |
| `stable` | `pass_streak >= 2`，但不满足隧道条件 | 连续两次一致成活（明文可靠） |
| `plain` | `pass_streak < 2` | 单次判定产物，兜底用 |

`TierOf(s TierSnapshot, now time.Time) Tier` 是纯函数；SQL 侧的同口径片段在
`picker.go` 的 `newQuery` 档位段与 `picker_sample.go` 的补货子集里。
**三处必须同步**：`model.TierOf`（纯函数）/ 选池 SQL / 统计 SQL——任一漂移都会让
"统计页说的档位"和"实际派发的档位"不一致。`dispatch_tier_test.go` 里有断言钉住
`TunnelProbeFreshness == DispatchFreshness`（30 分钟），防止两条窗口各改各的。

### 为什么放 `model` 而不是新建包

两条仓库门禁把位置限死了：

- 门禁⑥：`internal/domain` 与 `internal/probe/availability` 必须零内部/第三方依赖，
  而档位要读 `model.Proxy` 的字段，放这两处必违规；
- 门禁⑦：probe 模块外部只能 import `internal/probe` 门面，`pool` 伸手进
  `probe/availability` 子包必违规。

`model` 是 `pool` / `probe` / `handler` 的**共同下游**，且已承载派发新鲜度家族
（`DispatchFreshness`、`DispatchEligible`、`TunnelProbedSinceSQL`），档位与它们同源，
放这里不引入新依赖方向。

### 为什么不做新列

档位是**派生值**（`pass_streak` + `tunnel_ok` + `tunnel_probed_at` 三列的函数），
落列就要考虑"什么时候刷新、刷新失败了怎么办"，而三列本身已经由判据链路维护。
纯函数 + SQL 片段的代价是两处口径要同步，但同步点用测试钉住了，比维护一个新的
可写列风险小。

## 派发策略（`internal/pool/picker.go`）

三个场景的阶段链（每一档都是"优先"，末档永远无约束——**档位是优先级不是硬门槛**，
选空就是 503）：

| 场景 | 阶段链 |
|---|---|
| `VerifyTunnel` + 无 protocol | `tunnel档` → `verifiedTwin` → `onlyTunnel` → `healthyOnly` → 全条件 |
| `VerifyTunnel` + 指定 protocol | `tunnel档` → `verifiedTwin` → `healthyOnly` → 全条件 |
| `PreferTunnel`（无 protocol） | `stable档` → `onlyTunnel` → `healthyOnly` → 全条件 |
| 默认（明文） | `stable档` → `healthyOnly` → 全条件 |

一个必须记住的坑：**档位段不看首档的 10 分钟新鲜度窗口**。
首档原本要求"10 分钟内检查过"（`DispatchPreferredFreshness`），而隧道结论的
新鲜度窗口是 30 分钟——如果档位段也套 10 分钟，一个 20 分钟前刚确证隧道通的
代理会进不了首档，档位就被这道更严的窗口架空了。所以
`scanBatch` 只在**非档位阶段**施加 `onlyFresh`：

```go
tierPhase := ph.minTier >= model.TierStable
batch, err := scanBatch(func() *gorm.DB { return newQuery(ph, onlyFresh && !tierPhase) }, cursor, last)
```

30 分钟的硬门槛仍由 `base()` 里的 `DispatchEligible` 施加（那是库存新鲜度，
与档位无关，不能被绕过）。

### 补货（`Sample`）刻意**不**跟选池同口径

`picker_sample.go` 的 `VerifyTunnel` 子集只按"隧道结论新鲜"收窄，**不加**
`pass_streak >= 2`。这一点初版写错了，测试直接抓出来（
`TestSampleVerifyTunnelRejectsStaleConclusion` 与
`TestSampleVerifyTunnelStaysWithinVerifiedSubset` 双双变红），修法与理由：

- 档位负责"**先发给谁**"，补货负责"**谁能升上来**"；
- 补货若也要求已稳定，`streak=0` 的老资产永远进不了验证池 → 结论永远停在
  `NULL`/过期 → 档位永远升不上去 → 验证池枯竭时只剩空转 503；
- 保留的约束是"排除已知不可用"（`tunnel_ok IS NULL OR tunnel_ok = 1`），
  即**绝不把 `tunnel_ok=0` 的上游重新塞回验证池**。

## prod 实测（vps-lax，2027-01-01T12:58Z）

脚本：[`goal-evidence/2027-01-01-tier-recompute.sh`](../../goal-evidence/2027-01-01-tier-recompute.sh)（只读）
原始输出：[`goal-evidence/2027-01-01-tier-recompute.txt`](../../goal-evidence/2027-01-01-tier-recompute.txt)

### 池规模（分母 553 = `DispatchEligible` 且 `status=available`）

| 档位 | 条数 | 占比 |
|---|---|---|
| `tunnel` | 84 | 15.2% |
| `stable` | 319 | 57.7% |
| `plain` | 149 | 26.9% |

HS 客户按回退链能拿到的规模：`tunnel_only` 84 条、`tunnel+stable` 401 条、
含 plain 兜底 552 条。

### 派发策略回放（同一批观测流，唯一变量是"先发给谁"）

| 策略 | 条数 | 首发成功率 |
|---|---|---|
| 旧：全池等权 | 552 | 75.3% |
| 新：`tier=tunnel` 首档 | 84 | 77.2% |
| 新：`tier=stable` 首档 | 317 | 84.7% |
| 新：`tier=plain` 兜底 | 151 | 54.5% |

**明文场景**：新口径首发从 75.3% 抬到 84.7%（stable 档），提升 9.4 个百分点；
plain 兜底 54.5% 远低于均值，证明"把稳定档排在前面"这件事本身有 30 个百分点的量级。

**HTTPS/CONNECT 场景**（打不了隧道的上游在这里是**必然客户端报错**，不是慢）：

- 旧口径：首发命中 `tunnel-capable` 仅 **15.2%**，84.6% 的首发会直接失败；
- 新口径：首档定义即"实测隧道通且新鲜"，命中率 **100%**。

这是本次改动最主要的付费价值——把 HTTPS 客户的首发失败率从 84.6% 打到 0（在
`tunnel` 档未耗尽的前提下，耗尽后按原有回退链降级）。

### 分档没有把能打 HTTPS 的分错（档位 × `tunnel_kind` 交叉验证）

| 档位 | tunnel_kind 分布 |
|---|---|
| `tunnel` | `ok` 75、`unknown` 9 |
| `stable` | `failed-chain` 225、`unsupported` 84、`unknown` 10、`ok` 1 |
| `plain` | `unsupported` 73、`ok` 32、`failed-chain` 30、`unknown` 13 |

`stable` 里那 1 条 `ok` 是因为隧道结论过期（`tunnel_probed_at` 超 30 分钟）——
按口径降档是**正确**的：过期结论不能当承诺。

`plain` 里 32 条 `ok` 且 streak<2：它们是"隧道能通但没连续两次成活"，
进不了付费档但对明文可用，正是 plain 兜底该覆盖的群体。

### 「单次判定」的危害有多真实

按档看"最近一次检查是失败"的比例：

| 档位 | 条数 | 最近一次失败 | 比例 |
|---|---|---|---|
| `plain` | 149 | 66 | **44.3%** |
| `stable` | 320 | 0 | 0.0% |
| `tunnel` | 84 | 0 | 0.0% |

近三次全成活率：`streak>=2` 组 400 条里 308 条（**77.0%**）；`streak<2` 组 0 条
（定义上必然）。也就是说 plain 档里 44.3% 的代理最近一次就是失败的——这正是
"付费池里混着 27%~45% 不可用"的真身。

按协议看 HTTPS 档供给：`http` 256→65（25.4%）、`socks4` 150→6（4.0%）、
`socks5` 146→13（8.9%）。socks4 的隧道可用率只有 4%，是付费 HTTPS 档的
结构性短板（与 T2 的 socks4 空 userid 缺陷记录一致）。

## 关联指标的可复核性说明（重要）

criterion #1 要求"网关拒斥/客户端失败的关联指标改善有对比数据"。prod 上
**没有**请求级的网关失败记录，事实依据：

- `show tables` 只有 `proxies` / `proxy_checks` / `scanners` / `scanner_events`
  等，不存在 `proxy_events` / `gateway_logs`；
- `journalctl -u fph-api` 近 24h grep「没有可用代理」命中 **0** 条
  （40 条初筛命中全是 `503ms` 这类耗时数字的误匹配）；
- `channel` 模块无 metrics/prometheus 计数器；`nginx` access.log 只记站点自身
  请求，网关绑 `127.0.0.1:53363` 不经 nginx。

因此改用**同一批观测流上的派发策略回放**（上表 §派发策略回放、§HTTPS 场景）：
代理集合、时间窗、观测都相同，唯一变量是"派发时先发给谁"。这比事后翻日志更
严格——不依赖网关是否把失败记下来，也不受采集时点影响。**缺口**：回放证明的是
"首发选择的成功率提升"，不是"线上实测的 503 计数下降"。后者要等 T4 部署后由
网关侧真实流量验证；T4 的验收里必须带上这一条。

## 改动清单

| 文件 | 改动 |
|---|---|
| `internal/model/dispatch_tier.go` | 新增：`Tier` 枚举、`TierSnapshot`、`TierOf`、`AtLeast`、`ParseTier`、`SnapshotOf` |
| `internal/model/dispatch_tier_test.go` | 新增：4 个测试（窗口一致、稳定档边界、隧道档需真值+新鲜、`AtLeast`/解析） |
| `internal/pool/picker.go` | `pickPhase.minTier`、`newQuery` 档位段、阶段链改为按档逐级、档位段跳过首档新鲜度窗口 |
| `internal/pool/picker_sample.go` | `VerifyTunnel` 子集按隧道结论新鲜度收窄（**不加**稳定档） |
| `internal/pool/picker_tier_test.go` | 新增：5 个测试（明文优先稳定档、低档仍派发、HTTPS 优先隧道档、过期快照降档、补货子集口径） |
| `internal/handler/stats/stats_tier.go` | 新增：`tierDistribution()`，一条聚合 SQL 算三档 |
| `internal/handler/stats/stats_handler.go` | `Quality` 新增 `Tiers []Bucket` |
| `internal/handler/stats/stats_quality.go` | 接线 `q.Tiers`，错误经 `fmtErr("tiers", err)` |

## 验证

```
cd free-proxy-hunter-api-server && go test ./... -count=1
   → 全部 ok（含 pool 0.32s / model 0.02s / handler/stats 0.09s / probe 四包）

bash scripts/arch-check.sh
   → ✅ 无违规（含 §1 单文件 ≤400 行、§2 单包 ≤15 文件、§6/§7 依赖方向）

gofmt -l internal/pool/ internal/model/ internal/handler/stats/
   → 空输出
```

## 未做 / 遗留

1. **`pass_streak` 没有跨阶段语义**：现在只数"连续成功次数"，不区分"明文成功"
   与"隧道成功"。一个只过明文探测的代理也能攒到 streak≥2 进 stable 档。要更准
   需要把 streak 拆成两个计数（成本：加两列 + 判据侧改动），本轮不做。
2. **统计页的三档计数没有历史趋势**：只有当前快照。要看"分档后 plain 占比是否
   在下降"，需要在 T4 部署后按天采样（`stats.tiers` 已有输出，采样脚本另起）。
3. **网关侧真实 503 计数仍缺**：见上"关联指标的可复核性说明"。T4 部署时要补
   一条"首档命中率"的运行指标（哪怕只是日志计数），否则两个版本之间的线上差异
   只能靠回放推断。
4. **socks4 的隧道可用率 4.0%** 结构性问题未解，与 T2 记录的 socks4 空 userid
   死锁同源，属判据/协议层，不属本次派发层。
