# 规模化演进方案（SCALING）

> 目标：从当前 ~4 万行演进到 **100 万行**时，仍然能「改一处不炸一片」。
> 本文回答两个问题：代码放在哪（结构），以及怎么保证它不腐化（流程）。
>
> 配套：`ARCHITECTURE.md` 是**当下必须遵守的硬约束**；本文是**分阶段演进路线**。

---

## 一、百万行的数学约束

百万行不可怕，可怕的是**单个单元太大**。按经验值定死三个量：

| 指标 | 上限 | 理由 |
|---|---|---|
| 单文件 | 400 行 | 一屏读不完就说明它混了多件事 |
| 单包 | 15 个生产文件 / 8k 行 | 超过后包内符号太多，改一个函数要担心影响谁 |
| 单仓库 | 15 万行 | 再大则编译、测试、CI 都变慢，且多人协作冲突率陡增 |

100 万行 ÷ 15 万 = **7~10 个仓库**；单仓库 15 万 ÷ 8k = **20 个包**。
这个数量级人类可以维护。**超过就拆，不要靠"某人记得住"。**

---

## 二、仓库演进路线（分阶段）

### 阶段 1（当前 → 30 万行）：仓库内部分层

每个仓库内部统一成四层（见 ARCHITECTURE §2.1）：

```
cmd/       装配
domain/    领域规则（纯，不依赖框架）
infra/     数据库、外部协议、第三方调用
app/       用例编排（HTTP handler 实际属于这层）
```

**关键动作**：把 `handler` 里的业务计算下沉到 `domain`，
把 DB 查询下沉到 `infra`。目标是 handler 只剩「解参 → 调 domain → 出参」。

### 阶段 2（30 万 → 60 万行）：按「限界上下文」拆仓库

当一个仓库出现**两个明显不同的子领域**时拆开。当前可预见的拆分点：

| 从 | 拆出 | 触发条件 |
|---|---|---|
| api-server | `proxy-delivery`（隧道网关+计费+配额） | 网关流量相关代码 > 3 万行 |
| api-server | `proxy-inventory`（库存/池/复验） | 池规则维度 > 10 种 |
| scanner | `scan-engine`（扫描调度） | 扫描策略 > 10 种 |
| scanner | `proxy-validators`（协议校验库） | 校验维度 > 8 类 |
| webpage | 按模块拆微前端 | 单页 > 5 个业务域 |

**拆仓库的判据（必须同时满足）**：
1. 子领域有独立的**发布节奏**或**故障域**；
2. 两边共享代码 < 20%（否则该拆的是包不是仓库）；
3. 拆分后**跨仓库调用可接受**（≤ 每个请求 1 次跨进程调用）。

### 阶段 3（60 万 → 100 万行）：服务化与契约化

- 每个仓库对应一个**独立部署单元**（容器/pod）。
- 仓库间只通过 **HTTP/gRPC 契约**通信，禁止共享数据库表。
- 契约定义放独立仓库 `free-proxy-contracts`（OpenAPI/proto），双方都依赖它。
- 共享库 `free-proxy-shared` 版本化（语义化版本 + tag），各仓库锁版本。

---

## 三、模块化的四条铁律

### 1. 依赖单向
高层 → 低层单向；**同层之间只通过接口**。`domain` 永远不 import `infra`。
违反检测：`arch-check.sh` 第 5/6 项 + CI。`domain` 不得 import gorm/gin，
也不得 import 除标准库外的任何包（§6 项）。

### 2. 能力唯一
同一能力（条件→SQL、复验判据、协议握手）**全项目只有一份**。
出现第二份时不是「照抄」，而是「下沉共享库」。双份一旦分叉就是 bug 温床。

### 3. 边界显式
跨包只通过**导出符号**；包内私有不外泄。接口定义在使用方。
禁止：`internal/xxx` 被外部直接 import（Go 本身会拦，但 `pkg/` 里的要自己管）。

### 4. 变更半径可度量
每次 PR 记录「改动波及的包数」。**长期 > 5 个包的改动是设计问题**，
应当在评审时被拦住，而不是合并后再重构。

---

## 四、维护流程（防腐化）

### 4.1 提交前门禁（本地 + CI 同一套）

```bash
./scripts/arch-check.sh --strict   # 文件/包规模、重复实现、含糊包名
go vet ./...                       # 静态
go test ./...                      # 测试
goimports -l . | grep . && exit 1  # import 卫生
npm run build                      # 前端
```

