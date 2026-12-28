# 架构总览：代理池产品（ARCHITECTURE-MAP）

> 回答「这个工具的整体架构是什么」，以及四个关键问题：
> **代理池是否是独立模块 / 活跃性检测放哪 / 固定 IP 怎么支持 / 对外认证怎么设计**。
>
> 前提规则见 `ARCHITECTURE.md`（分层与依赖）、`SCALING.md`（规模与拆分）。

---

## 一、整体架构（分层视图）

```
┌─────────────────────────────────────────────────────────────────────┐
│ 交付层：把代理卖给客户                                                 │
│   HTTP 网关 (:53363)   SOCKS5 网关 (:53364)   提取 API (/api/v1/pool) │
│   自检端点 proxy.self                                                  │
└────────────────────────────┬────────────────────────────────────────┘
                             │ 都要问同一个问题：
                             ▼
┌─────────────────────────────────────────────────────────────────────┐
│ 选池层：pool（唯一模块）                                               │
│   CriteriaForPool(池→条件) → Query(SQL) → Pick(选一条)                 │
└────────────────────────────┬────────────────────────────────────────┘
                             │
                             ▼
┌─────────────────────────────────────────────────────────────────────┐
│ 库存层：proxies 表 + 池定义表                                          │
│   model/proxy_domain.go （唯一 schema 所有者）                         │
└────────────────────────────┬────────────────────────────────────────┘
                             │ 谁能进来 / 谁该被踢
                             ▼
┌─────────────────────────────────────────────────────────────────────┐
│ 质量层：活跃性 & 有效性                                                │
│   probe：verifier（唯一判据）→ check（唯一写回）→ scheduler（周期驱动） │
└────────────────────────────┬────────────────────────────────────────┘
                             │
                             ▼
┌─────────────────────────────────────────────────────────────────────┐
│ 供给层：scanner（发现）→ report（入库）                                │
└─────────────────────────────────────────────────────────────────────┘
```

**一句话**：`pool` 是唯一「池」的语义所有者；所有交付入口都调它，不各自拼 SQL。

---

## 二、问题一：代理池是否应该是一个独立模块？

### 现状（已基本正确，但需收口）

池逻辑现在散在 5 处：

| 位置 | 职责 | 评价 |
|---|---|---|
| `pool/filter.go`（166 行） | 条件 → SQL（唯一翻译） | ✅ 正确 |
| `pool/resolver.go`（149 行） | 池嵌套 / 成员模式 → 候选集合 | ✅ 正确 |
| `gateway/route/router.go`（249 行） | 网关侧：游标轮询 + 隧道协议偏好 | ⚠️ 混了「选一条的策略」 |
| `handler/pool/pool.go`（45 行） | 提取接口侧 | ✅ 只做编排 |
| `worker/pool_member_worker.go`（178 行） | 进出池规则执行 | ⚠️ 用了第三份条件拼装 |

### 结论：**应该是独立模块，且应进一步收口**

```
internal/pool/             ← 唯一「池」模块（对外只暴露这几个概念）
  filter.go     Filter / ApplyFilter / Base     条件 → SQL
  resolver.go   CriteriaForPool                 池嵌套、成员模式 → 自洽 Criteria
  criteria.go   【待建】Criteria（选池入参，当前在 gateway/route）
  picker.go     【待建】Picker（游标轮询 + 排除已试 + hot-skip 钩子）
  member.go     【待建】进出规则判定（当前在 worker）
```

**为什么 `Criteria` / `Picker` 要搬进来**：
- `criteria` 现在是 `gateway/route.Criteria`，但 handler 与 worker 也需要同样的概念，
  导致各自定义同构结构体；
- 游标轮询（keyset cursor）是「池怎么给出一条」的通用策略，与 HTTP 网关无关；
  SOCKS5 网关、提取接口完全可以复用同一份。

**不做的事**：不把 `pool` 拆成多个子包。它有 5 个文件、约 700 行，
在这个规模下多包反而增加跳转成本。

### 依赖方向（必须保持）

```
gateway/serve → pool        （网关只调 pool，不自己拼 SQL）
handler/pool → pool         （提取接口同理）
worker       → pool        （进出规则同理）
pool → model               （只有数据模型，不 import 上层）
```

---

## 三、问题二：活跃性 / 有效性检测放哪？

### 现状

> **本节是 2026-12-04 之前的问题分析记录，布局已过期。**
> 实际落地结果见 §十九：`proxytest/poolcheck/worker/prober/domain/availability`
> 已合并为 `internal/probe`（含 availability/check/verifier/batch/scheduler 子包）。
> 保留本节是为了留「当时为什么这么想」的上下文。

```
proxytest/          判据（nonce 回显 + 按协议分派）     ← 唯一
poolcheck/          结果写回（BatchReport/StaleProxies）  ← 唯一
worker/prober/      周期驱动（每 15 分钟一批）
probe/probe.go      【冗余】转发到 proxytest.Test 的薄封装
```

### 概念区分（这是关键，之前混在一起）

| 概念 | 含义 | 判据 | 频率 |
|---|---|---|---|
| **有效性**（validity） | 是不是真的代理、能不能转发 | nonce 回显 + 非 CF 目标 | 入库时一次 |
| **活跃性**（liveness） | 现在还能不能用 | 同有效性判据，但容错更宽 | 周期复验 |
| **健康度**（health） | 最近表现好不好 | 连续失败计数 + 延迟 | 每次请求反馈 |

三者是**同一判据的不同时间窗口**，所以：

```
proxytest/   ← 判据（唯一实现，两个时间窗口共用）
     ↑
poolcheck/   ← 写回 + 队列（谁该复验、结果如何落库）
     ↑
worker/prober ← 周期驱动（活跃性）
```

**要做的收口**：
1. 删除 `internal/probe/` —— 它是 `proxytest.Test` 的薄封装，存在的唯一理由是
   「让 handler 测试能替换」，而这已经由 `probe.Test` 变量做到了。**两者其实是同一件事**，
   合并为一个 `internal/probe`（判据的注入点），把 `proxytest` 变成它的默认实现。
2. `poolcheck` 保留，但明确它**只做写回**，不做判据、不做调度。

### 新增能力应放哪

| 要加的东西 | 放哪 |
|---|---|
| 新的判据（如 ASN 校验） | `proxytest` |
| 新的复验调度策略 | `worker/prober` |
| 新的写回语义（如分级降权） | `poolcheck` |
| 健康度算法（网关侧反馈） | `gateway/health` |

---

## 四、问题三：固定代理 IP 怎么支持？

### 现状：语义分散在 `member_mode`，但没有「固定」这个一等概念

```
member_mode = condition  纯条件实时选
member_mode = manual     纯手动成员（管理员钉入）
member_mode = hybrid     条件 ∪ 手动
```

「固定 IP」目前只能靠 `manual` 模式近似——但它表达的是「管理员选定的一批」，
不是「我要稳定不变的这几个而且不许被踢」。

### 建议：引入池的**三种供给形态**（显式建模，而非靠 mode 猜）

```
PoolKind:
  dynamic   —— 实时条件选（当前 condition）
  fixed     —— 固定代理列表（外部传入 IP:PORT 集合，我负责验证+托管）
  hybrid    —— 以上并集（当前 hybrid）
```

**`fixed` 的语义**（这是产品需要但代码没有的）：
- 客户直接指定 `IP:PORT`（或上传列表），系统负责**验证它们确实可用**；
- 这些代理**不受「连续失败 3 次判死」影响**——客户给的资产，坏了要报错而不是静默摘掉；
- 存储上单独一张 `fixed_proxies` 表（含 `owner_key_id`、`source`=customer，
  与扫描得来的 `proxies` 分开），池引用它时 UNION 进来。

