# 探活域的组织形式决策（2026-12-04）

问题：探活（prober/poolcheck/proxytest/availability）要不要重构成单独模块？
整个代码该用什么形式组织——仓库 / workspace / 其他？

## 一、探活域：不独立成 git 仓库，也不合成大包

现状（api-server 内，依赖严格向下）：

```
domain/availability  纯规则（零依赖，可单测）     ← 评分/退避/重试/判死/复活
poolcheck            写回（唯一）                  ← BatchReport + DueProxies
proxytest            判据（唯一）                  ← 经代理取回显 + 通用目标可达
worker/prober        调度（顶层编排）              ← DueProxies → 探测(单轮重试) → BatchReport
```

**不该独立成仓库**：
- 含业务语义（知道代理/可用/评分），不满足 `shared` §3 三条件（≥2 仓库、无业务语义、API 稳定）；
- 只有 api-server 一个调用方，独立仓库只增发布/版本同步成本。

**不该合成一个大包**：会让「判据/写回/调度/纯规则」互相 import，丢掉可测试性与分层。
现 4 包职责单一、依赖单向，正是最合适的粒度。

**是否与 scanner 的 validator 合并？不合并**：同构但目标不同——scanner 用于「发现准入」
（本地回显证明流量穿过代理），api-server 用于「事后保活」（公网回显 + 通用目标可达，
8s 与网关 5s 同量级）。共用 only `shared/netdirect`（拨号），判据层保持分离。

## 二、整体组织形式：装配仓库 + git submodule + go.work（保留，不改成 monorepo）

- 现状已是「装配仓库 + 5 个 git submodule，各自独立 go.mod」，与 docs/ARCHITECTURE.md
  §1 的仓库边界一致（scanner=发现准入、api-server=库存交付、webpage=展示、shared=无业务底层）。
- 本轮**新增根 `go.work`**（use api-server / scanner / shared）：开发期一处改 shared，
  其它仓库立刻编译到最新版，不必依赖 `replace ../shared` 手动同步；仅影响本地开发，
  不改各仓库单独构建/发布的形态（CI 可 `GOWORK=off`）。
- **不采用**：单仓库 monorepo / npm workspace（四仓库各有部署节奏与 pm2 进程，合并破坏
  独立发布）；也不「每能力一仓库」（会为只共用底层能力的仓库制造版本矩阵）。

## 三、本轮落地的具体改动

1. 新增 `go.work`（3 个 module 入 workspace，两仓库构建/测试均通过）。
2. `docs/ARCHITECTURE-MAP.md` 新增第十九节：探活域四包职责、数据流、与 scanner validator
   的边界、硬约束。
3. `scripts/arch-check.sh` 新增 §6：**domain 必须零第三方依赖**（只允许标准库）。
   已验证「注入 gorm import 能被抓到、删除后恢复干净」。
4. 修一个真实缺陷：prober 生产代码直调 `proxytest.Test` 而非 `TestFn`，导致探测桩不可注入
   （单测真跑外网 61s）。改用 `TestFn` 后单测 0.8s。
5. 新增 `prober_test.go`：锁定「只探到期条目」「成功按评分排到未来」「一直失败重试到 3 次」。

## 四、验证

```
bash -n scripts/arch-check.sh           ✅
./scripts/check.sh（arch+build+vet）     ✅ 门禁通过
go test ./...（workspace 下）           ✅ 全绿
go.work 下 api-server / scanner build   ✅
§6 违规注入能被抓到、删除后恢复干净     ✅
```

## 五、遗留（供决策）

- 若未来 scanner 与 api-server 的「拨号/协议握手」进一步收敛，只能往 `shared/upstream`
  放无业务语义部分（多轮握手/Relay）；判据层（回显/准入门槛）保持各自独立。
- go.work 若让 CI 行为不一致，CI 用 `GOWORK=off go build ./...` 即可回退到各仓库独立构建。

## 六、生产上线验证（2026-12-04 19:53 重新部署）

修复 prober 的 `TestFn` 注入缺陷后重建部署，核对评分调度真实生效：

```
available 224 条，全部已有 next_probe_at（不再是固定 TTL 轮询）
已到期待探 0 条（刚探过的都被排到未来）
评分=85 → 222 条 → 下次探测 ~3225 分钟后（约 2.2 天）
评分=60 →   2 条 → 下次探测 ~595 分钟后（约 10 小时）
```

对比旧方案（全部每 4 小时一轮、每天 6 次）：新方案高健康代理近 2 天探一次，
**探测次数/流量降约一个数量级**，且健康度低的仍会被更早复探——既省又稳。

---

## 七、按用户要求：探活抽象为独立模块 `internal/probe`（2026-12-04）

用户倾向单独成模块，已落地。四个原顶层包收敛为同一模块的子包：

```
internal/probe/
  probe.go           模块门面（边界/依赖硬约束）
  availability/      ← internal/domain/availability（纯规则）
  check/             ← internal/poolcheck（写回）
  verifier/          ← internal/proxytest（判据）
  scheduler/         ← internal/worker/prober（调度）
```

- 依赖单向：availability ← check ← verifier ← scheduler，无环。
- 调用方用别名（poolcheck/proxytest/prober）保持旧名，改动面最小。
- arch-check §6 路径已更新覆盖 `internal/probe/availability`（注入 gorm 能被抓到）。

### 过程中一次误删与恢复

把 `internal/proxytest` 移动到 `probe/test`（因包名/目录不合适）后又删目录，而该子仓库
大量文件未纳入 git，目录一度丢失。随后用 `git fsck --lost-found` 找到悬空 blob，
恢复了 `test.go`(409 行完整核心逻辑) 与 `tester_test.go`(160 行)，并据已知内容重建
`inject.go`（TestHook/TestFn）。恢复后 `probe/verifier` 单测全过（含真实探测用例）。
**教训：未纳入 git 的目录，移动必须先 `cp` 再删原目录，不能先删。**

### 验证

```
go test ./...（workspace 下）         ✅ 全绿
./scripts/check.sh                     ✅ 门禁通过
go build ./...                         ✅
生产重启后 health ok，available 224 全部有 next_probe_at（评��调度仍活）
```
