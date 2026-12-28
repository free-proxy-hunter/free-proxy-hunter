# Scanner 重构为 Rust：成本与收益测算（2026-12-28）

第 1~4 节是成本与收益测算，第 5 节是四档方案与推荐结论。所有「现状数字」来自
[scanner-inventory.md](scanner-inventory.md)（prod `vps-lax` 实测，采集命令见该文末尾）；
第 5 节中标注为「设计预期」的内容尚未执行验证，与前面的实测结论分开放置。

**证据等级约定**：每项收益标注

- **实测否决** — 有 prod 实测数字，可直接判定该项不存在收益空间；
- **实测可验证** — 有明确的采集指标，能在本机/靶场测出数字，只是当前未采集；
- **仅理论** — 没有任何可承载的现有指标，只能靠预言或直觉，也就无法在验收时确认是否兑现。

---

## 1. 收益侧：逐项拆解

### 1.1 CPU 开销 — **实测否决**

prod 实测 `ps %CPU = 0.7%`，systemd 累计 `CPUUsageNSec = 372s / 13h ≈ 0.8% 单核`。
Rust 在这一负载下的理论优势（零成本抽象、无 GC 扫描）最多把 0.7% 压到 0.6%~0.5%，
即每天省下约 10 分钟机器时间。该指标不是约束项（节点 CPUWeight=20、Nice=10，
扫描是后台礼让进程）。

### 1.2 常驻内存 — **实测否决**

`VmRSS = 35160 kB (35 MB)`，systemd `MemoryMax = 800M`，余量 23 倍。
Rust 的预期收益是把 35MB 降到约 5~10MB，绝对值 25~30MB，发生在 2GB 的 VPS 上。
同时注意 `VmSize = 1.5 GB` 是 Go 运行时地址空间预留，不是占用；Go 内存回收按
`GOGC` 默认 100 已把 RSS 压在 35MB，说明实际存活集合很小（主要是布隆过滤器与
任务池）。

### 1.3 扫描吞吐 — **实测否决**（这是关键一条）

实测吞吐 2.6~3.2 条/s（整轮 6409~6428 条 / 1988~2461 s），补扫 2.1~3.1 条/s。
而见第 6 节的定位：**单候选约 3 秒花在 `precheckEgressTimeout = 3s` 的拨号等待与
完整准入的网络往返上，吞吐 ≈ 并发数 ÷ 超时时长**。12 并发理论 4.0 条/s，
实测 2.6~3.2（差额来自完整准入与上报）。CPU 0.7% 直接证明线程不饿。

Rust 无法缩短网络超时，也不能把 3s 的 `epoll` 等待变快。要让吞吐提升只有三条路：
提高并发数、缩短预筛超时、改 IPO（多节点分片，已由 `--shard` 实现）。这三条
**Go 侧同样可做且已做过一条**（三节点分片已上线），不需要换语言。

唯一可能存在差异的细分项——单进程能承载的并发上限（goroutine 8KB 起始栈 vs tokio
task 数百字节）——被三层现实约束封死：节点 1 vCPU、fd 实测 92、且本机扫描守卫
在 `SYN-SENT > 800` / `TIME-WAIT > 15000` 时直接杀扫描进程（见
`proxy-scan-guard` 约束）。判定：「**仅理论、且无落地空间**」。

### 1.4 二进制体积与分发 — **实测否决**

12.6 MB（`-s -w` 构建），`ls -l` 实测；节点磁盘无压力，部署走 `publish-scanner.sh`
单二进制覆盖。Rust 静态链接无 libc 依赖可缩到 ~4MB，省 8MB，不构成决策依据。
反面：Rust 交叉编译（musl + 静态链接 + 可能的 openssl/aws-lc 依赖）比 Go 的
`GOOS/GOARCH` 单命令**更难**，是净成本。

### 1.5 GC 停顿 / 延迟抖动 — **仅理论**

当前没有任何 p99 延迟指标被采集：GOAT 靶场的验收口径是「**结论正确性**」
（109/109 精度、FP 0、FN 0），不是耗时分布。所以「GC 让判定延迟抖动」这句话在
本项目里既没有观测到痛点、也没有指标能证明 Rust 消除了它。

若要把它变成「实测可验证」，需要采集：同一批候选在本地回放时的单候选准入耗时
分布（p50/p99/max）、以及 GC 停顿（`GODEBUG=gctrace=1`）。但即便测出 p99 抖动，
收益对象也只是上报时序，不影响产出质量。