**为什么必须分开存**：
1. 客户 IP 与扫描 IP 的生命周期不同（前者不应被复验作业的批量逻辑改写状态）；
2. 计费口径不同（固定代理通常按「托管数量」而非「请求次数」计费）；
3. 一旦混表，`poolcheck` 的判死逻辑会误伤客户资产——这是**事故级风险**。

### 落位

```
internal/fixedproxy/          ← 新增独立模块
  store.go     客户代理的增删查（独立表）
  verify.go    验证（复用 proxytest）
  pool.go      与 pool 模块的衔接（作为池的一种来源）
```

---

## 五、问题四：对外认证鉴权怎么设计？

### 现状：三套鉴权并存，但场景不同，是合理的

| 鉴权 | 用于 | 载体 |
|---|---|---|
| `middleware.AuthRequired` | 控制台用户 | JWT |
| `middleware.APIKeyAuthRequired` | 对外提取 API | `X-API-Key` |
| `middleware.ScannerAuthRequired` | 扫描器上报 | `X-API-Token` + `X-Scanner-ID` |
| `gateway/credential` | **隧道网关** | `Proxy-Authorization`（Basic） |

**关键点**：网关的鉴权**不能复用 middleware**——接口协议不同（代理协议而非 HTTP 头），
所以 `gateway/credential` 独立是对的。

### 要补的：用户名/密码的**完整语义**

当前只支持「用户名 = API Key，密码位 = 条件串」。产品化需要：

```
认证维度（按优先级）:
1. API Key（必填）        —— 用户名或 Basic 用户位
2. 条件串（可选）          —— 密码位，如 country=CN&session=job-1
3. 子账号（待支持）        —— 同一 API Key 下区分多个终端
4. IP 白名单（待支持）     —— 绑定来源 IP，防 key 泄露被滥用
```

### 建议的模块划分

```
internal/authn/            ← 新增：认证策略的唯一实现
  apikey.go      API Key 校验（从 gateway/credential 抽出来，供网关与 HTTP API 共用）
  policy.go      鉴权策略接口：Allow(ctx, credential) error
  allowlist.go   【待支持】IP 白名单 / 子账号
```

**为什么抽出 `authn`**：
- `gateway/credential` 现在同时做「提取凭据 + 校验 + 账户快照 + 限速写入」，职责过多；
- HTTP API 的 `APIKeyAuthRequired` 与网关各自实现一次 Key 校验，规则一旦分叉
  （如「过期时间判断」），两个入口行为就会不一致。

**统一后**：`authn.Authenticate(key) (*Identity, error)` 是唯一入口；
网关与 HTTP 中间件都调它，各自只负责「从哪取 key」。

---

## 六、目标包结构（api-server）

```
internal/
├── domain/            【阶段 1 目标】纯业务规则
│   ├── proxy/         代理与池的领域模型、可用性判定
│   └── policy/        配额、计费规则
├── authn/             认证（唯一）
├── pool/              选池（唯一）：filter / resolver / criteria / picker / member
├── fixedproxy/        固定代理（客户托管）
├── quality/           出库前的一次性有效判定 + 结构性校验
├── proxytest/         判据（唯一实现）
├── poolcheck/         复验结果写回（唯一）
├── gateway/           交付入口（HTTP/SOCKS5），只做编排
├── handler/           对外 API（按领域分子包）
├── worker/            周期作业（prober/pool_member/retention…）
└── infra/             DB、外部调用
```

---

## 七、实施顺序（按「风险/收益」排序）

| 序 | 动作 | 风险 | 收益 |
|---|---|---|---|
| 1 | ~~`Criteria`/`Picker` 搬进 `pool`，网关改调~~ **✅ 已完成（2026-11-29）** | 中 | 消除 3 处同构结构体；`gateway/route` 包已删除 |
| 2 | ~~`authn` 抽出~~ **✅ 已完成** | 中 | 网关与 HTTP 共用 `authn.Authenticate` |
| 3 | ~~合并 `probe` 与 `proxytest`~~ **✅ 已完成** | 低 | `proxytest.TestFn` 是唯一注入点 |
| 4 | ~~`fixedproxy` 建模~~ **✅ 已完成** | 高 | 独立表 `fixed_proxies` + 完整 API |
| 5 | ~~`domain/` 首次抽取~~ **✅ 已完成** | 高 | `domain/availability` 是判定规则的唯一出处 |

> 1~3 是纯重构（行为不变，可逐包验证）；4 是**新能力**，要先定表结构与计费口径；
> 5 是长期工程，随功能推进逐步做。

---

## 八、明确的「不做」

- **不把 `pool` 拆成多个子包**（5 个文件 700 行，拆了反而更难跳转）。
- **不让固定代理进 `proxies` 表**（生命周期与计费口径都不同，混表会误伤）。
- **不把网关鉴权改成 JWT**（代理协议只认 `Proxy-Authorization`）。
- **不在 `handler` 里新增任何「池/选代理/判活」逻辑**——一律调对应模块。


---

## 九、已完成与踩到的坑（2026-11-29）

### 已完成：pool 模块收口

`internal/pool` 现在是「池」的唯一模块：

```
internal/pool/
  filter.go      Filter / ApplyFilter / Base      条件 → SQL（唯一翻译）
  picker.go      Criteria / Query / Picker         选池入参与选法（新增）
  resolver.go    EffectiveQuery                    池嵌套与成员模式
  poolcache.go   PoolCache                         池实体缓存（从 gateway/route 迁入）
```

删除的重复：
- `internal/gateway/route/`（整包，249+166 行）→ 并入 `pool`
- 网关、handler、worker 三处各自的「选代理」写法 → 统一为 `pool.Picker`
- 4 个 `route.*` 测试迁到 `pool/picker_test.go`

### 踩到的坑：去掉全协议兜底导致 CONNECT 成功率骤降

`Picker` 的隧道阶段一度从三阶段改成两阶段（socks → 零失败 http），
理由是「失败过的 http 代理不做 CONNECT，白耗预算」。

**实测证明这是错的**：改完后 CONNECT 成功率从 ~85% 掉到 **25%**。
原因是 socks 池本身波动大，当第一、二阶段都空时**直接返回 nil**，
网关回 503 —— 而池里其实还有 http 代理能用（至少 http 目标请求可以）。

**结论**：隧道场景必须是**三阶段**（socks 系 → 零失败 → 全协议兜底），
「兜底候选质量差」不等于「不该有兜底」。已在 `picker.go` 注释里写明。


---

## 十、五项全部完成（2026-11-30）

### 1. `pool` 模块收口（已在 §九 记录）

删除 `gateway/route`，`Criteria`/`Query`/`Picker`/`FromPool`/`PoolCache` 并入 `internal/pool`。

### 2. `authn`：Key 校验唯一实现

```
internal/authn/authn.go
  Identity       KeyID / UserID / 单价 / 授信 / 停用标记
  Authenticator  Authenticate / Valid / Invalidate / Sweep（30s 缓存 + 节流回写）
```

- `middleware.APIKeyAuthRequired` → 只负责取 `X-API-Key`，校验调 `authn`；
- `gateway/credential` → **变成薄封装**：只剩「从代理协议取 Key」+ 类型别名。

**收益**：之前两套校验的差异（缓存/单价/过期判断）已消除。

### 3. `probe` 合并进 `proxytest`

删除 `internal/probe` 包。可替换点改为：

```go
proxytest.TestHook   // 默认 = Test；测试替换它
proxytest.TestFn()   // 生产代码调用；**每次读取 TestHook**
```

`TestFn` 必须每次读取而非包级别名——否则测试替换后仍指向旧实现（已踩过）。

### 4. `fixedproxy`：客户固定代理

