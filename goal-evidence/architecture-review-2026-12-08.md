# 架构审查与完善（2026-12-08，第二轮）

目标与上一轮一致：按「门禁 → 库存 → 交付 → 发现」四条链路复核架构，修真实缺陷
并把「文档说的」与「代码做的」对齐。本轮**以实测为准**：每个结论都有库内数据或
端到端请求佐证。

## 一、交付层：条件池吞掉请求条件（对客事故级）

**现象（修复前实测）**：

```
curl -x 'http://<key>:pool=socks4-usable&country=CN@127.0.0.1:53363' http://ip-api.com/json
→ {"country":"United States","countryCode":"US"}   # 客户写的 CN 被静默丢弃
```

**根因**：`channel.resolvePlan` 里 `p.criteria = cp`——用池的 Criteria **整个
替换**请求条件。提取接口同理（`baseQueryBuilder` 先 `ApplyFilter(请求条件)`，
再用 `IN (池成员子查询)` 圈范围，条件与成员范围谁生效取决于 SQL 结构）。

**修复（ADR-0004）**：

| 位置 | 改动 |
|---|---|
| `pool/conditions.go`（新增） | `Intersect(a,b) (Filter,bool)`：同名维度交集、数值阈值取更严、排除项并集；`bool=false` 表示「两边都声明且交集为空」 |
| `pool/resolver.go` | 新增 `CriteriaForPool`：池实体 + 成员模式 + 来源池嵌套 → **一个自洽的** Criteria；`manual` 池的成员集合现在包含**来源池成员**（此前静默丢掉一半配置） |
| `pool/picker.go` | `Query` 不再按 `PoolID` 二次调 `EffectiveQuery`（那会让两套条件互相覆盖）；新增 `CriteriaFromFilter` / `SQLForCriteria`；修掉 `SkipHot` 「整批被跳过时仍返回 batch[0]」的绕过 |
| `channel/plan.go` | 请求条件与池条件取交集；交集为空 → **400 + 明确文案**（不再是「没有可用代理」） |
| `handler/pool` | 提取/列表/池统计统一走 `queryCriteria` → `pool.Query`；池统计由两次解析改为一次 |
| 国家码校验 | 三份实现（网关 / 池表单 / 地理选项）合并为 `pool.ValidateCountries` + `CountryHint`；此前两份不接受区域别名 `EU` |

**修复后实测**：

```
pool=http-usable&country=CN   → China / 113.204.79.230    HTTP 200
pool=socks4-usable&protocol=socks5 → 400「请求条件与条件池 … 无交集」  ✅ 明确报错
SOCKS5 入口 pool=socks5-usable&country=CN → Chongqing, CN  ✅
提取接口 pool=http-usable&country=TR → 3/3 TR              ✅
粘性会话（两次同 session）→ 同一出口 199.116.114.11        ✅ 无回归
```

新增测试：`pool/conditions_test.go`（6 个交集语义）、`pool/resolver_criteria_test.go`
（5 个池→Criteria）、`channel/plan_pool_intersect_test.go`（3 个网关回归）、
`pool/picker_test.go` 追加 hot-skip 全跳过回归。

## 二、门禁：§14 有白名单漏洞（本轮已修 + 全项注入验证）

ADR-0003 声称「违规即失败」。本轮注入验证发现 **§14 拦不住 script 写错**：

```
sed -i "s|script: './free-proxy-hunter-api-server'|script: './bogus-binary'|" ecosystem.config.js
./scripts/arch-check.sh --strict   → 退出码 0（应为 1）
```

根因：§14 对 `base` 用了白名单 `case "$base" in *api-server|free-proxy-scanner)`
——写错的 `bogus-binary` 命中不到分支，被 `continue` 跳过；恰好注入的值落在
白名单外，门禁就「看不见」它。这不是「违规恒返回 0」，而是**覆盖面**问题。

**修复**：去掉显示白名单，改为「ecosystem 里每个非 npm 入口都必须有
`go build -o <basename>`」；npm 入口（前端 dev server）只要求由
`ecosystem.config.js` 整体托管；`name` 必须出现在 manage.sh 的判据只对
二进制入口生效（npm 入口没有按名字重启的修复动作）。

**全项注入验证**（每项都在 `--strict` 下确认退出码）：

| 检查项 | 注入 | 退出码 |
|---|---|---|
| §1 单文件 ≤400 行 | 新增 410 行文件 | 1 ✅ |
| §2 单包 ≤15 文件 | 临时塞到 17 个 | 1 ✅ |
| §3 含糊包名 | 新建 `internal/utils` | 1 ✅ |
| §14 script 名写错 | `./bogus-binary` | 1 ✅ |
| §14 name 写错 | `free-proxy-api` | 1 ✅ |
| §14 stop_exit_codes | 注入 `stop_exit_codes: [0]` | 1 ✅ |
| 恢复 | — | 0 ✅ |

## 三、库存层：内网地址判定漏掉三大网段

**事实**：`LocalInventoryExcludeSQL` 与 `IsLocalInventoryIP` 只排除
127/8、10/8、192.168/16、0/8。漏掉：

- `172.16.0.0/12`（RFC1918 最大一块，含 172.17~172.31）
- `169.254.0.0/16`（链路本地，含云元数据端点 169.254.169.254）
- `100.64.0.0/10`（CGNAT，家庭宽带出口常见）

