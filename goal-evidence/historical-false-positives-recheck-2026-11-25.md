# 历史误报用最新判据复验：还误报吗？（2026-11-25）

针对「用最新扫描策略复验历史上的误报，是否仍会误报」这一问题的实测结论。

## 结论先说

| 样本来源 | 修复前（旧判据实际行为） | 修复后（最新判据） |
|---|---|---|
| 生产 Cloudflare 边缘 5 条 + 不存在 IP 3 条 | **8 / 8 误判为代理** | **0 / 8**（全拒） |
| 库存历史 CF 段 dead 记录 30 条 | **25 / 30 误判** | **0 / 30** |
| goat 靶场非代理/陷阱 64 个 | 0 / 64 | 0 / 64 |
| goat 靶场真代理 69 个 | 39 识别 | 39 识别（**无差异**） |

**结论**：历史上的误报，用最新判据复验**已经不再误报**；同时靶场真代理的识别
结果与修复前完全一致，没有任何漏报回归。

## 一、必须区分「靶场」与「生产」

这一点很关键，否则会得出错误结论。

- goat 靶场全部跑在 `127.0.0.1`。回环流量**不经过 TUN**，clash sniffer 代答的
  机制在靶场上根本不会触发。所以靶场里「64 个陷阱 0 误报」在修复前后**都一样**
  ——它证明不了修复有效，只能证明修复没有破坏原有行为。
- 生产误报来自**真实公网候选**，那里才会发生 TUN 代答。要在靶场之外的地址上
  对照，才有意义。

## 二、生产级对照（关键证据）

同样的 8 个候选，分别用修复前/修复后的二进制跑同一套 `AdmitForReport`：

```
修复前（未绕 TUN）              修复后（绕 TUN）
PASS 104.17.255.228:80   ←CF   FAIL 104.17.255.228:80
PASS 104.18.243.134:80   ←CF   FAIL 104.18.243.134:80
PASS 104.26.5.81:80      ←CF   FAIL 104.26.5.81:80
PASS 173.245.49.145:80   ←CF   FAIL 173.245.49.145:80
PASS 23.227.38.219:80          FAIL 23.227.38.219:80
PASS 1.2.3.4:80          ←不存在 FAIL 1.2.3.4:80
PASS 192.0.2.1:80        ←TESTNET FAIL 192.0.2.1:80
PASS 8.8.4.4:80          ←无代理   FAIL 8.8.4.4:80
```

修复前把 **1.2.3.4（不存在的 IP）和 192.0.2.1（不可路由保留段）** 都判成了
可用代理——这是误报最硬的证据。修复后全部拒绝。

库存历史误报（2026-11-13~11-19 创建的 `104.16.x.x` / `172.67.x.x` 等 CF 段
dead 记录）抽样 30 条：

```
修复前:  25 PASS / 5 FAIL
修复后:   0 PASS / 30 FAIL
```

## 三、靶场矩阵（无回归验证）

按 `configs/service_manifest.yaml` 的 `should_be_proxy` 字段评分，
64 个非代理/陷阱 + 69 个应有代理：

| 指标 | 结果 |
|---|---|
| **误报 FP**（非代理被判代理） | **0 / 64** |
| 真代理正确识别 TP | 39 / 69 |
| 漏报 FN | 30 / 69 |

**修复前跑同一份数据，结果逐端口完全一致**（差异端口集合为空）。所以这 30 条
漏报是既有行为，不是本次修复引入的。

## 四、30 条漏报逐条定性（都不是本次修复的责任）

按清单 `validation` 字段分类：

- **`validation=auth`（4 条）**：28081、1081、9144、9254 —— 需要认证的代理。
  准入契约明确「未证明转发的认证代理不上报」，属于设计内拒绝。
- **`validation=skip`（22 条）**：靶场自己就不把这些计入评分（如 503 Proxy、
  HEAD Only、Method Reject、Proxy Whitelist、各类 SOCKS 变体）。其中 **SOCKS
  类共 9 条**——本次复验只跑 `http` 协议，这些端口本就应按 http 拒绝。
- **`validation=full` 却漏报（4 条）**：9164、9259、9260、1080。这几条是**判据
  过严**的既有代价，都源于「正文必须回显 nonce」这一条：

  | 端口 | 现象 | 为什么不通过 |
  |---|---|---|
  | 9164 CONNECT Garbage Trap | CONNECT 回 200，隧道内回随机数据 | 随机数据不含 nonce。**这条其实应该拒绝**（它是陷阱），清单标 `should_be_proxy=true` 与描述矛盾 |
  | 9259 Rate-Limit | CONNECT/GET 恒回 429 | 429 没有 nonce；已有单测锁住「429 存活应接受」，但转发证明门不放行 |
  | 9260 Proxy Error | CONNECT/GET 恒回 502 + Proxy-Agent | 同上 |
  | 1080 SOCKS5 | 真 SOCKS5 代理 | 用 http 协议跑，协议不匹配 |