| 项 | 内容 |
|---|---|
| 独立表 | `fixed_proxies`（key_id/ip/port/protocol/state/凭据/最近验证） |
| 状态机 | `pending` → `active`，失败 → `broken`（**记录永不删除**） |
| 上限 | 每 Key ≤ 30 个 |
| 计费类型 | `TxTypeFixedHost`（按托管数×天，与按请求计费分开） |
| API | `POST/GET /pool/fixed`、`POST /pool/fixed/:id/verify`、`DELETE /pool/fixed/:id` |
| 选池接入 | `pool.FixedProxyPicker.Pick(keyID)` —— 网关在动态池之前优先派发 |
| 计费落地 | `fixedproxy.Billing.ChargeDay` + `fixed_host_charges` 台账（按天幂等） |

**实测**：添加 → 列表 → 验证（1270ms，active）→ 删除，全链路通过。

### 5. `domain/availability`：判定规则唯一出处

```
OnProbeFailure(snapshot) → Outcome{MarkDead}      连败 ≥ DeadThreshold(3)
OnProbeSuccess(snapshot) → Outcome{Revive}         dead 需连续 ReviveThreshold(2) 次通过
IsUsable(status)
```

`poolcheck` 改为引用这些常量，不再各自硬编码 3 与 2。

**为什么值这个包**：此前 `poolcheck`（写回内联）、`integrity`（SQL 硬编码 3）、
`pool`（MaxFailures 池条件）三处各自理解「死/活」，参数一改只改一处就会分叉。


---

## 十一、收口与验收（2026-11-30）

### 清理的技术债

| 项 | 动作 |
|---|---|
| `handler` 16 文件超限 | 删除 `dashboard_compat.go`（兼容别名），router/测试直接引子包；`proxy_livetest.go` 并入 `proxy_detail.go` → **14 文件** |
| 过期注释 | `gateway.go` 里 `DialTimeout=5s`/`Socks5HandshakeTimeout=6s` 的描述与代码（均为 4s）不符；`remainder` 占位函数无意义 → 全部清理 |
| 临时数据 | scanner 的 `probe_*.txt`（含真实代理地址）删除并 gitignore |

### 验收结果（余额 914，池零失败占比 66~93%）

| 入口 | 结果 |
|---|---|
| HTTP | **10/10** |
| SOCKS5 | **10/10** |
| CONNECT | **9/10** |

`./scripts/check.sh` 通过，`arch-check --strict` **0 违规**，
`go test ./...` 全绿。

---

## 十二、固定代理：优先派发与按天计费（2026-11-30）

### 1. 优先派发（数据面）

网关 `bindProxy` 的顺序改为：

```
会话已绑定 → 复用
否则：FixedProxyPicker.Pick(keyID) 命中 → 绑定固定代理
     否则 → 动态池 PickWithSession
```

旧的 `WithFixedProxies` 从 `proxies` 表按 IP 查固定代理，而固定代理只在
`fixed_proxies` 表里，永远查不到——已删除，换成独立表的 `FixedProxyPicker`。

**实测**：客户 `key_id=2` 托管 `199.116.114.11:4145 socks4`，
经网关 CONNECT `https://ipinfo.io/ip` 5/5 出口 = `199.116.114.11`；
删除该记录后 5 次请求回落到动态池（其余 IP）。重启 api-server 后 3/3 仍命中固定代理。

### 2. 按天托管计费（账务面）

| 项 | 内容 |
|---|---|
| 计价 | `billing.fixed_host_daily_price`（爬虫币/代理/天），默认 **0 = 免费** |
| 模块 | `internal/fixedproxy/billing.go`（幂等扣费）+ `internal/worker/fixedhost_biller.go`（每小时一轮） |
| 幂等 | `fixed_host_charges` 唯一键 `(fixed_proxy_id, billing_date)`；先插台账再扣费，冲突即跳过 |
| 失败 | 余额不足 → 删台账，下一轮重试（宁晚扣、不漏扣、不重扣）；不影响转发 |
| 口径 | 只对 `active` 计费；`pending`/`broken` 不产生费用 |

选择「每小时跑」而非「零点跑一次」：幂等已由台账保证，频繁跑不会多扣；
反过来能覆盖重启错过零点、当天充值后补扣两种情况。

---

## 十三、对客代理池：真实派发打通（2026-12-01）

### 关键修复：网关拨号必须绕 TUN

**症状**：`/pool/stats` 显示 503 条 available，但经网关转发的请求 100% 失败
（`SOCKS4 响应失败: EOF`）。

**根因**：本机 clash TUN 把 `not from all iif lo` 流量推进表 2022。裸 `net.Dial`
到任意公网 IP 连上的是 clash 而不是候选代理。复验侧（`proxytest`）早就用
`netdirect` 绑定源地址绕开了，所以库里的 state 是真的；但转发侧 `upstream.dialTCP`
用裸拨号 → **库里活、派发必败**。

**修复**：`upstream.dialTCP` 与 `Forwarder` 默认拨号改走 `netdirect.DialContext`。

**铁律**：凡是「连公网候选地址」的拨号都要经 `netdirect`，否则在本机环境
下判定恒假/恒真。目前三处已统一：`proxytest`、`upstream`、`egress`。

### 实测（修复后）

| 入口 | 结果 |
|---|---|
| CONNECT `https://ipinfo.io/ip` | 5/5 200（固定代理 199.116.114.11） |
| SOCKS5 (`-k`) | 5/5 200，5 个不同出口 |
| HTTP 正向 | 3/3 200 |
| 删除固定代理后动态池 8 次 | 8 个不同出口 |

### 新增端点 `GET /api/v1/pool/stats`

池规模/分布/新鲜度 + Key 的配额/限流/余额/本月消耗。条件与 `/extract` 完全一致。

### 三处一致性收口

1. 国家码统一大写（`SplitCodes`），不再依赖 MySQL ci 排序；
2. 档位解析统一为 `resolveProduct`（此前配额与单价可能来自不同档位）；
3. sqlite `:memory:` 测试统一 `SetMaxOpenConns(1)`。

### 先探测再派发（`gateway/dispatch_probe.go`，默认关闭）

派发前用「绑源拨号 → 协议握手 → 经上游取回显」真实探测，维护一个已验证池；
枯竭时后台批量补货，且有未验证放行上限。`gateway.probe_first` 控制开关。
默认关闭的原因：当前库存 freshness 过低（503 条里 1 小时内复验的只有 37 条），
先把转发链路打通、再用它当「快失败」兜底更稳妥。

---

## 十四、渠道代理模块（`internal/channel`）与粘性会话（2026-12-02）

### 模块位置

原 `internal/gateway` 改名为 **`internal/channel`**：它在本产品里的身份是
「渠道代理」——把代理池作为一条对外销售渠道，而不是泛义的网关。
网关 / HTTP CONNECT / SOCKS5 只是它的入口形态。

```
internal/channel/       渠道代理主包（14 生产文件 / 2320 行 / 单文件 ≤ 365）
  session_dispatch.go   粘性 + 独占的分配规则（唯一实现，两入口共用）
  dispatch_probe.go     先探测再派发
  unverified_quota.go   未验证放行额度
  session/              会话租约（粘性 + IP 独占）
  health/ access/ credential/ fee/
```

**边界约束**：外层只有 `cmd/server/bootstrap_channel.go` 依赖它。
`upstream` 不在它下面——传输层与渠道层正交（渠道只管「选谁/何时重试/计费」）。

### 粘性会话的产品语义

| 输入 | 行为 |
|---|---|
| 无 `session` | 每次请求换 IP |
| 有 `session=xxx` | TTL 内始终同一 IP |
| 多个会话并存 | **默认不共享 IP**（`force=false` 时 IP 已被占则 `ErrIPLeased`） |
| 池子无空闲 | 兜底共享（`force=true`），不返回 503 |

