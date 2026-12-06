# free-proxy-scanner 代码治理重构计划

> 依据 2026-11-29 的量化体检（见文末「体检数据」）。目标不是重写，而是
> **让 1.8 万行扫描器代码在继续膨胀前先立住**：消灭并存实现、消除职责重叠、
> 建立可执行的测试与门禁。
>
> 原则遵循 `docs/ARCHITECTURE.md`（硬约束）与 `docs/SCALING.md`（演进路线）。
> **本计划只做治理，不改扫描行为**；每一阶段结束都要能跑通同样精度验收。

---

## 0. 一句话诊断

**问题不在代码量，在于「同一件事有 4 套实现并存」，且唯一在用的那套
（`IPScanner`）与另外 3 套（`Scanner`/`ProxyScanner`/`EnhancedScanner`）
边界不清，新人无法判断该改哪个。**

---

## 1. 体检数据（事实依据）

| 项 | 数值 |
|---|---|
| 生产 Go 行数 | 18,702（104 文件） |
| 测试 Go 行数 | 36,131（167 文件） |
| 最大包 | `validator` 14 文件 / 10,718 行 |
| **并存的扫描器** | **4 套**：`IPScanner`、`Scanner`、`ProxyScanner`、`EnhancedScanner` |
| 主入口选择 | `scanner_type` 二选一：`ip_pool`(IPScanner) / `original`(Scanner) |
| `original` 实际使用 | **无配置在用**（默认 ip_pool，仓库内无 production 配置写 original） |
| 游离文件 | 47 个未跟踪：8 个 `cmd/diag_*` 工具、2 个 `.bak` 二进制、1 个旧二进制 |
| **遗留校验器** | `http_scanner`(816) / `socks_scanner`(534) / `enhanced_scanner`(2449) / `dictionary_scanner`(1163) 与 `validator` 重叠，外部引用分别为 1/1/2/0 |
| 单包测试耗时 | `scanner` 82s、`validator` 52s、`probe` 30s、`task` 28s |
| 测试中靶场依赖 | 5 个用例依赖 goat-server 端口，环境未起即红 |

---

## 2. 五个结构性问题（按严重度）

### P0 — 四套扫描器并存，主路径与遗留路径混杂

```
cmd/scan.go  ──选择──>  IPScanner (ip_pool, 默认)   ← 唯一在产路径
                    └>  Scanner (original, 无配置在用)
未接主路径:  ProxyScanner（仅 test_goat 用）
             EnhancedScanner（仅测试用）
```

后果：改一个协议判定要改 4 处；`scanner_batch.go` 的 `processIPBatch` 是旧路径的
核心，却留在主包里影响阅读；没人敢删。

### P1 — `validator` 是上帝包（10.7k 行 / 14 文件）

校验的 8 个维度（HTTP CONNECT、HTTP 正向、SOCKS5、SOCKS4、认证、出口比对、
转发证明、匿名度）全在一个包，`*Validator` 上有 40+ 方法。虽然文件已按能力分包，
但**包级共享的 `*Validator` 让任何维度改动都可能影响其它维度**。

### P2 — 1.67 万个测试用例文件 / 3.6 万行测试，但关键路径不是「行为测试」

测试量看似充足，但：
- 5 个用例依赖外部靶场（环境不齐就红，CI 不可用）；
- 大量 `*_coverage_test.go` 是「覆盖率驱动」而非「行为驱动」；
- 没有**精度验收基准**（precision/recall）作为回归门。

### P3 — `cmd/` 下 8 个 diag 工具是未跟踪的临时产物

`batch_probe`/`diag_admit`/`diag_flaky`/`diag_precheck`/`second_probe`/
`fetch_public_proxies_v2` 等，都是排查期写的，没进版本控制，也没有 README。

### P4 — 仓库卫生：二进制与备份未清理

`.bak-*` 二进制 17MB×2、旧 `fetch_public_proxies_v2` 二进制，均未跟踪但不该留在源码树。

---

## 3. 重构计划（四阶段，每阶段可独立验收）

### 阶段 A：仓库卫生（半天，零风险）

| # | 动作 | 验收 |
|---|---|---|
| A1 | 删除 `.bak-*`、旧二进制；`.gitignore` 补 `*.bak*`、`fetch_public_proxies_v2` | `git status` 干净 |
| A2 | 8 个 diag 工具：保留者移到 `cmd/diag/` 并加 README 说明用途；废弃者删除 | 目录只剩 `scanner/`、`diag/`、`verify_proxies/` |
| A3 | `docs/proxy-identification-logic.md` 纳入版本控制 | 文档可追溯 |

### 阶段 B：扫描器收敛（2~3 天，最大收益）

**目标：4 套 → 1 套主路径 + 1 套可删除的遗留。**

| # | 动作 | 说明 |
|---|---|---|
| B1 | 确认 `original`（`Scanner`）是否还有人用 | 查所有部署配置与运维记录 |
| B2 | 若无人用：`Scanner`+`processIPBatch` 标 `deprecated` 并停用入口 | 保留代码 1 个迭代，加 `// Deprecated:` 与迁移说明 |
| B3 | `ProxyScanner` 若只服务 test_goat：移出主包 | 放到 `test/` 或 `cmd/test_goat` 内部 |
| B4 | `EnhancedScanner` 与 `IPScanner` 合并：前者是后者的一层封装 | 保留 `IPScanner` 作为唯一入口，其内部注入 enhanced 能力 |
| B5 | `scanner_type` 配置移除或只剩一个值 | 配置简化 |

