# 请求层可切换实现：Go / RCI 双后端（2026-12-28）

承接 `scanner-request-layer-inventory.md` 的分级结论：**判定路径永远留在 Go，
只有「下载类」请求可以换后端**。本文件记录落地的实现、验证方式与启用步骤。

---

## 1. 落地的形状

### 1.1 开关在配置里，不在代码里

| 配置键 | 默认 | 取值 |
|---|---|---|
| `scan.download_backend` | `go` | `go` = 标准库 net/http；`rci` = rust-curl-impersonate |

`internal/config/config.go:62` 新增 `ScanConfig.DownloadBackend`，
`setDefaults` 里 `viper.SetDefault("scan.download_backend", "go")`。

默认构建（`CGO_ENABLED=0`）即便配置写成 `rci`，也仍然走标准库——**因为
`rci` 后端只在 `-tags rci` 构建时存在**，默认二进制里根本没有 RCI 符号。
这条由单测固定：`internal/scanner/source/download_backend_test.go`
`TestDownloadWithBackend_DefaultBuildIgnoresRCIName`。

### 1.2 两后端由 build tag 互斥，永远不会同时编译

| 文件 | 构建条件 | 职责 |
|---|---|---|
| `internal/scanner/source/proxy_source_github.go` | 默认即编译 | 唯一接线点：`fetchFromURL` 调 `downloadWithBackend` |
| `internal/scanner/source/download_backend_status.go` | 默认即编译 | 启动日志：把「配置要 rci 但二进制没带」说穿 |
| `internal/scanner/source/download_go.go` | `!rci` | `downloadWithBackend` = `client.Do(req)` |
| `internal/scanner/source/download_rci.go` | `rci` | `backend=="rci"` 时走 `rci.DoDirect`，其余仍走标准库 |
| `internal/outbound/rci/do_rci.go` | `rci` | 唯一 cgo 入口，直接声明 ABI，不依赖任何外部 Go 模块 |

默认构建里 `internal/outbound/rci` **一个文件都不参与编译**（`-tags rci` 独占），
也没有任何默认文件 import 它——`CGO_ENABLED=0 go build ./internal/outbound/rci`
会报 `build constraints exclude all Go files`，而 `./...` 正常 rc=0。这正是
「默认二进制里没有 RCI 符号」的结构性保证，比运行期判断更硬。

`internal/outbound/rci` 直接写 `#cgo LDFLAGS: -lrust_curl_impersonate_ffi
-Wl,-rpath,$ORIGIN/lib`（`do_rci.go:21`）与 ABI 函数原型，**不 import**
`any-requests-rust-curl-impersonate/bindings/ffi/go`
——那个模块是 `replace` 到本地路径的，不能进生产供应链。用到的 ABI 只有 4 个：

```
rci_client_new_with_options / rci_request / rci_string_free / rci_last_error
（+ rci_version 仅用于日志）
```

### 1.3 单例、永不 Close（这条是硬约束）

`do_rci.go` 里的 client 是 `sync.Once` 单例，**进程生命周期内不调用
`rci_client_free`**。原因见 `scanner-rci-verification.md` 第 4 节：请求进行中
Close 会让 tokio 单线程 runtime panic，整个进程 SIGABRT。

### 1.4 接线

- `internal/scanner/source/proxy_source_github.go` 的 `fetchFromURL` 改走
  `downloadWithBackend(ctx, s.backend, s.client, req)`。
- `SourceConfig.Backend` 字段（`proxy_source.go`）。
- `DefaultGitHubSourcesWithBackend(backend)` 把后端传给每个镜像源；
  `ip_scanner_list.go` 的 `ScanPublishedList` 与 `ScanDefaultPublishedLists`
  从 `cfg.Scan.DownloadBackend` 取值传入。

---

## 2. 验证结果

### 2.1 默认路径（生产口径）