库内实测：42932 行里 `100.x` 有 5 行（均 dead，尚未进可用池），`172.1x/2x`
0 行——**目前尚未造成对客事故**，但扫描器会把这类地址当可用代理上报，
服务端照收（scanner 的 `isLocalInventoryIP` 是同一份四网段实现）。

**修复**：`shared/ipcheck` 增加 `InventoryExcludedIPv4`（7 个网段）、
`IsLocalInventoryIP`（按位判定）与 `InventoryExcludedSQLPrefixes()`（展开成 85
个前缀）。api-server 的 `LocalInventoryExcludeSQL` / `LocalInventoryOnlySQL`
改为**由同一张表生成**（互补性由构造保证），scanner 的 `local_ip.go` 改为委托
`ipcheck`。scanner 的公开列表入队（`EnqueueCandidates`）在**入队前**剔除本地
地址——此前这些任务会占队列容量并计入 `TotalIPs`，进度永远到不了头。

> 踩坑记录：前缀以点结尾（`"172.16."`），生成 SQL 时必须补 `%`——漏掉时
> `ip NOT LIKE '172.16.'` 变成「整串精确等于」，排除规则静默失效，被新加的
> 互补性测试当场抓住（`172.16.5.5` SQL 判公网 / Go 判本地）。

## 四、探活层：内置 prober 没走预占队列

文档（ARCHITECTURE-MAP §十九）承诺「两个消费者都 `ClaimDueProxies`，取走即
预占」。实际：

```
probe/scheduler/prober.go:104   poolcheck.DueProxies(...)      ← 只读
handler/keepalive.go:80         probe.ClaimDueProxies(...)     ← 预占
```

内置 prober 是只读的 → 同窗口内外部 keepalive 领走一批后它仍会再探一遍，
同一上游被拨两次、结论可能不一致。已改为 `ClaimDueProxies`，新增回归
`TestRunOnceClaimsDueProxies`。

## 五、存储与保留期：两张高基数表从未清理

`retention` 只清 proxy_checks / scanner_events / task_executions / scan_tasks。
`scanner_metrics`（每秒一条）与 `cluster_snapshots`（每分钟一条）从未清理，
实测 8535 / 11878 行，最早 11-08。已纳入 7 天保留期。

部署后实测（02:43 一次启动）：`scanner_metrics 清理 10076 行`、
`cluster_snapshots 清理 6573 行`，库内各降至 1802 / 1962 行。

## 六、文档与代码对齐

| 文档说法 | 实际 | 处理 |
|---|---|---|
| `ARCHITECTURE.md` §6 称 scanner 根包「13 个生产文件」，门面见 `scanner/internal/scanner/doc.go` | doc.go **不存在**，实际 14 个 | 补写 `doc.go`（现 15 个 = 上限），§6 同步 |
| `SCALING.md` / `ARCHITECTURE-MAP.md` 引用 `docs/adr/0002-shared-in-assembly-repo.md` | 文件不存在 | 补写 ADR-0002（回填决策记录） |
| `ARCHITECTURE.md` §6 称 `util` 保留 `ParseInt` / `PathID` | `ParseInt` 与 `SplitCsv` 零调用 | 删除，doc.go 与 §6 同步 |
| `hasExplicitCriteria` 手写字段清单 | 与 `Criteria.HasMemberScope()` 重复 | 改为委托，避免新增维度漏判 |
| `ValidateMode` 已写但零调用 | 非法 `member_mode`（如 `conditions`）能建池成功，前端按模式渲染的按钮全部失效 | 在 CreatePool/UpdatePool 启用，返回 400 + 合法取值提示（含回归用例） |

同时给 12 个此前**无包注释**的包补上「这个包负责什么 / 不该放什么」
（api-server：router / worker / model / middleware / dashboard / catalog /
response；scanner：source / reporter / validator / probe / metrics / proxyscan /
anonymity / api / logger / dictionary / iputil / config_manager / task_manager /
filter / health / config）。

## 七、验证

```
./scripts/check.sh（含 arch-check --strict）             ✅
api-server:  go build ./... + vet + go test ./...         27 包 0 失败
scanner:     go build ./... + vet + go test -short ./...  18 包 0 失败
shared:      go build ./... + go test ./...                ✅（新增 8 个库存地址用例）
webpage:     本轮未改（在途改动属其它会话）
实机：api-server 新二进制运行中；上述四组端到端请求全部符合预期
库内：source 分布 scan-list 688 可用 / scan-cidr 159 可用；scanner_metrics 11878→1802
```

## 遗留（下一轮）

1. §4/§5/§6/§7/§8/§9/§10/§11/§12/§13/§14b 其余检查项尚未逐项注入验证
   （本轮验了 §1/§2/§3/§14 四项）。下一轮补齐。
2. `webpage` 未纳入 arch-check（`ProxyPool.tsx` 1046 行仍超限），前端没有规模门禁。
3. `internal/handler`、`internal/channel`、`internal/scanner` 均为 15 个生产文件
   = arch-check 上限，**再加文件就违规**；下一轮如需扩功能，先合并现有文件。
4. `pool.Picker` 的游标键对「条件池 + 成员模式」只按 `PoolID` 区分（`manual`
   成员集合变更后游标不回退），属可接受的小缺陷，记录待评估。
5. `dead` 且 `next_probe_at IS NULL` 的 42980 行历史库存按设计不参与复验
   （见 `dueScope` 注释），如需复活要显式排期。