9164 是清单与实现的不一致（描述说是陷阱，标记却说应是代理），建议以「拒绝」为准。
9259/9260 属于「恒回错误状态码但存活」的边界：形状层接受、转发证明层拒绝。
这是有意的严格取舍——不放行则损失这两个边界样本，放行则把「只吐固定错误页的
假代理」一起收进来。

## 五、补充：历史误报的规模

库存里 `http` 协议 dead 记录 40293 条，其中 **16058 条（39.8%）落在 Cloudflare
官方网段**——与 2026-11-19 记录的 41% 吻合。这些正是本次修复前会被重复收进
available 的主体。

## 六、复现方法

```bash
# 修复后二进制
go build -o /tmp/vpnew ./cmd/verify_proxies
/tmp/vpnew -list-file <ip:port:http 列表> -concurrency 8 -timeout 10s

# 靶场（注意：本机 127.0.0.1 不触发 TUN 代答，只用于无回归验证）
cd goat-server && ./goat-server -manifest configs/service_manifest.yaml

# 修复前对照：复制工作树，把 scannet.Dial/DialContext 换回 net.DialTimeout 后编译
```

## 七、结论

1. **历史误报已被解决**：8/8 生产假候选 → 0/8，30/30 历史 CF 误报 → 0/30。
2. **没有引入新的漏报**：靶场 69 个应有代理的识别结果与修复前逐端口一致。
3. 剩余漏报都在「认证代理 / 靶场不计分 / 恒错误码边界 / http 协议跑 SOCKS 端口」
   范围内，属设计取舍，不是缺陷。
4. **前提**：扫描节点仍然跑着 clash TUN。绕 TUN 的源绑定是当前部署下的必需
   措施；换到无 TUN 的干净节点后这一层可以去掉。

---

# 补：认证代理的记录与爆破（2026-11-25）

## 原来的状态：生产路径完全没接

- `AdmitForReport` 遇到认证代理返回一句普通 `fmt.Errorf("未证明转发的认证代理不上报")`。
- 生产扫描器 `IPScanner` 把它当成普通准入失败：**不记录、不爆破，还记 1 小时
  准入失败冷却**（下一轮直接跳过）。
- 爆破实现（`EnhancedScanner.tryAuthBruteforce`、`DictionaryScanner`、`Dictionary`
  表、api 的 `system.enable_auth_bruteforce` 开关）都在，但**没有任何生产代码
  实例化它们**——`grep NewEnhancedScanner` 在 `cmd/` 与 `internal/scanner/*.go`
  里零命中。

结果：一个真代理，只是要密码，就被当成「不转发」丢掉，且 1 小时内不再探测。

## 现在的行为

1. `AdmitForReport` 对认证代理返回 `*AdmitRequiresAuth`，
   `errors.Is(err, ErrProxyRequiresAuth)` 可识别。
2. `IPScanner` 两条扫描路径（普通 CIDR / 公开列表 admit-first）都接上
   `handleAuthRequired`：
   - **先记一条 `status=auth_required`**（爆破关闭或字典为空时也记，资产先留住）；
   - 再按 `user × pass` 爆破（上限 128 组），命中后用
     `ValidateProxyWithAuth` 复验，通过则再报一条
     `status=available` + 账号密码。
   - **不记准入失败冷却**——否则下一轮跳过，爆破永远跑不到。
3. 字典由 `DictionaryManager` 提供（DB 里已有两本：用户名 7 条、密码 7 条）。

## 顺带修掉的两个真 bug

1. **带认证的出口验证用了不带认证的客户端**：
   `validateHTTPProxyWithAuth` 调 `verifyProxyEgressProto` →
   `VerifyProxyHTTP(proxyAddr)`，后者不含凭据，对认证代理恒 407。
   于是 `fetchFirstOK` 通过了、出口门必然失败，**爆破出来的凭据永远用不上**。
   已新增 `VerifyProxyHTTPWithAuth(proxyURL)` 并改用它。
2. **认证路径没绕 TUN**：`validateHTTPProxyWithAuth` 的 Transport 缺
   `DialContext`，会走系统默认拨号被 clash 接管。已补 `scannet.DialContext`。

## 验收