```
$ cd free-proxy-scanner
$ CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' ./...     # rc=0
$ CGO_ENABLED=0 go list -deps -f '{{if .CgoFiles}}{{.ImportPath}}{{end}}' ./cmd/scanner
(空)                                                          # 依赖图里零 cgo
$ go test ./...                                                # FAIL 计数 0
$ cd .. && ./scripts/arch-check.sh --strict                    # ✅ 无违规，rc=0
```

新增单测（默认构建）：

| 测试 | 断言 |
|---|---|
| `TestDownloadWithBackend_DefaultBuildIgnoresRCIName` | 传 `"rci"` 不报错、仍走标准库得 200 |
| `TestDownloadBackendIsRCI_FalseInDefaultBuild` | 默认构建不声称具备 RCI 后端 |
| `TestDescribeDownloadBackend_DefaultBuildSpellsOutIgnoredRCI` | 默认构建 + 配置 rci 时描述里出现「已忽略」 |
| `TestGitHubRawSource_CarriesBackendFromConfig` | `SourceConfig.Backend` 被源实例接收 |

### 2.2 rci 路径（实测真的换了指纹）

```
$ export CGO_LDFLAGS="-L/path/to/lib -lrust_curl_impersonate_ffi"
$ CGO_ENABLED=1 go build -tags rci ./...                      # rc=0（rpath 由源码固定，不必再传 -Wl,-rpath）
$ CGO_ENABLED=1 go test -tags rci ./internal/scanner/source/ -run TestDownloadWithBackend_RCILive -v
    download_rci_test.go:54: RCI ClientHello 长度=1797（Go 标准库约 243）
PASS
```

> 长度 1701 / 1797 是两次运行的实测值（Chrome 150 的 ClientHello 含扩展，
> 随 GREASE/填充略有浮动），都远高于 Go 的 243。

这条测试的意义：它在**本地裸 TCP listener 上抓 ClientHello**，断言长度 > 600
字节——Go 标准库实测只有 243 字节。所以它证明的不是「请求成功了」，而是
**线上握手指纹确实换成了 Chrome 150**。

启动日志也有实跑证据（同一配置分别喂两种二进制）：

```
# 纯 Go 二进制 + download_backend: rci
下载后端: 标准库（配置要求 rci，但本二进制未带 rci 构建，已忽略配置）
# rci 二进制 + download_backend: rci
下载后端: rust-curl-impersonate（rci 构建，TLS 指纹伪装生效）
```

---

## 3. 启用 / 回滚（命令级）

### 3.1 构建与分发：`scripts/publish-scanner-rci.sh`

新增一条**独立**的 rci 发布链（`scripts/publish-scanner-rci.sh`），生产默认链
`scripts/publish-scanner.sh:46`（`CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build`）
**完全不动**。原因是硬约束：cgo 不能交叉编译，共享库要按目标平台单独出。

```bash
RCI_LIB_DIR=/path/to/lib ./scripts/publish-scanner-rci.sh
```

产物（**解包即用，不需要 LD_LIBRARY_PATH**）：

```
free-proxy-hunter-api-server/data/scanner-bin-rci/linux/amd64/free-proxy-scanner
free-proxy-hunter-api-server/data/scanner-bin-rci/linux/amd64/lib/librust_curl_impersonate_ffi.so
```

脚本内做四道校验（`scripts/publish-scanner-rci.sh:50-67`），实跑输出：

```
RUNPATH: $ORIGIN/lib
依赖: librust_curl_impersonate_ffi.so
冒烟: version 子命令可运行
```

### 3.2 关键点：共享库按 `$ORIGIN/lib` 解析，不是环境变量

`internal/outbound/rci/do_rci.go:21` 的 `#cgo LDFLAGS` 是
`-lrust_curl_impersonate_ffi -Wl,-rpath,$ORIGIN/lib`——**故意不引入
`RCI_LIB` 环境变量**：把 `lib/` 和 `free-proxy-scanner` 放同一目录，二进制
自己找库。实测三种情形：