### 1.6 内存安全 / 减少 bug — **仅理论，且方向存疑**

本项目历史上的真实 bug 全是**协议语义** bug，不是内存 bug：429/502 判活边界、
`inconclusive` 被当决定性失败（已修）、SOCKS4 空 userid 死锁、透明代理导致拨号恒成功。
Rust 的借用检查不拦这类错误；而**重写期本身**是语义回归的最大来源——3.3 万行
判据逻辑要在新语言里复刻 20+ 真实协议变体（CONNECT / 绝对 URI / SOCKS5 无认证、
user/pass、SOCKS4/4a / TLS 握手模仿），已经积累的边界处理会按概率丢失。

### 1.7 部署与运维形态 — **净成本**（列此以备均衡）

当前形态：单二进制 + systemd（`fph-scanner`，`MemoryMax=800M`、`CPUWeight=20`、
`Nice=10`）+ `scripts/scanner-supervisor.sh`（按进程名 `free-proxy-scanner` 硬编码）
+ `scripts/publish-scanner.sh` 分发。Rust 化需重建发布链与 supervisor 匹配规则，
且要与仍在 Go 的 api-server 共用同一套编排体系。

### 收益侧小结

| 收益项 | 证据等级 | 可兑现幅度 | 是否解决现有痛点 |
|---|---|---|---|
| CPU | 实测否决 | ≤ 0.7% 机器时间 | 否 |
| 内存 | 实测否决 | 25~30 MB | 否 |
| 吞吐 | 实测否决 | 0（网络超时决定） | 否 |
| 二进制 | 实测否决 | ~8 MB | 否 |
| GC 抖动 | 仅理论 | 未知，且无指标 | 否 |
| 内存安全/少 bug | 仅理论 | 负（重写期语义回归） | 否 |
| 交叉编译/分发 | 净成本 | — | 否 |

**收益合计：可实测兑现部分 ≈ 0；不可实测部分无法作为验收依据。**

---

## 2. 成本侧：重写量、生态、并发模型

### 2.1 重写量

| 范围 | 生产行 | 测试行 |
|---|---|---|
| scanner 侧（18 个包，见 inventory §3） | 32 689 | 24 520 |
| `shared/` 三包（liveness / ipcheck / netdirect） | 2 306 | — |
| **合计** | **≈ 35 000** | **≈ 25 000** |

文件面：92 个生产 `.go`、118 个 `_test.go`。代码结构上判据类占大头
（`validator` 9305 + `probe` 5094 = 1.44 万行），编排类 `internal/scanner` 6836 行。

工作量换算：协议语义 + 网络边界类的重写，含测试与调试按 **100~150 行/人天** 取乐观
中值（不含语义复验与靶场回归），3.3 万行 ≈ **220~330 人天 ≈ 11~16 人月**
（单人串行）。这还没算下面的 2.3、2.4 与 §3 的双语言运维。

### 2.2 生态缺口对照（结论：库层面无缺口）

| Go 依赖（go.mod 直接依赖，实测 11 个） | Rust 等价 |
|---|---|
| `spf13/cobra` | `clap`（derive） |
| `spf13/viper` | `config` / `figment`（需重写 config.yaml 的 key 展开与默认值语义） |
| `go-resty/resty` | `reqwest` + `serde` |
| `go.uber.org/zap` | `tracing` + `tracing-subscriber` |
| `bits-and-blooms/bloom/v3` | `bloomfilter` / `growable-bloom-filter`（需对齐误判率与位数组参数） |
| `google/uuid` | `uuid` |
| `stretchr/testify` | 内置 `assert!` + `rstest` |
| `leanovate/gopter` | `proptest` / `quickcheck` |
| `golang.org/x/net` | `tokio` + `std::net` + `socket2`（setsockopt、半关闭语义） |
| `gopkg.in/yaml.v3` | `serde_yaml` |
| （标准库 `net/http` 服务端：`/healthz`、metrics） | `axum` / `hyper` |

`go.mod` **无 CGO、无 cgo 数据库、无 GeoIP mmdb**（实测确认：全仓 `import "C"`
零命中；依赖闭包里仅 `runtime/cgo` 与 `net` 的标准库 cgo 备用文件，且发布脚本
`scripts/publish-scanner.sh:46` 明写 `CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build`，
即**生产二进制是纯 Go 交叉编译产物**），且全仓**无 `os/exec`**——扫描全部是
`net.Dial` + 手写协议握手，没有绑定 masscan/zmap 这类 C 工具。所以「Rust 可以绑
C 库提速」在这里不存在收益；反过来 Go 的交叉编译（一条 `go build` 出 linux
amd64/arm64）是 Rust 侧要额外付出 musl 工具链成本才等价的能力。