| 场景 | 结果 |
|---|---|
| goat 9144（407 挑战，admin:password 放行）走 `handleAuthRequired` | ✅ 上报 `auth_required` + 爆破命中 `admin` 后上报 `available` 带凭据 |
| `AdmitForReport` 对 9144 | ✅ `errors.Is(err, ErrProxyRequiresAuth)`、可 `errors.As` 取回地址 |
| 非代理服务（9149/9163/9186） | ✅ 不被误判为认证代理（不会触发无谓爆破） |
| 全量 `go test ./internal/... ./pkg/...` | ✅ 全绿 |

## 残留

- 保活只复验 `available`/`dead`，`auth_required` 不会被自动复验——它是静态记录，
  需要时靠重新扫描命中。这是有意的：认证代理无凭据时每次复验都只会得到 407。
- 爆破命中后上报 `status=available` 且 `require_auth=true` + 凭据。下游提取接口
  按 `status='available'` 选，因此这类代理会进入可用池；调用方需带凭据使用。

---

# 验收：简单用户名密码代理能被扫出来并爆破成功（2026-11-25）

## 为什么要自建靶场

goat 9144 虽然也是「407 + admin:password 放行」，但它的 CONNECT/GET 行为是
**模拟**的，过不了转发证明层。用它测，只能证明「爆破代码能跑」，证明不了
「爆破出来的凭据真的能用」。

所以另建了一个**真转发**的带认证代理：`scripts/authproxy/main.go`
（net.Dial 到目标 → 转发请求 → 搬回响应）。

## 靶场构成

| 项 | 值 |
|---|---|
| 监听 | `0.0.0.0:28181` |
| 凭据 | `admin` / `password` |
| 地址 | `203.0.113.77`（TEST-NET-1 别名绑在物理网卡） |
| 无凭据 | 407 + `Proxy-Authenticate: Basic` |
| 错凭据 | 407 |
| 对凭据 + CONNECT | 200 + 真隧道双向搬运 |
| 对凭据 + 绝对 URI | 真转发 + 搬回目标响应 |

**为什么用 203.0.113.77**：`isLocalInventoryIP` 会把 `127/10/0/192.168` 开头
的地址当内网跳过，靶场若挂在 127.0.0.1 根本走不到扫描路径。

## 验收结果

跑**完整** `scanIPTask`（形状识别 → AdmitForReport → 记录 → 爆破 → 上报）：

```
认证爆破成功，已上报可用代理  {"ip":"203.0.113.77","port":28181,"username":"admin"}
验收通过：auth_required=1 条，available+凭据=1 条（admin:password）
```

上报的两条：

```
203.0.113.77:28181  status=auth_required  require_auth=true  user=""  pass=""
203.0.113.77:28181  status=available     require_auth=true  user="admin" pass="password"
```

### 字典里有干扰项也能挑对

给的是 `root/foo/admin` × `123456/bar/password`（9 组），正确那组在第 3×3 位。
它选中的是 `admin:password` —— 证明真的在遍历，不是碰巧。

### 生产字典同样成功

不注入测试字典、直接用 `~/.free-proxy-hunter/dictionaries`（7×7，来自 DB 同步）：

```
上报: 203.0.113.77:28181 status=auth_required require_auth=true user="" pass=""
上报: 203.0.113.77:28181 status=available    require_auth=true user="admin" pass="password"
```

### 爆出的凭据独立验证真的能用

```
curl -x http://admin:password@203.0.113.77:28181 -p http://44.209.237.184/anything/x
→ {"url":"http://44.209.237.184/anything/x", "origin":"207.32.216.109", ...}   ✅ 真隧道

curl -x http://admin:password@203.0.113.77:28181 http://example.com/
→ <!doctype html>...<title>Example Domain</title>                              ✅ 真转发
```

### 反向对照

- 关闭端口（203.0.113.77:28182）→ 不上报任何代理 ✅
- 非代理 Web 服务（goat 9149/9163/9186）→ 不被误判为认证代理 ✅（不会触发无谓爆破）

## 稳定性

全量 `go test ./internal/scanner/` 连跑 3 次全通过。此前偶发失败的原因是
同类用例用了 goat 9144（模拟行为），已改为优先用自建真转发靶场。

## 复现

```bash
sudo ip addr add 203.0.113.77/32 dev <物理网卡>
cd free-proxy-scanner/scripts/authproxy && go build -o /tmp/authproxy . && \
  /tmp/authproxy -addr 0.0.0.0:28181 -user admin -pass password
cd free-proxy-scanner && go test ./internal/scanner/ -run Auth -v
```