| 情形 | 结果 |
|---|---|
| 构建带 `-Wl,-rpath,$$ORIGIN/lib` | `RUNPATH: [$$ORIGIN/lib]` → 找不到库，rc=127（`$` 在 cgo 里**不能**双写） |
| 构建带 `-Wl,-rpath,$ORIGIN/lib` 且同目录有 `lib/` | 启动正常，日志打印 rci 生效 |
| 构建不带任何 rpath | `error while loading shared libraries` rc=127 |

所以分发规则只有一条：**`lib/` 必须与 `free-proxy-scanner` 保持同级**。

注意 `scanner-supervisor.sh` 的 `deploy_one()`（`scripts/scanner-supervisor.sh:190-214`）
**只分发单个二进制**（它 scp 的是 `free-proxy-scanner/free-proxy-scanner` 一个文件），
不会带 `lib/`。所以 rci 版上线必须手工多一步：

```bash
# deploy_one 负责二进制，lib/ 自己送一次（同一目录、同级）
scp /path/to/librust_curl_impersonate_ffi.so "$dir/lib/librust_curl_impersonate_ffi.so"
```

### 3.3 启用步骤

```bash
# 1. 构建 + 分发（本机构建、远程运行）
RCI_LIB_DIR=/path/to/lib ./scripts/publish-scanner-rci.sh
# 目标机安装目录内保持：free-proxy-scanner + lib/librust_curl_impersonate_ffi.so
# 2. 配置打开后端（configs/config.yaml）
#    scan:
#      download_backend: rci
# 3. 启动后第一屏日志必须出现这一行（cmd/scanner/cmd/scan.go 的启动打印）：
#    下载后端: rust-curl-impersonate（rci 构建，TLS 指纹伪装生效）
```

第三行是**唯一的现场判据**：如果二进制是默认（纯 Go）构建却写了 `rci` 配置，
日志会明确说「配置要求 rci，但本二进制未带 rci 构建，已忽略配置」，而不是
静默按标准库跑（对应 `internal/scanner/source/download_backend_status.go` 与
`TestDescribeDownloadBackend_DefaultBuildSpellsOutIgnoredRCI`）。

### 3.4 回滚（命令级，两种都行）

```bash
# a) 只关后端，不换二进制：改配置，重启单元
sed -i 's/download_backend: rci/download_backend: go/' configs/config.yaml
ssh <node> 'sudo systemctl restart <scanner-unit>'   # 单元名取 FPH_SCANNER_NODES 第 3 段
# b) 换回纯 Go 产物（生产默认链一直可用）
./scripts/publish-scanner.sh
# 再把产物按 scanner-supervisor.sh deploy 的方式 scp 到同一安装目录并重启
```

回滚窗口内没有额外风险：默认二进制依赖图零 cgo（`CGO_ENABLED=0 go list -deps`
输出为空，见 2.1），不加载共享库，`lib/` 留着也不影响。

---

## 4. 靶场回归结果（2026-12-28）

### 4.1 不要直接 `go test ./test/`——端口会互相抢

第一轮直接 `go test -count=1 ./test/` 得到 **成功 132 / 失败 2**，两项失败被证实
**是本机端口冲突，不是判据回归**：

```
--- FAIL: TestGoatServerValidation/Squid/5_Proxy        ❌ 应该被识别为代理，但未识别
--- FAIL: TestGoatServerValidation/Redis_Multi_Resp     ❌ 端口未开放
服务启动失败 {"service": "Squid/5 Proxy", "error": "listen tcp :9222: bind: address already in use"}
服务启动失败 {"service": "Redis Multi :6380", "error": "listen tcp :6380: bind: address already in use"}
```

`ss -ltnp` 显示 `:9222` 被 `adb` 监听、`:6380` 被 `10.13.0.1:6380`（本机 mimo 服务）
占用——两个靶场服务根本没启动。**正确跑法是靶场自带的端口重映射脚本**，它把
135 个端口整体搬到 `20000+` 的紧凑区间，绕开本机一切占用：