实现落点在 `session.Manager`（双向索引 `session→proxy` 与 `ip→session`）：
`Bind` 负责独占判定，`LeasedIPs` 提供选池排除集合，换 IP/释放/过期时
**同步归还 IP 租约**（否则池子会被慢慢掏空）。

### 配置与用法

```
# 粘性（TTL 默认 300s，可用 session-time 覆盖，上限 3600s）
curl -x 'http://<key>:session=job-1@host:53363' https://target

# SOCKS5 同一套语法
curl --socks5-hostname '<key>:session=job-1@host:53364' https://target
```

自检 `http://proxy.self/` 会回显 `session` 与 `session_sticky`，客户可据此
确认「这个会话是否命中了既有 IP」。

---

## 十五、极端场景压测结论（2026-12-02）

压测发现并修掉 6 个隐藏缺陷，其中 3 个会直接导致对客故障。核心不变量：

### 1. 粘性 = 会话级不变量，并发不能破

```
同一 session N 并发 → 全部同一 IP（除非该 IP 被判坏）
不同 session N 并发 → 各自独立 IP（池子够用时）
```

实现：**按选池条件的互斥锁**，且临界区拆成「锁外选候选 → 锁内原子认领」。
整段持锁会让同条件请求完全串行（实测 30 并发成功率从 100% 掉到 10%）。

### 2. 粘性优先于单次成功

会话绑定的上游失败时：
- 一次失败 → 直接 502，**不换 IP**（客户登录态比一次成功重要）
- 近期失败达阈值（60 秒窗口内 ≥3 次）→ 判坏，解绑，**本请求仍失败**，
  下个请求才允许换 IP

**不能**用「连续失败数」判坏：免费代理是「失败→成功→失败」交替，连续计数
永远到不了阈值，会话会被永久钉死（实测重试 8 次全失败且不恢复）。

### 3. 限流只降级，不拒绝

「验证池没货」不是拒绝服务的理由——库存有货就必须服务。
未验证放行额度触顶时退化为纯选池，只有**选池真的返回空**才 503。
（实测：这条修复让 60 并发从 21/60 提升到 58/60。）

### 4. 免费代理的质量是物理上限

动态池 100 会话并发的成功率 ≈ 47%，成功数恰好等于独立 IP 数。
提升空间在扫描侧（复验质量、池新鲜度），不在网关。

---

## 十六、边界与健壮性铁律（2026-12-02）

对客网关必须假设「客户输入不可信、上游数据不可信」：

1. **SSRF**：三入口统一 `validateTarget`——拒绝内网/本机/云元数据字面量与
   敏感域名。局限：不防 DNS rebinding（经上游代理无法本地防御）。
2. **panic 兜底**：HTTP handler、SOCKS5 每连接 goroutine、探测 goroutine、
   所有后台 worker 都套 `recover`。一个坏请求 ≠ 服务下线。
3. **无界读**：任何读上游响应的路径都要有长度上限（CONNECT 响应行 8KB、
   目标 2KB、SOCKS 长度字段本就 ≤255）。
4. **客户端可控字符串**：进内存表前先限长（session ≤128）。
5. **连接超时**：`ReadHeaderTimeout`/`IdleTimeout`/`MaxHeaderBytes` 必须设；
   **不设** Read/WriteTimeout（会截断大文件与长隧道）。

---

## 十七、代理鉴权双模式与子账号（2026-12-02）

### 凭据模型

| 模式 | 用户名 | 密码 | 条件 | 计费 |
|---|---|---|---|---|
| 旧（API Key） | `fph-xxxx` | 条件串 | 密码位 | 父账号产品档位 |
| 新（子账号） | `crawler-a`（+后缀） | 真密码 | 用户名后缀 | 子账号覆盖，留空继承 |

判定依据：`api_keys` 命中即旧模式（API Key 都是 `fph-` 随机串，子账号名禁止该前缀）。

### 条件后缀语法（用户名 = 账号 + KV 对）

```
crawler-a-country-US-session-job1  →  crawler-a + country=US + session=job1
fph-<hash>-country-NL              →  完整 API Key + country=NL（旧模式也支持拼 KV）
```

解析铁律：**只有「恰好是已知 key」的段才作分隔点**，取最靠左的合法位置；
key 可跨段（`session-time`，最长匹配优先）。含 key 名的值（池名 `us-pool`）
按最长值吞掉，不误拆尾部。

**业内别名自动归一**（降低迁徙理解成本）：

| 业内写法 | 归一为 | 来源 |
|---|---|---|
| `cc` / `country_code` | country | Oxylabs |
| `zone` | pool | Bright Data |
| `sessid` | session | Oxylabs |
| `sesstime` | sessionduration（**分钟**） | Oxylabs |
| `sessionduration` | sessionduration（分钟） | Decodo |
| `session_iplock` / `sessid_oneip` / `const` | sticky（严格粘性） | Oxylabs / Bright Data |
| `continent` | region | Oxylabs |

条件杀**两个来源合并**：用户名后缀（子账号/API-Key-带后缀）> 密码位（旧模式）> X-Proxy-* 请求头。

### 国家隔离

- 动态池按 `country` 过滤（`country IN ?`）；固定代理是客户自有资产，不按国家过滤。
- 写池时校验 `IsValidCountryCode`（两个大写字母），防止错码导致池静默变空。
- **验证国家隔离用 `X-Proxy-IP` 响应头**，不要用出口 IP——
  出口 IP 受上游级联/透明转发影响，与选中的上游地址不是一回事。

---

## 十八、前端页面：代理池对客能力（2026-12-02）

菜单新增两项（对客可见，非管理员）：

| 页面 | 路径 | 内容 |
|---|---|---|
| 代理子账号 | `/user/proxy-accounts` | 独立用户名/密码、限流、计费、启停、重置密码、连接参数一键复制 |
| 固定代理 | `/proxy-fixed` | 客户托管 IP 的增删、验证、状态（待验证/可用/已失效） |
| 代理池服务 | `/proxy-service` | 新增「鉴权方式」页签，讲清子账号/API Key 双模式与条件后缀 |

### 页面设计要点

1. **子账号页在建好后直接给出连接串**：HTTP/SOCKS5 地址、国家示例、会话示例、
   组合示例，各带复制按钮。客户不需要看文档就能接入。
2. **固定代理页显式区分「删除」与「失效」**：文案说明验证失败只标记 broken、
   记录不删——这是与扫描池最容易被误解的差异。
3. **鉴权方式页签覆盖两种模式**：旧 API Key（条件在密码位）与子账号（条件在
   用户名后缀）并列，并说明判定规则（`fph-` 前缀）。

### 顺带修复（既有问题）

- `ProxyService` 页端口写的是旧的 `18000`（dynamic-proxy-server），改为实际的
  网关端口 `53363`(HTTP) / `53364`(SOCKS5)。
- 修掉 Dashboard 的 `ScanTasksPanel`/`ScannersPanel` 的 DOM 嵌套告警
  （`ListItemText` 默认渲染 `<p>`，内容里又有 `<div>`）——`primaryTypographyProps`
  与 `secondaryTypographyProps` 都设为 `component: 'div'`。

### 验证

- `tsc --noEmit` 通过、`vite build` 通过。
- Playwright 逐页加载（登录后）：`/user/proxy-accounts` `/proxy-fixed`
  `/proxy-service` `/` **控制台 0 错误**；截图确认渲染正常。

---

## 十九、探活域的组织：一域多包，不拆独立仓库（2026-12-04）

### 结论：不独立成 git 仓库，也不合成一个大包

探活（probe / liveness）在 api-server 内由 **4 个职责单一的包**组成，依赖方向
严格向下，**不该**拆成独立仓库，也**不该**揉成一个包。理由：