> 判据：阶段 B 完成后，`internal/scanner` 主包只剩「IPScanner 编排 + 任务池 + 源」。

### 阶段 C：validator 按能力拆包（3~5 天，风险中）

| # | 动作 | 说明 |
|---|---|---|
| C1 | 定义 `Validator` 的**显式契约**：它只做「编排 + 依赖注入」 | 把 8 个维度每个抽成独立 `Probe`/`Checker` 接口 |
| C2 | 拆出 `validator/httpconnect`、`validator/httpsabsolute`、`validator/socks`、`validator/egress`、`validator/forwardproof`、`validator/anonymity` | 已做 anonymity，其余按同模式 |
| C3 | `validator` 主包只留 `Validator` 结构 + 维度注册表 | ≤ 5 文件 |
| C4 | 每个子包带自己的行为测试 | 不再依赖 `Validator` 全量 |

> 注意：C2 的成本主要在测试迁移。建议**一次一个维度**，每个维度合并成
> 一个 PR 级别的改动，跑完 validator 全量测试再继续。

### 阶段 D：测试与门禁（2 天，奠定长期基础）

| # | 动作 | 说明 |
|---|---|---|
| D1 | 靶场依赖用例改为**可跳过**（`t.Skip` + 环境变量检测） | CI 不再因环境红 |
| D2 | 建立**精度验收基准**：一份固定的代理样本 + 期望结论 | 改动后跑一次对比，精度回退即失败 |
| D3 | 测试分层：`-short` 只跑单元，全量留给夜间 | 单包 82s → 单元部分 <20s |
| D4 | 把 `scripts/check.sh` 挂进 CI | 架构+构建+vet 强制 |

---

## 4. 不做什么（明确边界）

- **不重写扫描算法**。当前精度已达 STANDARD（见记忆 `scanner-standard-status`），
  治理只是移动代码位置，行为必须逐字节可比。
- **不急着拆仓库**。18.7k 行离 15 万行还很远；先解决包内结构。
- **不追求 100% 覆盖率**。覆盖率驱动的测试是负债，行为测试才有价值。

---

## 5. 验收标准（每阶段）

1. `go build ./...` + `go vet ./...` + `./scripts/check.sh` 全绿；
2. `go test ./...` 除**显式标记跳过的靶场用例外**全绿；
3. 精度基准对比：precision/recall 不低于治理前；
4. 生产部署一次（三节点分片各跑一轮），产出代理数不低于治理前基线。

---

## 5.1 已完成（2026-11-29）

| 阶段 | 动作 | 状态 |
|---|---|---|
| A1 | 删除 `.bak` 与旧二进制，`.gitignore` 补规则 | ✅ |
| A2 | 8 个诊断工具归入 `cmd/diag/` + README | ✅ |
| A3 | `docs/` 归档评估文档与识别逻辑说明 | ✅ |
| B1 | 确认所有配置 `scanner_type=ip_pool`，`original` 从未在生产使用 | ✅ |
| B2 | `Scanner`/`processIPBatch`/`ProxyScanner` 标记 Deprecated | ✅ |
| D1 | 靶场依赖用例改为**业务层探测**后跳过（端口通≠可用） | ✅ |
| B3 | `ProxyScanner` 移出主包 → `internal/scanner/proxyscan` | ✅ |
| B4 | 删除 `enhanced_scanner`(2449) + `dictionary_scanner`(1163)：能力已被 `IPScanner`+`validator` 覆盖 | ✅ |
| D4 | `scripts/check.sh` 就绪（架构+构建+vet+import 卫生） | ✅ |

### 量化成果

| 指标 | 治理前 | 治理后 |
|---|---|---|
| 生产 Go 行数 | 18,702 | **13,803**（-26%，删除 6,843 行重复实现）|
| `internal/scanner` 主包生产文件 | 16 | **12** |
| 并存的扫描器实现 | 4 套 | **2 套**（IPScanner 在产 / Scanner 已标 Deprecated）|
| 遗留校验器 | 4 个包 4,962 行 | **2 个**（http_scanner/socks_scanner，待 ProxyScanner 清理后删）|
| 全量测试 | 9 处失败（靶场环境） | **0 失败** |
| 门禁 | 无 | `check.sh` + `arch-check --strict` 全绿 |

**D1 修掉的真问题**：普通端口探测（`net.Dial` 成功即认为可用）会把「进程假死」
误判为可用，用例白等超时后失败，看起来像代码回归。现改为要求业务层响应
（CONNECT 状态行 / TLS 握手完成），且 TLS 端口不能用明文 CONNECT 探针。

## 6. 执行顺序建议

```
A（半天，先让仓库干净）
  ↓
B（收敛扫描器 —— 收益最大、能立刻降低后续所有改动的成本）
  ↓
D1/D4（门禁先立，防回潮）
  ↓
C（validator 拆包 —— 最慢、分批做）
  ↓
D2/D3（精度基准 + 测试分层）
```

> 为什么 B 在 C 前：扫描器收敛能把 `internal/scanner` 主包缩小一半，
> 后面拆 validator 时参照物更清晰。为什么 D1/D4 在 C 前：没有门禁的拆分
> 半年后又长回去。