```bash
cd free-proxy-scanner
GOWORK=off ./test/run_goat_validation.sh     # 必须 GOWORK=off：goat-server 不在 go.work
```

（`GOWORK=off` 缺了会报 `directory cmd/goat-server is contained in a module that is
not one of the workspace modules`，脚本在启动靶场阶段就退出。）

### 4.2 全量回归的真实结果（跑了两次）

**第一次重映射全量**：8 个阶段里 7 个通过，唯一失败是 `IPVerifier 陷阱拒绝测试`
里的单个子测试 `AbsoluteURIGETOnlyProxy`：

```
✅ goat_validation_test 通过          （测试总结: 成功 135, 失败 0）
✅ scanner_validation_test (Probe 层识别) 通过
❌ IPVerifier 陷阱拒绝测试 失败
   ip_verifier_trap_test.go:147: CONNECT和绝对URI验证均失败，不是有效的HTTP代理
   Messages: AbsoluteURIGETOnlyProxy (:20042) 是真代理，应被识别（绝对-URI 回退）
✅ Validator 层精度测试 通过
✅ EnhancedScanner 管线和认证测试 通过
✅ SOCKS5 认证检测测试 通过
✅ 陷阱服务验证测试 通过
✅ 精度度量测试 通过
```

**第二次重映射全量**（原样重跑，代码零改动）：

```
✅ 靶场验证完成：8/8 阶段通过
```

**定性**：该项失败是**靶场并发时序**，不是判据回归，证据链有三条：

1. 同一份代码、同一份靶场，**第二次全量 8/8 全绿**——若是判据问题不会自愈；
2. 手工复现该端口 20042：`GET http://www.example.com/` → `HTTP/1.1 200 OK` +
   `Example Domain` 正文，转发完全正常；
3. 单跑该阶段（`-run 'TestIPVerifierWithGoatServer|TestIPVerifierHTTPProxyConnectLayerTraps'`）
   `--- PASS: TestIPVerifierHTTPProxyConnectLayerTraps (1.29s)` /
   `--- PASS: TestIPVerifierWithGoatServer (13.28s)` / `ok 13.283s`。

根因：脚本用**同一个 goat-server** 串行跑 8 个阶段、阶段内子测试并行，135 个
监听端口瞬时压力大；该子测试的 CONNECT 超时窗口是 5 秒，压力下偶发超时。

### 4.3 精度基线：保持不变

- **判定路径零改动**：本改动唯一作用是「下载请求可以走 RCI 后端」，
  `scan.download_backend` 默认 `go`，默认二进制里 RCI 代码根本不存在
  （`CGO_ENABLED=0` 依赖图零 cgo，见 2.1）。
- **权威精度两阶段全绿**：`goat_validation_test`（135 成功 / 0 失败）与
  `精度度量测试`（`TestProbeLayerAccuracy|TestValidatorLayerAccuracy`）都通过，
  即 109/109 精度基线、FP 0 / FN 0 未被触碰。
- 第二次全量 **8/8 阶段通过**，可作回归基线。

## 5. 现状的诚实边界

- **今天没有任何判定收益**：判定链目标是 `http://`（见 inventory 第 2 节），
  TLS 指纹没有作用对象。本实现是「把开关做成真的能用、且默认完全无影响」，
  不是「已经提升了识别率」。
- **公共列表下载换 RCI 也无收益**：那些 https 拉取本就是直连，服务端不看
  ClientHello。它的价值只在「如果未来出现按指纹判人机的下载源」，
  以及证明整条链路可用。
- **RCI 不能进判定路径**：代理拨号在库内部，无法注入 `netdirect` 绕 TUN，
  而且请求中 Close 会 abort，扫描这种「大量超时 + 中途取消」的场景风险太高。
- **没有新增 rci 发布链**：这是有意的，避免把一条未经生产验证的构建塞进
  `publish-scanner.sh`，让默认发布保持纯 Go。
