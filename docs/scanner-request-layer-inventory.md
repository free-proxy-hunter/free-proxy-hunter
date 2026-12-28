# Scanner 请求层盘点与可替换性分级（2026-12-28）

目标：判断 scanner 的哪一层请求可以换成
`any-requests-rust-curl-impersonate`（Rust curl-impersonate，C ABI + Go 绑定，
下称 **RCI**），哪一层必须保留纯 Go。

盘点方法：`grep` 全部 `http.Client{` / `resty` 构造点（不含 `_test.go`），再逐点读
目标 URL 协议与是否依赖原始 `net.Conn` 字节。

---

## 1. 全部请求调用点（生产代码）

| # | 位置 | 构造方式 | 目标协议 | 经代理？ |
|---|---|---|---|---|
| 1 | `free-proxy-scanner/internal/scanner/validator/ip_verifier.go:144` `detectScannerIP` | `http.Client` + `Transport{Proxy:nil}` | **http** | 否（直连测自身出口） |
| 2 | `ip_verifier.go:190` `VerifyProxyHTTPWithAuth` | `Transport{Proxy: ProxyURL}` | **http** | 是（正向代理） |
| 3 | `ip_verifier.go:242` `VerifyProxyHTTP` | `Transport{Proxy: ProxyURL}` | **http** | 是 |
| 4 | `ip_verifier.go:302` `VerifyProxySOCKS5` | `Transport{DialContext: socks5}` | **http** | 是（SOCKS5） |
| 5 | `validator/ip_dialer.go:169` `precheckFetcher` http/https 分支 | `Transport{Proxy: ProxyURL}` | **http** | 是 |
| 6 | `ip_dialer.go:182` `precheckFetcher` socks5 分支 | `Transport{DialContext}` | **http** | 是 |
| 7 | `ip_dialer.go:185-190` `precheckFetcher` socks4 分支 → `fetchViaSOCKS4` | 手写 SOCKS4 | **http** | 是（手写协议） |
| 8 | `validator/forward_proof.go:80` `fetchViaHTTPProxy` | `Transport{Proxy}` + `CheckRedirect` | **http** | 是 |
| 9 | `forward_proof.go:98` `fetchViaSOCKS5` | `Transport{DialContext}` | **http** | 是 |
| 10 | `forward_proof.go:109` `fetchViaSOCKS4` | 手写 SOCKS4 | **http** | 是 |
| 11 | `validator/forward_proof_real.go:190` `probeBareIPViaTunnel` | **手写 CONNECT + 手写 GET** | **http**（裸 IP） | 是（手写 CONNECT） |
| 12 | `validator/post_validator.go:113` HTTP 后校验 | `Transport{Proxy}` | **http** | 是 |
| 13 | `post_validator.go:166` SOCKS5 后校验 | `Transport{DialContext}` | **http** | 是 |
| 14 | `validator/auth_validator.go:76` 带认证 HTTP | `Transport{Proxy, TLSClientConfig}` | **http** | 是 |
| 15 | `auth_validator.go:140` 带认证 SOCKS5 | `Transport{DialContext}` | **http** | 是 |
| 16 | `validator/socks_validator.go:292` SOCKS5 判定 | `Transport{DialContext}` | **http** | 是 |
| 17 | `validator/post_validate_socks4.go:28` SOCKS4 后校验 | 手写 SOCKS4 | **http** | 是 |
| 18 | `scanner/source/proxy_source_github.go:48` 列表源下载 | `http.Client{Timeout}` 默认 Transport | **https** | 否（直连） |
| 19 | `pkg/api/client.go:30` api-server 上报 | `resty.New()` | 取决于 api-server URL | 否（直连） |
| 20 | `cmd/fetch_public_proxies/main.go:81` | `http.Client` | https | 否 |
| 21 | `cmd/diag/diag_identify/main.go:187` | `http.Client` | 可配 | 是（诊断工具） |
| 22 | `cmd/diag/validate_proof/main.go:76/109` | `http.Client` | http | 诊断工具 |
| 23 | `shared/liveness/egress.go:73` `fetchForward` | `Transport{Proxy}` | **http** | 是 |
| 24 | `shared/liveness/test.go:252` / `:292` | `Transport` / 直连 | **http** | 是 |
| 25 | `shared/liveness/socks.go` `fetchTunnel` | **手写隧道 + 手写 HTTP 请求** | **http** | 是 |

---

## 2. 关键事实：指纹没有作用对象

**判定链里的目标全是 `http://`**，实测证据：

- 回显站清单 `shared/ipcheck/ipcheck.go:48` `EchoURLs` 共 6 个，**全部是 `http://`**
  （ident.me / ifconfig.me/ip / ipinfo.io/json / ip.3322.net / myip.ipip.net /
  ip-api.com/json）。2026-12-28 本机实测这 6 个站直连**均直接返回 200，无 30x 跳
  https**（`myip.ipip.net` 回 400 但不跳转），所以判定路径上不会触发 TLS。
- `validator.go:140-152` `defaultTargetURLs`：`http://www.example.com` + 调用方主目标，
  全 `http://`。
