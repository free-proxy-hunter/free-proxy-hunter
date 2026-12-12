# ADR-0005 代理池模块边界：五类职责分开，只有一个查询入口

- 状态：已采纳（2026-12-10）
- 影响面：api-server `internal/pool`、新增 `internal/advancedproxy`、
  新增 `internal/channel/poolcache`、`internal/worker/pool_member_worker.go`、
  `internal/handler/pool`、`internal/upstream`

## 背景

`internal/pool` 12 个文件 2006 行一次吃下五类互不相干的东西：条件载体与
条件→SQL、条件运算、池实体解析、选法（游标/取样）、池实体缓存，以及
客户托管固定代理的派发。同时「一个池有哪些代理」有**两条并行实现**
（`CriteriaForPool + Query` 与 `EffectiveQuery`），四个面板/后台入口用的是
旧口径，于是同一个池在网关与面板上可能给出不同答案。

2026-12-08 实测的两个症状是这条分叉的后果：
- `pool=socks4-usable&country=CN` 网关回 503「池里没有 CN」，而池本身有货；
- 提取接口对互斥条件静默返回 `count:0`，而网关回 400，两个入口语义不一致。

## 决策

### 1. 五类职责分到五个位置，pool 只保留「选池」本身

| 职责 | 位置 | 一句话理由 |
|---|---|---|
| 条件 → SQL、条件运算 | `internal/pool` | 选池的核心语义 |
| 池实体解析（来源池嵌套/环/成员集合） | `internal/pool` | 「这个池有哪些代理」的前半段 |
| 成员形态（condition/manual/hybrid） | `internal/pool/scope.go` | 成员怎么算是选池的输入 |
| 池实体缓存 | `internal/channel/poolcache` | 交付侧为省一次查询加读优化，选池层不该知道池存在哪张表 |
| 客户托管高级代理派发 | `internal/advancedproxy` | 独立表、独立生命周期、独立计费；不参与条件筛选，也不参与判死 |
| 进/出池规则 | `internal/pool/member.go` | 规则读的是池配置，和 Filter/Scope 同属「池怎么定义自己」；worker 只驱动 |

### 2. 只有一个查询入口

`poolquery.go` 对外只暴露：

```
CriteriaForPool   池实体 → 自洽 Criteria（含来源池嵌套、成员集合、无交集判定）
CandidateIDs      池实体 → 代理 id 子查询（计数/平均分/预览）
CandidateQuery    池实体 → 完整行查询（预览/体检）
Query / SQLForCriteria   Criteria → SQL
```

`EffectiveQuery` / `ApplyConditions` 已删除，四处调用方全部改走上面四个。
`ScopeQuery` 是「成员形态 → SQL」的唯一实现，`Query` 只是它的薄封装。

### 3. 成员形态收成一个值 `Scope{Kind, PoolID, Members, Sources}`

无人再需要自己写「manual 时只取成员、hybrid 时并集」的分支；`Criteria.Scope`
零值即「纯条件」。这消除了此前在 worker、提取接口、网关三处各自复制的分支。

来源池以**节点**形式携带（`Scope.Sources []SourceNode`，每个来源一个节点、
彼此取并集），而不是先把来源条件并成一个集合。后者会造成跨来源错配：
来源 A 限 socks4、来源 B 限美国，并集后变成「socks4 或美国」，候选比真实大一圈。

合成模型（与前端文案「来源池成员先取并集，再由本池条件进一步筛选」一致）：

```
本池条件 ∧ 来源候选范围 ∪ 本池成员
来源候选范围 = 各来源节点候选并集
   condition 节点 = 自身条件 ∧ 子来源
   manual 节点    = 其成员集合
   hybrid 节点    = (自身条件 ∧ 子来源) ∪ 其成员
```

纯手动池**不能**配置来源池（写入口 Create/Update 一致拒绝）——manual 的语义
是「成员由管理员钉入」，来源池是「候选范围」，两者叠加时无从确定成员算谁。

### 4. 协议能力归传输层

`TunnelCapableProtocols` 从 pool 移到 `internal/upstream`。为什么协议表属于传输层：
判断「某协议能否建隧道」的完整知识（握手形态、RFC 支持度、免费代理实测行为）
本来就只在 `upstream` 里，pool 只是消费它。

