# RCI（rust-curl-impersonate）Go 绑定本机验证报告（2026-12-28）

验证对象：`~/github/any-requests/any-requests-rust-curl-impersonate`，归档
`dist/rust-curl-impersonate-ffi-0.6.0-x86_64-unknown-linux-gnu/`，Go 绑定
`bindings/ffi/go`（走 cgo）。

验证在临时目录 `/tmp/rci-probe` 完成，**未加入 free-proxy-scanner 的任何依赖**。

环境：linux/amd64、go 1.2x、cargo 1.96.0 / rustc 1.96.0、共享库
`librust_curl_impersonate_ffi.so`（16.25 MB）+ 静态库 `.a`（62.6 MB）。

---

## 1. 能构建、能跑通

```bash
cd /tmp/rci-probe
export RCI_LIB_DIR=/tmp/rci-probe/lib
export CGO_LDFLAGS="-L/tmp/rci-probe/lib -lrust_curl_impersonate_ffi -Wl,-rpath,/tmp/rci-probe/lib"
go build -o probe .        # rc=0
./probe
```

`LookupProfile("chrome150")` 返回：

```json
{"name":"chrome150","wire":"chrome150","family":"chrome","platform":"",
 "fidelity":null,"deviation":null,"http1_only":false,"has_http3":true,"source":""}
```

真实请求（不经代理）成功：

```
A 真实 https status: 200 ver: HTTP/2.0
B 不可达      get err: ... tcp connect error: Connection refused (os error 111) [kind=connection]
```

**结论：Go 绑定可用，且内置了分类错误（`[kind=connection]` / `[kind=timeout]` /
`[kind=proxy]`），这一点比标准库的错误更好分类。**

---

## 2. 指纹确实换了（实测 JA3 两份原始数据）

做法：本地起一个裸 TCP listener，只读第一个 TLS record（ClientHello 原始字节，
`0x16` 开头），按 JA3 标准字段顺序算字符串与 MD5。列表服务端不完成握手，
客户端各自超时/断开，**不影响采集**。

| 客户端 | JA3 字符串 | JA3 MD5 | ClientHello 字节数 |
|---|---|---|---|
| Go `crypto/tls` | `771,49195-49199-49196-49200-52393-52392-49161-49171-49162-49172-156-157-47-53-49170-10-4865-4866-4867,11-65281-23-18-5-10-13-43-51,29-23-24-25,0` | `9460af62ae0af667130bf0d36514f084` | **243** |
| RCI `chrome150` | `771,47802-4865-4866-4867-49195-49199-49196-49200-52393-52392-49171-49172-156-157-47-53,31354-65037-11-18-45-23-17613-43-65281-51-35-27-10-5-16-13-47802,2570-4588-29-23-24,0` | `61d54369f9e82ea2ac7b735f90ec6886` | **1797** |

差异是全面的：cipher 顺序、extension 集合与顺序（RCI 多了 GREASE `47802`/`31354`、
ECH `65037`、ALPS `17613`、ESNI `0x0010`、`0x0027` compressed_cert、`0x002D` PSK
等），supported_groups 也从 Go 的 x25519/secp256r1 换成了 Chrome 的
`2570-4588-29-23-24`。字节长度差 7 倍——Go 的 ClientHello 明显更"瘦"。

**结论：RCI 会把线上的 TLS 指纹换成目标浏览器的，这一点实测成立。**

---

## 3. 判定链所需选项全部可用

| 选项 | 实测结果 |
|---|---|
| `no_system_proxy: true` | 创建 + Close 正常 |
| `insecure: true` | 请求 `https://self-signed.badssl.com/` 返回 **200** |
| `proxy: "socks5://…"` | 本地代理 listener 收到来自 `127.0.0.1:38164` 的连接；因假代理不完成 SOCKS 握手，回报 `[kind=proxy]`（行为正确） |
| `proxy: "http://…"` + https 目标 | 本地代理收到 CONNECT，回 `403` 后客户端报 `tunnel error: unsuccessful [kind=proxy]`（行为正确） |
| `timeout_ms: 1500` | 不可达/slow 请求按时报 `[kind=timeout]` |

