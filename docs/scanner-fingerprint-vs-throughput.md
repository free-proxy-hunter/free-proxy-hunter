# 指纹 vs 吞吐：本产品为什么把 TLS 指纹从关键路径拿掉

> 结论先行（对应诉求 A）：**对「爬虫代理 IP 扫描器」而言，TLS 指纹不是瓶颈。**
> 判定链的全部目标都是明文 `http://`，握手指纹在判定上根本没有作用对象；
> 真正决定产出的三项是 **供给（能拿到多少候选）**、**吞吐（每轮能验多少）**、
> **可用率口径（标「活」的代理用户拿去用真能用）**。本文用仓内数据与 prod
> 实测把这条结论钉死，并给出 RCI 该在什么位置继续保留。

---

## 1. 判定链的目标全是 `http://`——指纹没有作用对象

TLS 指纹（JA3/JA4、ClientHello 的密码套件顺序、扩展顺序、HTTP/2 SETTINGS 帧顺序）
只在 **TLS 握手阶段** 可被对端观测。判定一个代理是否活，本产品走的是：

| 环节 | 代码位置 | 目标形态 |
|---|---|---|
| 回显站清单（判据唯一来源） | `shared/ipcheck/ipcheck.go:49-54` | 6 个站点 **全部 `http://`**：`ident.me`、`ifconfig.me/ip`、`ipinfo.io/json`、`ip.3322.net`、`myip.ipip.net`、`ip-api.com/json` |
| Scanner 准入目标 | `free-proxy-scanner/internal/scanner/validator/validator.go:139-152` | `http://www.example.com`（默认 primary，注释见 :135「example.com 稳定 ~0.3s」） |
| 准入后校验目标 | `free-proxy-scanner/internal/scanner/validator/post_validator.go:43-48` | `http://ip-api.com/json`、`http://ipinfo.io/json`、`http://api.ipify.org?format=json` |
| 真转发证明 | `free-proxy-scanner/internal/scanner/validator/forward_proof_real.go:217` | `"http://"+key+path`，配合 :315 的「绝对 URI 打裸 IP:80」 |
| 唯一判据包 | `shared/liveness/liveness.go` | 见 `docs/liveness-architecture.md`：经代理取回显站出口 IP + 下发 nonce 到非 CDN 通用目标 |

统计方式（可复现）：

```bash
cd free-proxy-hunter
grep -c "http://" shared/ipcheck/ipcheck.go                       # -> 6
grep -rn '"https://' free-proxy-scanner/internal/scanner/validator/*.go \
  | grep -v _test                                                 # -> 1（唯一命中是 validator.go:172 的一句注释）
grep -n '"http://' free-proxy-scanner/internal/scanner/validator/forward_proof_real.go  # -> 217 行
```

**结论**：判定全过程没有一次真实的 TLS 握手是可以被指纹改动影响的。在这个链路上
启用 RCI（rust-curl-impersonate）只会让每个请求多背一层 BoringSSL 握手成本，
而判定结果不会变。

---

## 2. 反证：真正决定「用户拿去用」的是隧道能力，不是指纹

prod（vps-lax）在本机对**最新 30 条 `status=available`** 逐条实测
（同一批代理、同一台出口机，唯一变量是目标协议）：

| 目标 | 命令形态 | 结果 |
|---|---|---|
| 明文 JSON 回显 | `http://ident.me/` | **ok=22 / fail=8（73%）** |
| HTTPS / CONNECT 隧道 | `https://httpbin.org/ip` | **ok=11 / fail=19（37%）** |

失败样本（明文组也失败的那 8 条之外，HTTPS 组额外掉线的 11 条，典型形态）：

```
32.186.108.241:3128   curl code=000
181.129.74.58:1080    curl code=000
203.95.196.188:8080   curl code=307（把 CONNECT 当普通请求反射回来）
13.233.81.236:8088    curl code=403
```

也就是说：**「标记为活」与「用户真能用」之间的 36 个百分点落差，全部来自
HTTPS/CONNECT 未被验证**，而与 TLS 指纹毫无关系。补指纹 = 在这 36 个点上一分不赚；
补隧道能力验证 = 直接抬高可用率。这条反证是本轮 T2 的立项依据。

---

## 3. RCI 的两条硬约束（来自实测，不是猜测）

