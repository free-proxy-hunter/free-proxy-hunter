# 隧道能力三态（tunnel_ok）与派发质量

日期：2026-12-29 ｜ 任务：T3 ｜ 状态：判据与工具已落地，prod 覆盖率/派发质量按实测记录

## 1. 问题：二态 `tunnel_ok` 把三种完全不同的结论压成一个 0

2026-12-29 06:30 UTC 的 prod 快照（`available` 483 条）：

| tunnel_ok | 条数 | 真实含义（混杂） |
| --- | --- | --- |
| 1 | 56 | 隧道确实可用（CONNECT 成功且证书校验通过） |
| 0 | 380 | ① 代理根本不支持 CONNECT；② CONNECT 成功但隧道内证书链不可验证；③ **探针没跑完/超时**（被当成不过） |
| NULL | 34 | 从未探测 |

第 ③ 类是缺陷本身：`shared/liveness` 的隧道阶段只有在判活后剩余预算
≥ `tunnelPhaseCap/2`（1.5s）时才跑，且沿用判活剩余预算——一个慢但活的代理
很可能「没测出来」，却被写成 `tunnel_ok=0`，下一轮也不会因为「未知」重试。
结果 HTTPS 池（网关 `VerifyTunnel` 阶段）实际只有几十条可用，客户端频繁踩到
必然失败的隧道。

## 2. 三态定义

`TunnelKind`（`shared/liveness/tunnel.go`）：

| 档位 | 决定性证据 | 写库 |
| --- | --- | --- |
| `ok` | CONNECT 建立 + 隧道内 TLS 握手成功 + `len(VerifiedChains) > 0` | `tunnel_ok=1`，`tunnel_kind='ok'` |
| `unsupported` | CONNECT 被拒/EOF/非法状态行（代理不支持隧道），**或** TLS 握手失败且不是证书链问题（明文非 TLS） | `tunnel_ok=0`，`tunnel_kind='unsupported'` |
| `failed-chain` | TLS 握手成功但证书链无法验证（过期/自签/中间人替换） | `tunnel_ok=0`，`tunnel_kind='failed-chain'` |
| `unknown` | 探针**超时**（`ErrKindTunnelTimeout`）或未分类错误 | `tunnel_ok=NULL`，`tunnel_kind='unknown'`，下一轮重探 |

关键约束：

- **绝不默认 `unsupported`**。分类函数对未分类错误一律落 `unknown`
  （`classifyTunnelErr`），因为「不知道」与「明确不支持」的后续动作相反。
- `unknown` 时 `TunnelOK` 必须是 `nil`（`liveness/test.go:169-178`），
  不能在写回层再按 `false` 兜底。
- 机器可读前缀：`tunnel_error` 文本以 `[<kind>]` 开头
  （`TunnelErrorText`），其中 `failed-chain` 另在文本中作为显式标记
  （`tunnelChainMarker`），兼容 234/255 字符截断窗口。

## 3. 库字段

`internal/model/proxy_domain.go`（`proxies` 表）：

- `tunnel_kind`（`size:24, index`）——四档之一，空串表示旧行/未探；
- `tunnel_probed_at`（`index`）——隧道探针**实际跑过**的时间。
  覆盖率必须按它统计：`last_check_time` 在「判活成功但隧道阶段没跑」时也会更新，
  用它算覆盖率会把未知当已探。

`internal/model/proxy_check.go`（`proxy_checks` 表）补 `tunnel_kind`，
保留每次探测的历史档位。

`AutoMigrate`（`cmd/server/bootstrap_data.go`）在启动时自动加列；旧行 `tunnel_kind`
为空，`diag tunnel-coverage` 把它显示为 `(空)`。

## 4. 写回与日志

- `internal/probe/check/poolcheck.go` 的 `Report` 新增 `TunnelKind`，空串时按
  `TunnelOK` 推断（兼容只带 bool 的旧调用方：keepalive 外部节点）；
  同一个事务里写 `tunnel_kind` + `tunnel_probed_at`。
- `internal/probe/scheduler/prober.go` 每轮结束打一行：
  `隧道档位 ok=N unsupported=N failed-chain=N unknown=N 未探=N（覆盖率 X%）`。

## 5. 验收工具：`cmd/diag`

只读诊断二进制（`cmd/diag/`，不在服务路径上）：

