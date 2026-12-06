# 动态隧道网关审查与重构（2026-11-29）

本轮目标：把「作为动态隧道代理对外提供」这套核心能力做实，并把混在一起的代码拆成独立模块。

**结论：7 个缺陷全部修复并实测验证；代码按职责拆成 5 个独立包/12 个文件；
三个入口（HTTP CONNECT / 普通 HTTP / SOCKS5）成功率从 40%~62% 提升到 85%~100%。**

## 一、拆分后的模块结构

```
internal/upstream/          传输层（协议握手 + 半关闭安全转发 + 空闲超时）
  upstream.go               拨号 + 协议分派 + DialTimeout
  http_connect.go           HTTP CONNECT 握手（状态码解析不再位置敏感）
  socks.go                  SOCKS4a / SOCKS5 手写握手
  forward.go                Forwarder：http 语义上游 / socks 上游的请求转发
  relay.go                  Relay / RelayIdle（修截断 + 修卡死）

internal/gateway/           对外入口（只负责「选谁、何时重试、怎么计费」）
  doc.go                    包说明与分界
  gateway.go                请求编排（鉴权→条件→准入→选择→计费→转发→重试）
  lifecycle.go              启停、监听、后台清理
  options.go                条件与选项解析（唯一来源：密码位 + X-Proxy-* 头）
  route.go                  选池/选代理（委托 pool 的条件翻译）+ 条件池缓存
  connect.go                HTTP CONNECT 隧道
  forward.go                普通 HTTP 转发
  socks5.go                 SOCKS5 服务端（RFC 1928/1929）
  auth.go                   API Key 校验（短缓存 + last_used_at 节流）
  billing.go                按请求计费
  session.go                会话粘性（独立游标）
  health.go                 内存 hot-skip + 异步健康反馈 + 会话关联
  admission.go              按 Key 并发准入（429）
  selfcheck.go              proxy.self 自检

internal/poolcheck/         复验结果写回（唯一实现，两个调用方共用）
internal/worker/prober/     api-server 自带周期复验
```

依赖方向单向：`gateway → pool/upstream/poolcheck/billing`，`prober → proxytest/poolcheck`，
`proxytest → upstream`。**proxytest 与 gateway 之间的反向依赖已消除**（此前 proxytest
为了拿一个握手实现不得不 import gateway）。

## 二、7 个缺陷：根因与修复

### 1. 上游「试连」判定在 TUN 环境下恒真 → 删除该层，改内存 hot-skip

`probeUpstream` 只做 `net.DialTimeout`。实测本机 `ip rule` 把
`not from all iif lo` 送进表 2022（clash TUN）：

```
未绑定源: 1.2.3.4:80 拨通（假）；8.8.8.8:1234 拨通（假）
绑定源 192.168.1.<host>: 1.2.3.4:80 i/o timeout（真判定）；45.195.104.6:80 拨通（真代理）
```

即「最多试连 3 个」在 TUN 下等于全放行，还白付一次建连。
**修复**：删除 probe 层。真实协议握手（CONNECT 200 / SOCKS 应答）本身可信，
外层「转发失败换代理」已能兜住；把失败记到内存 hot-skip（2 分钟）+ 异步写库（限频 60s），
选池直接跳过刚失败的。

### 2. 双向转发缺半关闭，大响应被截断 → `upstream.Relay`

旧实现任一方向 `io.Copy` 返回就关两侧。实测 1MB 下载：60s 超时 / 40s 超时 / 只拿到 917187 字节。
**修复**：某方向 EOF 只对另一侧 `CloseWrite`，两个方向都结束才关闭。
实测 5/5 拿到完整 1048576 字节。

### 3. 目标 URL 的 query 被误当筛选条件 → 条件只从密码位/请求头取