- 它含业务语义（知道「代理」「可用/死」「评分」是什么），不满足 `shared` 的三个
  收录条件（§3：≥2 仓库、无业务语义、API 稳定）；
- 它只有一个调用方（api-server 自己），独立仓库只会增加发布与版本同步成本；
- 合成一个包会让「判据 / 写回 / 调度 / 纯规则」互相 import，丢掉可测试性。

### 已收敛为独立模块 `internal/probe`（2026-12-04，2026-12-05 加 batch 子包）

原先散在 4 个顶层包（`internal/domain/availability`、`internal/poolcheck`、
`internal/proxytest`、`internal/worker/prober`），现已集中到同一模块的子包：

```
internal/probe/
  probe.go            模块门面（包注释定义边界与硬约束）
  availability/       纯规则（零依赖，可单测）
      评分加减、退避间隔、单轮重试阈值、判死/复活判定
        ▲
  check/              写回（唯一）  包名 check（原 poolcheck）
      BatchReport：把探测结果写成 status / 评分 / PassStreak / NextProbeAt
        —— 判死/复活不再内联 SQL，统一调 availability.OnProbeFailure/OnProbeSuccess
      DueProxies：按 next_probe_at 挑「到期该探」的条目
      ClaimDueProxies：取走即预占（供两个消费者共用同一队列）
        ▲
  verifier/           判据（唯一：经代理取回显 + 通用目标可达）  包名 verifier（原 proxytest）
      egress.go 只负责「怎么取回显」；响应解析用 shared/ipcheck
        ▲
  batch/              批量探测（唯一：并发/超时/一轮内重试 + panic 兜底）
        ▲
  scheduler/          调度（顶层编排：DueProxies → batch.Run → BatchReport）
```

依赖只能向上（availability ← check ← verifier ← batch ← scheduler），**禁止反向**：
`availability` 不 import gorm/gin/任何框架（arch-check §6 与单测共同锁住）。

### 2026-12-05 高内聚复核：收敛掉的重复

复核发现「模块边界对了、但内聚是纸面上的」，已修正：

| 重复 | 收敛到 |
|---|---|
| 5 份手写 `sem+wg` 批量探测（上报复验 50、导入 200、池体检 12、调度 8+重试、网关补货 4），重试策略只在其中一份生效 | `probe/batch`；调用方统一 `probe.RunBatch` / `probe.BatchTest`（arch-check §8 锁住） |
| 写回内联判死/复活 SQL，`availability.OnProbe*` 成了死代码 | `check.BatchReport` 改为翻译成 `availability.Snapshot` 再按 `Outcome` 写回 |
| 出口 IP 解析三份（scanner validator、scanner enhanced、api-server verifier），且 api-server 那份没有劫持形态校验、不排除内网 IP | `shared/ipcheck`（arch-check §9 锁住） |
| 外部 keepalive 自建队列（TTL + `StaleProxies`）与第三套判据（Validator + PostValidator，10s） | 与内置 prober 共用 `ClaimDueProxies` 队列；判据统一到 `shared/liveness`（2026-12-28 前是 api-server 的 `/api/v1/scanner/probe` RPC，arch-check §10 锁住） |
| `dead` 在实际调度中被当终态（查询只取 available，注释却说会兜底） | `dueScope`：显式排过期的 dead 会兜底探一次，复活靠连续通过 |

### 两个保活消费者：一条队列，一套判据，执行位置可不同

```
        ┌─ scheduler（内置，本机出口，永远在）────────┐
队列 ───┤                                              ├─ check.BatchReport（唯一写回）
        └─ scanner keepalive（外部；--mode=rpc|local）─┘
```

- 队列 `next_probe_at` 由评分退避驱动（分越高探得越疏）；两个消费者都
  `ClaimDueProxies`，取走即预占 30 分钟，不会同一轮重复探同一批；
  （2026-12-08 复核修正：内置 `scheduler` 此前用的是**只读**的 `DueProxies`，
  与文档承诺不一致——同窗口内外部 keepalive 领走后它仍会把同一批再探一遍。
  已改为 `ClaimDueProxies` 并加回归测试 `TestRunOnceClaimsDueProxies`。）
- **判据唯一**：三步走（egress 取回显 → nonce 回显 → 非 CDN 目标可达）
  只有一份实现，2026-12-28 起在 `shared/liveness`；api-server 与 scanner
  都依赖它，`internal/probe/verifier` 退化为薄委托。
- **执行位置可按网络能力选**（2026-12-28 修正）：外部消费者不再只能
  RPC 让 api-server 代跑。`--mode=rpc` 保持旧行为（逐条调
  `/api/v1/scanner/probe`）；`--mode=local` 在扫描节点出口**本地拨号**
  执行同一份 `shared/liveness.Test`，再把结论 `/keepalive/report` 回报。
  选 local 的意义是把节点的网络位置（境外出口、干净拨号路径）用起来。
- **写回只有一份**：`check.BatchReport` 仍在 api-server；Scanner 只探不写。
- 内置 prober 的存在保证「扫描器停机不会让库存停止刷新」。

背景与缺陷定性见 `docs/liveness-architecture.md`。

### 与 scanner 的 `validator` 的关系：同构不同目标，不合并

| | scanner `validator`（1.07 万行） | api-server `verifier` |
|---|---|---|
| 用途 | **发现准入**：判一个候选是不是真代理 | **事后保活**：判一个已入库代理此刻还能不能用 |
| 证据 | 本地回显 `127.0.0.1`（证明流量穿过代理）+ 协议指纹 | 公网回显 + 不挂 CDN 的通用目标可达 |
| 判据偏向 | 宽（尽量不漏报真代理） | 严（prober 8s 与网关 5s 同量级，避免「prober 说活、网关超时」） |

两者**共用** `shared/netdirect`（绕 TUN 拨号）与 `shared/ipcheck`（出口 IP
解析）。保活判据层自 2026-12-28 起也收进 `shared/liveness`，两侧（api-server
内置 prober、scanner `keepalive --mode=local`）执行的是同一份代码。
**保活仍然不能用 validator**——外部 keepalive 曾用它，结果 10s 的宽判据与
网关 5s 打架，真代理被长期占位（2026-11-29 实测）。validator 的定位不变：
只服务「发现准入」，不服务「事后保活」。

### 跨仓库的组织形式：装配仓库 + git submodule + go.work（可选）

- 各子仓库独立 git + 独立 `go.mod`，`shared` 作为共享 module，通过
  `replace ../shared` 开发期同步；
- 新增仓库根 `go.work`（2026-12-04），把 api-server / scanner / shared 放进同一
  workspace：一处改了 shared，其它仓库立刻编译到最新版，不必等手动 replace；
  `go.work` 仅影响本地开发，**不改变**各仓库单独构建/发布的形态（CI 里可
  `GOWORK=off go build`）。
- 不采用「单仓库 monorepo / npm workspace」：四个子仓库有各自的部署节奏与
  pm2 进程，合并会破坏独立发布；也不采用「每能力一仓库」，那样会为只是共用
  底层能力的仓库制造版本矩阵。

### 硬约束（进 arch-check 视野）

1. `internal/probe/availability` 不得 import 除标准库外的任何包（§6）。
2. `internal/probe/check` 只能 import `availability` + `model` + gorm。
3. 探测判据只有 `probe/verifier` 一份供 api-server 用；**禁止**在
   check/scheduler 里内联「取回显」逻辑。
4. 生产代码统一走 `verifier.TestFn()`（可注入），不要直接调 `Test()`（§7）。
5. 外部只 import `internal/probe` 门面，不得直接 import 子包（§7）。
6. 「测一批代理」只能走 `probe.RunBatch` / `BatchTest`，禁止手写 `sem+wg`
   循环探测——重试与 panic 兜底只有那一份实现（§8）。
