# 代理池模块再独立化（2026-12-10）— 验收记录

> 配套：`docs/adr/0005-pool-module-boundaries.md`（决策）、
> `docs/ARCHITECTURE-MAP.md` §二十一（结构）、`docs/ARCHITECTURE.md` §7（落位）。

## 一、结论

`internal/pool` 从「12 文件 2006 行、五类职责混装、两条并行查询口径」收成
「9 个文件 1507 行、单一查询入口」，并搬迁三块不属于选池的东西：

| 搬出 | 新位置 | 原因 |
|---|---|---|
| `FixedProxyPicker`（托管代理派发，133 行） | `internal/advancedproxy` | 独立表/生命周期/计费，与免费库存不是一类东西 |
| `PoolCache`（池实体缓存，77 行） | `internal/channel/poolcache` | 交付侧的读优化，选池层不应有表 I/O |
| `TunnelCapableProtocols`（协议能力表） | `internal/upstream` | 判断「能否建隧道」的知识属于传输层 |

同时**删除**旧查询口径 `EffectiveQuery` / `ApplyConditions`，四处调用方
（池详情、池预览、池体检、进池 worker）改走唯一入口 `CandidateIDs` /
`CandidateQuery`；**进/出池规则**从 worker 挪回池模块（`member.go`）。

## 二、顺带修掉的对客缺陷

提取接口在「请求条件与池条件互斥」时此前**静默返回 `count:0`**，而网关回 400。
线上实测版本已从 `{"code":0,...count:0}` 变为
`{"code":400,"message":"请求条件与条件池 \"socks4-usable\" 的筛选条件无交集…"}`，
且区分两种文案：客户写法冲突 vs 池的来源池互斥（配置问题）。
回归用例：`internal/handler/pool/pool_test.go` 的
`TestPoolExtractContradictoryConditionsReturn400` /
`TestPoolExtractMissingPoolStaysEmpty`。

## 三、验证

```
$ go build ./...                     ✅
$ go vet ./...                       ✅
$ go test ./...                      ✅ 34 包 0 失败
$ ./scripts/arch-check.sh --strict   ✅ 无违规（此前 picker.go 408 行擦线，拆分后 284 行）
```

新增/改写的测试（全部通过）：

| 用例 | 锁定什么 |
|---|---|
| `pool/scope_test.go`（4） | Scope 三种成员形态的 SQL 语义（含「空成员=空集」） |
| `pool/poolquery_test.go`（6） | 唯一入口：来源池并集→本池条件、hybrid 跨来源、禁用来源、无交集、进/出池规则 |
| `advancedproxy/pool_test.go`（5） | 只派发 active、按 Key 隔离、带凭据、IsManaged 判来源、托管代理永不判死 |
| `channel/poolcache/poolcache_test.go`（4） | 同名池不跨用户、停用池不缓存、TTL 过期收敛、零值安全 |
| `handler/pool`（2 新增） | 互斥条件 400、停用池仍按空集 |

## 四、真机回归（部署新二进制后，对照改动前基线）

| 场景 | 改动前 | 改动后 |
|---|---|---|
| HTTP `country=CN` | 200 / 113.204.79.230 | 200 / 113.204.79.230 ✅ |
| `pool=http-usable&country=TR` | 502（上游抖） | 502（同一上游）✅ |
| 网关池+请求互斥 | 400 明确文案 | 400 明确文案 ✅ |
| **提取接口池+请求互斥** | **count:0（静默）** | **code=400 明确文案** ✅ 修正 |
| SOCKS5 `pool=socks5-usable&country=CN` | CN 出口 | CN 出口 ✅ |
| 粘性 `session=job-z` ×2 | 199.116.114.11 ×2 | 199.116.114.11 ×2 ✅ |
| 自检 `proxy.self` | sock4 199.116.114.11 | sock4 199.116.114.11 ✅ |
| 提取 `num=2` / 池统计 / 国家列表 | 正常 | 正常 ✅ |

## 四.5、来源池合成：额外修复（本轮线上自测发现）

在线上构造「父池 = [手工池(2 条 socks4), socks5 条件池]」实测，部署前父池
一共 173 条**全是 socks5**，手工池钉进去的两条 socks4 一条都没出现——
早期实现把「成员为 manual 的来源池」当成无限制（丢掉成员），父池悄悄变大。
修复后同一组合：

```
_tmp-src-manual   2   {socks4:2}
_tmp-src-socks5 173  {socks5:173}
_tmp-parent     175  {socks5:173, socks4:2}   ← 修复前 173
```

