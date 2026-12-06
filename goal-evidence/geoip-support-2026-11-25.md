# GeoIP 支持（2026-11-25）

## 问题

审查发现 43343 条代理的 `country` **全部为空**。`config.go` 里一直有
`geoip.db_path` 配置项，但全项目搜 `geoip` 零实现——功能从未接上。
后果：池提取的 country 筛选永远筛不出东西，前端国家分布一片空白。

## 实现

新增 `free-proxy-hunter-api-server/internal/geoip/`：

| 文件 | 作用 |
|---|---|
| `geoip.go` | 加载 MaxMind 格式库、按 IP 反查、进程内缓存 |
| `backfill.go` | 存量数据异步回填 |
| `geoip_test.go` | 缺库降级 / 真实库反查 / 只填空值 |

### 数据源

`/opt/geoip/dbip-city-lite.mmdb`（DB-IP City Lite，127MB，免费可商用）。
MaxMind 的 GeoLite2 格式同样适用。库由 `geoip.db_path` 配置指向，留空即禁用。

### 关键设计

1. **离线查库，不调在线 API**：入库是高频路径，逐条打外部接口会被限流且加延迟。
2. **缺库降级而非报错**：GeoIP 只是展示增强，不能让它成为 api-server 起不来的原因。
   `geoip.Load` 失败只告警，入库照常进行（地理字段留空）。
3. **只填空值**：报送方自带地理信息时以报送方为准，不覆盖更权威的数据。
4. **中文优先**：DB-IP 提供 `zh-CN` 名，按 `zh-CN → zh → en` 顺序取。

### 三个增强点

| 位置 | 行为 |
|---|---|
| 启动时 | `geoip.Load(cfg.GeoIP.DBPath)`，失败只告警 |
| 上报入库 | `geoip.Fill(updates, ip)` 自动补空字段 |
| 存量回填 | `POST /ops/geoip/backfill` 启动后台任务 / `GET .../status` 查进度 |

## 踩到的坑（都修好了）

### 1. 同步回填被请求超时打断

第一版把回填同步跑在 handler 里。4 万条要 25 分钟，curl 600s 超时断开后
gin 把请求 context 取消传导下去，回填停在一半——实测停在 id≈38790，
而最大 id 是 44360，剩 8459 条没人管（且这些 IP 在库里明明有数据）。

修复：改成异步。接口只负责启动，真正的活在独立 goroutine 里用
`context.Background()` 跑。有单飞保护（`ErrBackfillRunning`），
进度可查。实测接口 **6ms** 返回，后台跑完。

### 2. 逐条 UPDATE 太慢

第一版每行一次 UPDATE，实测 5 分钟只推进 1.5k 行——4 万条要两小时。
改成按「国家+省+市+经纬度」分组批量更新（`WHERE id IN ?`），
往返次数从行数降到组数级别（同国家的代理往往成片出现）。

最终：41569 行扫描 + 全部更新，在几分钟内跑完。

## 验收

### 存量回填（生产库实跑）

```
回填前：country 为空 43343 条
回填后：country 43343 / region 42221 / city 43343 / 经纬度 43343   ← 100% 覆盖
```

国家分布（回填后）：

```
CA 15555   US 6146   GB 3396   NL 1848   RU 1594   DE 1556
BZ 1382    CN 1297   SG 1122   FR 993    CW 735    KZ 555
```

抽查样例：

```
102.177.176.170  DE  Hesse        Frankfurt am Main   50.1109,  8.68213
170.114.46.43    US  California   San Jose            37.3329, -121.895
104.17.215.249   CA  Ontario      Toronto             43.6532, -79.3832
5.10.246.122     CW  Willemstad   12.1039, -68.9324
```

### 国家筛选（此前完全失效）

```
GET /pool/list?country=CA → total=175，首条 country=CA
GET /pool/list?country=US → total=339，首条 country=US
GET /pool/list?country=CN → total=93， 首条 country=CN
```

### 新入库自动填充

```
上报（不带任何地理字段）：
  {"ip":"8.138.217.152","port":21001,"protocol":"http","status":"available"}
库内结果：
  8.138.217.152  CN  Guangdong  Guangzhou  23.1291  113.264  source=scan-list
```

### 单元测试

- `TestLoadMissingFileIsNotFatal`：缺库不 panic、不 enabled、Lookup 安全返回零值
- `TestLookupWithRealDB`（`FPH_GEOIP_DB` 指定库时启用）：ES/Madrid/Alcobendas 反查正确
- `TestFillOnlyEmptyFields`：不覆盖报送方自带的 country

`go test ./internal/geoip/ ./internal/model/ ./internal/worker/ ./internal/pool/` 全绿。

## 遗留

- 库需要定期更新（DB-IP 每月出新版）。当前是手动放到 `/opt/geoip/`；
  可考虑加一个下载 worker，但不属本次范围。
- 扫描器侧 `GeoIPConfig` 仍未被使用——地理信息统一在 api-server 侧填，
  避免两处各自维护一套。

---

# 补：后续 IP 是否都会带地理信息？（2026-11-25 二次审查）

答案：**是的，但发现并修了两个会让它不成立的漏洞。**

## 漏洞 1：扫描上报会把已填好的地理清空（最严重）

`report.go` 的 `updates` 里**无条件**写入 `p.Country`/`p.Region`/`p.City`/经纬度，
而**扫描器从来不上报地理信息**（`api.Proxy.Country` 一直是空串）。

所以每轮扫描复验上报，都会把库里已填好的地理覆盖成空串。这就是
「43k 条记录 country 全为空」的直接原因之一——不是没人填，是填了又被清掉。

修复：地理字段改成「报送方有值才写」。GeoIP 查不到时字段保持原值，
绝不用空串覆盖。

**实测**：连续上报 5 轮，地理始终保留。

```
第1轮后: CN/Guangzhou/23.1291
第2轮后: CN/Guangzhou/23.1291
...
第5轮后: CN/Guangzhou/23.1291
```

## 漏洞 2：批量导入路径完全没接 GeoIP

`proxies` 表有两个写入路径：

| 路径 | 入口 | 原先接 GeoIP |
|---|---|---|
| 扫描上报 | `POST /api/v1/scanner/report` | ✅ |
| 批量导入 | `POST /api/v1/admin/proxies/import` | ❌ 完全没接 |

导入接口（供公共代理源回流用）原来只处理 `Country`（且调用方通常不传），
`region`/`city`/经纬度一概不管。结果：外部回流的代理地理信息永远为空。

修复：导入分支补上 `geoip.Lookup`，只填空值。

**实测**（真实 HTTP 调用，管理员登录）：

```
POST /api/v1/admin/proxies/import
  [{"ip":"8.138.217.152","port":21001,"protocol":"http"}]     ← 不带任何地理字段
返回: {"inserted":1,"revived":0,"skipped":0}
库内: 8.138.217.152  CN  Guangdong  Guangzhou  23.1291        ← 自动填上
```

## 已确认安全的写入点

- **保活**（`keepalive.go`）：只写 status / speed / consecutive_failures / dead_reason，
  不碰地理。
- **回填**（`geoip.BackfillEmptyGeography`）：只处理 country 为空的行。
- **集成接口的 `ImportProxies`**：见漏洞 2，已修。

## 结论

两条写入路径都已验证会填地理，且重复上报不会清空。后续新增的代理
（无论来自扫描还是导入）都会有 GeoIP 信息。

前提：`geoip.db_path` 指向的库文件存在且能打开。库缺失时降级为空字段
（不影响入库），日志会有告警。
