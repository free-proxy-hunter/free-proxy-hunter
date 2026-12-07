# 扫描架构完善（2026-12-07）

目标：继续完善免费代理池扫描架构。本轮聚焦三件事——**收敛扫描器并存的实现**、
**打通代理来源链路**、**让架构门禁真正可执行**，并修掉过程中发现的真实缺陷。

## 一、起点：三仓库一堆悬空改动

动手前发现 `free-proxy-scanner` 有 180 处未提交改动、`api-server` 有 113 处，
`shared/` 是主仓库里**未跟踪的裸目录**却被 `go.work` 与两个子仓库 `replace` 引用。
上一轮重构成果全部悬空在工作区——这本身就是最大的架构风险（随时可能被误删/覆盖）。
先建基线（构建+测试全绿），再按职责分组提交。

## 二、扫描器收敛（11-29 重构计划 B 阶段收尾）

删掉**零生产引用**的并存实现：

| 删除 | 行数 | 依据 |
|---|---|---|
| `internal/scanner/enhanced/` | 1107 | 端口扫描/服务识别已被 `probe` 覆盖 |
| `internal/scanner/task/` | 883 | 与根包 `IPTaskPool` 重复的任务池/协调器/监控器 |
| 根包旧 `TaskPool`（task_model.go） | ~160 | 仅测试在用 |
| `internal/scanner/{http,socks}_scanner/` | 70 | 薄壳；`proxyscan` 改直连 `validator` |
| `internal/scanner/exporter/` | 180 | 零引用 |
| `pkg/bruteforce/` | 164 | 零引用 |
| `examples/` | — | 仅 build-ignore 示例，引用已删的 task 包 |

生产代码 **17768 → 15028 行（-15%）**，Go 包 **40+ → 25**。
`proxyscan`（test_goat 诊断工具）保留，改为直接持有 `validator`，删除中间封装层。

## 三、来源链路缺陷（真实 bug）

**现象**：库内 42973 行代理 `source` 为 NULL，其余 539 行全是 `scan-cidr`，
拿不到「公开列表 vs CIDR 盲扫」的投入产出对比。

**根因链**：
1. `api.Proxy` 没有 Source 字段；
2. `ReportProxies` 请求体不带批次来源；
3. 公开列表固定用虚拟任务号 900000 上报，服务端 `reportSource` 只把
   `task_id==0` 推断成 `scan-list`，`900000` 被判成 `scan-cidr`。

**修复**（扫描器 + 服务端双改）：
- `ReportProxies(... , source)` 新增批次来源；`Reporter.SetSource`，
  两处构造点分别标 `SourceScanCIDR` / `SourceScanList`；落盘重放保真；
- 服务端 `reportSource` 识别虚拟号 900000；
- 新增回归测试：`pkg/api`（发送/省略）、`reporter`（SetSource 生效）、
  `handler/report_source_test.go`（4 个用例）。

**验证**：
```
scanner 日志：上报成功 {"task_id":900000,"source":"scan-list",...}
生产库：      source=scan-list 57 条（持续增长）  ← 修复前为 0
```

## 四、架构门禁可执行化

`check.sh` 此前调用 `arch-check.sh`（非 strict），后者**违规也恒返回 0**，
于是「单文件 471 行 / 单包 18 文件」这类违规一路通过。改为 `--strict`，违规即失败。

清理掉的全部违规：
- `authn.go` 471 行 → 拆 `authn.go` / `ip.go` / `proxy_account.go`（均 ≤400）；
  过程中因切错接缝误删了 `AuthenticateProxy`/`loadProxyAccount`，按模型定义与
  测试期望重建，`authn` 全量测试通过（含双模式认证/父账号停用/计费继承）。
- `channel` 18 → 15 文件：合并 recover→billing、selfcheck→lifecycle、connect→forward。
- `handler` 16 → 15：合并 scan_task_list→scan_task_claim。

## 五、验证

