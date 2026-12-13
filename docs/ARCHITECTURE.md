# 架构与维护原则（ARCHITECTURE）

> 本文件是**所有子仓库共同遵守的硬约束**。目标是让代码量在当前基础上再膨胀
> 3~5 倍（约 30 万行）时，仍然「改一处不会连锁爆炸、新增一块不会互相踩」。
>
> 修改本文件需要先想清楚为什么现有规则不够用。**不要为了省事绕过它。**

---

## 0. 一句话原则

**能力按「谁能改它」划分模块，而不是按「它在哪调用」划分。**
同一个能力只有一份实现；跨仓库共用能力下沉到共享库；业务编排只做编排。

---

## 1. 仓库边界

| 仓库 | 拥有什么 | 明确不拥有 |
|---|---|---|
| `free-proxy-scanner` | 发现与准入：扫描、协议探测、真假校验、上报 | 库存决策、计费、对外服务 |
| `free-proxy-hunter-api-server` | 库存与交付：数据模型、池规则、隧道网关、计费、对外 API | 怎么发现代理 |
| `free-proxy-hunter-webpage` | 展示与操作 | 任何业务判断（都经 API） |
| `goat-server` | 靶场：真假代理对照环境 | 生产逻辑 |
| `free-proxy-hunter/`（本仓库） | 装配：部署脚本、跨仓库文档、验证记录、**`shared/` 共享库** | 任何产品业务代码 |
| **`shared/`**（装配仓库内的独立 module） | 跨仓库共用的底层能力（`netdirect` / `ipcheck`，见 §3） | 任何业务逻辑 |

**判定标准**：一个改动只属于某个仓库时，不碰公共库；一个改动需要两个仓库同时
修改才能上线时，说明它原本该在公共库或应该合并——**先解决归属，再写代码**。

---

## 2. 模块划分规则（仓库内部）

### 2.1 三层结构，依赖只能向下

```
cmd/            进程入口：只做装配（解析配置、构造依赖、启停）
  ↓
internal/app/   用例编排：一次「业务动作」的流程（如 handle 一个请求）
  ↓
internal/domain 领域：纯业务规则与数据结构，不依赖 HTTP/DB/框架
internal/infra  基础设施：DB 访问、外部调用、协议实现
  ↓
internal/platform 平台：日志、配置、工具（无业务语义）
```

**硬约束**：
- `domain` 不得 import `infra`、`app`、`cmd`，也不得 import gin/gorm。
- `infra` 不得 import `app`、`cmd`。
- 跨层只能自上而下调用；同层通过**接口**协作，不直接互相 import 具体实现。

### 2.2 一个包一个职责，包名即职责

> **前端豁免**：React 项目的 `src/utils` 是社区惯例（纯函数工具箱，非业务域），
> 不适用「禁止含糊包名」；Go 侧一律禁止。

- 包内文件按**同一职责的不同部分**拆分（如 `socks5.go` 流程 + `socks5_codec.go` 编解码），
  **不是按代码行数平均切**。
- 单个生产文件 **≤ 400 行**；单个包 **≤ 15 个生产文件**。超了就说明职责粘在一起。
- 包内不允许出现「两套做同一件事的函数」（例：两份 CSV 解析、两份条件→SQL 翻译）。
  **发现即删一份**，保留的那份加注释说明为什么是唯一实现。

### 2.3 接口定义在「使用方」，实现在「提供方」

- 消费方定义它需要的接口（`type ProxySelector interface {...}`），提供方实现。
- 这样替换实现（换算法、加缓存、加 mock）不需要改提供方。

### 2.4 不为「以后可能用到」建抽象

抽象必须至少有 **2 个真实调用方**才提取。只有一个调用方的「通用化」是负债。

---

## 3. 共享库 `shared/`

跨仓库共用的无业务语义能力放在装配仓库内的 `shared/`（独立 go module）。
取舍见 `docs/adr/0002-shared-in-assembly-repo.md`。**只有满足以下全部条件才放进去**：

