# 探活模块高内聚复核与收敛（2026-12-05）

## 问题

用户要求复核：探活是否已单独抽取为一个模块、是否足够高内聚低耦合，以及
「扫描时 / 扫描之后」的活跃性维持逻辑是否尽可能复用。

结论：**模块边界是对的，但内聚是纸面上的**。复核发现 5 处实质分叉：

| # | 现象 | 后果 |
|---|---|---|
| 1 | `availability.OnProbeFailure/OnProbeSuccess`（判死/复活纯规则）**无人调用**，判死/复活逻辑内联在 `check.BatchReport` 的 SQL map 里 | 领域规则是死代码，改阈值/改语义只改一处就会与另一处漂移 |
| 2 | 5 份手写 `sem+wg` 批量探测：上报复验(50)、批量导入(200)、池体检(12)、调度(8+重试)、网关补货(4) | 重试策略只在地调度那一份生效，其余 4 处「一次失败即判死」 |
| 3 | 出口 IP 解析 3 份：scanner validator、scanner enhanced、api-server verifier | api-server 那份既没有「劫持响应形态校验」也不排除内网 IP（Result.EgressIP 可能是 10.x） |
| 4 | 外部 keepalive 自建 TTL 队列 + 第三套判据（Validator+PostValidator，10s 宽） | 与内置 prober 重复探测同一批；10s 宽判据与网关 5s 打架，真代理长期占位（2026-11-29 实测） |
| 5 | `dueScope` 只取 available，注释却说 dead 会兜底复活 | dead 实际是终态，复活路径不存在 |

## 落地

### api-server `internal/probe`

```
probe.go            门面：新增 RunBatch/SummarizeBatch/ClaimDueProxies/ClaimLease
availability/       纯规则：OnProbe* 注释改为「含本次」，成为唯一判定源
check/              BatchReport 改为「读快照 → availability.Outcome → 写回」；
                    dueScope 让显式排过期的 dead 也参与兜底复验；
                    ClaimDueProxies（取走即预占，事务内推 next_probe_at +30min）
verifier/           test.go(346→ 判据) + egress.go(取回显)；解析改 shared/ipcheck
batch/              新增：并发/超时/一轮内重试/panic 兜底唯一实现
scheduler/          RunOnce 改用 batch.Run(Retry=true)
```

### shared

`shared/ipcheck`（新增）：回显站列表、JSON 字段解析、公网 IPv4、形态校验、
原始状态行判定、限长读体。两个仓库共用（收录条件：≥2 仓库、无业务语义、
API 稳定）。

### scanner

- validator / enhanced 的 IP 解析全部委托 `shared/ipcheck`（删掉 2 份正则）；
- `candidate keepalive` 不再本地判活：领 `ClaimDueProxies` 队列 → 逐条调
  `/api/v1/scanner/probe` → `/keepalive/report` 上报；不再 import Validator/
  PostValidator；
- `pkg/api` 新增 `ProbeProxy` + `ProbeResult`（拆到 client_keepalive.go）。

### 门禁（scripts/arch-check.sh）

新增 §8（禁止手写批量探测骨架）、§9（出口 IP 解析只许 shared/ipcheck）、
§10（外部 keepalive 不得本地重新实现判活）。§9 上线即抓到 scanner
enhanced 里第三份实现。

### 文档

`docs/ARCHITECTURE-MAP.md` §十九 重写为「2026-12-05 高内聚复核」，含两个消费者
一条队列一套判据的图；§三 加过期提示；硬约束扩到 8 条。

## 验证

```
./scripts/check.sh                                  ✅ 门禁通过
api-server: go vet ./... + go test ./...            ✅ 全绿
api-server: probe/handler/channel -race             ✅ 全绿
scanner:    go test $(go list ./... | grep -v /test$) -short  ✅ 全绿
shared:     go test ./...                           ✅ 全绿
靶场 test 包（官方 run_goat_validation.sh，端口重映射）     8/9 阶段 PASS
```

靶场 04 阶段唯一失败是 `TestProbeIdentificationAccuracy`（类型识别率 43.7%），
用的是 `internal/scanner/probe`（发现期端口识别，mtime 17:19，早于本次改动
19:37），与本次收敛无关，属既有状态。

### 端到端冒烟（独立库 fph_smoke_20261205，验完已 DROP）

```
GET  /api/v1/scanner/keepalive-tasks          3 条到期（available×2 + 排期 dead×1）
GET  再次领取                                  count=0 → 取走即预占生效
POST /api/v1/scanner/probe  真代理 20133        alive=false，原因：环境绑源后
                                               通用目标 208.95.112.1 超时（非判据缺陷，
                                               直连 curl 同目标亦 6.5s 超时）
POST /api/v1/scanner/probe  死地址              alive=false，错误含「连接上游代理失败」
POST /api/v1/scanner/keepalive/report          processed=2；活代理 score 70→85、
                                               pass_streak=1；失败代理 cf=1、score=45
   dead 连续两次成功                            revived=1，status→available，pass_streak=2
生产库 43512 行未变（224 available + 43288 dead）
```

## 遗留

1. 绑源（netdirect）后到 208.95.112.1 的通用目标在本机需 ~6.5s（直连 curl 也慢），
   prober 8s 预算下判活偏严——这是环境性，非本次改动；若要放宽需联动网关预算。
2. `StaleProxies` 仍留作旧接口（无调用方）；`authn.go` 471 行 / channel 18 文件
   等历史门禁违规照旧。
3. sqlite 测试库对 `Update` 的 RowsAffected 语义与 MySQL 一致（已由单测覆盖），
   但线上大表 `id IN (...)` 批量预占建议后续用 EXPLAIN 复核执行计划。
