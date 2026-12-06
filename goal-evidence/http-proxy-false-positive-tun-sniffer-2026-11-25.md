# HTTP 代理误报的真正根因：TUN + sniffer 代答（2026-11-25）

2026-11-19 的复盘把误报归因为「出口 IP 无区分度 + CF 边缘按 Host 回源」，
并据此把准入判据改成「经候选 CONNECT 到裸 IP 目标、正文必须回显随机 nonce」。
本次审查发现**该判据在本环境下依然形同虚设**，根因与此前记录不同。

## 一、事故现象

把**根本不存在的 IP** 喂给生产判据 `verify_proxies`，结果：

```
PASS http://1.2.3.4:80        (这个 IP 上没有任何服务)
PASS http://8.8.4.4:80
PASS http://198.51.100.77:80  (TEST-NET-2 保留段，永不路由)
通过 6 / 7
```

`1.2.3.4` 与 `192.0.2.1`（TEST-NET-1）都不可能有代理。判据却把非现有地址收成
「可用代理」——这正是库存 http 误报的直接来源（619/655 条 available 都在 80 端口）。

## 二、根因：透明代理在 TCP 层替我们转发

扫描节点（001 192.168.1.<host> 与 002 192.168.1.<gw2>）都跑着 clash TUN：

```
$ ip rule show
9002: not from all iif lo lookup 2022     # 非本机发起 = 全部进程流量
$ ip route show table 2022
default dev Meta table 2022               # 默认路由指向 TUN
$ ip route get 192.0.2.1
192.0.2.1 dev Meta table 2022 src 198.18.0.<tun>
```

于是进程执行 `connect(1.2.3.4:80)` 时，内核**并不把 SYN 发到 1.2.3.4**，而是把
包送进 TUN。clash 开着 sniffer，它读取 TCP 流的前几个字节，从 HTTP 请求行里
解析出真实目标：

- `GET http://44.209.237.184/anything/<nonce>` → 目标 = 44.209.237.184
- `GET / Host: httpbin.org` → 目标 = httpbin.org

解析出来后，**clash 自己把请求转发到那个站点**，再把它拿到的回显原样送回来。
被 connect 的候选地址是什么，完全不参与。

实测（两台机器结论一致）：

| 经候选发 `GET http://44.209.237.184/anything/<nonce>` | nonce 结果 |
|---|---|
| 直连真目标 44.209.237.184:80 | 命中 |
| 经 Cloudflare 边缘 104.17.255.228:80（假代理） | **命中** |
| 经 192.0.2.1:80（TEST-NET，不可路由） | **命中** |
| 经 1.2.3.4:80（不存在） | **命中** |

nonce 是 clash 帮我们送到 httpbin 拿回来的。判据「正文含 nonce ⇒ 候选在转发」
把「clash 在转发」当成了「候选在转发」。

### 连带失效的两处

1. `targetReachable`（扫描器自身直连目标的探活）同样被代答，于是「系统性故障
   旁路」也恒真，判不出「目标真的不通」。
2. `realForwardingProof` 是「CONNECT 或绝对 URI 任一通过」。CONNECT 路径没被
   sniffer 代劳（clash 对 CONNECT 回 404），但绝对 URI 路径恒真 ⇒ 整门失效。

### 为什么只有 80 端口

sniffer 默认只嗅 80/443。实测 8080/3128/81/8000 都不被代答。库存里 619/655
条 http available 正是 80 端口，与观察到的误报规模吻合。

## 三、修复：把探测流量绑到物理网卡，绕开 TUN

新增 `internal/scanner/netdirect`：解析主路由表默认网关所在网卡的 IPv4，
拨号时把它设为 socket 源地址。

```
$ ip route get 192.0.2.1                          # 不绑源
192.0.2.1 dev Meta table 2022 src 198.18.0.<tun>      # → TUN
$ ip route get 192.0.2.1 from 192.168.1.<host>        # 绑源
192.0.2.1 from 192.168.1.<host> via 192.168.1.<gw> dev enp5s0
```

绑定源地址后路由查找走 main 表，SYN 真的发往候选，不再被 `iif lo lookup 2022`
那条规则命中。实测（源绑定后）：

| 经候选发 `GET http://44.209.237.184/anything/<nonce>` | nonce |
|---|---|
| 真目标 44.209.237.184:80 | 命中 ✅ |
| 真转发代理（本地混合端口 7890） | 命中 ✅ |
| Cloudflare 边缘 104.17.255.228:80 | 403，未命中 ✅ 拒绝 |
| 192.0.2.1:80 | 超时 ✅ 拒绝 |
| 1.2.3.4:80 | 超时 ✅ 拒绝 |

001 与 002 两节点均验证过同一张表。

### 接线范围

所有对外拨号都改走 `netdirect.Dial` / `DialContext`：

- 判据核心：`probeBareIPViaTunnel`、`probeBareIPViaAbsoluteURI`、
  `fetchViaSOCKS5Direct`、`targetReachable` 的 http client
- 形状层：`probe`（ScanPort/ScanAndIdentifyPort/probeProxy*）、`enhanced`
  （port_scanner、service_identifier、http_validator）、`task/pool`
- 出站观察：`IPVerifier.VerifyProxyHTTP` / `precheckFetcher`、
  `PostValidator.postValidateHTTP`
- SOCKS 握手：`createSOCKS5Dialer` 的 forward 由 `proxy.Direct` 换成绕 TUN 拨号器

回环目标不绑源（回环不经 TUN，绑了反而连不通——单元测试里大量使用 127.0.0.1
的本地回显）。

## 四、验收

| 场景 | 修复前 | 修复后 |
|---|---|---|
| 不存在/不可路由 IP（7 个） | 6 判 PASS | 0 判 PASS |
| 库存 http available 抽样 120 条 | — | 31 通过 / 89 拒绝 |
| 193.255.128.0/24 段（19 条通过）独立复核 | — | 随机 nonce 独立重放，ip-api 真实回显，确认该段确实转发 |
| 本地真代理（7890） | 通过 | 通过（未误伤） |
| socks5 库存 5 条 | 4 通过 | 4 通过（未误伤） |
| 002 节点同一批假地址 | — | CF 边缘/黑洞/不存在全部拒绝 |

单元测试新增 `netdirect` 包用例（源地址解析、绕 TUN 拒绝不可路由地址、
回环不绑源）与 `TestRealForwardingProof_NonexistentCandidateRejected`
（锁住「不存在的候选不得准入」）。全量 `go test ./internal/... ./pkg/...` 通过。

## 五、残留

- 库存里 655 条 http available 仍是脏的（修复只影响新扫描与保活复验）。
  用 `cmd/verify_proxies` + `cleanup-fake-http-proxies.sh` 可批量复验清洗。
- 根治办法是**扫描节点不要跑 TUN**（或给扫描器进程单独一条不走 TUN 的路由）。
  源绑定是对现有部署的最小侵入式补丁，不依赖改网络配置。