**真正的缺口不在库，而在语义**：`validator` 9305 行里的三步骤判定、匿名度分级、
auth 爆破字典策略、转发证明（`forward_proof_*`）以及 `probe` 的握手模仿，都是
在真实代理上反复校准出来的边界，Rust 侧必须逐条复刻并重新过 GOAT 靶场（109/109
精度基线 + 16 个代理类型的 429/502/503 边缘对照组）。

### 2.3 并发模型映射

实测：`go func` / `sync.WaitGroup` / `make(chan` 共 74 处，17 个文件使用
`context.Context`。映射直接但要逐处对齐语义：

- `context.Context` → `tokio_util::sync::CancellationToken` + `tokio::time::timeout`；
- `sem` + `wg` 的批量并发 → `tokio::sync::Semaphore` + `JoinSet`（注意 Go 侧
  `time.After` 泄漏、无界 channel 在 Rust 要改有界）；
- `time.Ticker` 驱动的 flush/report → `tokio::time::interval`。

这部分工作量不大，但与 2.1 的 74 处散落点合并后，仍是逐文件重写。

### 2.4 `shared/` 硬耦合 —— 最硬的一条成本

`shared/liveness`（1598 行）是与 api-server **共用的唯一判据实现**：api-server
`internal/probe/verifier` 委托它、`internal/upstream` 复用它、scanner
`keepalive --mode=local`（`keepalive_local.go`）直接 import 它。这条是 2026-12-28
刚立的铁律且已成门禁：

- `scripts/arch-check.sh` §10a：`keepalive*.go` 禁止出现
  `validator.NewValidator` / `NewPostValidator`（禁止 scanner 侧自实现判据）；
- §10b：任一仓库同时出现 `verifyGeneralTarget` 与 `generalTargetIP` / `randomNonce`
  即判「第二套判据」；
- §10c：`keepalive_local.go` 必须 import `free-proxy-shared/liveness` 且不得调用
  `client.ProbeProxy`。

Rust 化 scanner 后要满足这些，只有两条路，各有明确代价：

| 路径 | 做法 | 代价 |
|---|---|---|
| A. Rust 重写判据 | 在 Rust 里再实现一份 `liveness` | **直接违反「判据只有一份」**；§10 门禁需平行开 Rust 版本；两套判据必须长期对照（改一处要改两处），否则 api-server 与 scanner 的判活结论会分叉 |
| B. 跨语言调用 | ① 子进程（scanner 保持 `--mode=rpc`，判据留在 api-server/Go 侧）② cgo/FFI（Go 编译 `c-shared` 供 Rust 调） | ① 现有 `--mode=rpc` 已是可行先例，代价是每轮一次 RPC 往返与 api-server 必须在线；② 破坏「无 CGO」声明、构建链要 Go+Rust 双工具链、ABI 需冻结，且 c-shared 导出 1598 行判据的回调面 |

量化：B-① 可把判据耦合压到「保留 rpc 模式」，每轮 8 个候选 × 1 次批量 RPC，
实测 rpc 模式本就在跑，往返成本可忽略——**这是唯一不需要写第二份判据的路径**。
但它意味着「Rust 扫描器」实际上是「Rust 发现引擎 + Go 判据」的混合体，双运行时
仍存在（只是判据不重写）。

---

## 3. 双语言运维成本（量化）

| 面 | 现状（单语言） | Rust 化后需额外维护 |
|---|---|---|
| 进程编排 | `scripts/scanner-supervisor.sh` 按 `free-proxy-scanner` 进程名匹配；systemd 单元 | Rust 二进制名/进程名匹配规则、双单元或混合单元 |
| 配置 | `config.yaml`（viper key 展开、默认值、`--config` 优先级） | Rust 侧重写配置加载，需与 api-server 配置语义保持一致 |
| 精度验收 | GOAT 靶场 109/109 + 16 类型边缘组，Go 测试用 `testify/gopter` | 靶场脚本要适配 Rust 二进制；属性测试重写 |
| 门禁 | `scripts/check.sh` + `arch-check.sh`（§1 行数、§2 包文件数、§4 跨仓库重复、§7 probe 隔离、§8 sem+wg、§9 出口 IP 解析、§10 判据、§14 部署白名单、§15） | 每条门禁要补 Rust 实现（至少 §4/§8/§9/§10 是语言相关的） |
| 人员 | 改一处只需懂 Go | 发现引擎与判据分属两语言，改动的人要同时懂两边或跨组协作 |
| 依赖升级 | `go get` + 单一 go.mod | Cargo.lock + go.mod 两套供应链、两套安全扫描 |

