# 动态隧道网关：面向爬虫服务的加固（2026-11-25）

## 现状验证：核心能力可用

用真实爬虫场景实测（非推断）：

```
curl -x 'http://<api-key>@127.0.0.1:53363' https://httpbin.org/ip
→ {"origin": "199.116.112.3"}        ← 代理出口，HTTPS CONNECT 隧道正常
```

**注意**：本机测 HTTPS 会报 `self-signed certificate in certificate chain`，
那是本机 clash TUN 的 MITM，不是网关问题——加 `-k` 即可验证网关本身正常。

## 修复的核心缺口：单个死代理拖垮整个请求

爬虫场景最致命的不是慢，而是**一次失败就要重跑整条采集链路**。
池里实测可用率只有 50%~75%，意味着不加处理时 1/4~1/2 的请求会直接 502。

### 实现

1. **`pickHealthy` 选代理时试连**（`gateway.retry.go`）
   - 最多试 `maxRetryAttempts=3` 个上游代理，拨通才算数
   - 可用率 50% 时，3 次尝试成功率 87.5%（1-0.5³）
   - 每次排除刚失败的那个 IP

2. **转发失败自动换代理重试**
   - `handleConnect` / `handleForwardOnce` 改成**返回 error** 而不是直接写 502
   - 关键约束：只在**还没向客户端写出任何字节**时重试；
     CONNECT 一旦 hijack 就不能重试（连接已接管）
   - 重试不重复计费：计费在首次转发前扣，重试发生在同一请求内

3. **失败反馈到池**
   - 失败 → `consecutive_failures + 1`（同 IP 一分钟内只记一次，避免放大）
   - 成功 → 清零
   - **不改 status**：摘除代理是保活作业的职责，网关一次抖动就摘太激进

### 实测效果

```
连续 10 次 HTTPS 请求（真实代理池）
→ 成功 10 / 失败 0                                （之前会看到大量 502）
→ 扣费 14 次 / 14 个请求（重试不重复计费）        ✅
```

## 新增：爬虫上线自检端点

**问题**：HTTPS 流量在隧道内，客户端看不到网关加的 `X-Proxy-IP` 响应头，
无法自证「出口 IP 是什么、余额够不够、鉴权对不对」。

**方案**：访问 `http://proxy.self/`（明文 HTTP）直接返回诊断信息。

```
curl -x 'http://<api-key>@127.0.0.1:53363' http://proxy.self/
→ {"ok":true,"balance":89,"proxy_ip":"199.116.114.11","proxy_port":4145,
   "proxy_protocol":"socks5","proxy_country":"US","available":true,
   "hint":"用法：curl -x 'http://<api-key>@host:port' https://target"}
```

带条件池同样生效：`?pool=socks4-usable` → `proxy_protocol=socks4`。

一个端点解决三件事：**鉴权通不通、余额够不够、出口是哪个 IP**。

## 完整能力清单（爬虫服务视角）

| 能力 | 状态 |
|---|---|
| HTTP 转发（绝对 URI） | ✅ |
| HTTPS CONNECT 隧道 | ✅ |
| SOCKS4 / SOCKS5 上游 | ✅ |
| 按条件池选代理（`?pool=`） | ✅ |
| 直接条件筛选（`?country=&protocol=`） | ✅ |
| 会话粘性（`?session=`，同 IP 复用） | ✅ |
| 换 IP（session 过期/换 session） | ✅ |
| 失败自动换代理重试 | ✅ **本次新增** |
| 失败反馈到池（自动淘汰坏代理） | ✅ **本次新增** |
| 上线自检端点 | ✅ **本次新增** |
| 按请求计费 + 余额不足 402 | ✅ |
| API Key 限流 | ✅ |

## 用法示例（给爬虫团队）

```bash
KEY=<your-api-key>
GW=127.0.0.1:53363

# 1. 上线前自检
curl -x "http://$KEY@$GW" http://proxy.self/

# 2. 每次请求换 IP（默认）
curl -k -x "http://$KEY@$GW" https://target.com/page

# 3. 同一 IP 保持 5 分钟（登录/分页场景）
curl -k -x "http://$KEY@$GW" "https://target.com?a=1"  # 带 header: X-Proxy-Session: job-123
# 或 curl -k -x "http://$KEY@$GW" -H "X-Proxy-Session: job-123" https://target.com

# 4. 只用某个条件池
curl -k -x "http://$KEY@$GW?pool=socks4-usable" https://target.com

# 5. 只用特定国家
curl -k -x "http://$KEY@$GW?country=US,GB&protocol=http" https://target.com
```

Python（requests）示例：

```python
proxies = {"http":  f"http://{KEY}@127.0.0.1:53363",
           "https": f"http://{KEY}@127.0.0.1:53363"}
# 会话粘性：
proxies["http"] = proxies["https"] = f"http://{KEY}@127.0.0.1:53363?session=job-123"
r = requests.get("https://target.com", proxies=proxies, timeout=30)
```

## 遗留

- **重试预算与超时**：单请求最坏耗时 = 3 次 × (拨号 + 握手超时)。当前
  上游超时 30s，最坏约 90s。爬虫若设了短超时会先于网关放弃。建议后续
  把上游超时下调到 10~15s，或让客户端可用 `?timeout=` 覆盖。
- **没有并发上限**：单客户可开大量并发把上游打满。建议加按 key 的并发信号量。
- **失败反馈是同步 UPDATE**：高 QPS 下每个失败都写库。已有 1 分钟去重，
  但极端情况下仍可能成为瓶颈，可改批量。