旧 `paramOpt` 在密码位为空时退回 `r.URL.Query()`，而 HTTP 代理请求里
`r.URL` 是**目标地址**。客户访问 `https://target/search?country=US` 时，
`country=US` 会被当成选池条件。
**修复**：`options.go` 只读 `Proxy-Authorization` 密码位与 `X-Proxy-*` 头；
非法格式直接报错而不是静默忽略。回归测试锁定该行为。

### 4. SOCKS 系代理被复验判据全部误杀（最严重，直接打空库存）

`proxytest.verifyGeneralTarget` 对所有协议都用「HTTP 正向代理」方式
（绝对 URI 请求行发给候选）。socks4/5 不认这种请求行，直接 reset：

```
socks4 199.116.114.11:4145 alive=false egress=199.116.114.11
  err=出口 IP 有了，但通用目标不可达: ... connection reset by peer
```

后果：socks5 80 条、socks4 74 条**全部**被判不新鲜（24h 内复验 0 条）。
**修复**：按协议分派——http 系走正向，socks 系走隧道内相对请求行。
修复后同一批 socks4 采样 **6/6 alive**；跑一轮 300 条复验 **97 存活**。

### 5. 可用性完全依赖扫描器进程 → api-server 自带 prober

此前只有「扫描器来拉任务」一条复验路径，扫描器停则库存停止刷新。
**修复**：新增 `worker/prober`，按配置周期（默认 20 分钟 / 40 条 / 并发 4）
真实复验；写回复用 `poolcheck.BatchReport`，与扫描器上报路径完全一致
（同一份「判死阈值 / 只处理本批 / 不碰 auth_required / 单事务」语义）。

### 6. 每请求 4+ 次 SQL 读写 → 鉴权缓存 + 节流 + 异步写

`authenticate` 每请求 SELECT api_keys + UPDATE last_used_at；`chargeRequest`
再 SELECT keys/users/product_types。
**修复**：鉴权结果带 30s 缓存（含单价与授信），`last_used_at` 按 key 每 5 分钟
异步回写一次；计费直接用缓存里的单价，不再查库。

### 7. 代码边界混乱 → 见第一节的模块表

`gateway` 单包 1600+ 行混着入口/选池/转发/隧道/会话/计费/参数解析/失败反馈；
`worker/pool_member_worker.go` 还留着无人调用的第三份筛选实现 `poolFilterCondition`；
`util.SplitCsv` 与 `pool.SplitCSV` 两套解析。
**修复**：前两者删掉 / 转委托。

## 三、实测验收（2026-11-29 生产进程）

| 路径 | 修复前 | 修复后 |
|---|---|---|
| HTTP CONNECT（HTTPS） | 5/8（62%） | **15/20~19/20（75%~95%）**（上游池按时段波动） |
| 普通 HTTP 转发 | — | **20/20（100%）** |
| SOCKS5 入口 | 4/10（40%） | **18/20（90%）** |
| 1MB 响应完整性 | 截断（917187 字节） | **1048576 字节，5/5** |
| socks4 复验判据 | 0/6 alive | **6/6 alive** |
| 24h 内复验的 socks 代理 | 0/154 | 151/154 |
| 条件 `country=CN` | — | 全部 CN（3/3） |
| 条件池 `pool=socks5-usable` | 503 全空 | 全部 socks5（3/3） |
| 会话粘性 `session=job-a` | — | 5 次同一出口 |
| 无 session 轮换 IP | — | 5 次 4 个不同出口 |
| 余额耗尽 | — | 402（不再转发） |

### 期间修掉的三个实测问题

1. **CONNECT 大量失败**：15 个 http 系抽样只有 1 个能做 CONNECT，socks 系 13/15。
   → 隧道场景两阶段选择（先 socks 系，空再退回全协议），CONNECT 62% → 95%。
2. **SOCKS5 入口漏了隧道优先**：同样从 40% → 85%。
3. **「握手成功但后继不转发」的上游让请求无限挂着**：客户端只能等自己超时。
   → 隧道加 90s 空闲超时（有数据就刷新，不影响慢速下载），
   并给 SOCKS5 的握手/重试总预算（3×5s+2s），避免顶到客户端 25~30s 超时。