---

## 4. 量化上下界汇总

**收益上界（乐观假设全部理论收益兑现）**

- CPU：0.7% → ~0.5%，折 ≈ 10 分钟机器时间/天；
- RSS：35 MB → ~8 MB，折 ≈ 27 MB；
- 吞吐：**0**（瓶颈是网络超时，不是运行时）；
- 二进制：12.6 MB → ~4 MB；
- 可观测痛点解决：**0**（当前无 GC/延迟/内存压力相关故障记录，NRestarts=0）。

**成本下界（最省的做法：只重写 scanner 侧，shared 走 `--mode=rpc` 保留 Go 判据）**

- 代码：32 689 生产 + 24 520 测试 ≈ 220~330 人天（11~16 人月）；
- 运维：双运行时 + 上述 §3 全部新增面；
- 回滚：保留 Go 二进制作为回滚目标，双版本并行至少一个发布周期。

**成本上界（全量含 shared 重写 + 第二套判据常年对照）**

- 再加 2 306 行判据重写 + 两套判据对照机制（每改判据双改双测）；
- 门禁体系重构（§10 平行化）+ 靶场双跑。

**风险项（无法用数字定价的部分）**

- 重写期协议语义回归：现有精度基线是 109/109、FP 0、FN 0，任何一条边界丢失都会
  直接表现为误报/漏报，而这类 bug 的发现成本高于编码成本；
- 若走路径 A（第二套判据），api-server 与 scanner 判活结论分叉属于**静默故障**
  （写回侧按 api-server 判据计 consecutive_failures），比编码成本更贵。

---

## 5. 分档方案与建议

判据来自第 1 节（收益 ≈ 0）与第 2.4 节（shared 判据耦合）：**任何方案的关键不是
"用不用 Rust"，而是"有没有一条只有 Rust 能做、且当前真正缺失的能力"**。下面四档
按这个标准排序。

### 方案 A（推荐）：不重构，按现有语言把瓶颈修掉

- **改动范围**：无语言变更。针对第 1.3/1.4 节定位的瓶颈，只调 Go 侧参数与能力：
  预筛的 `precheckEchoURLs` 当前**实测为 1**（`ip_dialer.go:75`），且 `deadline` 是
  3 秒整批共享、死代理必然吃满（`ip_dialer.go:113-140`）。可做的三件事：
  ① 把单候选并发回显数从 1 提到 2~3（仅对通过率低的公开列表批次，代价是出口请求量，
  受 `proxy-scan-guard` 并发 40 约束）；② 继续用已上线的 `--shard` 多节点扩展
  （吞吐线性可扩且不碰判据）；③ 若需要 TLS 指纹能力，见方案 B。
- **收益**：吞吐 ≈ 并发/超时，扩并发与分片是唯一有效杠杆，收益可实测（每轮
  条数/s 直接可测）。**不需要 3.5 万行重写。**
- **风险**：低。回显站请求量上升（已有 `PrecheckEgress` 轮转与失败关闭保护）。
- **回滚**：改回常量即可。
- **工作量**：0.5~2 人天（含靶场回归一輪）。
- **为什么是推荐**：第 1 节已用量化数字证明「换语言」在 CPU/内存/吞吐/二进制
  四项全部实测否决，只剩「仅理论」项；而修瓶颈本身在 Go 里一行常量就能做。

### 方案 B：局部引入 Rust（唯一有真实技术增益的切口）

- **切口（唯一可落地）**：**TLS 客户端指纹模仿**。实测确认 Go 侧只有标准
  `crypto/tls`（`validator/validator.go:65` 注入 `tls.Config`、
  `probe/service_probes.go:120` 用 `tls.Client` + `InsecureSkipVerify`），**没有
  JA3/JA4 伪装能力**——这是本仓 Go 生态的真实缺口，而 Rust 侧有成熟实现
  （`rustls` 自定义 ClientHello、`boring`/`utls` 系）。
