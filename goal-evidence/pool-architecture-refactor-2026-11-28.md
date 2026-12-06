# 代理池架构审查与重构（2026-11-28）

## 你的判断是对的，而且现状有 5 个实打实的架构缺陷

**池的本质**：从底层大池按规则**实时**选。这一层设计是对的——池 1/2/3 确实是
纯条件实时选（`proxy_pools.entry_rule` 为空、`pool_members` 无记录）。

但「规则 → SQL」的实现被复制了 **三份**，而且已经分叉。

### 缺陷 1：三份筛选实现，语义已经不一致

| 位置 | 支持的过滤维度 |
|---|---|
| `pool/resolver.go` `applyConditions` | protocol/country/anonymity/min_speed/max_failures/fresh_hours |
| `gateway/selector.go` `conditionClause` | 同上 |
| `handler/pool.go` `baseQueryBuilder` | 同上 **+ auth_state**，且**额外排除本地地址** |

后果：
- `auth_state` 只有提取接口能筛，网关筛不了；
- 本地地址排除只有提取接口有，**网关可能选中 127.x 的代理**；
- 三套 CSV 解析（`util.SplitCsv` / `csvFilter` / `splitCsv`）语义略有差异。

### 缺陷 2：可用性基线不一致（严重）

`NOT (require_auth=1 AND 凭据为空)` 这条「要认证但没凭据的代理不能选」
**只有 handler 有**。gateway 与 resolver 都没有——意味着动态隧道可能选中
一个需要密码的代理，客户端直接吃到 407。

### 缺陷 3：`r.URL.Query()` 读错对象（最严重，导致条件完全失效）

实测：`curl -x 'http://key@host:53363?country=CN' https://target`
网关读到的 `country` 是**空**。

原因：HTTP 代理请求里 `r.URL` 是**目标地址**，客户端的条件挂在**代理 URL** 上
（`-x 'http://key:opts@host:port'`），Go 的 `http.Server` 解析代理请求时把它丢了。

**这是「按条件选池」整个能力形同虚设的根因**——条件从来没传到 SQL。

### 缺陷 4：同名池跨用户串联

`poolCache.get(name)` 按名字取**第一个**匹配。同名池分属不同用户时，
A 用户的池可能被 B 用户拿到。（生产路径已走 `getForUser`，但 `get` 仍在。）

### 缺陷 5：每请求 2 次 DB 查询

`randomSample` 里 `Count()` + `Offset()` 各建一次 builder，条件复用不彻底。

## 重构做了什么

### 1. 单一条件载体：`pool.Filter` + `pool.ApplyFilter`

新增 `internal/pool/filter.go`：

```go
type Filter struct {
    Protocols, Countries, Anonymity, AuthStates []string
    MinSpeed, MaxFailures, FreshHours int
    ExcludeIP string
}
func ApplyFilter(q *gorm.DB, f Filter) *gorm.DB   // 唯一 SQL 翻译
func FromPool(p *model.ProxyPool) Filter
func SplitCSV(v string) []string                   // 唯一 CSV 解析
```

**可用性基线也统一在这里**：`status=available` + 排除"要认证没凭据" +
排除本地地址。三个入口现在行为一致。

### 2. 三处调用方全部改成委托

- `pool/resolver.go`：`applyConditions` → `ApplyFilter(q, FromPool(p))`
- `gateway/selector.go`：`conditionClause` → `ApplyFilter(...)`，`splitCsv` → `pool.SplitCSV`
- `handler/pool.go`：`baseQueryBuilder` / `applyPoolFilter` → 同样委托

### 3. 条件改走 `Proxy-Authorization` 密码位

与 SOCKS5 入口统一：

```bash
# HTTP 入口
curl -x 'http://<key>:country=CN@host:53363' https://target
curl -x 'http://<key>:pool=socks4-usable@host:53363' https://target
curl -x 'http://<key>:session=job-1&session-time=600@host:53363' https://target

# SOCKS5 入口（同样写法）
curl -x 'socks5h://<key>:country=CN@host:53364' https://target
```

**兼容旧写法**：`X-Proxy-Country` 等请求头仍然生效（`paramOpt` 会退回）。

### 4. 测试夹具修正

统一 `ApplyFilter` 后，原本用 `10.0.0.x` 的测试夹具被本地排除规则挡住了
（这是**正确行为**——内网地址不该进库存）。已把夹具换成公网段
`203.0.113.x`；确实需要本地代理的用例（网关单测用 127.0.0.1 搭本地上游）
通过 `Filter.AllowLocalInventory` / `Gateway.allowLocal` 显式打开。

## 实测验收

### 条件筛选真正生效（修复前的反例 → 修复后）

**修复前**（条件被丢掉，返回随机国家）：
```
?country=CN → MY / DE / US / CN / ZW  （只有 1 个对）
```

**修复后**：
```
http://<key>:country=CN@127.0.0.1:53363
→ 39.106.165.196 (CN)
→ 106.14.104.209 (CN)
```

### 三个入口语义一致

同一条件 `country=CN`：
- 提取接口 → 全部 CN ✅
- 网关 HTTP 入口 → 全部 CN ✅
- 网关 SOCKS5 入口 → 全部 CN ✅

### 测试

`pool` / `gateway` 包全绿。`handler` 有 2 个**既有失败**
（`TestReportHandler_*`，stash 掉本次改动后同样失败，与本次无关）。

## 架构评价与后续建议

### 当前分层（重构后，合理）

```
proxies 表（底层大池）
   ↓  pool.Filter / ApplyFilter（唯一规则翻译）
ProxyPool（命名规则：条件 + 成员模式 + 源池嵌套）
   ↓  pool.EffectiveQuery（池之间的关系：并集 / 手动 / 混合）
三个消费入口：提取接口 / HTTP 网关 / SOCKS5 网关
```

### 仍可改进的两点

1. **`EffectiveQuery` 每请求重算**：纯条件池每次要跑递归 SQL。
   对当前规模（池 3 个、代理 200 条）无压力；池数量上去后可加 10s 级缓存
   （网关已有 `poolCache`，提取接口没有）。
2. **`EntryRule` 物化与「实时」并存**：池 4 用了 `entry_rule` 把成员写进
   `pool_members`。这与「实时按规则选」是两种模型，混用会让「池里到底有什么」
   变得难解释。建议要么全用条件实时（推荐，符合你的直觉），
   要么明确 `entry_rule` 只用于「冻结快照」场景。