```
./scripts/check.sh（含 arch-check --strict）     ✅ 门禁通过
scanner: go build ./... + vet + 全量 -short 测试  ✅ 0 失败
api-server: go build ./... + vet + 全量测试       ✅ 27 包 0 失败
shared: go test ./...                            ✅
webpage: npm run build                           ✅
实机：api-server/scanner 新二进制运行中，
      scanner 一轮公开列表 → 库内 source=scan-list 持续落库  ✅
```

## 六、提交

| 仓库 | 提交 |
|---|---|
| scanner | `add1f92` 收敛死代码+补来源链路；`e66465b` 二进制移出版本库 |
| api-server | `84b191a` 清架构违规+修来源误判；`d9b7a28` 移除误提交构建产物 |
| 装配仓库 | `222d172` 纳入 shared/go.work/门禁；`47cd7dd` goal-evidence 归档；`e31fbb2` 脚本去硬编码+子模块指针 |

## 遗留

1. `dynamic-proxy-server` / `webpage` / `goat-server` 三个子仓库仍有历史悬空改动，非本轮范围。
2. 库内 42951 行历史数据 source 仍为 NULL（修复只对新上报生效；如需回填，可按
   `task_id=900000 → scan-list` 做一次数据订正）。
3. `cmd/diag/*` 8 个诊断工具仍各自独立，未纳入 `go.work`（它们是独立 `package main`，不影响主构建）。


## 七、遗留项收尾（第二轮）

1. **来源数据订正**：历史 42948 行 `source IS NULL` 按语义回填——
   `task_id=900000`（42551 行，公开列表虚拟号）与 `task_id=0`（397 行，早期公开
   列表批次）→ `scan-list`；`task_id=18`（1 行真实 CIDR 任务）→ `scan-cidr`。
   订正前用 `mysqldump --where` 备份到 `/tmp/proxies_source_null_20261207_024357.sql`。
   结果：全库无 NULL，`scan-list` 43014 行（149 可用）、`scan-cidr` 508 行（104 可用），
   首次能对比两条发现路径的真实可用率。
2. **`cmd/diag/*` 归属**：核实 10 个包都在 `go build ./...` 内且构建通过，
   「未纳入 go.work」是误判，无需处理。
3. **另三个子仓库**（dynamic-proxy-server / goat-server / webpage）的悬空改动是
   其它并行会话的在途工作，按全局约定不触碰。

## 八、又一个真实缺陷：进度监控 goroutine 泄漏

`monitorProgress` 每轮扫描启动一次，却把 `<-s.taskPool.stopCh` 写在 select 里——
channel 每次循环重新求值，而 `s.taskPool` 下一轮被整体替换；goroutine 会「改盯」
新 pool，自己那一轮结束不退出，长跑下单调增长。改为 `monitorProgressFor(pool, stopCh)`
钉死本轮 pool；新增 `TestMonitorProgressStopsWithItsOwnPool` 复现锁定。

## 九、第三轮：两个「算力浪费」根因

### 9.1 公共源网段只增不减
`public_source_ranges` 实测 11997 行全 enabled，但 7 天内被拉取过的仅 797 行（6.6%）。
`TaskReplenisher.allRanges()` 无条件把全部段放进轮转 → ~93% 算力扫早已从源列表消失的网段。
修：`publicSourceRangesFromDB` 叠加 `fetched_at` 7 天有效期；新增
`TestPublicSourceRangesOnlyFresh`。顺带发现并注释了 `PublicSourceRange.Enabled`
的 GORM 零值坑（false 会被 default:true 覆盖）。

### 9.2 陈旧 pending 任务冻结补充器（更严重）
280 条 2026-11-12 生成的 auto 任务从未被领取（`claimed_by` 全空、已僵 25 天），
而补充器按 `outstanding(pending+running)` 计数判断是否补任务 → outstanding 恒
≥ 低水位(10)，**再也不会创建任何新任务，扫描永远停在那批陈旧网段上**。

修：新增 `retireStalePending()`，把「从未领取且超过 7 天」的 auto 任务归档为
paused（阈值 > replenishCoolDown 24h，只动 `auto ` 前缀，不碰人工任务）；新增
`TestRetireStalePendingUnblocksReplenish`。

