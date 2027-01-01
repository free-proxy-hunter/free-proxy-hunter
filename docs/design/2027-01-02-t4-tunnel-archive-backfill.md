# T4 隧道档案随扫描上报回填（设计与改动清单）

日期：2027-01-02 · 关联任务：T4（risk=high，gate=strict）
前置：T3（上报复验分档 / `[docs/audits/2027-01-02-report-inconclusive-park.md](../audits/2027-01-02-report-inconclusive-park.md)`）
判据来源：`shared/liveness/tunnel.go`（`ProbeTunnel` 是外部唯一入口）、`liveness.TunnelCapableProtocols`

## 1. 问题（prod 实测口径）

隧道档（`dispatch_tier.TierTunnel`，网关优先派发 HTTPS）要求三件事同时成立：
`pass_streak >= 2`、`tunnel_ok = 1`、`tunnel_probed_at` 落在 `TunnelProbeFreshness`（30 分钟）。
现状是这三件里的第二、三件**只有 prober keepalive 一条路径**会写：

- `liveness.Test` 在 `Alive=false` 时早返回（`shared/liveness/test.go`），判死行的隧道档案永远是 NULL；
- scanner 的准入链只有「明文转发证明」，`grep Tunnel internal/scanner/validator` 命中 0 处探测调用；
- scanner 上报体 `pkg/api.Proxy` 没有 tunnel 字段，api-server `ProxyEntry` 也没有，
  `report.go` 的 upsert 只写存活/地理/认证，隧道三字段一条不写。

后果：新发现的代理即使此刻隧道可用，也要等到 prober 排到它那一轮（分钟级到小时级，且受死库存配额约束）
才可能进隧道档；扫描这条最便宜的「顺手实测」通道被完全浪费。

## 2. 口径约束（决定设计形态，不是可选项）

| 约束 | 出处 | 对设计的影响 |
| --- | --- | --- |
| 判据只能有一份 | `ARCHITECTURE.md` §判据唯一性 + `arch-check.sh` §10b | scanner 不自己写 CONNECT/TLS 判定，只调 `liveness.ProbeTunnel` |
| `TunnelCapableProtocols = socks5/socks4/socks4a` | `shared/liveness/liveness.go:78` | http 系**不探**。`callTimeoutFor` 对非 socks 协议返回错误，那个错误会被 `classifyTunnelErr` 归到 `unknown`——若硬探，等于用一次「协议不支持」污染 `tunnel_kind`，正是验收 #3 要防的「把没探到记成结论」 |
| `TunnelOK` 必须指针三态 | `shared/liveness/test.go:93`、`pkg/api/client_keepalive.go:71` | scanner 上报体用 `*bool`；nil=没探/没结论，false=实测不过 |
| `unknown` 档不写 `tunnel_ok` | `probe/check/poolcheck.go:243-267` | 写回沿用同一套分支，只写 `tunnel_kind`+`tunnel_error`+`tunnel_probed_at` |
| 新鲜度唯一数值 | `model.DispatchFreshness = 30m`、`model.TunnelProbeFreshness`（与其同值且有断言） | 冲突保护的时间窗直接引用，不新造常量 |
| 单包生产文件 ≤ 15 | `SCALING.md` / `arch-check.sh` §2 | `internal/scanner` 已 15/15、`internal/handler` 已 15/15，**两边都不许新增文件** |

## 3. scanner 侧改动

### 3.1 上报体（`pkg/api/client.go` 的 `Proxy`）

新增三个字段，与 keepalive 上报体同名同语义：

```go
// TunnelOK / TunnelError / TunnelKind 是隧道能力探针的结论（判据在
// shared/liveness）。必须指针三态：nil=没探到（协议不支持/预算不够），
// false=本轮实测不过。把 nil 折成 false 会让写回侧用一次「没跑」覆盖
// 上一轮已确证的结论。
TunnelOK    *bool  `json:"tunnel_ok,omitempty"`
TunnelError string `json:"tunnel_error,omitempty"`
TunnelKind  string `json:"tunnel_kind,omitempty"`
```

`pkg/api` 当前 5 个生产文件，有余量；但字段直接加在 `client.go`（342 行 → 约 360 行），不新增文件。

### 3.2 探针接线（`internal/scanner` 包）

`internal/scanner` 生产文件 15/15 顶格，所以**不能新建 `tunnel_probe.go`**；探针方法落在
`ip_scanner_funnel.go`（与漏斗计数同处，两者是同一条观测链），字段与构造接线在 `ip_scanner_main.go`：