出处：`docs/scanner-rci-verification.md` 第 4~5 节，`docs/scanner-rci-request-layer.md` 第 5 节。

1. **请求进行中 `Close()` 会让整个进程 SIGABRT。**
   实测日志：`Oh no! We never placed the Core back` → `SIGABRT: abort`。
   规避方式只成立一种——Client 单例、进程生命周期内**永不 Close**。
   对「长驻扫描进程」可以接受，但对任何需要按任务/按租户回收资源的场景都是地雷。
2. **拨号在库内部，无法注入 `shared/netdirect`。**
   本机（001）出口是 198.18.0.1 透明代理（见记忆 `env-transparent-proxy-dial-no-timeout`），
   所有 Go 侧请求都靠 `shared/netdirect` 绕开它；RCI 的拨号由 Rust 侧决定，
   注入不进去，等于把「绕本机透明代理」这条环境适配能力丢掉。

两条约束叠加的结论：RCI 只适合放在 **「下载类、无状态、可接受单例不回收、
不依赖 netdirect 绕代理」** 的请求点上，恰好就是 `scan.download_backend` 那一个开关。

---

## 4. 指纹到底在什么场景才值钱（RCI 继续保留的依据）

把上一轮的盘点（`docs/scanner-request-layer-inventory.md`，25 处请求调用点）浓缩：

| 请求类别 | 数量 | 指纹收益 |
|---|---|---|
| 判定链（回显站 / 准入目标 / 转发证明） | 大部分 | **0**（全 `http://`，无握手） |
| 本地自建资源（本地回显、靶场 goat-server） | 5 类 | **负**（明文 TCP，不需要指纹） |
| 公开列表页抓取（GitHub raw、jsDelivr、列表站） | 少量 | **正**：静态页反爬靠 UA/TLS 联合指纹，RCI 是真赢 |
| 真正需要冒充 Chrome 去访问「TLS 指纹 + HTTP2 帧序」双向校验站点 | **0 处** | 本产品目前没有这类目标 |

所以 RCI 的正确位置就是：**下载类后端的一个可选开关（默认 `go`）**，
专门为「列表源被反爬挡住」这类场景留一条后路。

什么时候值得把 RCI 推回关键路径（三个触发条件，任一条成立才重新评估）：

1. 出现「必须冒充 Chrome 访问、否则 403/JS 挑战」的**判定目标**（而不是下载目标）；
2. 公开列表源的抓取成功率在 `go` 后端下跌破 50%，且换成 RCI 后实测回升 ≥20 个点；
3. 客户端不再是长驻进程（需要按任务回收资源），RCI 的「单例不 Close」前提不再成立。

---

## 5. 三条诉求对应的真实抓手

| 诉求 | 真实瓶颈 | 对应任务 |
|---|---|---|
| A 指纹没那么重要 | 判定链无 TLS 握手，指纹零作用 | 本文（T1） |
| B 池子里「活的」全是死的 | 判据只验明文 HTTP，CONNECT 未验证 → 37% 可用率 | T2 |
| C 扫描好久扫不出来 | 预筛 3s 封顶吞吐 + 供给端近 7 天 0 新增 | T3 / T4 |
| D 要在 prod 有 scanner 持续更新 | 节点已在跑但需确认保持供给型（`--cidr-tasks=false`） | T4 |

对应 prod 基线数字（2026-12-28 实测，用作 T3/T4 的对照基线）：

```
published-lists 一轮：candidates 6479 / budget 6479 / scanned 6379 / found 214
                       precheck_pass 342 / precheck_fail 6037（淘汰 94.6%）
                       queue_discarded 46639 / elapsed 2018s（≈34 分钟）
池状态：available 440 / dead 43542 / auth_required 50
近 2 天新增 184 条，全部 source=scan-list；其中 127 条已判死，存活时长 31~85 分钟
```

---

## 6. 一句话交付结论

**别在指纹上花力气。** 判定全部走明文 HTTP，指纹改不动判定结果；RCI 留着当
「列表源被抓」的备用下载后端即可。把力气花在 **CONNECT 能力验证（T2）**、
**预筛与并发吞吐（T3）**、**prod 常驻供给节点（T4）** 上，这三项才真正动到
「池子质量」和「扫描扫不出来」。