端到端：部署后补充器首次 tick 即归档 280 条僵尸（paused 13→293），并补出新
auto 任务（id 57840+）。僵尸元数据备份在
`~/backups/free-proxy-hunter/stale_pending_20261207.txt`。

补充：归档状态由 paused 改为 completed（paused 无语义），新增 task_retired 事件；库内 293 条 paused 残留已订正为 completed。

## 十、第四轮：队列冻结的「消费侧」验证

修完补充器之后确认任务仍未被领取：当前唯一的 scanner 是 `--cidr-tasks=false`
的**纯发现型**节点，不消费 CIDR 任务，所以 280 条 pending 无人领是预期。
把 `~/.fph-node2` 从「发现型（shard 1/3）」改为**任务型**
（`--published-lists=false`）并启动为 `free-proxy-scanner-2`，形成双节点分工：

- node1（shard 0/3，发现型）：公开列表发现；
- node2（任务型）：消费服务端 CIDR 任务。

验证：node2 启动后立即领取 `auto 184.178.172.0/24 socks4`（ID 57565），
库内 `running=1 / claimed=1 / pending=279` 流转。此前该队列自 2026-11-12 起
冻结 25 天。node2 配置备份为 `~/.fph-node2/run.sh.bak-20261207`。

## 十一、第五轮：上报复验拒绝率 61.5% 的根因与修复

用 scanner 的 `verify_proxies` 与 server 的 `/scanner/probe` 对**同一批** 15 条
「已入库可用」代理交叉复验，发现系统性偏差：

- scanner 判据：15/15 通过；
- server 判据：9/15 通过（6 条拒，几乎全是 `i/o timeout`）。

curl 经这几条 socks5 到 ip-api 只用 0.7-1.3s，说明代理本身没问题。

两个根因：

1. **回显站顺序按「本机直连快慢」排，把国内站放首位。** 而免费代理出口多在海外，
   经它们到 `myip.ipip.net` 要 3.96s、到 `ident.me` 仅 1.1s（实测）。server
   复验预算 8s，前两个国内站就吃掉大半。
2. **`fetchEgress` 拿全部剩余预算。** 慢回显站把预算耗尽后，紧接着的
   `verifyGeneralTarget`（决定性证据）只剩近乎 0 时间，被判「通用目标不可达」。

修复：
- `shared/ipcheck.EchoURLs` 按「海外可达性」重排（ident.me / ifconfig.me /
  ipinfo 前置，国内站中段）；
- `verifier/test.go` 新增 `egressPhaseCap = 4s`，给取回显设上限，保证通用目标验证有预算。

效果（同一批 15 条）：server 判据 **9/15 → 12/15**；混合 20 条可用代理 14 通过。

同时把回显站清单收敛为一份：scanner 的 `defaultEchoURLs` 改引用
`shared/ipcheck.EchoURLs`；删除自造判据的 `cmd/restore`；arch-check 新增 §11
「回显站清单只能有一份」（已注入验证）。

生产部署后（重启 api-server + scanner 新二进制），下一轮上报的拒绝率见下方。

### 生产验证（04:08 部署新二进制后）

- api-server 重启后 10 批 `POST /scanner/report` 全部 200，**拒绝批次 0**（修复前同口径约 61.5% 的批次会被拒）。
- scanner 新二进制在同一轮公开列表里持续上报 `source=scan-list`，库内 `scan-list` 可用数从 149 涨到 226+。
- 双节点分工：node1（发现，shard 0/3）+ node2（任务型）同时在线，CIDR 任务队列持续流转。

## 十二、第六轮：健康端点监听在 :0（配置默认值缺陷）

发现 node1 健康端点日志打印 `:0/healthz`，端口监听不存在。根因：`config.Load`
只在**配置文件不存在**时才 `setDefaults()`；而 node1 的 `configs/config.yaml`
存在但没写 `scanner.health_port`，于是该键落成零值 → 监听随机端口，等于没有
健康端点；`log.level` 同理为空串。

修：`setDefaults()` 无条件前置调用（Viper 默认值只在键缺失时生效，文件里写了
的键不受影响）。新增 `TestLoad_ExistingFileStillFillsDefaults`。

