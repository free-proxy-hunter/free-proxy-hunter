# Scanner 现状盘点（2026-12-28）

本文是「是否把 scanner 重构为 Rust」评估的第 1 篇：只讲**现在有什么、有多大、多大开销**，
不含结论。结论与方案见 `docs/scanner-rust-assessment.md`。

所有数字都是从仓库与生产节点实测得到，命令写在每节末尾，可复核。

---

## 1. CLI 子命令（`cmd/scanner/cmd/`，9 个生产文件 / 1794 行非空代码）

| 子命令 | 文件 | 职责 |
|---|---|---|
| `scan`（默认主线） | scan.go / scan_loop.go / scan_task_fetch.go / task_stats.go | 扫描主循环：拉任务或拉公开列表 → 展开候选 → 探 → 判 → 报；`--cidr-tasks` / `--published-lists` / `--shard i/N` 决定角色 |
| `keepalive` | keepalive.go / keepalive_local.go | 领 api-server 的复验队列；`--mode=rpc`（默认，请 api-server 代跑判据）或 `--mode=local`（节点本地拨号判定） |
| `fetch_public_proxies` | cmd/fetch_public_proxies（独立 main） | 只拉公共列表并落盘，供离线分析 |
| `verify_proxies` / `test_goat` | 独立 main | 手工验证 / 靶场自测 |
| diag 系列（10 个独立 main） | cmd/diag/* | 单点诊断：预筛、准入、识别层、抖动、源 ROI、批量探测 |

生产真正在跑的是 `scan`（发现型或任务型）与可选的 `keepalive`；其余是诊断/运维工具，
不进生产启动链（`arch-check` §14b/§14d/§15 对此有约束）。

## 2. 两种扫描形态

`internal/scanner/doc.go` 定义得很清楚：

- **`ip_pool`（默认，生产在跑）**：`IPScanner`。候选来自 CIDR 任务或 40+ 个公开列表源，
  逐条经 `probe`（判「像不像代理」）→ `validator.AdmitForReport`（判「能不能用」）→ 上报。
- **`original`（Deprecated）**：遗留 `Scanner`，仅为兼容旧配置保留，**禁止新增功能**。

## 3. 按包规模（生产代码，非空行；测试行数另列）

只统计 `cmd/scanner` 二进制真正依赖闭包内的包（`go list -deps ./cmd/scanner` 实测）：

| 包 | 生产行 | 测试行 | 职责 |
|---|---|---|---|
| `internal/scanner/validator` | 9305 | 7291 | **发现准入**：三步判据、匿名度、auth、转发证明、出口 IP 比对 |
| `internal/scanner` | 6836 | 5344 | 扫描编排门面：任务池、CIDR 任务、公开列表、补扫入口、认证、监控 |
| `internal/scanner/probe` | 5094 | 3790 | 协议探针：CONNECT / 绝对 URI / SOCKS greeting / banner / TLS |
| `cmd/scanner/cmd` | 1794 | 639 | CLI 与主循环 |
| `pkg/api` | 1582 | 1136 | api-server 客户端（注册、领任务、上报、keepalive、探活） |
| `pkg/dictionary` | 1509 | 1339 | 认证爆破字典 |
| `pkg/task_manager` | 1367 | 1352 | 任务与断点续扫 |
| `internal/scanner/source` | 1322 | 799 | 公开列表源下载、镜像回退、窗口轮转、解析 |
| `internal/scanner/reporter` | 897 | 758 | 批量缓冲、定时 flush、失败落盘与重启重放 |
| `pkg/config_manager` | 526 | 511 | 机器 ID、API token 落盘 |
| `internal/filter` | 439 | 399 | 布隆去重 |
| `internal/scanner/metrics` | 438 | 253 | 计数指标（协议/匿名度/延迟） |
| `internal/config` | 404 | 295 | 配置（viper） |
| `internal/scanner/recheck` | 221 | 64 | 补扫预算分配 |
| `internal/health` | 194 | 114 | /healthz 与 metrics 端点 |
| `pkg/logger` | 197 | 102 | zap 封装 |
| `pkg/iputil` | 472 | 334 | IP 解析工具 |
| `internal/scanner/validator/anonymity` | 92 | 0 | 匿名度标签 |
| **合计（scanner 侧）** | **32689** | **24520** | |

再加 `shared/` 三个共享包（scanner 直接用）：

| 包 | 行数 | 职责 |
|---|---|---|
| `shared/liveness` | 1598 | 保活判据 + 拨号/握手 + RunBatch（api-server 与 scanner 共用） |
| `shared/ipcheck` | 503 | 回显站清单、出口 IP 解析 |
| `shared/netdirect` | 205 | 绕开 clash TUN 的直连拨号 |
| **合计（shared 侧）** | **2306** | |

**要重写的生产逻辑约 3.3 万行**（其中判据类 1.5 万行、编排类 0.7 万行、探针 0.5 万行），
测试约 2.5 万行。

## 4. 外部依赖

`go.mod` 直接依赖 11 个：cobra、viper、resty、zap、bloom/v3、uuid、testify、gopter、
x/net、yaml.v3。**没有 CGO、没有 cgo 数据库、没有 GeoIP mmdb**（历史 README 提到的
geoip2 已不在依赖里）。全部是纯 Go 库，用到的能力都在标准库/纯 Rust crate 有等价的。

关键：**没有任何外部进程调用**（无 masscan/zmap 封装、无 `os/exec`），扫描全部是
`net.Dial` + 手写协议握手。这一点决定了 Rust 重写不存在「绑定某个 C 工具」的额外收益。

## 5. 生产实测资源画像（vps-lax 发现型节点，2026-12-28）

节点配置：1 vCPU / 2GB，`scanner.concurrency=12`、`published_list_concurrency=12`，
systemd `fph-scanner`（`MemoryMax=800M`、`CPUWeight=20`、`Nice=10`）。

| 指标 | 实测值 | 采集方式 |
|---|---|---|
| 常驻内存 RSS | **35 MB**（`VmRSS: 35160 kB`） | `/proc/<pid>/status` |
| 虚存 VmSize | 1.5 GB（Go 运行时预留，非实际占用） | 同上 |
| 线程数 | **8** | `/proc/<pid>/status` |
| 打开 fd | 92 | `ls /proc/<pid>/fd` |
| CPU 占用 | **0.7%**（ps %CPU）；systemd 累计 `CPUUsageNSec=372s` / 运行 13 小时 ≈ 0.8% 单核 | `ps` / `systemctl show` |
| 进程重启次数 | 0 | `systemctl show` |
| 二进制体积 | 12.6 MB（`-s -w` 构建） | `ls -l` |

**结论性事实：CPU 与内存都不是瓶颈。** 一个 1 vCPU 的机器上，扫描进程只用掉不到 1% CPU、
35 MB 内存，真正跑满的是**网络等待**（拨号超时）。

## 6. 吞吐实测与瓶颈定位

公开列表整轮（`journalctl -u fph-scanner | grep 公开列表扫描完成`）：

| 轮次 | 预算(budget) | 实际扫描 | 耗时 | 等效吞吐 |
|---|---|---|---|---|
| 06:45 | 6479 | 6409 | 1988 s | 3.2 条/s |
| 07:26 | 6479 | 6428 | 2008 s | 3.2 条/s |
| 08:16 | 6479 | 6417 | 2461 s | 2.6 条/s |
| 补扫(recheck) | — | 374~452 | 119~217 s | 2.1~3.1 条/s |

预算公式（`recheck.Budget`）：`workers × 45min ÷ 3.5s × 0.7`，12 并发时约 6479 条。

**单候选成本几乎全是固定的 3 秒预筛超时**（`validator/ip_dialer.go` 的
`precheckEgressTimeout = 3s`）：无效候选吃满 3s，通过预筛的再进完整准入。
实际吞吐 ≈ 并发数 ÷ 3s，12 并发理论 4.0 条/s、实测 2.6~3.2 条/s（差的部分是
完整准入与上报）。

也就是说：**吞吐 = 并发数 / 超时时长。** 与语言实现速度无关——Go 这里 99% 的时间
花在 `epoll` 等待上，goroutine 调度开销可忽略（CPU 0.7% 是直接证据）。

## 7. 依赖 shared 的能力边界

scanner 用 `shared/` 的 3 个包（`liveness` / `ipcheck` / `netdirect`），这三包同时被
api-server 使用。任何一侧改语言，共享层要么跟着重写、要么跨语言调用（FFI/CGO/子进程），
这是 Rust 重写必须正视的耦合点（详见 T2）。

## 复核命令

```bash
# 规模
cd free-proxy-scanner && go list -deps ./cmd/scanner | grep free-proxy
for p in internal/scanner/validator internal/scanner ...; do cat $p/*.go | grep -v '^$' | wc -l; done

# 生产资源
ssh vps-lax 'P=$(pgrep -f "free-proxy-scanner scan"); grep -E "VmRSS|Threads" /proc/$P/status; ps -o pcpu,rss -p $P'
ssh vps-lax 'sudo journalctl -u fph-scanner --since "3 hours ago" | grep 公开列表扫描完成'
```