7. 出口 IP 解析只在 `shared/ipcheck`；scanner 与 api-server 都不得自建
   「JSON 字段 → IP」正则或公网判定（§9）。
8. 外部 keepalive 不得用 scanner 的 Validator/PostValidator 判活，也不得
   自建队列；只能 `ClaimDueProxies` + 判活 + `/keepalive/report`（§10）。
   判活来源（2026-12-28 起）：必须是 `shared/liveness`；执行位置可为 api-server
   内置 prober（本机出口）或 scanner `--mode=local`（节点出口），但**不得**
   在任一仓库再写第二套三步走判据（§10 升级后锁住）。

---

## 二十、跨仓库协调复核（2026-12-07）

本轮以「架构设计审查」为目标，按「门禁 → 库存 → 交付 → 发现」四条链路逐段复核，
发现的真实缺陷与落地改动如下。

### 1. 门禁失真两处（ADR-0003）

| 问题 | 事实 | 处理 |
|---|---|---|
| `check.sh` 不带 `--strict` | 违规恒返回 0，超限文件一路通过 | 已改为 `--strict`（上一轮） |
| 只查工作区、不查 index | scanner 仓库 index 里 12 个二进制 + 4 个 `.pid`（约 100MB，多为 Mac arm64） | 新增 arch-check §12（`git ls-files` + `file` 类型识别）；历史残留 12 个已 `git rm --cached` |

### 2. 库存层：hot-skip 有一处缺口

`pool.Picker` 的两条候选来源中，`Pick` 走了注入的 `SkipHot`，
**`Sample` 没走**。`Sample` 正是网关「验证池枯竭 → 后台补货」的来源，
于是刚失败过的上游会被立刻重新塞进补货队列，探测预算反复浪费在同一批抖动
代理上。已补齐并加 2 个回归测试（含与 `ExcludeIPs` 同时生效的组合）。

### 3. 判定层：死亡阈值三处各自硬编码

`availability.DeadThreshold = 3` 是唯一领域规则，但：
- `integrity` 自检与自动修复写死 `3`（`repairFailureThreshold`）；
- `channel` 会话改绑阈值 `sessionRebindThreshold` 写死 `3`。
参数只改一处就会产生「自检说没问题、保活已经判死」的分叉。两处已改引用
`probe.DeadThreshold`（门面对外暴露的同一常量）。

### 4. 发现层：端口启发式混入测试资产

`isLikelyProxyService` 把 goat 靶场专用端口（9140-9153 等）与常见代理端口混在
一个函数体内联 map 里，让「按端口猜」看起来像判据的一部分。已抽出
`standardProxyPorts`（`proxy_ports.go`），只保留公开互联网上确有代理分布的端口；
协议探针仍是唯一判据，未知类型才看端口。

### 5. 测试环境的假失败：HTTP 400 被当成「goat 代理」

精度用例的 `portOwnedByOther` 以「CONNECT 回 200/407/400 就算 goat」判定。
本机 28081 被 nginx 占用时实测同样回 `400 Bad Request`，于是该端口不被跳过，
探针把 nginx 判成 `http-proxy`，`Probe precision: 0/1` 恒失败——
**这是测试判定缺陷，不是扫描器缺陷**。改为只认 200 或带 `Proxy-Authenticate`
的 407。修后 goat 本机运行时：Probe 4/4、Validator 4/4。

### 6. 参数解析三层并存

`handler` 里同时存在手写 `parseInt`（`auth.go`）、`httpx.IntWithDefault`、
`httpx.QueryInt`；`util` 里还有零调用的 `SplitCsv` 与 `ParseInt`，`handler/pool`
里另有 `parseNum`（零调用）与 `parseIntOr`。已收敛：

- 分页统一 `httpx.QueryInt`（自带上限钳制，替换 4 处 page/size + 删掉手工钳制）；
- 主键统一 `util.PathID`（钳到 `1<<40`，垃圾值不进 SQL）；
- 删 `parseInt` / `parseNum` / `util.SplitCsv`；`util` 加 `doc.go` 声明收录标准。

### 验证

```
./scripts/arch-check.sh --strict      12 项全过（含新增 §12）
scanner:  go build ./... + vet + go test -short ./...      全绿
          goat 本机运行下精度用例 Probe 4/4、Validator 4/4
api-server: go build ./... + vet + go test ./...           全绿
```

### 新增文档

`docs/adr/0001-probe-module.md`、`0002-shared-in-assembly-repo.md`、
`0003-gate-is-enforced.md`；`SCALING.md` §4.4/§5 与 `ARCHITECTURE.md` §3/§5/§6
同步为当前事实。

### 7. 版本库卫生：又两类「不该进库」的东西

| 问题 | 事实 | 处理 |
|---|---|---|
| 未声明的 gitlink | `api-server/` 里有一份 `webpage` 的检出（自带 `.git`），被 Git 记成 mode 160000；没有 `.gitmodules`，也没有任何代码引用。克隆到别处会既拉不到该提交、又留一个空目录 | 解除跟踪 + ignore；arch-check 新增 §13（有 160000 条目但无 `.gitmodules` 声明即违规） |
| README 模块表过期 | 仍写着 `gateway/route`、`poolcheck`、`proxytest`、`worker/prober`，而实际已是 `channel/` 与 `probe/{check,verifier,scheduler}` | README、ARCHITECTURE §7、本文件顶部流程图同步，并加旧名对照一行 |

### 8. 靶场精度用例的口径修正（两处期望错）

1. **环境占位端口计入分母**：综合用例把本机被 nginx 占用的 28081、
   被 squid 占用的 3128、被其它程序占用的 9090 计入精度，探针看到的是别人
   的服务，恒定 `Probe:FAIL`。改为先按端口归属筛选（与 `portOwnedByOther`
   同一判据），未监听/被占用的显式 SKIP，分母只算靶场真正在跑的用例。
2. **9248 域名白名单代理**：它只放行 `example.com` / `httpbin.org` /
   `127.0.0.1`，而准入判据要求能到任意裸 IP 目标，必然被拒。它「是代理」
   但「不可作为通用代理上报」，期望应归入 `notReportable`（此前期望通过，
   被记成 FALSE-NEGATIVE）。

修后（靶场单实例、端口未被抢占）：
```
Probe:     106/106 correct (100.0%)
Validator: 106/106 correct (100.0%)
False Positives: 0    False Negatives: 0
```

> 注意：靶场的限流代理（9181）按**进程内连接计数**限流（>64 连接即 429）。
> 同一靶场实例被多轮用例反复打满后会出现偶发 FALSE-NEGATIVE，重启靶场即恢复。
> 这不是扫描器缺陷——判定时应先重启靶场再下结论。

### 9. 部署链：构建产物名与 pm2 进程名两处错位

| 问题 | 事实 | 后果 |
|---|---|---|
| `manage.sh build:scanner` | 编译输出 `scanner` | pm2 加载的是 `./free-proxy-scanner`；`build:scanner` 之后 `pm2 restart` 重启的仍是**旧二进制**，构建形同虚设 |
| `ecosystem.config.js` app 名 | `free-proxy-api` | 与 pm2 实际进程名、`manage.sh health` 的重启目标 `free-proxy-hunter-api-server` 都不一致；`pm2 start ecosystem.config.js` 会另起一个新进程 |

两处都已修正（build 输出改为 `free-proxy-scanner`，app 名改为
`free-proxy-hunter-api-server`），并新增 arch-check §14 静态拦截：
ecosystem 的 `script` 必须有对应 `go build -o <同名>`，每个 `name` 必须被
`manage.sh` 引用。

### 10. 启动期注册没有重试：部署窗口会把扫描节点打成 errored

部署新 api-server 时 scanner 先 `os.Exit(1)`（注册撞 `connection refused`），
pm2 `max_restarts=5` 在重启窗口内打满 → 两节点同时 `errored`、健康巡检
2112/2113 一起 FAIL（2026-12-07 实测）。