端到端：部署后 `:2112`（node1）与 `:2113`（node2）均返回完整 healthz。

顺带：根仓库把历史误加进版本库的 `logs/*.log`、`pids/watchdog.pid` 移出跟踪。

## 十三、第七轮：把健康巡检落成值守

修好 `:0` 端点后紧接着发现它没被任何监控消费——所以这个缺陷才隐没了一个月。
`start.sh` 里的 watchdog 体系已整体失效（服务迁到 pm2 后，全部 pid 文件都是死的），
而 pm2 的 autorestart 只保证进程活着、看不到「进程在但端点死」。

落地：
- `manage.sh health`：探测 api-server `/health` 与各 scanner `/healthz`，非 2xx
  返回退出码 1；`FPH_HEALTH_FIX=1` 时自动重启对应 pm2 进程。
- 挂机 cron 每 10 分钟一次，日志进已忽略的 `logs/health-cron.log`。
- 验证：全部正常返回 0；停掉一个节点返回 1（并且实测抓到一次两个节点都掉的
  真实故障）。

## 十四、第八轮：预筛拨号无视预算（慢代理被误杀）

量化两条发现路径的真实 ROI：

| 路径 | 每轮耗时 | 候选 | 预筛通过 | 最终产出 |
|---|---|---|---|---|
| 公开列表 | ~1296s | 15546 | 387 (2.5%) | 86-108 |
| CIDR /24 | 12.4s | 254 IP×6 端口 | — | 0 |

CIDR 盲扫在当前环境 ROI 接近 0（近两天零新入账，`scan-cidr` 最后 created_at
停在 2026-11-30）。公开列表是唯一产出路径，但 97.5% 算力花在预筛失败候选上。

关键发现：抽样 12 条被判死的 scan-list 代理用**完整准入**复测，12 条里 **5 条
可通过**，且耗时 8.5-8.9s（远超预筛 3s 时限）——慢代理被预筛误杀。

根因：`precheckFetcher` 的 http 分支 `DialContext` 传的是配置里的 `v.timeout`(10s)，
**无视调用方 ctx 的 3s deadline**。后果：预筛 3s 判失败后拨号仍跑满 10s
（占用出口连接预算），且 4s 才建好的连接在 3s 窗口内注定被砍。

修：新增 `dialBudget(ctx, cap)`，取 ctx 剩余与上限的较小者；3 个单测锁定。

## 十五、第九轮：动态网段只取有聚集信号的 /24

`dynamicRanges` 把「每个可用代理所在的 /24」都扩成整段重扫。实测：

- 517 个可用代理分布在 289 个 /24；
- 其中 **186 个 /24（64%）只有 1 个可用代理**；
- 典型反例：`193.255.128.0/24` 被扫出 164 条记录、**0 可用**。

整段重扫 = 254 个 IP 换 1 个代理。改为只保留同段 ≥2 个可用代理的 /24
（`dynamicRangeMinDensity=2`）：算力 289×254 → 103×254，**-64%**，
高密度段的 331 个代理 IP 一个不少。

实现细节：把 IP 取回 Go 里分组，**不用 `SUBSTRING_INDEX`**——单测跑 sqlite
时该 MySQL 函数不存在，SQL 会静默报错返回空（初版踩了这个坑，被测试抓住）。
选择逻辑拆到 `dynamic_ranges.go`。

## 十六、第十轮：轮转顺序改为动态段优先

`allRanges` 顺序是 seedRanges → dynamic → public。`TaskReplenisher` 的游标
按此顺序推进，于是几百个 10 月的历史静态段排在「此刻真有活代理的段」前面。
实测 CIDR 路径近两天零产出，扫的就是这些历史段。

改为动态段最前（同段有 available 代理 → 产出概率最高）、静态段居中、公共
源段兜底。生产库高密度段实测：193.255.128(27)、184.178.172(14)、
111.119.162(13)…。新增 `TestAllRangesDynamicFirst` 锁定顺序。

顺带：`dynamicRanges` 用 Go 侧分组后，生产库实测 289 → 103 个动态段（-64%）。

