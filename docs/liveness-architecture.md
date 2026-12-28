# 探活域架构：判据唯一，执行可外挂（2026-12-28）

本文回答一个问题：**代理池 IP 探活到底该由谁执行？**

结论先给：**判据（规则）必须唯一，执行位置可以外挂到 Scanner 节点。**
现状把这两件事绑死了——规则和执行都只能在 api-server 里跑，Scanner 节点只能
发 HTTP 请求请 api-server 代为判定。这是架构缺陷，不是刻意设计，本轮重构解决它。

---

## 1. 现状实测（2026-12-28）

### 1.1 判据在哪

判据只有一个实现，在 api-server：

| 文件 | 行数 | 职责 |
|---|---|---|
| `free-proxy-hunter-api-server/internal/probe/verifier/test.go` | 348 | 判据主体：三步走 + `Result` |
| `.../verifier/egress.go` | 140 | 第 1 步：经代理取回显站出口 IP |
| `.../verifier/rawerrors.go` | 87 | 失败分类（connect / echo-reject） |
| `.../verifier/stage.go` | 45 | 失败落在哪一步（egress / general） |
| `.../verifier/inject.go` | 24 | `TestHook` 注入点 |
| `.../batch/batch.go`、`check/poolcheck.go`+`schedule.go`、`availability/*.go`、`scheduler/prober.go` | 155 / 424 / 473 / 388 | 并发批处理、写回、纯规则、周期调度 |

`internal/probe/` 共 15 个非测试文件、4121 行（含测试 4404 行）。

### 1.2 判据是什么样的判据

`verifier.Test`（`test.go:72`）三步走，总预算 8s，其中「取回显」这一步
硬顶 `egressPhaseCap = 4 * time.Second`（`test.go:40`）：

1. **egress（`test.go:110` → `egress.go:39`）**：经代理取回显站，拿它的出口 IP。
   HTTP 系先走正向（绝对 URI），失败再隧道兜底；SOCKS 系直接走隧道。
2. **nonce 回显（`test.go:132` → `test.go:179`）**：经代理向一个不挂 CDN 的
   通用目标（`ip-api.com`，`test.go:175-176`）下发随机 nonce，目标站必须把它
   回显回来。
3. 两步都过才 `res.Alive = true`（`test.go:140`）。

**唯一可靠证据是「目标站回显了我们随机下发的 nonce」**（包注释 `test.go:6`）。
「能拿到一个 IP」「出口 IP 变了」都**不能**作为转发证据——本机跑着 clash TUN +
sniffer，它会按请求行里的目标替我们转发，连不存在的 IP 都能「转发成功」
（`test.go:163-171` 的注释记录了 2026-11-25 的实测）。

### 1.3 判据是怎么被执行的

| 执行者 | 在哪跑 | 怎么拿到判定 |
|---|---|---|
| 内置 prober（`internal/probe/scheduler/prober.go`） | api-server 进程内 | 直接调 `verifier.TestFn` |
| 外部 keepalive（`free-proxy-scanner/cmd/scanner/cmd/keepalive.go`） | Scanner 节点 | **只发 RPC**：`client.ProbeProxy` → `POST /api/v1/scanner/probe` |

`cmd/scanner/cmd/keepalive.go:219-222` 的注释写得很直白：

> 走 api-server 的上报复验路径（而不是本地 Validator）……真正的探测仍在
> api-server 侧、用同一套 ≤8s 判据完成。

`internal/handler/keepalive.go:137-158` 的 `Probe` 端点则把候选塞回一个
`model.Proxy` 再交给 `probe.TestFn`，`probeHandlerTimeout = 8 * time.Second`
（`keepalive.go:135`）。

### 1.4 门禁把现状钉死了

`scripts/arch-check.sh` §10：

```
KA=free-proxy-scanner/cmd/scanner/cmd/keepalive.go
grep -q 'validator\.NewValidator\|validator\.NewPostValidator' "$KA" → 违规
```

这条门禁的**本意是对的**：禁止 Scanner 用自己那套「发现准入」宽判据
（`internal/scanner/validator`，10s、含匿名度分类与形状验证）去做保活。
2026-11-29 实测，用它做保活会出现「这边说活、网关超时」的代理长期占位。

但它**顺带把「Scanner 本地执行同一份保活判据」也堵死了**——因为它检查的是
文件，不是判据来源。而 Scanner 也确实拿不到那一份：判据在
`internal/probe/verifier`，Go 的 `internal/` 语义决定 scanner 根本无法 import。

---

## 2. 缺陷定性：两件事被绑成了一件

| 概念 | 含义 | 正确答案 |
|---|---|---|
| **规则来源** | 「什么叫活着」的判据 | **必须唯一**，一份实现、一处演进 |
| **执行位置** | 「在哪个网络位置拨号」 | **可以多处**，谁有网络能力谁就能执行 |

现状把两者绑在 api-server 一家：

- 判据在 `internal/probe/verifier` → 只有 api-server 能跑；
- Scanner 想参与，只能发 RPC 让 api-server 代跑；
- 于是 **Scanner 的网络位置完全没用上**：`cmd/scanner/cmd/keepalive.go:16-17`
  自己都承认「若 api-server 与代理库存同机部署，本命令可以不跑」。