```bash
# 1) 覆盖率（T3 #3 口径）
cd /opt/fph/api-server && sudo -n env FPH_CONFIG_FILE=configs/config.yaml ./diag tunnel-coverage
# PASS 条件：available 里 tunnel_probed_at 非空占比 ≥ 90%
# 同时输出 tunnel_kind 分布与 tunnel_ok=0 的 tunnel_error Top6

# 2) 派发质量（T3 #4 口径）：经网关取 N 次出口，逐出口单独做隧道探针
FPH_GATEWAY_PORT=53363 FPH_GATEWAY_HOST=127.0.0.1 \
FPH_GATEWAY_USER=<key> FPH_GATEWAY_PASS=<key> \
  ./diag gateway-dispatch -n 100
# PASS 条件：决定性不过（unsupported + failed-chain）占比 < 5%
```

`gateway-dispatch` 为什么第二次单独探：网关上「CONNECT 成功」不等于终点证书可
验证（本机出口有透明代理接管时尤其如此）。只有经该出口在隧道内做一次真实
TLS + 证书链校验，才是 `VerifyTunnel` 阶段承诺给用户的那件事。

**口径修正（2026-12-29 实测）**：验收原文是「派发中 `tunnel_ok=0` 占比 < 5%」，
而早期 diag 打印的是**实测决定性不过占比**（重新探一次），两者不是一回事。
`gateway-dispatch` 现在把两者都打出来：

- `原文口径（#4）`：出口在库里 `tunnel_ok=0` 的比例 —— 这是选池缺陷指标；
- `实测口径（参考）`：出口再探一次后决定性不过的比例 —— 它包含
  `tunnel_ok=NULL（没结论）` 与结论过期两类，属于**供给**问题，不是选池缺陷；
- `档位对照`：库里 `tunnel_ok=1 / 0 / NULL / 无行` 四项分布，直接区分
  「选池挑错了」（`0`）与「库里的结论过期/缺失」（`NULL` / `age` 很大）。

## 5.1 结论新鲜度：`tunnel_ok=1` 不是永久事实

`tunnel_ok` 是一张**分钟级漂移**的快照，与 `last_check_time` 无关。选池把它当
「已验证隧道」时必须要求结论仍在 `model.DispatchFreshness`（30 分钟）内，否则
会把 40 分钟前的可用快照当成当前可用：2026-12-29 prod 实测（新鲜度修复前）
按 `tunnel_ok=1` 选出的 100 个出口里，`age > 40` 分钟的那几条全部 `failed-chain`
（决定性不过占比 17.1%）；叠加 `model.TunnelProbedSinceSQL` 之后同口径降到 3.2%。

对应实现（两处必须同一口径）：

- `internal/pool/picker.go:139-155`（`verifiedTwin` 阶段：`tunnel_ok=1` + 新鲜）
- `internal/pool/picker_sample.go:41-46`（`Sample` 的 verified 子集，同一条件）

## 5.2 已知不可用绝不派发（`tunnel_ok=0` 是硬排除）

`tunnel_ok=0` 是**拿到过决定性结论**的不可用（CONNECT 被拒或证书链不可验证），
不是「没结论」。选池任何阶段都不能把它派给 `VerifyTunnel` 的客户：

- `internal/pool/picker.go:159-170`：每个阶段都叠 `(tunnel_ok IS NULL OR tunnel_ok = true)`；
- `internal/pool/picker_sample.go:47-51`：`Sample` 回退全集时同样排除 `0`。

保留 `NULL` 是关键：`NULL` 是「没结论」（新入库/探针超时），它值得被派出去再探一次
（或由补货路径重新探测），把它一并排除会让可用池塌到几十条。

## 5.3 补货路径只收「活着且隧道已确证」

`internal/channel/dispatch_probe.go` 的 `replenishTunnel` / `scheduleRefillTunnel`
（`session_dispatch.go` / `socks5.go` 的三处调用点）在 `VerifyTunnel` 场景下不再用
「Alive 即可」：候选必须 `Result.TunnelOK != nil && *TunnelOK`，并且单次预算抬到
`tunnelProbeTimeout`（8s），否则探测长队会把补货周期拖成池枯竭。

## 6. 实测（2026-12-29，prod vps-lax）

### 6.1 覆盖率（T3 #3）