### 4.2 每周架构巡检（自动）
`arch-check.sh` 输出趋势：超限文件数、最大包、重复实现数。
**趋势上涨即停新功能，先还债**。

### 4.3 依赖可视化
```bash
go list -deps ./... | head            # 依赖树
go mod graph | grep cycle             # 环检测
```
新增让依赖树变深的改动要评审。

### 4.4 文档即约束
- `ARCHITECTURE.md` 是**规则**（改了要改文件）；
- 每个包有 `doc.go` 或文件头注释说明职责与「不该放什么」；
- 关键决策记录在 `docs/adr/`（Architecture Decision Record，一页一篇）。
  已有：`0001-probe-module`（探活一域多包）、`0002-shared-in-assembly-repo`
  （共享库放装配仓库）、`0003-gate-is-enforced`（门禁违规即失败）、
  `0004-pool-criteria-intersection`（池条件与请求条件取交集）、
  `0005-pool-module-boundaries`（池模块边界收紧）、
  `0006-process-supervision-one-way`（本机托管唯一走 pm2）、
  `0007-validate-mode-conditions`（模式类条件写错必须 400 而非静默空池）。

### 4.5 新人/新会话上手路径
`README.md` → `ARCHITECTURE.md` §7 落位速查表 → 目标包的 `doc.go`。
**任何模块如果无法用一段话讲清职责，就是没拆够。**

---

## 五、当前差距与下一步（可执行清单）

| # | 动作 | 现状 | 目标 |
|---|---|---|---|
| 1 | 单文件 ≤ 400 行 | 0 处超限 | 保持 0 |
| 2 | 单包 ≤ 15 文件 | 0 处超限 | 保持 0 |
| 3 | 跨仓库重复 | 0（netdirect/ipcheck 已下沉） | 保持 0 |
| 4 | `handler` 业务计算下沉 `domain` | 部分（availability/probe 已独立） | 阶段 1 持续推进 |
| 5 | 契约仓库 `free-proxy-contracts` | 不存在（阶段 3 才需要） | 触发时再建 |
| 6 | `shared` 独立仓库 + 版本化 | 在装配仓库内（本地 replace，见 ADR-0002） | 需要独立发布时再拆 |
| 7 | CI 门禁 | 本地 `scripts/check.sh`（含 arch-check --strict） | 维持；无远端 CI 时靠本地 + 值守 |
| 8 | `docs/adr/` | ✅ 已建（0001~0007） | 每个跨仓库决策一篇 |
| 9 | 二进制/调试残留入库 | ✅ arch-check §12 拦截，历史残留已清 | 保持 0 |

> 顺序很重要：**先把规则和门禁立起来，再谈拆仓库**。
> 没有门禁的拆分，半年后又会长回原样（ADR-0003 是这条原则的落地记录）。

---

## 六、本轮已完成的拆分（2026-11-29）

`arch-check.sh --strict` 从 8 处超限降到 **0 违规**。

| 仓库/包 | 之前 | 之后 |
|---|---|---|
| api-server `handler` | 27 文件 / 677 行单文件 | 拆出 `handler/pool`、`handler/catalog`、`handler/dashboard`、`handler/httpx` 四个子包 |
| api-server `model` | 16 个小文件 | 按域合并成 3 个（proxy/scan/account） |
| scanner `validator` | 18 文件 / 737 行单文件 | 15 文件，最大 384 行；匿名度下沉 `validator/anonymity` |
| scanner `probe` | `proxy_probes.go` 737 行 | 4 文件（入口/CONNECT/绝对URI/服务识别），最大 320 行 |
| scanner `internal/scanner` | `proxy_source.go` 704 行 | 下沉 `scanner/source` 子包 + 拆 3 文件 |
| scanner `pkg/utils`（含糊包名） | 字典/IP/SOCKS爆破混装 | `pkg/dictionary`+`pkg/iputil`+`pkg/bruteforce` |
| 跨仓库重复 | `netdirect` 两份 201 行 | 下沉 `shared/netdirect`（含 `DefaultDirectForward`） |
| 仓库根目录 | 空嵌套目录、macOS 硬编码路径、游离脚本 | 清理 + 脚本路径改为自推导 |

**同时建立**：`scripts/arch-check.sh`（5 项检查）、`scripts/check.sh`（统一门禁）、
`docs/ARCHITECTURE.md`（硬约束）、本文（演进路线）。