修复：`api.Client` 增加幂等请求重试预算（默认 5×3s，仅对网络错误/5xx），
4xx 立即返回。实测：api-server 停机期间启动 scanner，17:09:30 启动失败后
重试，17:09:37 `Scanner注册成功`——不再退出。

### 15. 门禁自身的 bug：管道子 shell 丢失违规标记

§14 首次实现用 `node ... | while read`，失败标记写在子 shell 里，父 shell 的
`FOUND` 恒 0，于是「打印违规 + ✅ 通过」并存。改用进程替换后注入验证：
`clean=0 / injected=1 / restored=0`。ADR-0003 已加铁律：新增检查项必须实测
退出码，不能只看打印。

### 12. pm2 托管扫描节点的事故与退出（2026-12-07 深度复盘）

> **本节的执行对象已不存在（2026-12-08）**。§12 讨论的是「在本机托管 scanner」，
> 而本机从 2026-12-08 起不再运行 scanner（全部迁到远程节点，见 §13）。这一节
> 保留为历史复盘：其中的 pm2 pid 污染、健康巡检自激循环、supervisor 的
> `setsid`/`ps`/端口未释放三个坑**仍是有效的教训**，与是否本机托管无关。


**现象**：扫描节点每几分钟被停一次，`pm2 list` 显示 `stopped`（有时 `errored`），
`/healthz` 同时不可达；`pm2 restart` 之后 30~90 秒内又停。

**证据链**（`~/.pm2/pm2.log`）：

```
18:19:32 App [free-proxy-scanner:31] exited with code [0] via signal [SIGINT]
18:21:25 error: TypeError: One of the pids provided is invalid
18:21:25 log:  Stopping app:free-proxy-scanner id:31
18:25:28 error: TypeError: One of the pids provided is invalid
18:25:28 log:  Stopping app:free-proxy-scanner id:31
18:35:13 log:  Stopping app:free-proxy-scanner id:33     ← pid=3019475 实际是 scanner-2 的
```

日志里累积 **11,315** 条 `pidusage: One of the pids provided is invalid`、
**2,770** 条 `failed to kill - retrying`。同一污染也波及本机其它项目的进程
（`paimian-backend` 被反复 SIGINT）。

**根因（两层）**：

1. **pm2 v7 daemon 状态损坏**：daemon 已连续运行 13.5 小时，其间反复
   `pm2 delete` / `pm2 start` 同一组名字前缀相同的进程（`free-proxy-scanner`
   与 `free-proxy-scanner-2`），daemon 的 pid 跟踪表把 id:33 的 pid 记成了
   3019475（实际属于 scanner-2），随后按错误 pid 发 `Stopping app`。这是
   daemon 级问题，**不该由本仓库靠反复 pm2 操作去对抗**。
2. **健康巡检的自激循环**（本仓库自己的问题）：`manage.sh health` 任意端点失败
   就立刻 `pm2 restart`；重启窗口里端点必然不可达，cron 每 10 分钟又当新故障
   再重启 → 节点永远起不来。

**处置**：

| 项 | 动作 |
|---|---|
| 扫描节点托管 | 退出 pm2，改由 `scripts/scanner-supervisor.sh`（`setsid` + pid 文件 + 15s 轮询）独立监督；`ecosystem.config.js` 不再包含 scanner |
| `manage.sh health` 自动修复 | 连续两次确认才算故障；同进程 30 分钟冷却；重启后等 30s 复验、失败只告警不二次重启；扫描节点改调 supervisor 的 `once` |
| 门禁 | arch-check §14b：ecosystem 不得托管 scanner（避免两套托管抢节点）、supervisor 引用的二进制必须存在；§14 增加「禁止 `stop_exit_codes`」 |

**验证**：supervisor 托管后，4 分钟窗口内 pid 不变、拉起计数 0 增长、
`healthz` 全程 200，`pm2 list` 中不再有 scanner。

### 12.1 supervisor 自身的两个坑（一并封存）

写监督器时连踩两坑，都不是「代码逻辑错」而是**进程语义错**：

| 坑 | 现象 | 根因 | 修法 |
|---|---|---|---|
| `setsid` 会 fork | 每 15s 判定「不在」并拉起，4 分钟 50~80 次拉起风暴 | `setsid` 发现自己不是进程组 leader 时 **fork 子进程后立即返回**，`$!` 记下的是已退出的包装进程 pid | 改用 `nohup`（exec 不 fork），`$!` 即节点进程本身 |
| `ps -o args` 取空 | 活着的节点被判死 | `setsid`/脱离会话的子进程上 `ps` 偶发取不到命令行；「取不到」被误当成「不在」 | 命令行比对只用于**证伪**（明确不匹配才判死），取空时保留 |
| 端口未释放就拉起 | 节点启动即报 `listen tcp :2112: bind: already in use` 后退出，监督器再拉，15s 一轮永不停 | 上一轮进程仍在优雅退出、端口还没放，新一轮启动立刻失败 → 判「不在」→ 再拉 | 启动前先 `kill_port_owner` 清占用者（只匹配本项目路径），确认端口空闲再起 |

**最终判据**：存活以**健康端点**为准（`curl :2112/healthz` 2xx），pid/ps 只用于
`status` 展示与「证伪」。端点通就绝不动；不通且 pid 存活则给一轮宽限；不通且
pid 不存在才清理端口并拉起。这一条同时切断了「绑端口失败 → 再拉」的自激循环。

四个坑都写进脚本注释，避免下一个人重新踩。


**遗留**：pm2 daemon 的 pid 污染仍影响同一台机器上的其它项目，需要一次
`pm2 kill` + `pm2 resurrect` 才能彻底清掉，但那会重启所有其它会话的进程，
**不在本仓库范围内**，留给该机运维决定。

### 13. 扫描节点退出本机：本地构建、远程运行（2026-12-08）

**问题**：扫描节点曾跑在本机（local-server-001，家宽后面），最多两实例。
扫描一轮是对约 4.4 万候选的并发拨号，它同时吃掉三样**共享**资源：

| 资源 | 后果 |
|---|---|
| 路由器 NAT 表 | 2026-11-11、11-12 两次整机 TCP 卡死都源于扫描风暴打满家宽路由 |
| 本机出口带宽 | 与 api-server / 网关 / 同机其它项目抢带宽 |
| 本机内存 | scanner 常驻数百 MB，与 k8s、多个爬虫争抢 |

本机的 `proxy-scan-guard` 因此会在 `SYN-SENT > 800` 或 `TIME-WAIT > 15000`
时**直接杀掉** scanner 进程（见 `docs/scanner-ops-runbook.md`）。也就是说，
在家宽上跑扫描是「要么打垮路由、要么被 guard 杀掉」的两难。

**决策**：本机只跑 api-server（+ 前端 / 网关），扫描节点一律部署在**具备独立
公网出口**的远程主机上。本仓库负责「本地构建、远程分发、跨机巡检」。

| 环节 | 落地 |
|---|---|
| 构建 | `./manage.sh build:scanner`（`CGO_ENABLED=0` 静态二进制） |
| 分发 | `./manage.sh deploy:scanner` → `scanner-supervisor.sh deploy`（scp + rename + restart） |
| 常驻 | 远端 **systemd**（`Restart=always`、`TimeoutStopSec=30`、`LimitNOFILE=65535`） |
| 巡检 | `scripts/scanner-supervisor.sh check|once`：SSH 判 active + 健康端点 2xx，带冷却才重启 |
| 回连 | 节点经 WireGuard（`10.13.0.x`）访问 001 的 api-server；健康端点只监听回环，不裸奔公网 |