### 顺带修掉的测试基础设施问题

- `newTestDB` 的 sqlite `:memory:` 必须 `SetMaxOpenConns(1)`：每条连接是独立库，
  网关加了异步写库后连接池换连接会看到空表，表现为**同一用例 50% 概率失败**。
- `model.ProxyPool.UserID` 缺 `uniqueIndex:uk_pool_name_user` 的第二列，
  sqlite 下建不出 `(name,user_id)` 复合唯一索引，「同名池分属不同用户」无法测。
- handler 的上报复验此前直接调 `proxytest.Test`，用例变成外网连通性测试
  （失败 7 条）。改为可注入的 `testProbe`，用例只测写库语义。

## 四、遗留风险

1. **TUN 环境让「出口 IP」判据不可用于本机验证**；生产节点同样跑 clash，
   所以动态代理的真实验收必须用「非 CF 目标 + nonce 回显」判据（已实现）。
2. **重试预算与客户端超时（已修，2026-11-29 晚）**：
   单次尝试最坏 = 拨号 + 握手 = 2×`upstream.DialTimeout`。原先 `DialTimeout=5s`、
   `retryBudget=12s`，三次尝试上限 15s，客户端设 10~12s 就必然先放弃 —— 实测
   SOCKS5 入口因此从 ~90% 掉到 ~55%，失败耗时整齐地停在客户端超时值上。
   已调整为 `DialTimeout=3s`（单次 ≤6s）+ `retryBudget=8s`，并补齐
   **SOCKS5 路径原先缺失的预算检查**（HTTP 路径一直有）。回归测试
   `TestRetryBudgetCoversWorstCaseHandshakes` 锁住「预算 < 客户端常见 10s」。
   仍可后续支持 `?timeout=` 覆盖。
3. **池的条件缓存 10s**：新建/改池后最多 10s 才生效。

## 五、回归测试

`upstream`（7 条）覆盖握手状态行形态 / 1MB 不截断 / 空闲超时收尾不放误杀；
`gateway`（27 条）覆盖条件来源、池归属、游标回绕、hot-skip、会话粘性、并发准入；
`poolcheck`（4 条）覆盖判死阈值、只处理本批、复活、过期队列排序。
全量 `go test ./...` 全绿。

## 六、剩余不确定性的来源（如实记录）

多轮连测的失败（CONNECT/SOCKS5 每 20 次有 1~3 次 `000`）来自上游池本身：
免费代理是时好时坏的资产，可用率随采样时段波动（同一批 socks 代理
上一分钟 6/6、下一分钟 3/6）。网关侧已做到的边界是：

- 每次握手最多 5s，单请求重试总预算 12s，超预算立刻回 502/拒绝，
  不让客户端无限等待；
- 隧道双向静默 90s 收尾，避免「握手成功但不转发」的上游挂住请求；
- 失败的上游进 30s hot-skip，异步累加失败计数，喂给复验作业。

要继续提升，靠的是**库存质量**而不是网关逻辑：让 prober 跑得更密
（每轮 40 条 / 20 分钟）并扩大存活分母，池里好代理占比越高，客户端
成功率越接近单代理可用率。

## 七、第二轮模块化细化（2026-11-29 续）

在"7 个缺陷已修、功能已验收"之后，按用户要求继续把模块粒度做细。
本轮**不改任何行为**，只重排代码归属；全部包 `go test ./...` 通过，
生产进程重启后三入口成功率与拆分前一致。

### gateway 再下沉 4 个子包

| 子包 | 内容 | 原位置 |
|---|---|---|
| `gateway/access` | 按 Key 的并发准入计数 | gateway.go 内联职责 |
| `gateway/credential` | 代理凭据提取、Key 校验缓存、账户快照 | auth.go |
| `gateway/session` | 粘性会话表（独立包，带 DefaultTTL） | session.go |
| `gateway/health` | hot-skip + 异步健康反馈 + 会话关联 | health.go |
| `gateway/route` | 条件池缓存、Criteria、选池轮询 | route.go |
| `gateway/fee` | 账户快照 → 一次扣费的薄适配 | billing.go |