实现方式：来源以**节点**（`Scope.SourceNode`）逐个保留、彼此并集，避免把
来源条件先并成一个集合造成的跨来源错配；父池按
「本池条件 ∧ 来源范围 ∪ 本池成员」合成。回归用例
`TestCandidateQueryMixedSourceKindsBothContribute` 以同类数据锁定。
临时池（id 11/12/13）测后已删除，线上库无残留。

## 四.6、二三轮：对外契约收窄 + 唯一键收敛

**契约收窄**（外部 0 调用的符号一律私有/删除）：

| 符号 | 处理 |
|---|---|
| `ApplyFilter` / `Base` / `FromPoolFilter` | → `applyFilter` / `base` / `fromPoolFilter` |
| `SQLForCriteria` / `ScopeQuery` / `Scope.MemberIDs` | 私有（`CandidateIDs`/`Query` 内部使用） |
| `CountryHint` / `SplitNames` / `FromPool` | 私有或删除（`FromPool` 与 `CriteriaForPool` 重复） |
| handler 直接比较 `Scope.Kind` | → `Criteria.IsManualMembership()` 语义方法 |

**顺带收掉的分叉**：池表单的国家码错误文案（「国家码 X 不合法」）与网关
（「未知国家/区域码 X（是不是想写 US？）」）不一致；现在 handler 只做语形
解析，校验与文案统一委托 `pool.ValidateCountries`，回归
`TestCreatePoolCountryErrorMatchesGatewayWording`。

**唯一键收敛**：`ip:port` 身份键原有三份实现（`health.Key`、`pool.ProxyKey`、
`advancedproxy` 内联）+ 两份 `itoa` 副本，喂的是「健康记忆 hot-skip」与
「选池 SkipHot」两张独立表，格式一旦分叉就会对同一上游给出不同结论。
现在唯一实现 `upstream.Key`（与拨号形态 `upstream.Address` 并列），
三处委托，回归 `upstream/key_test.go`。

`internal/pool` 生产代码：1936（起点整理后）→ **2324 行 / 9 文件**（新增
member.go 与 scope 的来源节点逻辑，删除 fixedproxy/poolcache/FromPool 等）。
注意这是「职责更清楚后的净增」，不是膨胀：来源节点的逐条渲染替代了此前
「先并集再取交集」的错误合成。

## 四.7、回归补强：来源合成表驱动用例

`scope.go` 的逐节点渲染此前只有 44% 覆盖（嵌套子来源、hybrid 来源节点、
manual 的分配约束排除项都未覆盖）。新增 `internal/pool/sources_test.go`：

| 用例 | 锁定 |
|---|---|
| 单条件来源 | 来源条件即候选范围 |
| 两个条件来源取并集 | 并集，不是先并条件再取交集 |
| 成员来源 + 条件来源 | 两类来源同时生效 |
| hybrid 来源：成员不筛条件 | 成员与「自身条件 ∧ 子来源」取并集 |
| 嵌套来源：父子条件取交集 | 嵌套来源与父来源条件交集为空时=合法空集 |
| 条件型来源与成员型来源并存 | 两类并存不互相覆盖 |
| `TestScopeQueryHybridOwnMembersBypassConditions` | 本池成员不筛条件 |
| `TestExcludeScopeAppliesToManual` | 排除项是分配约束，manual 也生效 |

`internal/pool` 语句覆盖率 67.3% → **69.6%**；`scopeQuery`/`scopedWithSources`/
`renderUnion`/`conditionWithChildren` 均达 100%，`renderNode` 44.4% → 77.8%。

## 五、遗留（不影响上线）

1. 池缓存仍是 10s TTL 整体重载：池停用/改名最长 10s 收敛（跨包无法主动
   invalidate）。既有行为，本次未改；若要做零延迟，需把控制面与数据面
   装进同一进程并暴露 `Invalidate` 钩子。
2. `internal/handler` 仍是 15 个生产文件（门禁上限），本次在 `handler/pool`
   内新增函数未加文件；再扩功能须先合并现有文件。
3. `internal/pool` 的 `filter.go` 319 行接近门禁，但仍是「条件解析 + 翻译」
   同一职责，暂不按行数强拆。
4. **库存与出口不一致（既有问题，非本轮引入）**：线上 `183.60.148.6` 库内
   `country=CN`、`status=available`（2026-12-09 20:33 由 api-prober 标记），
   实际经它转发出口是 HK（`209.248.0.195`）。`pool` 按库存的 country 选池，
   无法阻止这类「上游 ≠ 出口」的代理进入国家池。`pool=…&country=CN` 的
   HTTP 入口 5/6 命中正确的 CN 上游，1/6 落到该代理。建议后续在复验阶段
   把 `EgressIP` 解析出的国家回写到库存（probe/check 目前未落库 egress）。



