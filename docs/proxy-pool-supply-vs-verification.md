# 代理池「无效 IP 多」的真因：验证端在跑，供给端停了

本文回答一个被反复问到的问题：**代理池里很多 IP 无效，是不是因为没部署扫描器，
所以没有客户端去验证池子？**

结论：**不是。** 验证（判定一个已入库代理此刻还能不能用）一直由 api-server 内置
prober 在做，24 小时跑了 2.2 万次、峰值时期一天 2.4 万次。真正停掉的是**供给端**——
负责去公网找新代理的那个环节，最后一次入库是 **2026-12-08**，此后 7 天、20 天新增
均为 0。池子不是「没验证」，而是「只出不进」：4.3 万条历史候选渐渐变死，却没有新的
活代理补进来。

本文用 prod（vps-lax）的实测数据把这件事钉死，并说清 scanner 各子命令在其中的角色。

## 1. 数据（prod 实测，2026-12-28）

### 1.1 判定端：一直在跑，量还很足

`proxy_checks` 近 24 小时按来源聚合：

| source | 判定次数 | 判为存活 |
|---|---|---|
| `api-prober` | 22,314 | 17,565 |

**没有任何其它来源。** 也就是说 24 小时内池子里每一条判定都来自 api-server 内部的
prober 定时任务，没有外部 scanner 参与。按天看：

| 日期 | 判定次数 | 存活 |
|---|---|---|
| 2026-12-25 | 24,674 | 18,374 |
| 2026-12-26 | 20,966 | 17,359 |
| 2026-12-27 | 18,212 | 14,178 |
| 2026-12-28（截至采样） | 22,314（含 24h 窗口） | 17,565 |

累计 `proxy_checks` 共 170,827 条，最早一条 2026-11-27。判定从来没有断过。

### 1.2 验证结果的新鲜度：池子里的 available 全是新判的

`status='available'` 的 356 条代理，`last_check_time` 距今分布：

| 距今（分钟） | 条数 |
|---|---|
| 0 | 64 |
| 3 | 46 |
| 7 | 38 |
| 8 | 139 |
| 12 | 50 |
| 16 | 19 |

`available` 中 `last_check_time` 超过 60 分钟的：**0 条**；24 小时内更新过的：**356 / 356**。
这说明「留在 available 里的每一条」都是 prober 刚验过、确实还能用的。池子里
不新鲜的不是验证环节的锅。

### 1.3 供给端：彻底停了

| 指标 | 值 |
|---|---|
| `proxies` 最新 `created_at` | **2026-12-08 14:35:52** |
| 近 7 天新增 | **0** |
| 近 30 天新增 | 460 |
| `dead` | 43,442 |
| `available` | 356 |
| `auth_required` | 47 |
| 无状态 | 5 |

存量的 available 来源都是历史扫描产物：`scan-list` 291 条 + `scan-cidr` 65 条。
`scanners` 表**为空**——当前没有任何扫描节点注册在册。

两者一并看：探活每天判 2 万多次、把 356 条活代理维持得很新；但**没有新代理进来**，
`dead` 只增不减（43,442 条，其中 41,218 条连 `dead_reason` 都没写，属于历史批次
一次性判死的存量）。这正是「池里无效 IP 多」的机制——不是验得不准，是补给断了。

## 2. 为什么「扫描器 = 验证端」这个理解是错的

`free-proxy-scanner` 有两个子命令，职责完全不同：

| 子命令 | 干什么 | 在哪判活 | 对池子的作用 |
|---|---|---|---|
| `scan`（发现型 `--cidr-tasks=false`） | 拉 40 个公开列表源，对每个候选做实拨号验证，通过 `AdmitForReport` 准入后上报入库 | **节点本地**拨号 | **供给端**：把新代理喂进池子 |
| `scan`（任务型 `--published-lists=false`） | 领服务端下发的 CIDR 盲扫任务 | 节点本地拨号 | 供给端（低产出路径，公开列表实测远优于盲扫） |
| `keepalive` | 从 `/api/v1/scanner/keepalive-tasks` 领到期复验的**已入库**代理，逐条调 `POST /api/v1/scanner/probe` | **api-server 本地**拨号（节点只做 RPC 转发） | 验证端，但与内置 prober 共用同一队列、同一判据 |

关键点：`keepalive` 的注释原文就写着「若 api-server 与代理库存同机部署，内置 prober
已覆盖这件事，本命令可以不跑」。它不借用节点出口拨号，只是把「该验谁」的调度权
从 prober 手里接过来，判据仍然在 api-server（`arch-check.sh` §10 锁死：保活判据只能有
一份）。所以**把 keepalive 放到跑 api-server 的那台 VPS 上，收益为零**——它既不能
增加验证吞吐（1 vCPU、2GB 内存，还要和 api-server 抢），也不增加任何供给。

真正缺的是 `scan` 的发现型节点：它才是把公网新代理喂进池子的唯一稳定路径
（公开列表真实可用率 3~6%，是当前唯一有效产出）。

## 3. 因此，部署扫描器的正确姿势

- **要的是发现型节点**：`scan --cidr-tasks=false`，节点必须有能直连公网的独立出口，
  且出口 IP 不能被 NAT 成目标代理的 IP（否则出口比对恒相等，产出为 0）。
- **不是为了补验证**：验证由 api-server 内置 prober 承担，24h 2.2 万次判定已经把
  available 维护在 16 分钟内。再挂一个 keepalive 消费者只会重复领同一条队列。
- **部署位置**：必须是专用扫描机。生产业务服务器在红线黑名单内（2026-12-08 事故：
  业务机上跑扫描 2h38m，构成真实封禁风险）。vps-lax 若要承载扫描，须走
  `FPH_SCANNER_PROD_EXEMPT` 显式放行开关（见 `docs/distributed-scanning.md` §4）。
- **并发按出口能力压**：vps-lax 是 1 vCPU / 2GB，同时跑 api-server，发现型并发需
  从默认 40 下调，避免影响 API 响应与回显站判定。

## 4. 复核方法

```bash
# 判定端有没有在跑（应始终只有 api-prober，且量大）
mysql -N -B -e "SELECT source, COUNT(*), SUM(alive=1) FROM proxy_checks \
  WHERE checked_at >= NOW()-INTERVAL 24 HOUR GROUP BY source"

# 供给端有没有恢复（部署扫描器后 created_at 应出现新行）
mysql -N -B -e "SELECT MAX(created_at), SUM(created_at >= NOW()-INTERVAL 7 DAY) FROM proxies"

# available 新鲜度（应全部 <60 分钟）
mysql -N -B -e "SELECT TIMESTAMPDIFF(MINUTE,last_check_time,NOW()) m, COUNT(*) \
  FROM proxies WHERE status='available' GROUP BY m ORDER BY m"
```

## 5. 一句话

**验证端没缺（api-prober 24h 判 2.2 万次，available 全部 16 分钟内）；缺的是供给端
（最新入库 2026-12-08，近 7 天 0 新增）。要恢复池子质量，部署的是发现型 `scan`
节点，不是 `keepalive`。**
