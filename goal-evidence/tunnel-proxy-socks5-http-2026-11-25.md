# 隧道动态代理：SOCKS5 + HTTP 双入口（2026-11-25）

目标：给爬虫任务一个**直接可用**的隧道代理——HTTP 或 SOCKS5，接上就能跑。

## 关键缺口：原先只有 HTTP 入口

审查发现网关只监听 HTTP（53363），**没有 SOCKS5 入口**。而很多爬虫框架
（scrapy 的 Socks5 中间件、requests 的 socks 扩展、部分浏览器工具）
只支持 SOCKS5，HTTP 代理用不了。

## 实现：SOCKS5 服务端

新增 `internal/gateway/socks5.go`（RFC 1928 + RFC 1929）：

| 设计点 | 说明 |
|---|---|
| **认证必须开** | 用户名 = API Key，密码留空。公网服务开免认证等于白送代理池 |
| 只支持 CONNECT | BIND / UDP ASSOCIATE 明确拒绝（爬虫基本用不到，半吊子支持不如不支持） |
| 与 HTTP 入口共用后端 | 同一套 `pickHealthy`（试连+重试）与 `dialUpstream`，行为一致 |
| 共用计费 | 每次转发扣爬虫币，与 HTTP 入口同样规则 |
| 支持条件筛选 | 用户名可编码 `socks5://<key>|country=US&protocol=http:@host` |

### 踩到的两个 bug（都已修 + 加回归测试）

1. **`index out of range [3] with length 3`**
   CONNECT 请求头是 `VER CMD RSV ATYP` **4 个字节**，首版只读了 3 个，
   取 `req[3]` 直接 panic，且 panic 在 goroutine 里会让**整个进程崩溃**。
   已加 `TestReadSocksAddr`（三个子用例覆盖 IPv4/域名/IPv6）。

2. **端口被旧进程占用**
   重启时旧进程没退干净，`bind: address already in use` 只打了一行日志，
   服务照常运行但 SOCKS5 静默不可用。已改为显式报错。

## 实测验收

### SOCKS5 入口（53364）

```bash
# HTTP 目标
curl -x 'socks5h://<key>:@127.0.0.1:53364' http://target
→ {"origin":"199.116.114.11"}      ← 代理出口 ✅

# HTTPS 目标
curl -k -x 'socks5h://<key>:@127.0.0.1:53364' https://httpbin.org/ip
→ {"origin":"199.116.114.11"}      ✅
```

### 双入口并存

```
HTTP   入口 (53363)：origin = 98.170.57.241
SOCKS5 入口 (53364)：origin = 142.54.237.34
```
两个入口同时工作，各自独立轮换代理。

### 鉴权与计费

```
转发 3 次：余额 88 → 85（每次扣 1）    ✅
错误 API Key：连接被拒（HTTP 000）      ✅
```

## 爬虫接入（最省事的方式）

```bash
KEY=<your-api-key>

# HTTP 入口
export http_proxy="http://$KEY@127.0.0.1:53363"
export https_proxy="http://$KEY@127.0.0.1:53363"

# SOCKS5 入口（推荐给只支持 socks 的框架）
export http_proxy="socks5h://$KEY:@127.0.0.1:53364"
export https_proxy="socks5h://$KEY:@127.0.0.1:53364"
```

Python / requests：

```python
KEY = "<api-key>"
proxies = {
    "http":  f"socks5h://{KEY}:@127.0.0.1:53364",
    "https": f"socks5h://{KEY}:@127.0.0.1:53364",
}
# 需要安装 pysocks：pip install requests[socks]
```

Scrapy：

```python
# settings.py
DOWNLOADER_MIDDLEWARES = {'scrapy.contrib.downloadermiddleware.httpproxy.HttpProxyMiddleware': 110}
# 或直接用 HTTP 入口，Scrapy 原生支持 http_proxy
```

> 注意 `socks5h://` 而不是 `socks5://`：`h` 表示**由代理端解析域名**。
> 不加 `h` 会让本地解析 DNS，爬虫机器的 DNS 可能暴露真实位置，
> 也可能因为本地 DNS 不可用而连不上。

## 配置

```yaml
gateway:
  enabled: true
  port: 53363        # HTTP 入口
  socks_port: 53364  # SOCKS5 入口（0 = 不启用）
```

## 完整能力对比

| 能力 | HTTP 入口 | SOCKS5 入口 |
|---|---|---|
| HTTP 目标 | ✅ | ✅ |
| HTTPS（CONNECT） | ✅ | ✅ |
| 非 HTTP 的 TCP 协议 | ❌ | ✅ |
| 条件池 `?pool=` | ✅ | ✅（用户名内编码） |
| 国家/协议筛选 | ✅ | ✅（用户名内编码） |
| 会话粘性 | ✅ `?session=` | ⬜ 未实现 |
| 试连+失败重试 | ✅ | ✅ |
| 按请求计费 | ✅ | ✅ |

## 遗留

1. **SOCKS5 会话粘性未实现**：HTTP 入口支持 `?session=`，SOCKS5 的
   用户名里也能编码，但当前 `parseCriteriaFromAuth` 没接 session 逻辑。
   对需要「同一 IP 保持登录态」的爬虫，建议先用 HTTP 入口。
2. **SOCKS5 用户名长度限制**：RFC 1929 的 ULEN 是 1 字节（最长 255），
   API Key 是 50 字节，加条件参数后容易超。当前条件编码不宜过长。
3. **没有 UDP ASSOCIATE**：明确拒绝。若有需要 UDP 的爬虫（如某些 DNS/QUIC 场景），
   需要单独实现。

---

# 补：SOCKS5 会话粘性（已完成）

## 编码方式

SOCKS5 没法像 HTTP 那样在代理 URL 上挂 query（`socks5://host:port` 后面
不能带 `?session=`），所以条件通过**认证的密码位**传递：

```
socks5h://<api-key>:<条件串>@host:port
```

| 用途 | 写法 |
|---|---|
| 全池、每次换 IP | `socks5h://<key>:@host:port`（密码留空） |
| 会话粘性 10 分钟 | `socks5h://<key>:session=job-1&session-time=600@host:port` |
| 指定国家 | `socks5h://<key>:country=US&protocol=http@host:port` |
| 组合 | `socks5h://<key>:session=job-1&country=US&protocol=socks5@host:port` |

**为什么放密码位而不是用户名**：
- RFC 1929 的 ULEN 上限 255 字节，API Key 已占 50；
- curl 会截断/拒绝用户名里的 `|` 等分隔字符（实测失败）；
- 密码位同样 255 上限，但 API Key 不占它，**全部预算留给条件**。

## 实测

```
session=a → 199.116.112.3
session=b → 98.175.31.195
session=c → 72.195.34.42
session=d → 98.190.239.3
回到 session=a → 199.116.112.3      ✅ 粘性生效且能回溯
```

无 session 时正常轮换：
```
68.71.240.210 → 72.195.34.59 → 98.170.57.241 → 142.54.237.34
```

## 能力矩阵（更新后）

| 能力 | HTTP 入口 | SOCKS5 入口 |
|---|---|---|
| HTTP 目标 | ✅ | ✅ |
| HTTPS（CONNECT） | ✅ | ✅ |
| 非 HTTP 的 TCP 协议 | ❌ | ✅ |
| 条件池 | ✅ `?pool=` | ✅ 密码位 |
| 国家/协议筛选 | ✅ query | ✅ 密码位 |
| **会话粘性** | ✅ `?session=` | ✅ **密码位 `session=`** |
| 试连+失败重试 | ✅ | ✅ |
| 按请求计费 | ✅ | ✅ |
