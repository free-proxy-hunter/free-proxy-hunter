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
