# 渠道代理模块抽取 + 住宅代理式粘性会话（2026-12-02）

本轮目标：把「渠道代理」从 api-server 的一个子目录抽成**独立可识别的模块**，
并补上住宅代理产品的核心能力——**session ID 粘性 + IP 独占分配**。

结论：模块抽取完成（`gateway` → `internal/channel`，19 个生产文件/2320 行，
外层只依赖 1 处）；粘性与独占语义已实现并用真实流量验证。

## 一、模块抽取：`internal/gateway` → `internal/channel`

### 为什么改名为 channel

原名称 `gateway` 描述的是「网关这种技术物」，但它在本产品里的身份是
**渠道代理**（把我们的代理池作为一条对外销售渠道）。改名后：

- 包名即职责：`channel` = 「对客的渠道接入层」，与「池（pool）」、
  「计费（billing）」并列，读代码的人一眼知道这是对客售卖面；
- 网关/HTTP CONNECT/SOCKS5 只是这个模块的**入口形态**，不是它的本质。

### 结构（19 个生产文件 / 2320 行，单文件最大 365 行）

```
internal/channel/            渠道代理主包（14 文件）
  channel.go                 装配与常量（超时链、重试预算）
  serve.go                   HTTP 入口编排
  socks5.go / socks5_codec.go   SOCKS5 入口（RFC 1928/1929）
  session_dispatch.go        ★ 粘性+独占的分配规则（唯一实现）
  plan.go / options.go       选项解析与选代理计划
  connect.go / forward.go    CONNECT 隧道 / 普通 HTTP 转发
  dispatch_probe.go          ★ 先探测再派发（已验证池）
  unverified_quota.go        ★ 未验证放行额度（拆自 dispatch_probe 以免超 400 行）
  selfcheck.go               proxy.self 自检
  billing.go / lifecycle.go / doc.go
  session/                   ★ 会话租约（粘性 + IP 独占）
  health/  access/  credential/  fee/
```

外层只依赖 1 处（`cmd/server/bootstrap_channel.go`），符合「模块边界 =
改动爆炸半径」的原则。

## 二、住宅代理式粘性会话

### 需求拆解

| 场景 | 期望行为 |
|---|---|
| 不指定 session | 每次请求换 IP（现有行为） |
| 指定 `session=job-1` | TTL 内始终同一 IP |
| 两个会话同时存在 | **默认不共享 IP**（池有闲时） |
| 池子确实不够 | 兜底共享，而不是直接 503 |

### 实现要点

1. **`session.Manager` 从纯 KV 升级为租约表**
   维护双向索引 `sessionID → proxy` 与 `ip → sessionID`，新增：
   - `Lookup`：粘性读（过期即释放租约）
   - `Bind(id, proxy, ttl, force)`：`force=false` 时若 IP 被别的会话占用
     返回 `ErrIPLeased`；`force=true` 才允许共享
   - `LeasedIPs(excludeSession)`：返回被**其它**会话独占的 IP（续租不被自己挡）
   - 换 IP / 释放 / 过期时**同时归还 IP 租约**（否则池子会被慢慢掏空）

2. **`Criteria.ExcludeIPs`**：批量排除已租 IP，选池 SQL 层生效
   （与单 IP 的 `Exclude` 分开：后者是「本次已失败」的重试约束）。

3. **`session_dispatch.go` 是唯一分配规则**，HTTP 与 SOCKS5 共用：
   ```
   1 会话已租且可用 → 直接复用（粘性）
   2 固定代理优先
   3 已验证池里、排除其它会话已租 IP
   4 动态池里、排除其它会话已租 IP
   5 兜底：允许共享（池子没空闲）
   ```

4. **自检 `proxy.self` 回显存量**：新增 `session` / `session_sticky` 字段，
   客户能直接看到「我这个会话是不是命中了既有 IP」。

### 实测（真实流量，2026-12-02）

```
同一会话 session=job-a 连续 5 次   → 142.54.237.34 ×5   ✅ 严格粘性
7 个不同会话各取一次              → 7 个不同 IP          ✅ 独占生效
同样 7 个会话第二轮再取            → 7/7 回原 IP          ✅ 粘性持久
SOCKS5 入口 session=sx 4 次       → 142.54.239.1 ×4       ✅ 两入口同一语义
proxy.self (session=sx)          → session_sticky: true  ✅ 自检可见
```

> 注：客户托管了固定代理时它优先，所有会话都会拿到固定代理——这是
> 「客户买的就是稳定不变」的正确行为。上面的动态池验证是在临时移除
> 固定代理后做的，验证完已恢复。

## 三、顺带修复

- `dispatch_probe.go` 365 行逼近 400 上限 → 拆出 `unverified_quota.go`（49 行），
  主文件降到 328 行。
- 旧的 `session.Set/Get` API 全量迁移到 `Bind/Lookup`，测试同步更新。

## 四、验证

```
./scripts/check.sh        ✅ 门禁通过
arch-check --strict       ✅ 0 违规（单包 14 文件，无超限）
go test ./...             ✅ 20 包全绿
```

新增单测 12 个：
- `session/session_test.go`（7）：粘性、独占、force 共享、换 IP 回收、
  过期释放、显式释放、自我排除
- `session_dispatch_test.go`（5）：端到端走完 pickForSession 的分配顺序，
  含「池不够时兜底共享」与「无 session 不粘性」

## 五、遗留

- 会话表是**进程内存**：多实例部署时每个实例各有一套租约，独占语义只在
 单实例内成立。上多实例前需要换 Redis（与限流、IP 冷却同一个待办）。
- `session_ttl` 目前取配置默认（300s），客户端可用 `session-time=` 覆盖，
  但**上限** 3600s 是硬编码；要做「按套餐给不同上限」需要接 ProductType。
- 提取接口（`/pool/extract`）还没有接 session：客户拿到的是一批静态 IP，
  要支持「提取出粘性入口」需要另做一个「会话入口下发」模型。