```go
// attachTunnelVerdict 给一条已准入的代理补上隧道能力结论（2027-01-02 T4）。
// 只对 TunnelCapableProtocols（socks 系）探：http 系按协议语义就不支持
// CONNECT，硬探只会把「协议不支持」记成一次「没结论」，白耗预算还污染
// tunnel_kind。探针没跑（配置关闭）时什么都不写，字段缺席即「本轮没测」。
func (s *IPScanner) attachTunnelVerdict(p *api.Proxy) {
	if p == nil || s.tunnelProbe == nil || s.tunnelProbeTimeout <= 0 { return }
	if !s.tunnelCapable(p.Protocol) { return }
	kind, reason := s.tunnelProbe(liveness.Candidate{...}, s.tunnelProbeTimeout)
	atomic.AddInt64(&s.tunnelProbed, 1)          // 每探一条计一条（含没结论）
	p.TunnelKind = string(kind)
	switch kind {
	case liveness.TunnelKindOK:                  // true，原因清空
		atomic.AddInt64(&s.tunnelOK, 1); p.TunnelOK = boolPtr(true)
	case liveness.TunnelKindUnsupported,
		liveness.TunnelKindFailedChain:          // 决定性 false + 原因
		p.TunnelOK = boolPtr(false); p.TunnelError = reason
	default:                                     // unknown：TunnelOK 留 nil
		p.TunnelError = reason
	}
}
```

`tunnelCapable` 直接遍历 `liveness.TunnelCapableProtocols` 做集合判定，协议表仍然只有 shared 一份
（探针本身注入成 `s.tunnelProbe func(liveness.Candidate, time.Duration) (liveness.TunnelKind, string)`，
默认闭包调 `liveness.ProbeTunnel`，测试按 `scanPort`/`admit` 同风格替换）。

预算与并发：

- 预算来自配置项 `scan.tunnel_probe_timeout`（默认 `4s`，**≤0 关闭探针**即一行回滚）。
  判据内部对 >3s 的入参自行夹到 `tunnelProbeTimeout`，所以 >=3s 与判据同一口径；
  该值只用于「关掉」或按目标收紧，不会真的延长单次预算。
- 探针在**准入成功之后、上报之前**跑，串行于该候选：每轮只有通过完整准入的数十条候选会各多一次
  最坏 3s 的等待，而该轮的主要成本是死候选的预筛超时（3s × 数万条），量级上可忽略。

计数器：`IPScanner` 加两个 `int64` 原子量 `tunnelProbed/tunnelOK`（与 `precheckPass/precheckFail` 同区），
`attachTunnelVerdict` 内记账，两个上报收口点都经它。

### 3.3 两个上报收口点

- `reportProxy(proxy *validator.Proxy, ip, port, protocol)`（`ip_scanner_task.go:188`）：
  `admitted = append(admitted, s.reportProxy(...))` 之前先赋值 `proxy.TunnelOK/TunnelError/TunnelKind`，
  `reportProxy` 里原样透传到 `api.Proxy`。把探针放在 `reportProxy` **内部**（而不是调用处）
  可以让两条准入路径（识别层路径、`admitFirst` 公开列表路径）都覆盖到，且不必改调用签名。
- 爆破命中后的上报（`ip_scanner_auth.go:66`）：带凭据再探一次（`Candidate` 有 `AuthUsername/AuthPassword`），
  认证代理的隧道能力与匿名代理同等重要。

### 3.4 漏斗

`metrics.RoundFunnel` 增两个字段 `tunnel_probed` / `tunnel_ok`（int64），在
`ip_scanner_list.go:376` 的 `Store` 里用**轮内差值**（与 `ReportDelivered` 同一取法）填：

```go
ReportDelivered: ...,
ReportFailed:    ...,
TunnelProbed:    atomic.LoadInt64(&s.tunnelProbed) - tunnelProbedBefore,
TunnelOK:        atomic.LoadInt64(&s.tunnelOK) - tunnelOKBefore,
```

## 4. api-server 侧改动

### 4.1 上报体（`internal/handler/report.go` 的 `ProxyEntry`）

加同名字段（`TunnelOK *bool` / `TunnelError string` / `TunnelKind string`）。`internal/handler` 已 15/15，
只能改现有文件。

### 4.2 写回逻辑：新文件 `internal/probe/check/scanarchive.go`

`check` 包 4/15，有余量；`handler` 不该再长判定代码（§7 外部只能走 `internal/probe` 门面）。
新文件承载「把一条上报的隧道结论合并进库里的档案」，导出为：

```go
// ScanTunnel 是一条扫描上报自带的隧道结论（只来自本轮实测）。
type ScanTunnel struct {
	OK        *bool
	Error     string
	Kind      string
	ProbedAt  time.Time
}

// MergeScanTunnel 决定这次上报能给库里那条档案写哪些字段；nil 表示一条都不写。
func MergeScanTunnel(cur model.Proxy, in ScanTunnel, now time.Time) map[string]interface{}
```

规则（验收 #2、#3 的全部语义）：

1. `in.Kind == "" && in.OK == nil` → 什么都不写（scanner 没探，老版本节点）。
2. `in.Kind == "unknown"`（`in.OK == nil`）→ 库里已有结论且仍在 `model.TunnelProbeFreshness` 内时**一条不写**
   （它是「没拿到结论」，不该抹掉刚测出来的 fresh 结论）；否则只写
   `tunnel_kind` / `tunnel_error`（截断 255B）/ `tunnel_probed_at`，**不动 `tunnel_ok`**。