1. 至少 **2 个仓库**在用（或确定马上会用）；
2. 不含任何业务语义（不知道「代理」「池」「扫描任务」是什么）；
3. 有独立测试，且 API 稳定（改动要 bump 版本）。

当前内容：

| 包 | 内容 | 收敛的重复 |
|---|---|---|
| `shared/netdirect` | 绕 TUN 的源地址绑定拨号 | scanner + api-server 各一份 201 行，**完全相同** |
| `shared/ipcheck` | 从回显响应提取出口 IP + 回显站清单 | scanner 与 api-server 各一份，且已漂移（形态校验/内网排除不一致） |

使用方式：Go module `github.com/free-proxy-hunter/free-proxy-shared`，两个子仓库用
`replace` 指向 `../shared`，根 `go.work` 把三者放进同一 workspace（开发期零同步成本）。

> **禁止**：把「以后可能两个仓库都用」的东西提前塞进来。等第二个真实调用方出现再搬。
> 反过来，**同一能力出现第二份时必须下沉**——两份一旦分叉就是 bug 温床。

---

## 4. 数据与契约

### 4.1 数据库 schema 只有一个所有者
表由 **api-server** 定义并迁移（`internal/model` + `AutoMigrate`）。
scanner 只通过 HTTP API 读写，**不直接连库**（现有例外需逐步移除）。

### 4.2 对外契约集中声明
HTTP 路由集中在 `router/routes_*.go`；请求/响应结构体集中在 `handler` 同文件顶部。
**不允许**在业务逻辑里临时构造 JSON 字面量。

### 4.3 前端契约由类型生成或手写单点维护
`webpage/src/types/` 必须是**唯一**的接口类型来源；`src/api/` 只做调用，
不重复定义类型。

---

## 5. 质量门（提交前必须全绿）

| 检查 | 命令 | 阈值 |
|---|---|---|
| 构建 | `go build ./...` | 0 错误 |
| 静态检查 | `go vet ./...` | 0 告警 |
| 测试 | `go test ./...` | 0 失败 |
| 前端构建 | `npm run build` | 0 错误 |
| 文件规模 | `./scripts/arch-check.sh --strict` | 无超限（违规即失败） |
| 重复实现 | `./scripts/arch-check.sh --strict` | 0 新增 |
| 版本库卫生 | `./scripts/arch-check.sh --strict` §12 | 无二进制/pid |
| 前端类型 | `./scripts/check.sh`（`tsc --noEmit`） | 0 错误 |
| 进程托管唯一 | `./scripts/arch-check.sh --strict` §15 | 只走 pm2（ADR-0006） |
| **对客池 API 回归** | `tests/e2e/run.sh`（39 条硬断言） | 0 失败（改 pool/channel/handler/pool 后必跑） |

**新增功能必须带测试**。修 bug 必须带回归测试（先在测试里复现，再修）。

> **对客契约的回归要有独立于单元测试的黑盒面**：`tests/e2e/` 直接打运行中的
> 实例（网关 / 提取 / SOCKS5 三入口同语义、条件写错的 400 文案、统计口径
> 一致性），它抓的是「单元测试都绿、但对客语义已经漂移」这一类问题——
> ADR-0004/0005 两轮对客事故都是这样发现的。用例只读、不写库（见 `tests/e2e/README.md`）。

> 门禁只有在 `--strict` 下才真正拦人：不带参数时 arch-check 只打印清单、
> 恒返回 0（2026-12-07 踩过，见 `docs/adr/0003-gate-is-enforced.md`）。

---

## 6. 已知的历史债（按优先级清理）

1. ~~**`scanner/internal/scanner` 根目录 43 个文件**混装编排/任务/源/队列~~ →
   已收敛到 15 个生产文件（含 `doc.go` 门面，**已到上限**，再增即违规），
   职责见 `internal/scanner/doc.go`。
   同时 `api-server` 的 `channel` 与 `handler` 均为 15 个生产文件，同处上限。