---

## 4. 实测缺陷：请求进行中 `Close()` 会让整个进程 SIGABRT

**复现**：先发一个会挂住的请求（本地 listener 收了 ClientHello 但永不回），
在请求还没结束时调 `client.Close()`：

```
RCI ClientHello 长度=1733 首字节=0x16
--> 请求仍在进行中，调用 Close

thread '<unnamed>' panicked at tokio-1.54.1/src/runtime/scheduler/current_thread/mod.rs:264:21:
Oh no! We never placed the Core back, this is a bug!
fatal runtime error: failed to initiate panic, error 5, aborting
SIGABRT: abort
```

**Go 侧表现**：`signal arrived during cgo execution`，整个 Go 进程终止
（`exit status 2`）。不是 Go panic 可以 recover 的那种——是 Rust 侧 abort，
cgo 边界救不回来。

**不影响的场景**（均已实测通过）：

- 创建后空闲再 Close；
- 请求已正常成功/正常失败后 Close；
- 超时错误返回后 Close（`timeout` 分支正常）。

**规避方式（已实测）**：**Client 单例、进程生命周期内不 Close**。扫描器本来就是
长驻进程、进程退出即回收，不需要显式 Close。实测单例 Client 并发 16 个请求
（8 个真实 `https://ident.me` + 8 个不可达地址，强制一半走超时/错误路径），
7.4 秒内全部返回，**成功 8、失败 8、无 panic**。

> 这条必须写进任何接入方案：**禁止在请求进行中关闭 Client**。宁可泄漏那个
> 句柄——进程退出时由内核回收，也不要触发 abort。

---

## 5. 与 scanner 现有机制的冲突（比缺陷更硬）

scanner 所有经代理的拨号都走 `shared/netdirect.DialContext`，目的是**绕开本机
clash TUN**——否则 clash 的 sniffer 会按目标域名代答，让「连不存在的 IP 也能转发
成功」，判据直接失效（`shared/netdirect` 包注释、`ip_dialer.go:160`、
`ip_verifier.go:133` 都写着这条）。

RCI 的代理拨号发生在库内部（`wreq`/BoringSSL 里），**没有注入自定义拨号器的入口**
（Go 绑定的 `Options` 只有 `proxy` / `proxy_auth` / `no_system_proxy` / `dns` /
`doh_url`，见 `go/rci.go:140-157`）。也就是说：一旦把判定请求交给 RCI，就失去了
`netdirect` 这层保护。

**结论：RCI 可以替代"经代理发 http 请求"，但不能替代 scanner 的判定拨号路径。**

---

## 6. 汇总

| 项 | 结论 | 证据 |
|---|---|---|
| Go 绑定可构建可调用 | ✅ | `go build` rc=0；`LookupProfile` / `Get` 真实 200 |
| 指纹真的会变 | ✅ | 两份 JA3，MD5 与 1797 vs 243 字节 |
| 判定所需选项（insecure/socks5/http proxy/timeout） | ✅ | 第 3 节逐项实测 |
| 请求中 Close | ❌ **进程 abort** | 第 4 节日志；规避：单例不 Close |
| 能否注入 `netdirect` 绕 TUN 拨号 | ❌ 无入口 | 第 5 节 |
| 对当前判定链有无收益 | ❌ 无 | 见 `scanner-request-layer-inventory.md` 第 2 节：目标全 `http://` |

---

## 复核命令

```bash
A=~/github/any-requests/any-requests-rust-curl-impersonate/dist/rust-curl-impersonate-ffi-0.6.0-x86_64-unknown-linux-gnu
ls -la $A/lib $A/go
# 建一个临时目录，把 $A/go $A/lib 复制进去，用 replace 指向 $A/go，然后：
export RCI_LIB_DIR=<tmp>/lib
export CGO_LDFLAGS="-L<tmp>/lib -lrust_curl_impersonate_ffi -Wl,-rpath,<tmp>/lib"
go build && ./probe           # JA3 对比见第 2 节
```