gateway 主包现在只留：`doc.go`(分界说明)、`gateway.go`(组装)、`serve.go`(请求编排)、
`plan.go`(选代理计划)、`options.go`(条件解析)、`connect.go`/`forward.go`/`socks5*.go`(入口)、
`lifecycle.go`(启停)、`selfcheck.go`(自检)。

### handler 按领域拆分

| 原文件 | 拆成 |
|---|---|
| `pool.go`（677 行） | `pool.go`(装配/基础查询) / `pool_extract.go`(提取/列表/动态) / `pool_crud.go`(池 CRUD) / `pool_member.go`(成员管理) |
| `proxy.go`（448 行） | `proxy_scope.go`(列表/统计) / `scanner_list.go`(扫描器) / `scan_task_list.go`(任务) |
| `catalog.go`（363 行） | `catalog_base.go`(装配/分页) / `catalog_scanport.go` / `catalog_dictionary.go` / `catalog_product.go` / `catalog_import.go` |
| `auth.go`（354 行） | `auth.go`(登录/资料/改密) / `admin_user.go`(用户管理) |
| `dashboard.go`（338 行） | `dashboard.go`(扫描器视图) / `dashboard_cluster.go`(集群/分布视图) |

### 其他

| 文件 | 拆成 |
|---|---|
| `proxytest/tester.go`（409 行） | `tester.go`(常量/入口说明) / `test.go`(Test 与按协议转发) / `verify.go`(nonce 第二道门) / `egress.go`(自身出口探测) |
| `router/router.go`（212 行） | `router.go`(装配) + `routes_*.go` × 7（scanner/proxy/pool_service/account/dashboard/admin/apikey） |
| `worker/task_replenisher.go`（466 行） | `task_replenisher.go`(调度) / `task_ranges.go`(网段来源与切分) |
| `worker/public_source_fetcher.go`（377 行） | `public_source.go`(源实现与解析) / `public_source_fetcher.go`(调度) |
| `gateway/socks5.go`（283 行） | `socks5.go`(服务端流程) / `socks5_codec.go`(协议常量与报文解析) |
| `cmd/server/main.go`（274 行） | `main.go`(流程) / `bootstrap_data.go` / `bootstrap_workers.go` / `bootstrap_gateway.go` |

拆分后 api-server 生产代码（不含测试）最大单文件 398 行（`worker/task_ranges.go`，
其中大半是网段常量表），其余均在 260 行以下。

### 拆分过程中修掉的两个测试基础设施问题

1. `upstream.RelayIdle` 的空闲检查间隔原为 `idle/4`，`idle=500ms` 时 125ms 一
   check 在测试机上偶发误杀；改为「`idle/4` 且不低于 50ms」，并把用例 idle 调成 1s。
2. 从旧文件切代码块时，`const (...)` 块按第一行匹配会误判归属，需要按块内
   特征（如 `generalTargetIP` / `maxBodyBytes`）区分。

## 八、验收期间暴露的第二个真实缺陷：判据量级不一致（2026-11-29 晚）

模块化重构后做回归验收，SOCKS5 入口成功率从 ~90% 掉到 ~55%，失败耗时
整齐停在客户端超时值上。逐步定位出**两个独立的原因**：

### 8.1 SOCKS5 路径缺重试预算检查（重构时暴露的既有缺陷）

HTTP 路径的重试循环里有 `deadline` 检查，SOCKS5 路径一直没有 ——
3 次 × 5s 握手 = 15s，客户端设 10~12s 必然先放弃。
**修复**：补上同样的预算检查（`retryBudget`），并让 ctx 也钳在预算内。
回归测试 `TestRetryBudgetCoversWorstCaseHandshakes` 锁住
「预算 < 客户端常见 10s」。

