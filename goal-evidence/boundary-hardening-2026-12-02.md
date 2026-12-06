# 边界 case 与健壮性加固（2026-12-02）

本轮目标：在已有能力基础上补齐**边界 case**，让服务在高并发、恶意输入、
畸形上游下都「不崩、不泄漏、不误伤」。

结论：修补 **5 类真实健壮性缺口**（其中 SSRF 是安全漏洞），新增 **88 个
测试全绿**，无死锁、无内存/线程泄漏。

## 一、补掉的缺口

### 1. SSRF 防护缺失（安全漏洞，P0）

**风险**：网关是对客服务，客户可把任意目标塞进 CONNECT/正向请求。缺防护时
可借网关访问内网、本机、云元数据端点，例如：

```
curl -x http://<key>@gateway  http://169.254.169.254/latest/meta-data/  # 云元数据
curl -x http://<key>@gateway  http://127.0.0.1:6379/                    # 内网 Redis
```

**修复**：`internal/channel/target.go` 新增 `validateTarget`，三入口
（CONNECT / 正向 / SOCKS5）统一校验：
- 字面量 IP：回环、私有段（10/8、172.16/12、192.168/16）、链路本地
  （169.254/16）、未指定地址、IPv4-mapped 形式全拒绝；
- 敏感域名：`localhost*`、`*.internal`、`metadata`、`instance-data` 等；
- 畸形输入（空、`:80`、方括号、多冒号 IPv6 混写）既不能放行也不能 panic。

**实测**：7 类内网目标全部 502 拦截；公网目标 20/20 正常。

**已知局限（如实记录）**：不做「域名解析后校验」——流量经上游代理出去，
用的是上游的解析器，DNS rebinding 类绕过在本地无法防御。

### 2. 完全没有 panic recovery（P0）

**风险**：SOCKS5 入口每连接一个自管 goroutine，**没有任何框架兜底**。一个
畸形包触发的 panic 会打崩整个进程——整个代理服务下线。

**修复**：
- `recover.go`：`recoverHTTP`（handler 级）+ `recoverGoroutine`（自管 goroutine）；
- HTTP handler、SOCKS5 handle、探测 goroutine 全部接入；
- 后台 worker 在 `startWorkers` 统一 `safeGo` 兜底（不改各 worker）。

**实测**：注入 panic 的用例全过（进程存活、回 502）；畸形 SOCKS5 字节流
7 种不崩。

### 3. 上游响应行无限读（内存炸弹，P1）

**风险**：`bufio.Reader.ReadString('\n')` 无长度上限。畸形/恶意上游发一条
永不换行的超长流，就能让网关无限分配内存。

**修复**：`http_connect.go` 改用 `readBoundedLine`（逐字节读 + 计数，
超过 8KB 立即报错）；CONNECT 目标地址加 2KB 上限。

**实测**：发 8KB+ 不换行数据 → 立即拒绝，内存不涨。

### 4. 会话 ID 无长度限制（资源耗尽，P1）

**风险**：会话 ID 是客户端可控字符串，同时进 `sessions`/`owners` 两张 map。
客户传 10MB ID 可让每次请求吃几十 MB 内存。

**修复**：`session.MaxSessionIDLen = 128`，`Bind` 拒绝超长；
入口层 `resolvePlan` 直接回 400。

**实测**：200 字符 session → 400「会话 ID 过长」。

### 5. HTTP server 无连接超时（slowloris，P1）

**风险**：不设超时，客户端只建连、发半个请求头就挂住，几百连接拖垮网关。

**修复**：`lifecycle.go` 统一构造 `http.Server`：
`ReadHeaderTimeout=15s`、`IdleTimeout=90s`、`MaxHeaderBytes=32KB`。
**不设** ReadTimeout/WriteTimeout（会截断大文件与长连接隧道）。

## 二、验证的健壮性不变量

| 不变量 | 验证方式 | 结果 |
|---|---|---|
| panic 不打崩进程 | 注入 panic 的 handler/goroutine/SOCKS5 | ✅ 存活 |
| 无死锁 | 200 并发 × 3 轮 + 并发 Sweep，15s 超时保护 | ✅ 无死锁 |
| 无内存泄漏 | 1000 会话创建-过期后 `Len()=0`、租约清空 | ✅ 归零 |
| 无 goroutine/线程泄漏 | 持续高频后 RSS 稳定 32MB、线程数不变 | ✅ 稳定 |
| 大响应不截断 | 8MB 经 Relay 完整转发 | ✅ 8MB |
| 半关闭安全 | net.Pipe 无 CloseWrite 时降级不卡死 | ✅ |
| 畸形输入不 panic | 10 种畸形 option / 9 种怪异 target / 7 种畸形 SOCKS5 | ✅ |

## 三、被拒绝的「过度防御」

明确**没有**做、也不该做的：

- **不做 DNS 解析后校验**：上游用它自己的解析器，本地校验是虚假承诺。
- **不给 Relay 设总时长超时**：会截断大文件下载，长隧道靠空闲超时。
- **不给每字节读加锁**：逐字节读只用于 ≤8KB 的 CONNECT 响应头，几行而已。

## 四、测试规模

`internal/channel` + `session` + `upstream` 共 **88 个测试**全绿，
`go test -race ./...` 无数据竞争，`./scripts/check.sh` 通过。

新增测试文件：`target_test.go`（SSRF 6 组）、`recover_test.go`（panic 4 组
+ 畸形 SOCKS5）、`relay_idle_test.go`（+5 组大/半关闭/无 CloseWrite）、
`options_test.go`（+4 组畸形）、`session_test.go`（+2 组泄漏/长度）。

## 五、遗留

- SSRF 只防字面量与敏感域名，不防 DNS rebinding（架构决定，已记录）。
- 免费代理并发成功率是上游质量决定的物理上限，与本次加固无关。