这不是「刻意的架构选择」，是一句**能力缺失导致的自我否定**。扫描节点的价值
恰恰在它的网络位置：境外出口（vps-lax `192.238.245.22`）、扫描节点的带宽、
不经过 api-server 本机 clash TUN 的干净拨号路径。这些在保活上全被浪费了。

### 2.1 为什么当初会这么写（历史原因，不是理由）

1. `internal/` 边界让 scanner 无法复用判据，最省事的做法就是 RPC；
2. 2026-11-29 那轮「保活不能用 validator」的修复，是在「只有 api-server
   判据可用」的前提下做的，于是「统一判据」被实现成了「统一到 api-server」；
3. 当时没有 `shared/` 承载业务判据的先例（`shared/` 只有 `ipcheck` 与
   `netdirect` 这类纯底层）。

第 3 点本轮已经不成立：`shared/` 已被 `go.work` 纳入工作区，两个子仓库都已
`replace ../shared`，把判据下沉到 `shared/liveness` 是**零额外基础设施成本**。

---

## 3. 目标架构

```
        ┌──────────────────────── shared/liveness（唯一判据 + 传输层）─────────────┐
        │  Candidate{IP,Port,Protocol,RequireAuth,...}                          │
        │  Test(ctx, Candidate, timeout) Result   ← 三步走，唯一实现              │
        │  Runner(...)                            ← 批量执行器，唯一并发骨架      │
        │  Dial / 握手 / egress / nonce / Stage / ErrorKind                      │
        └───────────────┬───────────────────────────────────┬───────────────────┘
                        │                                   │
         ┌──────────────▼─────────────┐      ┌──────────────▼──────────────────┐
         │ api-server internal/probe  │      │ scanner keepalive --mode=local  │
         │ （薄委托，行为零变化）      │      │ （节点本地拨号判定）             │
         │ 内置 prober / Handler      │      │ 上报 /keepalive/report          │
         │ 写回 check.BatchReport     │      │ 写回仍只在 api-server           │
         └────────────────────────────┘      └─────────────────────────────────┘
```

三条铁律：

1. **判据只有一份**——就是 `shared/liveness.Test`。任何仓库不得再实现第二套
   三步走。api-server 的 `verifier` 退化成类型别名 + 转发。
2. **写回只有一份**——`check.BatchReport` 仍在 api-server。Scanner 只「探」和
   「报」，判死/复活/评分/退避规则不跟着下沉（它们依赖 `model.Proxy` 与 DB）。
3. **执行位置按网络能力选**——内置 prober 用 api-server 本机出口（永远在）；
   `--mode=local` 的 Scanner 用节点出口（境外、干净路径）。两个消费者共用
   `ClaimDueProxies` 一条队列，取走即预占，不会重复探。

### 3.1 `Candidate` 为什么要与 `model.Proxy` 解耦

`shared/` 不能 import 子仓库的 `internal/model`（`internal/` 语义 & 依赖方向）。
判据真正需要的字段只有 6 个：`IP / Port / Protocol / RequireAuth /
AuthUsername / AuthPassword`。抽成 `Candidate` 后：

- api-server 侧做个一行映射 `model.Proxy → Candidate`；
- scanner 侧从 `KeepaliveTask` 直接构造，不引入任何 api-server 依赖。

### 3.2 传输层跟着下沉的理由

`internal/upstream` 里的 `HTTPConnect` / `SOCKS4Handshake` / `SOCKS5Handshake` /
`DialThroughProxy` 只用到 `model.Proxy` 的上述 6 个字段（已逐个核对，
`grep -o 'p\.[A-Z][A-Za-z]*'`），且它们本身就是「与业务无关的传输层能力」
（`upstream/upstream.go` 包注释自己就是这么写的）。下沉到
`shared/liveness`（或 `shared/upstream`）后两端共用，`internal/upstream` 变成
转发 + 保留网关专用的 `Forwarder` / `Relay`。

---

## 4. 门禁演进

| 门禁 | 现状（§10） | 目标 |
|---|---|---|
| 判据来源 | 检查 `keepalive.go` 里有没有 `validator.NewValidator` | 检查**任何仓库**有没有第二套「取回显 + nonce 回显」实现；保活判据必须 import `shared/liveness` |
| 判据唯一 | 隐含（因为只有 api-server 有） | 显式：`verifier` 里出现三步走逻辑即违规（必须是薄委托） |
| 写回位置 | 隐含 | 显式：Scanner 不得写库存，只能上报 |

§10 的本意（**禁止 Scanner 用发现准入的宽判据做保活**）完整保留，只是判据从
「不许用 validator」升级成「必须用 shared/liveness，且不许自建第二套」。

---

## 5. 本轮落地顺序

1. **T1（本文）**：定性 + 文档修正，把「绑死」说清楚；
2. **T2**：抽 `shared/liveness`（Candidate + 传输层 + 判据），api-server 改薄委托，
   行为零变化、测试全绿；
3. **T3**：Scanner 新增 `keepalive --mode=local`，用同一份 `shared/liveness` 本地拨号，
   上报仍走 `/keepalive/report`；
4. **T4**：门禁加固 + vps-lax 实测，确认本地判定生效且与 api-prober 口径一致。

---

## 6. 相关文档

- `docs/distributed-scanning.md` §2：扫描节点角色（供给端 / 验证端）
- `docs/proxy-pool-supply-vs-verification.md`：prod 实测「验证端在跑、供给端停了」
- `docs/ARCHITECTURE-MAP.md` §十九：探活域的组织（本轮会随之修正）
