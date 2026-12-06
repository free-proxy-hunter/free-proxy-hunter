# 代理池对外服务能力审查与加固（2026-11-25）

## 一、现状：能力比预期完整（实测可用）

### 两种消费模式都已跑通

**1) 提取型（拉取代理列表，自己去连）**

```
GET /api/v1/pool/extract?num=10&format=txt&country=CN
GET /api/v1/pool/list?format=json
GET /api/v1/pool/dynamic          # 每次返回单个
```
鉴权：`X-API-Key`。支持 txt / csv / json。

**2) 动态隧道型（把网关当 HTTP 代理用）**

```
curl -x 'http://<api-key>@host:53363' https://target
curl -x 'http://<api-key>@host:53363?pool=socks4-usable' https://target
curl -x 'http://<api-key>@host:53363?country=CN&protocol=http' ...
```
实测：`origin` 返回的是代理 IP 而非本机（199.116.114.11 / 68.71.240.210 / 72.195.34.59）。

### 条件池能力

`ProxyPool` 支持：
- 条件筛选：`protocol` / `countries` / `anonymity` / `min_speed` / `max_failures` / `fresh_hours`
- 三种成员模式：`condition`（纯条件）/ `manual`（只用手动成员）/ `hybrid`（并集）
- **源池嵌套**（最多 32 个、深度 16、有环检测）
- 进出池规则 `entry_rule` / `exit_rule`
- 按 `user_id` 隔离（网关解析 pool 名时校验归属）

现网已有 3 个池：`socks4-usable`、`http-usable`、`socks5-usable`。

### 网关细节

- 鉴权：`Proxy-Authorization: Basic` / `Authorization` / URL 用户信息 / `X-API-Key`
- 会话粘性：`?session=xxx` 在 session-time 内复用同一代理（实测 3 次同 IP）
- 换 IP：session 到期或显式换，会排除上一个 IP
- 轮询：按代理 ID keyset 游标，不受固定候选窗口限制
- 池缓存 10s，避免每请求查库

## 二、发现并修掉的四个硬缺口

### 缺口 1：`APIKey.RateLimit` 从未被校验（严重）

字段一直存在、建 key 时写入默认 1000，但**没有任何中间件读它**。
外部用户可以把 API 打到任意频率。

修复：新增 `middleware.APIKeyRateLimit`，按 key 做 1 分钟滑动窗口限流。
`rate_limit <= 0` 视为不限流；查库失败时保守放行（限流不能因 DB 抖动挡正常客户）。

**实测**（把 rate_limit 临时设为 3）：
```
200 200 200 429 429
```

### 缺口 2：提取没有 IP 冷却（严重）

`ProductType.ip_cooldown_seconds` 只在管理端 CRUD 读写，提取接口无视。
后果：同一批 IP 可被反复拉取，客户拿到的永远是同一群，"换 IP" 名存实亡。

修复：`pool_quota.go` 记录每个 API Key 最近派发的 IP，冷却期内不再派发。

**实测**（连续三次提取 10 条）：
```
三次结果互相重叠的 IP 数 = 0
```

### 缺口 3：单次提取上限写死 500

`parseNum(c.Query("num"), 10, 500)` 与客户等级无关，`max_ips_per_request`
形同虚设。

修复：上限改读 `ProductType.max_ips_per_request`。
**实测**（默认产品配额 10）：`?num=50` → 只返回 10 条。

### 缺口 4：配额与客户等级的关联是缺失的

`ProductType` 表有 4 条配置（default/high-frequency/stable/bulk），但
**没有任何字段把 User 关联到 ProductType**。当前用「取第一个启用的
ProductType 作为默认配额」兜底。

这是**待补的设计缺口**，见下节。

## 三、仍在的缺口（建议后续）

| 优先级 | 缺口 | 影响 |
|---|---|---|
| 高 | **User 没有 product_type 关联字段** | 无法按客户分级配额，当前所有 key 共用默认产品 |
| 中 | 限流/冷却状态在进程内存 | 多实例部署会失效，需要换 Redis |
| 中 | 网关不限制并发 | 单个客户可开大量并发把上游代理打满 |
| 低 | 提取无「黑名单/白名单 IP 段」 | 客户无法排除特定来源 |
| 低 | 池使用统计缺失 | 无法回答"这个池今天被提取了多少" |

## 四、验收命令

```bash
KEY=<api-key>
# 提取（配额与冷却生效）
curl -H "X-API-Key: $KEY" 'http://127.0.0.1:53361/api/v1/pool/extract?num=50&format=txt'
# 动态隧道（会话粘性）
for i in 1 2 3; do
  curl -x "http://$KEY@127.0.0.1:53363?session=abc" \
       -s 'http://44.209.237.184/anything/x' | jq .origin
done
# 按条件池
curl -x "http://$KEY@127.0.0.1:53363?pool=socks4-usable" -s https://target
```

## 五、代码位置

- `internal/pool/resolver.go`：条件解析、源池递归、环检测
- `internal/gateway/{gateway,selector,session}.go`：动态隧道、轮询、会话粘性
- `internal/handler/pool.go`：提取/列表/动态
- `internal/handler/pool_quota.go`：**新增** 配额与 IP 冷却
- `internal/middleware/ratelimit.go`：**新增** API Key 限流