**保留**在 pool 的是「隧道场景怎么逐级放宽」（socks → 零失败 → 全协议三阶段）。
2026-11-29 实测：去掉第三阶段后 CONNECT 成功率从 ~85% 掉到 ~25%。这是
选池策略，与协议表是两个东西。

## 后果

**正面**

- 同一条件在网关、提取接口、池面板、进池 worker 四处语义一致；
- 互斥条件在两个入口都明确 400（提取接口此前静默空列表）；
- `internal/pool` 生产代码 1936 → 1507 行，单文件全部 ≤ 319 行；
- 新增包都有独立测试与包注释，`arch-check --strict` 通过。

**代价 / 已知取舍**

- 池缓存仍按 10s TTL 整体重载；池停用/改名最长 10s 收敛（跨包无法主动
  invalidate，见 `poolcache` 包注释）。这是既有行为，未变。
- 来源池的条件与父池条件**同源属性**才互斥；不同维度（父 socks4、来源美国）
  是正常用法（AND 之后仍非空），不会被误报 400——静态互斥判定只在「来源全部
  为纯条件型、且合并后交集为空」时触发。
- manual 池的进池候选仍用「本池自身条件」而不是 `CandidateQuery`——
  成员正是 worker 要写入的对象，用「已有成员集合」当候选会永远无候选。
  该语义用用例 `TestEntryCandidatesSkipsExistingMembers` 锁定。
- `inventory` 补货路径（`Criteria.PreferTunnel` 三阶段）未改，仅协议表来源变化。

## 验证

```
go build ./... / go vet ./... / go test ./...   全绿
./scripts/arch-check.sh --strict                ✅ 无违规
```

线上（部署新二进制后逐项对照改动前基线）：

```
HTTP country=CN                200 / 113.204.79.230       与基线一致
pool=http-usable&country=TR    502 / 193.255.128.112     与基线一致（上游抖）
池+请求互斥（网关）             400 明确文案               与基线一致
池+请求互斥（提取接口）         code=400 明确文案          **由 count:0 修正**
SOCKS5 pool=socks5-usable CN   CN 出口                   与基线一致
粘性 session ×2                199.116.114.11 ×2         与基线一致
自检 proxy.self                sock4 199.116.114.11      与基线一致
```

## 补充：对外契约收窄（2026-12-10 第二轮）

第一轮把职责搬准了，但导出的符号多于实际需要，`pool` 的公共面仍然虚胖。
第二轮按「外部有真实调用才导出」收窄：

| 由导出改为包内私有 | 外部调用数 |
|---|---|
| `ApplyFilter` / `Base` / `FromPoolFilter` | 0 |
| `SQLForCriteria`（改由 CandidateIDs/CandidateQuery 内部使用） | 0 |
| `ScopeQuery`、`Scope.MemberIDs`、`ScopeKind` 的成员比较 | 0 |
| `CountryHint`、`SplitNames`、`FromPool`（已删除） | 0 |

并补一个**语义方法** `Criteria.IsManualMembership()`，替代 handler 直接比较
`Scope.Kind`——成员形态的内部枚举不应成为对外契约，未来加 fixed/sticky
时不必回头改所有比较点。

同时收掉一处真实分叉：池表单自己写了一套国家码错误文案
（「国家码 X 不合法」），网关写的是「未知国家/区域码 X（是不是想写 US？）」。
现在 handler 只做语形解析，校验与文案统一委托 `pool.ValidateCountries`；
回归用例 `TestCreatePoolCountryErrorMatchesGatewayWording`。

## 补充二：唯一键收敛到 `upstream.Key`（2026-12-10 第三轮）

`ip:port` 这个「代理身份键」原本有三份实现（`channel/health.Key`、
`pool.ProxyKey`、`advancedproxy` 的 `IsManaged` 内联拼接），其中两份各有
一份 `itoa` 副本。它们共同喂给两张独立记忆表（网关健康记忆的 hot-skip、
选池的 `SkipHot`），靠「同一个字符串」对齐——任一份改了格式，就会出现
「hot-skip 认为没失败、健康记忆认为失败」的静默不一致。

现在唯一实现在 `internal/upstream.Key`（与 `upstream.Address` 并列：
Address 是拨号形态、Key 是身份形态），三处调用方委托它，`itoa` 副本删除。
回归用例 `upstream/key_test.go` 锁定格式。