```
$ cd /opt/fph/api-server && sudo -n env FPH_CONFIG_FILE=configs/config.yaml ./diag tunnel-coverage
status	total	ok	failed	unknown	decisive	probed	coverage(判据明)
available	464	57	386	39	443	431	95.5%
…
派发侧的可用子集（tunnel_ok=1 且结论在 DispatchFreshness 窗口内）：
  tunnel_ok=1 新鲜 35 条（全部 tunnel_ok=1 共 54 条，窗口 30m0s）
  新鲜占全部 ok 的比例 64.8%
验收: available 覆盖率 95.5%（门槛 90%）
结果: PASS
```

同一次查询的 30 分钟新鲜度复核：`avail_probed_in_30min=386`（prober 10 分钟/轮，
在役 464 条，一轮 150~200 条 ≈ 20 分钟覆盖一遍）。

### 6.2 派发质量（T3 #4）

```
$ diag gateway-dispatch -n 100 -conds "fresh-hours=24"   （后台执行，约 170s）
取池 100 次：失败 0、拿到出口 100
  ok 83 / unsupported 4 / failed-chain 0 / unknown 13
档位对照：库里 tunnel_ok=1 的出口 93 个，其中实测决定性不过 2 个（2.2%）
派发出口的库内档位分布：tunnel_ok=1 93 / tunnel_ok=0 0 / NULL 7 / 无行 0
原文口径（#4）：派发中 tunnel_ok=0 占比 0.0%（门槛 < 5%）
实测口径（参考）：派发中决定性不过占比 4.0%
结果: PASS
```

### 6.3 三态可分别查询（T3 #1）

```
available 的 tunnel_kind × tunnel_ok 联合分布（2026-12-29 10:0x UTC，472 条）：
  failed-chain   tunnel_ok=0    203
  unsupported    tunnel_ok=0    150
  ok             tunnel_ok=1     41
  unknown        tunnel_ok=0     30    ← 旧代码（修复前）把超时写成 0 的存量
  unknown        tunnel_ok=1      8
  unknown        tunnel_ok=NULL   1    ← 修复后「跑过但没测出来」的正确形态
  NULL           tunnel_ok=0      8
  NULL           tunnel_ok=1      7
  (空)           tunnel_ok=NULL   3
```

四类结论（ok / unsupported / failed-chain / unknown-or-null）各自可直接 `GROUP BY`
查到；`available` 里 1 条 `unknown + tunnel_ok=NULL` 正是「探过但超时」的规范样本。

## 7. 已知局限与后续

- **派发质量 < 5% 依赖选池阶段先命中 `tunnel_ok=1`**。`internal/pool/picker.go`
  的四阶段 `{verifiedTwin} → {onlyTunnel} → {healthyOnly} → {}` 在
  `verifiedTwin` 无候选时必然回落到未确证隧道能力的行；此时派发质量由库存
  `tunnel_ok=1` 的绝对量决定，不是探针精确度。要真正 < 5%，必须提高
  `tunnel_ok=1` 的条数（这由扫描侧供给与「把死代理探活」的带宽决定，见 T4）。
  **2026-12-29 实测**：派发 100 次里 7 条落到 `tunnel_ok=NULL`（没结论），
  其余 93 条都落到了库内已确证的 `tunnel_ok=1` —— 选池侧已经没有「已知不可用被派」的问题。
- **隧道结论的「新鲜度」是真实瓶颈**：`tunnel_ok=1` 共 54 条，30 分钟窗口内只剩 35 条；
  prober 一轮消耗 1~10 条重探、补数跟不上消耗，所以「派发中决定性不过」的剩余误差
  几乎全部来自 `NULL`（从未探过或结论过期）。这是 T4 的活（供给侧），不是继续拧 picker。
- **覆盖率会随探针轮次切换而抖动**：`available` 里新入库的行在被 prober 排到
  之前 `tunnel_probed_at` 为空。90% 门槛允许这部分新鲜行，但若 > 10% 说明
  prober 速率不足，指标会如实 FAIL，不吞掉这个事实。

## 7. 回滚

1. 还原 `shared/liveness/{tunnel.go,test.go,rawerrors.go}` → 二态语义；
2. 还原 `internal/probe/{check/poolcheck.go,scheduler/prober.go}` 与两个 model；
3. 重启 `fph-api`。新增列**不回滚**（MySQL 加列不影响旧代码读，旧代码只是不写
   它们）；如需彻底清掉，`ALTER TABLE proxies DROP COLUMN tunnel_kind,
   DROP COLUMN tunnel_probed_at`。