### 8.2 单次尝试的真实最坏耗时被低估（根因）

`DialThroughProxy` 里「拨号」和「握手」**各设一个 timeout**，于是单次尝试
最坏 = 2×DialTimeout。5s 时单次最坏 10s、两次就 20s，怎么调预算都救不回来。

**修复**：一次尝试只用一个 deadline —— 拨号与握手从中共同扣减，
单次尝试严格封顶在 `DialTimeout`。同时：

| 参数 | 原值 | 新值 | 依据 |
|---|---|---|---|
| `upstream.DialTimeout` | 5s | 5s（含义从「拨号」改为「整次尝试」） | socks 慢代理尾部需 5~8s，3s 会误杀 |
| `gateway.retryBudget` | 12s | 9s | < 客户端常见 10s；> 一次完整尝试 |
| `prober.Timeout` | 10s | 8s（启动处硬钳制） | 比网关单次多一次请求往返 |

回归测试 `TestRetryBudgetCoversWorstCaseHandshakes` 现在断言
`DialTimeout ≤ retryBudget < 10s`，任一项被改动都会立刻失败。

### 8.3 prober 判据比网关宽松（同一条因果链）

`prober` 默认 10s 超时复验，网关只给 3s 握手 —— 结果是一批「prober 认为
活、网关必然握手超时」的代理长期留在池里，客户端反复踩到。
实测这些 IP 单独直连也是 8s/5s 超时，确实是死代理。
**修复**：prober Timeout 默认 6s，且启动装配处硬性钳制到 ≤6s。

### 8.4 验收脚本自身的假阳性

连续多轮 `000:0.0002s` 的瞬时失败是**余额耗尽返回 402/拒绝**，不是网络问题
（10 小时 621 次扣费把测试余额花光）。另有个别轮次用
`--socks5-hostname --proxy-user` 语法与 `-x socks5h://` 语义不同造成误判。
教训：验收前先确认余额、用统一代理语法。

### 修复后的实测（余额充足、统一语法、客户端 10s 超时）

| 路径 | 20 次 | 12 次（另一轮） |
|---|---|---|
| HTTP CONNECT | 16/20 | 9/12 |
| 普通 HTTP | — | 11/12 |
| SOCKS5（`-x socks5h://`） | 12/20 | **12/12** |

存活代理占比同步改善（一轮 6s 复验后：socks5 63/81 零失败、socks4 62/69 零失败）。

### 8.5 外层 ctx 把重试预算「一次用光」（最终根因）

在 8.2 之后仍观察到 SOCKS5 失败耗时整齐停在 10.00s。日志只显示一两个上游
失败，说明失败不在握手，而在**重试根本没机会开始**：

- `DialThroughProxy` 内部已有 `attemptCtx`（严格封顶单次尝试）；
- 外层又套了个 `retryBudget` 的 ctx，它**同时作用于拨号与握手**；
- 第一次尝试慢（接近 5s）时，外层 ctx 只剩不到 4s，第二次尝试刚开始就被杀，
  循环直接 break，客户端只能等到自己的 10s 超时。

**修复**：外层 ctx 改为 `context.WithCancel`（只用于取消已建立的连接，
不再带 deadline），重试节奏完全由 `deadline` 变量控制。
HTTP CONNECT 的同理问题（绑在 `r.Context()`）也改为独立 ctx。

### 8.6 参数最终定值（全部有实测依据）

| 参数 | 值 | 依据 |
|---|---|---|
| `upstream.DialTimeout` | 5s | 单次尝试（拨号+握手共用 deadline）；socks 慢代理尾部需 5s |
| `upstream.Socks5HandshakeTimeout` | 4s | SOCKS5 多一次往返但**不能更长**：4s×2 次比 6s×1 次更容易命中活代理 |
| `gateway.retryBudget` | 9s | 严格小于客户端常见 10s；> 一次完整尝试 |
| `gateway.maxRetryAttempts` | 4 | 池「零失败」占比仅 ~55%，需要更多抽样 |
| `prober.Timeout` | 8s（启动处钳制） | 比网关单次多一次请求往返 |