- `post_validator.go:44-49` `testURLs`：`http://ip-api.com/json` 等，全 `http://`。
- `forward_proof_real.go:20-23` 裸 IP 目标 `209.51.188.20:80`，**端口 80**。
- `forward_proof.go:80-90` 明确设置 `CheckRedirect: ErrUseLastResponse`——**不跟随
  重定向**，所以即便回显站有 https 跳转也到不了 TLS 层。
- `source/proxy_source_github.go` 与 `proxy_source_registry.go` 的列表源是 `https://`
  （本机实测 jsDelivr / raw.githubusercontent / ghproxy.net 均 200），但这类请求
  **直连、不经候选代理、且结果只是一份文本清单**——服务端不会对"拉公共列表的
  Go 客户端"做指纹判定。

**结论：TLS 指纹（JA3/JA4）在当前判定链上没有任何作用对象。** 求值方式全在
HTTP 层与应用层（`EchoURLs` 的 IP 比对、`forward_proof` 的 nonce 回显、CF
`error code 1003/1001/...` 文本匹配、状态码）。把请求层换成 RCI **不改变任何判定
结果**——这是本次盘点最重要的结论。

另：`probe/service_probes.go:120` 确实用了 `crypto/tls`，但那是**识别服务端口**的
探测（`probeTLSService` / `probeHTTPSService`，只判断端口是否完成 TLS 握手、是否
回 `goat https web`），服务端不看 ClientHello 形状，替换无收益。

---

## 3. 分级

### 3.1 必须保留纯 Go（依赖原始字节 / 手写协议语义）

| 位置 | 原因 |
|---|---|
| #7/#10/#17 SOCKS4（`fetchViaSOCKS4`、`fetchSOCKS4`、`post_validate_socks4.go`） | 手写 SOCKS4 报文并**直接读原始响应字节**（`ip_verify_util.go:83` 注释明写「SOCKS4 只返回原始 HTTP 字节，不能依赖 http.Client 替我们过滤」）。RCI 的 `socks5://` 只覆盖 SOCKS5，SOCKS4 不在其代理协议里。 |
| #11 `probeBareIPViaTunnel` | 手写 `CONNECT`，**故意不带代理认证、固定 `Connection: close`**，且要观察 CONNECT 的状态码本身（CF 边缘回 400/404 正是判据的一部分，`forward_proof_real.go:266`）。交给 RCI 会把这层语义包起来，判据不可观测。 |
| #25 `shared/liveness` `fetchTunnel` | 与 #11 同构：本包自己按协议握手、手写最小 HTTP 请求，是「判据只有一份」的铁律载体（arch-check §10）。 |
| #1 `detectScannerIP` | 直连自身出口，且要求 `Proxy: nil` 明确绕开环境代理；无 TLS 目标。 |
| 所有 `scannet.DialContext`（`netdirect` 绕 TUN） | 这是本仓防「clash 代答」的命脉，RCI 的拨号在库内部，无法注入 `netdirect`。 |

### 3.2 可替换但不能解决任何问题（仍无指纹对象）

#2~#6、#8/#9、#12~#16、#23/#24 这一类「经代理把 `http://` 回显站拉回来」的
请求，**技术上可以交给 RCI**（RCI 支持 `proxy: socks5://`、`proxy_auth`、
`insecure`、`no_system_proxy`），但它们是纯 HTTP，RCI 在这类请求里用的仍是普通
socket 写 HTTP/1.1——指纹字段一个都不会出现在线上。

### 3.3 唯一的 `https` + 经代理场景，但不在 scanner 内

`pkg/api` 上报走 resty 直连 api-server；`source` 的 https 拉取直连。二者都不是
「经候选代理打 https 目标」，也就都不是指纹场景。

> 若将来新增一条**经代理、打真实 https 目标、且目标按 JA3/JA4 判人机**的判定
> 路径（例如直接验证 `https://` 站点可用性），那才是 RCI 的靶场，需要先建 GOAT
> 陷阱目标再讨论。当前代码里没有这条路径。

---

## 4. 汇总

| 分级 | 数量 | 说明 |
|---|---|---|
| 必须保留纯 Go | 5 类（#1、#7/#10/#17、#11、#25、全部 netdirect 拨号） | 手写协议/原始字节/绕 TUN |
| 技术可替换、但无指纹收益 | 12 处 | 目标是 `http://` 回显站 |
| 真正的 TLS 指纹场景 | **0 处** | 当前判定链不存在 |

**优先级**：没有需要优先替换的点。若只是为了「换请求层」，收益为 0，还要付出
cgo + BoringSSL 共享库 + 交叉编译的成本（见 `docs/scanner-rust-assessment.md`
第 5 节方案 B 的成本项）。

---

## 复核命令

```bash
cd free-proxy-scanner
grep -rn 'http.Client{' --include='*.go' internal pkg cmd ../shared | grep -v _test
grep -rn 'http://' --include='*.go' ../shared/ipcheck/ipcheck.go | head
grep -n 'defaultTargetURLs' -A 14 internal/scanner/validator/validator.go
grep -n 'bareIPProof' internal/scanner/validator/forward_proof_real.go
grep -n 'CheckRedirect' internal/scanner/validator/forward_proof.go
# 回显站是否跳 https（本机实测）
for u in http://ident.me http://ifconfig.me/ip http://ipinfo.io/json; do
  curl -s -o /dev/null -w "$u %{http_code} %{redirect_url}\n" --max-time 8 "$u"
done
```