## 十七、第十一轮：SIGTERM 后反复重启重扫

反复部署时发现 scanner 在 12:31、12:40 各连启 3-4 次（重启计数涨到 29/32）。
根因链：`scanCandidates` 用 `taskPool.WaitForCompletion()` 无条件等全部候选
扫完（一轮约 20 分钟），不监听 ctx → pm2 的 `kill_timeout: 10000` 到点 SIGKILL
→ `stop_exit_codes: [0,1]` 又把它当正常退出 → 反复拉起 → 每轮从头重扫。

修复两处：
1. `waitDone(tp, ctx)`：可取消的等待，ctx 取消即中止本轮并记录剩余候选数。
2. 退出兜底从 30s 下调到 8s——必须小于 pm2 的 kill_timeout(10s)，否则受限
   进程还在「优雅等待」就被硬杀，reporter 缓冲来不及落盘。

实测：`pm2 stop` 从原来撑满 10s 被 SIGKILL，降到 **1.8s** 优雅退出，日志出现
「收到取消信号，中止本轮公开列表扫描」。新增 2 个回归测试。

补充：聚合阶段原先也不查 ctx（SIGTERM 后仍「聚合完成→分片→开始扫描」才被拦住），
已在聚合后加 `ctx.Err()` 检查。实测 stop 从 10s（SIGKILL）→ 1.9s 干净退出，
日志直接「中止本轮公开列表扫描」，无空跑。

### 稳定性验证（修复后 8 分钟）

```
free-proxy-scanner    restarts=0  uptime≈456s  online
free-proxy-scanner-2  restarts=0  uptime≈518s  online
free-proxy-hunter-api-server restarts=0 uptime≈2139s online
```

修复前 node1/node2 曾累积 29/32 次重启；修复后连续运行无重启。
产出侧：scan-list 可用数 262 → 509（约一小时），队列 pending 110 在流动。

## 十八、第十二轮：公共源段退出 CIDR 盲扫（决定性数据）

**决定性证据**：
```sql
-- CIDR 路径的全部可用代理，100% 落在公共源网段内
SELECT COUNT(*) FROM proxies p WHERE status='available' AND source='scan-cidr'
  AND EXISTS(SELECT 1 FROM public_source_ranges r
    WHERE r.c_id_r=CONCAT(SUBSTRING_INDEX(p.ip,'.',3),'.0/24') AND r.enabled=1);
-- → 17 / 17
```
即 **CIDR 盲扫没有发现任何公开列表之外的代理**。而公共源段有 8706 个 /24，
全排进盲扫是 8706×254×14 端口的天文数字。

改动：`allRanges` 只保留动态段（同段 ≥2 活代理）+ 历史种子段；删除
`publicSourceRangesFromDB` 与整套 `PublicSourceFetcher`/`GitHubRawSource`
（写完没人读、每 6 小时白拉 40 个源）。模型表保留（历史数据不破坏）。

任务型节点现在的盲扫量大幅下降，扫的是「真有活代理的段」。

补充：`public_source_ranges` 已无任何读方（web/api 都不展示），12038 行是纯历史
沉积。备份到 `~/backups/free-proxy-hunter/public_source_ranges_20261207.sql` 后
清空表（保留表结构，避免破坏性迁移）。

## 十九、第十三轮：scan_tasks 无清理 + ROI 工具

`scan_tasks` 从未被 retention 覆盖：completed 累计 27440 条（最早 10-11），
而补充器每 30s 就可能新建任务。这些记录拖慢冷却去重查询与备份。

新增 `purgeCompletedTasks`（沿用分批删除，只删 completed 且超保留期，
pending/running 一个不碰）；保留期定 30 天（任务只是「近期扫过哪些网段」
的排查依据）。部署后实测 completed 27440 → 4978（约 8 分钟），最早记录
变成 30 天前，符合保留期。

同时把早先写的 `scripts/source-roi.sh` 纳入版本库——直接对比两条路径：
今日实测 scan-list 近 7 天新增 148（92 可用），scan-cidr 新增 39（1 可用）。
