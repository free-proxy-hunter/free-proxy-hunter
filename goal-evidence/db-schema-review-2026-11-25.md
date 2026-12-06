# 数据库表设计审查（2026-11-25）

审查范围：生产库 `free_proxy_hunter` 全部 17 张表。按「已修复 / 建议后续」分类。

## 一、已修复的问题

### 1. 池提取查询全表扫描（严重，性能）

```
修复前：EXPLAIN ... WHERE status='available' ORDER BY updated_at DESC LIMIT 500
        type=ALL           ← 全表扫
        rows=43160
        Using filesort     ← 额外排序

修复后：type=ref
        key=idx_proxies_status_updated
        rows=1080
        Backward index scan   ← 直接按索引倒序，无排序步骤
```

原因：只有 `status`（无索引）和 `updated_at`（无索引）两个独立条件，单列索引
无法同时满足「过滤 + 排序」，MySQL 只能二选一 → 全表 + filesort。

新增两个复合索引（`cmd/server/main.go` 的 `ensureProxyIndexes`，幂等创建）：

| 索引 | 服务的查询 |
|---|---|
| `idx_proxies_status_updated (status, updated_at)` | 池提取 / 列表（按更新时间倒序） |
| `idx_proxies_status_lastcheck (status, last_check_time)` | 保活取待复验队列 |

GORM 的 tag 表达不了「多列 + 排序方向」，所以用显式 `CREATE INDEX`。

### 2. 三张日志表无限增长（严重，容量）

| 表 | 现状 | 保留策略 |
|---|---|---|
| `proxy_checks` | 168164 行 / 9.5MB，日均 ~3k | 无 → **新增 30 天** |
| `scanner_events` | 80828 行 / 12.5MB（最大表） | 无 → **新增 30 天** |
| `task_executions` | 57372 行 / 7.5MB | 无 → **新增 90 天** |

对比：`scanner_metrics` 和 `cluster_snapshots` 早就有保留策略（7 天 / 30 天），
上面三张却没有——漏了。

新增 `internal/worker/retention.go`：

- 每天跑一次，分批删（5000 行/批），避免一次 DELETE 锁表太久；
- 用**显式主键列表 SQL**而不是 `Delete(nil)`：后者在条件没挂上时可能变成
  全表删除，而这个 worker 删的是无法恢复的日志表；
- 有两条用例锁定安全性：只删过期行、无过期数据时一行不删。

### 3. 缺少代理来源字段（诊断）

`proxies` 无法回答「这条是哪条路径发现的」。新增 `source varchar(32)`：

- 优先级：请求显式声明 > 条目自带 > 按 task_id 推断（0 → `scan-list`，其余 `scan-cidr`）；
- 用于按来源统计产出质量（公开列表 vs CIDR 盲扫 vs 外部推送）。

实测落库：`195.114.209.50 ... source=scan-list` ✅

### 4. 缺少失效原因字段（诊断）

`proxies` 只有 `status=dead`，答不出「为什么死」。42k 条 dead 全是哑的。
新增 `dead_reason varchar(255)`：

- 保活置 dead 时写入具体原因（扫描器侧的验证错误原文）；
- 扫描器 `KeepaliveReportEntry` 加 `Error` 字段，一路带到 api-server。

这条对「把误杀的代理捞回来」很关键——没有原因就只能盲猜。

## 二、发现但不属于本次修复的建议

### A. `proxies` 没有 (ip, port, protocol) 唯一约束（中）

当前靠 `FirstOrCreate` 在应用层保证唯一，数据库层没有约束。实测已有 1 条重复
（`47.104.27.249:3128:http` 两行）。

并发上报时应用层 upsert 存在竞态窗口。建议加唯一索引，但需要先清洗存量重复
并确认所有写入路径都是 upsert 语义——属于有迁移风险的改动，单列。

### B. GeoIP 完全未实现（中）

**43343 条记录的 `country` 全部为空**。`config.go` 里有 `GeoIPConfig.DBPath`
配置项，但全项目搜 `geoip` 零实现。后果：

- 池提取的 `country` 筛选（`pool.go` 已实现）永远筛不出东西；
- 前端国家分布图全是空。

建议：接一个离线 GeoIP 库（如 `oschwald/geoip2-golang` + MaxMind GeoLite2），
在 api-server 入库时按 IP 反查填充，或由扫描器上报时带上。

### C. 端口列类型是 `bigint`（低）

`port bigint` —— 端口范围 1-65535，`smallint unsigned` 或 `int` 足够。
不影响功能，只是每行浪费 6 字节 + 索引偏大。改造需要全表重建，收益低，
不建议单独动。

### D. 遗留表 `proxies_backup_invalid_20261103`（低）

1017 行、无人引用的备份表（全项目搜 `proxies_backup` 零命中）。建议确认后清理。

### E. `proxy_checks` 缺少「保留每个代理最近 N 条」的精细策略（低）

当前按时间整体清理。若要保留「每个代理的存活区间历史」，需要按 proxy_id 分组
保留最近 N 条——比按时间清理复杂，但能避免活跃代历史被整体截断。

## 三、验证

| 项 | 方法 | 结果 |
|---|---|---|
| 复合索引生效 | `EXPLAIN` 前后对比 | type `ALL`+filesort → `ref`+Backward index scan ✅ |
| 索引幂等创建 | 重启两次检查日志 | 第二次不再重复创建 ✅ |
| 清理只删过期 | sqlite 用例（3 过期 + 2 近期） | 删 3 留 2 ✅ |
| 清理无过期不删 | sqlite 用例 | 0 行删除 ✅ |
| source 落库 | 上报 `source=scan-list` | 库内 `source=scan-list` ✅ |
| 生产清理实跑 | 启动即跑一次 | `proxy_checks 清理 4 行（早于 2026-10-26）` ✅ |

相关包测试：`model` / `worker` / `pool` / `integrity` / `proxytest` 全绿。