- **落地形态（最小侵入）**：不作为独立扫描器，而是作为 **Go 进程内的一次 FFI
  调用**，只替换 `service_probes.go` 的 TLS 探测这一段：Rust 编 `cdylib`，用
  `cgo` 从 Go 调，接口只有「给定 target，用哪个指纹建 TLS，返回服务端证书/响应
  摘要」，不碰判据、不碰 `shared/liveness`。这是唯一**不重写判据、也不违反
  §10「判据只有一份」**的引入 Rust 的方式。
- **注意**：这会打破当前「生产纯 Go、`CGO_ENABLED=0`」（`publish-scanner.sh:46`），
  交叉编译要改用 musl 目标并加 Rust 工具链；§10 门禁不受影响（判据仍在 Go）。
- **收益等级**：**实测可验证**——可用 GOAT 靶场新增一组「只看 TLS 指纹就拒的
  CF 边缘/反爬目标」，对比引入前后被识破率。这是全文档里**唯一**能测出正收益的
  Rust 项。
- **风险**：中。cgo 打破纯静态编译；`service_probes.go` 是判据相关代码，改动要过
  全量 GOAT 回归（109/109 基线不能破）。
- **回滚**：保留原 `crypto/tls` 路径作为 build tag 开关，`-tags notlsfp` 直接回 Go。
- **工作量**：3~6 人天（Rust 指纹库 + cgo 桥 + 靶场对照组）。

#### 2026-12-28 落实状态（与上面原方案有出入，以下为准）

- **已完成**：RCI 库选型与可用性验证 → [scanner-rci-verification.md](scanner-rci-verification.md)
  （Go 绑定可构建、JA3 实测从 Go 的 243 字节换成 Chrome 150 的 1701 字节、
  `insecure`/`socks5`/`http proxy`/`timeout` 全部可用）。
- **已完成**：可切换请求层落地 → [scanner-rci-request-layer.md](scanner-rci-request-layer.md)
  （`scan.download_backend` 配置项；`-tags rci` 与默认构建互斥；默认
  `CGO_ENABLED=0` 依赖图实测零 cgo）。
- **改动范围比原方案小**：原方案打算替换 `service_probes.go` 的 TLS 探测；盘查
  （[scanner-request-layer-inventory.md](scanner-request-layer-inventory.md)）证明
  **判定链目标全是 `http://`，TLS 指纹没有作用对象**，所以实际只接通了「下载类」
  请求这一个安全的边角，判定路径零改动。
- **原方案的两个盲点被实测推翻**：① `service_probes.go:120` 的 `tls.Client` 只用于
  端口识别（服务端不看 ClientHello），换它无收益；② RCI 的 Client **请求进行中
  Close 会让进程 SIGABRT**，且代理拨号无法注入 `netdirect` 绕 TUN——这两条使 RCI
  在扫描判定场景里不可用，只能限制在下载路径的单例、不 Close 模式。
- **仍待验证**：
  1. **真机上「下载后端换 rci 后的产出差异」**——当前证据只到「指纹确实换了」，
     没有任何判定结果改善的实测数据，因为这个场景本身不存在。
  2. **没有接进 api-server 的二进制分发链**。后者只认 `server.bin_dir`
     （默认 `data/scanner-bin/`，见 `free-proxy-hunter-api-server/internal/config/config.go:245`
     与 `internal/handler/scannermanage/bindownload.go:13`），是**单文件**下载；
     rci 产物是「二进制 + `lib/`」两件，而且只出 linux/amd64。rci 发布脚本
     （`scripts/publish-scanner-rci.sh`）刻意把产物写到 `data/scanner-bin-rci/`
     而不是 `scanner-bin/`，就是为了**不污染自助下载链**。真要走 api-server
     下发，需要给 `bindownload` 增加「目录打包」能力，目前没有做。
  3. **没有在生产节点上跑过**。靶场回归只回答「判据不回归」，回答不了「rci
     下载后端在 2GB/1vCPU 节点上的内存与 fd 表现」——tokio 单线程 runtime 与
     16MB 共享库的实际占用尚未测量。

### 方案 C：全量重写 scanner 为 Rust

- **改动范围**：第 2.1~2.3 节全部——3.3 万行生产 + 2.5 万行测试、92 个文件、
  74 处 goroutine/信号量映射、17 处 context 映射、11 个依赖换 crate。
- **收益**：第 1 节已证明可实测部分 ≈ 0；理论内存/CPU 收益在 1 vCPU/2GB 节点无意义。
- **风险**：高。重写期的协议语义回归（20+ 真实代理类型、429/502/503 边缘、SOCKS4
  空 userid 等历史坑）是最贵风险；精度基线 109/109 靠靶场复验才能保。