**⚠️ 事故与红线（2026-12-08）**：第一版把扫描节点放在了 `aigchub-001`
（阿里云内蒙，承载对外业务的生产服务器）上，实际运行 **12:11:05 → 14:49:36，
约 2 小时 38 分钟**。这是**严重错误**：扫描是 4.4 万候选的并发拨号，对生产
服务器的公网声誉、云厂商风控与备案构成真实封禁风险。处置：立即停止并禁用
远端单元、删除 `/root/fph-node` 与 `~/.free-proxy-hunter`、清掉 DB 里该
scanner 及其 158 条 metrics；仓库默认节点清单清空，并加生产主机黑名单。

**现行纪律**：

- **默认无节点**。`scanner-supervisor.sh` 的 `nodes()` 默认输出空，未显式
  设置 `FPH_SCANNER_NODES` 时**不巡检、不部署、不启动**——宁可扫不了，也
  不误伤生产机。
- **生产主机黑名单**（`PROD_HOSTS_RE`）：`aigchub-001|aigchub-wg|landui-001|
  leetcode-001|vps-lax|local-server-001|local-server-002`。`check/status/once/
  stop/deploy` 全部路径先过 `is_prod_host`，命中即 REFUSED，连 SSH 都不发。
- **要启用节点**：必须是**专门的、可接受扫描流量的扫描机**（不承载业务），
  以 `FPH_SCANNER_NODES` 显式声明，格式
  `名字|SSH主机|systemd单元|远端健康地址|安装目录`。
- 门禁 **§14d**：默认清单必须为空、文档不得出现生产主机、supervisor 必须
  带黑名单且在 deploy/once 调用 `is_prod_host`（三者缺一即 exit 1）。

**删掉的路径**（都为「在本机拉起 scanner」）：`start.sh` 的 `start_scanner`
改为「清本机残留 + 巡检远程」、watchdog 不再重启本机 scanner、`start_keepalive`
改为不启动；`manage.sh health` 不再探测本机 `:2112/:2113`，改为委托跨机巡检 +
  检查本机有无 scanner 进程；`scanner-supervisor.sh` 从「本机 setsid/nohup +
  15s 轮询」重写为「SSH 跨机巡检 + 冷却重启 + deploy」；`arch-check.sh` 新增
  **§14c**（本机不得启动 scanner）与 **§14d**（生产主机黑名单）。

**验证**（2026-12-08，事故处置后）：

```
./manage.sh health
  api-server :53361  OK
  scanner    未配置节点  OK（默认安全状态：不外发扫描）
  本机扫描进程 0 个  OK
  [SUCCESS] 全部健康

./scripts/scanner-supervisor.sh status   → 未配置节点（exit 0）
FPH_SCANNER_NODES=aigchub-001 时：
  status → REFUSED（生产服务器黑名单，exit 1）
  deploy → 拒绝：aigchub-001 在扫描黑名单里（exit 1，未发 SSH）
./scripts/arch-check.sh --strict → ✅ 无违规（exit 0）
```

`aigchub-001` 处置后复核：unit 文件已删、`systemctl list-unit-files | grep -c fph`
= 0、`pgrep -af free-proxy-scanner` 无输出、`:2114` 未监听、`/root/fph-node` 与
`/root/.free-proxy-hunter` 已不存在。

---

## 二十一、代理池模块边界收紧（2026-12-10）

详见 `docs/adr/0005-pool-module-boundaries.md`。要点：

### 1. `internal/pool` 只剩「选池」五件事

```
filter.go      条件 → SQL（ApplyFilter/Base）
conditions.go  条件运算（Intersect）与国家码校验
criteria.go    Criteria 与 Filter ↔ Criteria ↔ 池实体 的两侧转换
scope.go       成员形态（condition/manual/hybrid）的语义与 SQL
resolver.go    池实体 → 自洽 Criteria（CriteriaForPool）、来源池嵌套
poolquery.go   池的**唯一**查询入口（CandidateIDs/CandidateQuery）
member.go      进/出池规则的判定（worker 只驱动）
picker.go      Criteria → 候选查询、游标轮询、随机取样、隧道三阶段
```

### 2. 搬出去的三件事

| 搬出内容 | 新位置 | 理由 |
|---|---|---|
| 池实体缓存 `PoolCache` | `internal/channel/poolcache` | 交付侧的读优化，选池层不该知道池存在哪张表 |
| 固定代理派发 `FixedProxyPicker` | `internal/advancedproxy` | 独立表/生命周期/计费；不参与条件筛选与判死 |
| 协议能力表 `TunnelCapableProtocols` | `internal/upstream` | 判断「能否建隧道」的知识属于传输层；隧道三阶段策略**留在** pool |

### 3. 查询入口从两条收成一条

`EffectiveQuery`（旧口径）与 `CriteriaForPool + Query`（新口径）并存，
导致池详情/预览/体检/进池 worker 与网关/提取接口对同一个池可能给出不同答案。
**旧口径已删除**，四处调用方全部改走 `CandidateIDs` / `CandidateQuery`（ADR-0005）。

### 4. 同时修掉的对客缺陷

提取接口对「请求条件与池条件互斥」此前返回 `count:0`（静默），
现在与网关一致：`code=400` + 可操作文案，且区分「客户写法冲突」与
「池的来源池互斥（配置问题）」两种文案。回归用例：
`TestPoolExtractContradictoryConditionsReturn400`。


---

## 二十二、模式类条件校验与对客回归（2026-12-13）

详见 `docs/adr/0007-validate-mode-conditions.md`、`tests/e2e/`、
`goal-evidence/architecture-and-source-efficiency-2026-12-13.md`。

### 1. 条件分两类，错误语义必须分开

| 条件类型 | 例子 | 写错时 | 为什么 |
|---|---|---|---|
| **可枚举（模式类）** | `protocol=ftp`、`country=USA`、`auth_state=noslved` | **400 + 改法提示** | 该取值根本不存在，永远匹配不到；回「没货」会让客户去排查库存 |
| 自由文本 / 数值 | `city=Seattle`、`min_speed=2000` | 空结果 | 语义合法，只是当下无候选 |

`pool.ValidateCountries` / `CanonicalProtocols` / `ValidateAuthStates` 是
这一类的**唯一**实现与文案，网关、提取、列表、动态、统计、国家目录全部调用。
`https`/`http_proxy`/`socks4a` 是**等价别名**，归一后参与选池（不是报错）。

### 2. 自检端点 `proxy.self` 必须与真实派发同判据

- 固定代理抢跑只在「无条件全池」请求时发生（`hasExplicitCriteria`）；
- 条件写错时回 `condition_error`，而不是只回 `available:false`。

### 3. 对客池 API 要有黑盒回归框架

`tests/e2e/`（39 条硬断言）覆盖：三入口同条件语义、互斥条件 400 文案、
统计口径一致性、鉴权、条件写错、协议别名。它是「单元测试全绿但对客语义
漂移」这一类问题的唯一防线（ADR-0004/0005 两次事故均由此类问题引发）。

### 4. 发现层的取源策略：源够、验证算力不够

`cmd/diag/source_roi` 对 50 个源抽样 68k 候选实测：总命中率 2.2%，头部源
（vakhov-socks4 23.8%、gproxynet-http 14.7%、stormsia-http 13.5%）远高于
长尾。因此验证预算按 ROI 分配：

```
拉取：全量（各源窗口偏移跨轮持久化，保证长列表尾部也能轮到）
验证：recheck.Budget(workers) 只验队头的一批
补扫：上一轮命中候选（内存索引）在下一轮开始前先验一遍（命中率 8~15%）
```

这三件事都落在 `scanner/internal/scanner/recheck` 与
`ip_scanner_list.go` / `ip_task_pool_stats.go`，**不需要再靠「跑更多 CIDR
任务」提升产出**。