2. ~~**`netdirect` 跨仓库重复**~~ → 已下沉 `shared/netdirect`（ADR-0002）。
3. **webpage 超大页面组件**（`ProxyPool.tsx` 1046 行等）→ 页面只做编排，逻辑抽 hook/组件。
   `webpage` 尚未纳入 `arch-check`（只检查 Go 仓库），前端规模门禁见 SCALING §4.1 待补。
4. **`handler` 27 个文件**已按领域拆开，但部分 handler 仍含业务计算 → 逐步下沉到 domain。
5. ~~`scanner` 直接连库~~ → 已核实无 `gorm` / `database/sql` 引用，全部走 HTTP API。
6. **`internal/util` 只保留 `PathID` 一个函数**（`ParseInt` / `SplitCsv` 已于
   2026-12-08 删除：零调用，且各自的唯一实现在 `httpx.QueryInt` / `pool.SplitCSV`）。
   收录标准见包内 `doc.go`；不要再往它塞业务工具。

---

## 7. 新功能落位速查表

写新代码前先查这张表：

| 你要做的事 | 放哪 |
|---|---|
| 新的协议探测/握手 | `api-server/internal/upstream`；两端都要用的下沉 `shared/` |
| 新的选池条件 | `api-server/internal/pool/filter.go`（唯一翻译层） |
| 新的**模式类**条件（可枚举取值，如协议/认证状态） | `api-server/internal/pool/conditions.go`（`CanonicalProtocols`/`ValidateAuthStates`，写错必须 400，见 ADR-0007） |
| 条件之间的合并语义（交集/并集） | `api-server/internal/pool/conditions.go`（`Intersect`） |
| 池实体 → 自洽选池条件 | `api-server/internal/pool/resolver.go`（`CriteriaForPool`） |
| 池的「有哪些代理」（计数/预览/体检/进池） | `api-server/internal/pool/poolquery.go`（`CandidateIDs`/`CandidateQuery`，**不要自己拼**） |
| 进/出池规则判定 | `api-server/internal/pool/member.go`（worker 只负责周期驱动） |
| 客户托管高级代理的派发 | `api-server/internal/advancedproxy`（独立表、不判死） |
| 池实体缓存（按名字取池） | `api-server/internal/channel/poolcache`（交付侧读优化） |
| 「哪些协议能建隧道」 | `api-server/internal/upstream`（`TunnelCapableProtocols`） |
| 「不该进公网库存」的地址判定 | `shared/ipcheck`（SQL 与 Go 两侧同表） |
| 新的复验判据 | `api-server/internal/probe/verifier` |
| 新的判死/复活规则 | `api-server/internal/probe/availability`（零依赖纯规则） |
| 新的对外接口 | `api-server/internal/router/routes_*.go` + `handler/<领域>_*.go` |
| 新的周期作业 | `api-server/internal/worker/<作业名>.go` |
| 新的扫描策略 | `scanner/internal/scanner/<策略名>/`（如补扫 `scanner/internal/scanner/recheck`） |
| 新的管理页面 | `webpage/src/pages/<领域>/`，逻辑进 `src/hooks/` |
| 部署/运维脚本 | 本仓库 `scripts/` |
| 对客池 API 的回归用例 | 本仓库 `tests/e2e/test_pool_api.py`（新增入口/条件必须加一条硬断言） |

> 表里没有的，先判断它属于「领域规则 / 基础设施 / 平台工具 / 用例编排」，
> 再按 §2.1 落位。**不要新建含糊的 `utils` / `common` / `helpers` 包。**
>
> 旧名对照（2026-12-04 起不再使用）：`gateway/`→`channel/`、
> `poolcheck/`→`probe/check`、`proxytest/`→`probe/verifier`、`worker/prober/`→`probe/scheduler`。