- **回滚**：保留 Go 二进制并行发布至少 1 个周期，出问题切回。
- **工作量**：11~16 人月（不含 §3 双语言运维建设）。按本仓实际单人维护节奏，
  这是**数月级**投入。

### 方案 D：双实现并存（Go + Rust 两套扫描器）

- **改动范围**：方案 C 全量 + api-server 侧要有「区分 scanner 实现类型」的上报/
  调度能力；两套判据若都跑 `--mode=local`，直接违反 §10（第二套判据），因此必须
  强制其中一套只走 `--mode=rpc`。
- **收益**：无（复用方案 C 的收益评估）。唯一价值是可做 A/B 对照。
- **风险**：最高。双运行时、双判据对照（静默分叉）、双门禁、双发布链、运维复杂度
  翻倍，而且是长期持续成本而非一次性成本。
- **回滚**：难以干净回滚（两套实现已产生不同产出）。
- **工作量**：C 的 11~16 人月 + 持续维护（每月每人天级）。

### 对比与推荐

| 档 | 改动范围 | 可实测收益 | 风险 | 工作量 | 是否碰判据铁律 |
|---|---|---|---|---|---|
| A 不重构、修瓶颈 | Go 侧常量/分片 | 吞吐线性可扩 | 低 | 0.5~2 人天 | 否 |
| **B 局部引入（TLS 指纹）** | 单段 TLS 探测 + cgo | **可测（靶场对照组）** | 中 | 3~6 人天 | 否 |
| C 全量重写 | 3.3 万行+2.5 万测试 | ≈ 0 | 高 | 11~16 人月 | 是（共享层） |
| D 双实现 | C + 调度/门禁改造 | 无 | 最高 | C + 持续 | 是（强制 rpc） |

**推荐顺序：先做 A（1 天内可看到吞吐数字），若确有「被 CF/指纹拒」的业务痛点，
再做 B 作为单点能力补齐；不做 C 与 D。** 理由可追溯到数字：A 直接作用于
第 6 节唯一的吞吐杠杆（并发/超时/分片），成本 0.5~2 人天；B 直接作用于本仓当前
**唯一有实测缺口的 Rust 可补能力**（Go 无 TLS 指纹伪装），成本 3~6 人天且靶场
可验证；C/D 的收益侧四项全部实测否决（CPU 0.7%、RSS 35MB、吞吐网络决定、二进制
12.6MB），成本侧 11~16 人月外加判据耦合与双语言运维，投入产出比不成立。

**关键决策理由（一句话）**：Rust 在本项目里能带来的唯一真实收益是**TLS 客户端
指纹模仿能力**（Go 标准库结构性做不到），而不是性能；要这个能力就按 B 点状引入，
不要为了性能全量重写。

### B 的验证方法（可落地，尚未执行——属方案设计，不属已完成验证）

```bash
# 1. 对照组：同一 target、同一出口，Go 标准库建连 vs Rust 指纹库建连
#    前提先在 GOAT 靶场新增一个「只按 TLS 指纹放行」的陷阱目标（当前靶场无此类）
# 2. 断言引入后该组被识破率下降，且既有 109/109 精度不回归
go test ./... && ./scripts/arch-check.sh --strict    # 判据侧零改动；门禁不绿即回滚
```

本节所有「收益」都是**设计预期**，第 1~4 节的收益判断才是已有实测支撑的部分。

---

## 复核命令

```bash
# 规模与依赖
cd free-proxy-scanner
go list -deps ./cmd/scanner | grep free-proxy     # 依赖闭包：3 个 shared 包 + scanner 18 包
grep -rn 'import "C"' --include='*.go' .         # 无输出 = 无 cgo
go list -deps -f '{{if .CgoFiles}}{{.ImportPath}}{{end}}' ./cmd/scanner   # 仅 runtime/cgo、net（标准库备用）
grep -n 'CGO_ENABLED' ../scripts/publish-scanner.sh                       # CGO_ENABLED=0（生产纯 Go）
grep -rn 'os/exec' --include='*.go' . | grep -v _test                     # 无输出

# 并发/context 面
grep -rn 'go func\|sync.WaitGroup\|make(chan' --include='*.go' internal pkg cmd | grep -v _test | wc -l
grep -rln 'context.Context' --include='*.go' internal pkg cmd | grep -v _test | wc -l

# 判据耦合（§10 门禁）
cd ..
./scripts/arch-check.sh --strict
```