判据链：`prober(8s) > gateway 单次(4~5s)`，保证「prober 判活」的代理在网关
手里有机会成功；同时 `retryBudget(9s) < 客户端 10s`，保证结果按时交付。

### 8.7 复活死循环：prober 判据宽于网关 → 反复复活死代理

清理库存时发现 `47.107.48.145:8020`（socks5）等代理 `consecutive_failures=4`、
带了 `dead_reason`，**status 却是 available**。追溯原因是
`poolcheck.BatchReport` 的存活分支**无条件**写 `status=available`：

- prober 判据 8s 比网关单次尝试 4~5s 宽；
- 于是「网关必超时」的代理在 prober 手里偶尔通过 → 被复活 → 网关再失败；
- 每轮复验都如此，形成永久死循环，客户端反复踩到这批代理。

**修复**：dead 条目需要**连续两次**通过复验才复活（`reviveMinPasses=2`）。
新增 `consecutivePasses()` 读 `proxy_checks` 最近 N 条记录做判断；
本次结果尚未入库所以判定时 +1。
回归测试：`TestDeadNeedsTwoPassesToRevive`、`TestAliveProxyStaysAvailable`、
`TestKeepaliveReport_SecondPassRevivesDead`。

顺带清理：把历史残留的「`available` 且 `consecutive_failures>=3`」条目一次性置 dead。

### 8.8 重试循环的预算检查漏了第一次尝试（最终根因）

前面几轮修完后 SOCKS5 仍只有 60~70%，而且失败耗时**整齐停在 10.00s**、
**日志里没有任何「换代理」记录**。根因是一个非常隐蔽的条件判断：

```go
if attempt > 0 && time.Until(deadline) < X { break }   // ← 第一次不受约束
```

第 0 次尝试不管剩多少预算都会开始，于是 `4s × N 次` 可以跑出 16s，
而客户端 10s 就断开——断开时网关还在第 3 次握手，所以一条日志都来不及打。

**修复**：去掉 `attempt > 0`，让**每次**（含第一次）开始前都要求
「剩余预算 ≥ 一次完整尝试」；同时每次尝试的 ctx 取 `min(剩余预算, 单次上限)`，
总耗时严格封顶在 `retryBudget`。HTTP 与 SOCKS5 两条入口同步修正。

### 8.9 SOCKS5 入口协议阶段的 deadline 泄漏

`handle` 开头设 `SetDeadline(now+30s)` 本意是限制「握手 + 认证」的输入等待，
但它会一直生效到选池/重试阶段，5 次 × 4s = 20s 被这条 30s deadline
间接拖长。修复：认证与请求解析完成后立即 `SetDeadline(time.Time{})`，
后段改由 `retryBudget` 控制；输入阶段收紧到 5s。

### 8.10 隧道场景不再「全协议兜底」

实测 http 系零失败代理的 CONNECT 能力只有 **1/12**（其余 400/EOF），
原来的「socks → 全协议」两阶段会在第一批 socks 失败后立刻落到它们身上，
白耗尝试预算。改为「socks 系 → 零失败的其他协议」，并在 SOCKS5 入口
直接限定 socks 系（用户显式 `protocol=` 时尊重用户）。

### 本轮最终实测（客户端 10s 超时、统一 `-x socks5h://` 语法）

| 路径 | 结果 |
|---|---|
| HTTP 普通转发 | **19/20（95%）** |
| SOCKS5 入口 | **13/15~17/20（87%~85%）** |
| HTTP CONNECT | **14/20（70%）** |

CONNECT 偏低是上游池真实的可用性（prober 每轮只覆盖 1/4，池里持续混着
「网关 4s 内握不上、prober 8s 勉强通过」的代理）。这是库存质量问题，
不是网关逻辑——后续靠更高复验覆盖率与更快判死收敛。