3. 决定性结论（`in.OK != nil`）→ 库里 fresh 且 `*cur.TunnelOK != *in.OK` 时**保留库里结论**（记日志口径
   `kept=fresh`），其余情况写 `tunnel_ok` / `tunnel_kind` / `tunnel_probed_at`，通过时把 `tunnel_error` 清空。

「fresh」的口径：`cur.TunnelProbedAt != nil && now.Sub(*cur.TunnelProbedAt) <= model.TunnelProbeFreshness`。
新鲜度是 30 分钟（`TunnelProbeFreshness = DispatchFreshness` 且有等值断言），与验收 #1 的「新鲜度内落库」
是同一个数值——「更旧或未知的结论不许覆盖新鲜结论」正是它的直接推论。

### 4.3 调用点（`internal/handler/report.go` 的 upsert 循环）

`updates` map 构造完、`Assign` 之前：

```go
// 隧道档案：报告里的 tunnel 字段只是「本轮实测」的一次快照，合并规则
// （未知不抹新鲜、决定性结论也不抹 freshness 内的相反结论）在
// probe/check/scanarchive.go，这里只负责把结果并进 updates。
if tun := probe.MergeScanTunnel(*proxy, probe.ScanTunnel{...}, now); len(tun) > 0 {
	for k, v := range tun { updates[k] = v }
}
```

需要 `proxy` 的现值（`FirstOrCreate` 前 `proxy` 是零值结构，取不到 `TunnelOK/TunnelProbedAt`）：
改成 `h.db.Where(...).First(&proxy)`，`ErrRecordNotFound` 时按新行处理（新行没有任何档案，全部可写），
再 `Assign(updates).FirstOrCreate`（gorm 的 `Assign`+`FirstOrCreate` 在命中时会再次回填，`ID` 仍然可用）。
多一次主键/唯一索引查询，与现有 `FirstOrCreate` 的代价同量级，且这条路径本来就在做 8s×3 的复验。

### 4.4 门面

`internal/probe/probe.go` 加两行导出（320 行 → 约 335）：

```go
type ScanTunnel = check.ScanTunnel
func MergeScanTunnel(cur model.Proxy, in ScanTunnel, now time.Time) map[string]interface{} { ... }
```

## 5. 测试计划

### scanner

- `pkg/api`：`Proxy` 的 JSON 编解码三态（nil 不出现在报文里 / false 出现在报文里 / true 同）——
  这是验收 #1「上报体带 tunnel 字段」的可复核证据。
- `internal/scanner`：注入 `tunnelFn`（与 `scanPort`/`admit` 同风格的测试注入点），断言
  ①ok → 上报体 `TunnelOK=true`；②unsupported → `false`；③unknown → `nil` 且 `TunnelKind=unknown`；
  ④http 协议 → 根本不调探针（注入函数计数为 0）；⑤漏斗 `tunnel_probed/tunnel_ok` 增量为本轮实测值。

### api-server

- `internal/probe/check/scanarchive_test.go`：`MergeScanTunnel` 的 8 条表驱动用例
  （未知抹新鲜/不抹陈旧、决定性相反结论不覆盖 fresh、覆盖 stale、通过清 error、超长原因截断）。
- `internal/handler/report_tunnel_test.go`：起 sqlite 库 + `probe.SetTestHook` 使复验通过，
  发一包带 tunnel 字段的上报，断言落库行三字段；再发一包 unknown 的，断言 `tunnel_ok` 保持不变；
  再发一包相反结论的（库里 fresh=true），断言仍为 true。（`internal/handler` 的**测试**文件不受
  §2 的「生产文件 ≤15」限制，但为稳妥仍并入现有 `report_test.go`。）

## 6. 风险与回滚

| 风险 | 处置 |
| --- | --- |
| 探针把「慢代理」判成 unknown，漏斗看起来「探了没结论」 | 这不写 `tunnel_ok`，只是白花一次预算；`tunnel_probed - tunnel_ok` 就是这个量的可观测值 |
| 扫描轮次变慢 | 探针只对已通过完整准入的候选跑（每轮数十条量级），最坏 +3s/条；`scan.tunnel_probe_timeout: 0` 一键关 |
| 「本轮只测了 socks 系」被误读成「http 系不支持隧道」 | 漏斗的 `tunnel_probed` 计数就是「本轮实际探了几条」；扫描日志把 `tunnel_probed` 与 `found_proxies` 一起打印，比例即覆盖率 |
| 冲突保护把「真实翻转」挡住 | 只在 30 分钟窗口内保留，窗口外的相反结论照写；被保留的次数记日志，可据此调窗口 |
| upsert 多一次查询 | 与现有 `FirstOrCreate` 同量级；该路径已有 8s×3 复验，DB 不是瓶颈 |

回滚：scanner 端 `scan.tunnel_probe_timeout: 0` 立刻停产 tunnel 字段（探针不调、字段缺席，即老行为）；
api-server 端 `MergeScanTunnel` 恒返回 nil 即退回「上报不碰隧道档案」。

## 7. 文档产物

- 本文件（design）→ `docs/README.md` 索引补一行；
- 落地报告（audits）：`docs/audits/2027-01-02-tunnel-archive-backfill.md`，含单测清单与 prod 只读基线。
