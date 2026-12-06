# 对客代理池迭代：真实派发修复 + 池概况端点（2026-12-01）

本轮目标：继续迭代「能对客的代理池」——让派发真正能用，并补齐对客需要的
概览信息。结论：**修掉一个让整个动态隧道服务形同虚设的隐藏缺陷**，并新增
客户自助查询端点；两个入口（HTTP/HTTPS + SOCKS5）实测 200 且真正换 IP。

## 一、最关键修复：网关拨号没绕 TUN

### 症状
`GET /pool/extract` 返回的代理列表看着全是 200（`pool/stats` 报 503 条
available），但**经网关转发的请求 100% 失败**（`code=000`），日志里
全是 `SOCKS4 响应失败: EOF` / `SOCKS5 greeting 响应失败: EOF`。

### 根因
本机跑着 clash TUN：`ip rule` 把 `not from all iif lo` 的流量推进表 2022
（`dev Meta`）。所以进程 `connect(任意公网 IP:4145)` 时内核并不把 SYN 发到
那个代理，而是送进 TUN、由 clash 接管——它按 HTTP 语义回应，SOCKS 握手
自然 `EOF`。

- **复验侧（proxytest）早就绕了 TUN**：用 `netdirect` 绑定物理网卡源地址，
  所以库里的 `state=available` 是**真的**。
- **转发侧（upstream）没绕**：`dialTCP` 用裸 `net.Dial`，于是「库里活、
  派发必败」。两边判据不一致 = 整个动态隧道入口形同虚设。

### 修复
`internal/upstream/upstream.go` 的 `dialTCP` 改走 `netdirect.DialContext`；
`internal/upstream/forward.go` 的 `Forwarder` 默认拨号同样走 netdirect。
（`upstream` 包已经在扫描侧用过 netdirect 的兄弟实现，加 import 即可。）

### 实测
修复前：CONNECT 5/5 `code=000`；修复后同一批请求：
```
CONNECT  https://ipinfo.io/ip : 5/5 200, 出口 199.116.114.11（固定代理）
SOCKS5   (https, -k)          : 5/5 200, 出口 72.195.114.169 / 199.116.114.11 / ...
SOCKS5   (http 明文)          : 3/3 200, 出口 68.71.240.210 / 72.195.34.59 / ...
HTTP 正向 http://ip.sb        : 3/3 200, 出口 199.116.114.11
```
> 注：`curl --socks5` 默认要验证证书，对 HTTPS 目标必须带 `-k`（免费代理
> 不改写证书链，报 `self-signed certificate` 是正常现象）。

## 二、动态池真的换 IP（删除固定代理后）

固定代理优先派发会**遮蔽**动态池效果（客户托管单一 IP 时永远出口相同）。
临时删除后测动态池：
```
8 次 → 68.71.240.210 / 72.195.34.59 / 72.195.114.169 / 98.170.57.241 /
        142.54.237.34 / 199.116.112.3 / 184.178.172.26 / 174.64.199.79
```
8 次 8 个不同出口，「每次换 IP」属实。恢复固定代理后 5/5 回到 199.116.114.11
（优先派发生效）。

## 三、新增：`GET /api/v1/pool/stats`（客户自助概况）

此前客户只能「调一次试试」才知道池里有什么、额度多少、余额剩多少。
新端点一次给全，且**遵循与 `/extract` 完全相同的过滤条件**（看到的即取到的）：

```json
{
  "pool":    {"available": 503, "fresh_1h": 37,
              "by_protocol": [...], "by_country": [...], "by_anonymity": [...]},
  "quota":   {"max_ips_per_request": 10, "ip_cooldown_seconds": 350,
              "price_per_ip": 1, "price_per_request": 1, "credit_limit": 0},
  "key":     {"id": 2, "name": "pool-service", "rate_limit": 1000, "expires_at": null},
  "account": {"balance": 771, "monthly_usage": [...]}
}
```

支持 `?country=cn` / `?protocol=socks5` / `?country=us&anonymity=elite` 等
组合，实测 4 种条件返回数一致且符合预期。

## 四、顺手修的三处一致性问题

1. **国家码大小写**：`SplitCSV` 把所有 CSV 转小写，但 GeoIP 写入的 country
   是 ISO 大写（US/HK/CN）。MySQL 默认 ci 排序下侥幸能匹配，但这是隐藏
   脆弱性（换区分大小写的库 / sqlite 测试就失效）。新增 `SplitCodes`
   统一转大写，`country` 条件改用它。
2. **档位解析分叉**：`lookupExtractQuota` 无视 `users.product_type_id`
   直接取第一个启用档位，`billingContext` 却按用户取——同一请求里「配额」
   与「单价」可能来自不同档位。统一成 `resolveProduct` 单一关系链。
3. **测试假绿**：`TestHeartbeatHandler_Success` 用 sqlite `:memory:` 但没限
   连接数，读写在不同的内存库 → 补 `SetMaxOpenConns(1)`。

## 五、门禁与验证

```
./scripts/check.sh              ✅ 门禁通过
arch-check --strict             ✅ 0 违规
go test ./...                   ✅ 19 包全绿
```

新增单测：
- `internal/gateway/dispatch_probe_test.go` — 已验证池取用/过期/隔离/额度 7 例
- `internal/handler/pool/pool_quota_test.go` — 档位优先级 3 例
- `internal/handler/pool/pool_stats_test.go` — 概况端点 2 例

## 六、先探测再派发（已启用，`gateway.probe_first: true`）

在 TUN 修复打通转发之后进一步收敛成功率：派发前用「绑源拨号 → 协议握手 →
经上游取回显」真实探测，命中验证池直接派发，枯竭时后台批量补货（低水位 6、
补货并发 4、冷却 20s），未验证候选有放行上限（20）。

**前后对比（动态池，临时移除固定代理）**：

| 入口 | 修复前 | 仅修 TUN | 修 TUN + 探测 |
|---|---|---|---|
| HTTP 正向 `http://ip.sb` | 0/10 | 8/8 但平均慢 | **10/10，0.66~1.26s** |
| SOCKS5 `https://ipinfo.io/ip` | 0/10 | 5/5 | **10/10，1.2~2.6s** |

库存抽样实测（40 条随机 available，绑源 IPv4 探测）：30/40 = 75% 真能用，
其中 http 17/27、socks4 6/6、socks5 7/7 —— 复验判据准确，池是真池。

## 七、遗留

- 免费代理长尾抖动仍存在（抽样 75%），探测启用后网关成功率高但长尾在
  失败重试里会被 amortize 掉，客户端感知稳定。
- 扫描器复验节奏可以再快一些（当前 prober 15min/80 条，库存 503 条 1 小时
  内全覆盖一遍是够的）。
