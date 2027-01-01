# 判据口径修复与误杀率重测（prod 实测，2027-01-01）

> T2 交付物。承接 [探活错误率基线](2027-01-01-liveness-error-baseline.md)。
> 本轮只做一件事：**修正判据的失败分类口径，并给出同一批样本上的误杀率前后对比**。
> 所有数字来自 vps-lax prod 库（只读采集），采集时刻 **2027-01-01T12:09Z / 12:2xZ**，
> 复跑脚本见 §6。

## 一、结论先行

| 项 | 修复前 | 修复后 | 依据 |
| --- | --- | --- | --- |
| 同一批 24h 样本上的判死误杀率 | **33.4%** | **30.0%** | §2（650 条判死，误杀 198→195） |
| 其中「真死被漏记、没判死」 | 62 条 | 0 条 | §2 拆分 |
| 其中「限流被误判成真死」 | 被救回 4 条 | — | §2 拆分 |
| general 阶段失败占 24h 失败总量 | 18% | — | §1 |
| ip-api 免费额度实测 | **60 次请求第 7 次就 429**，429 正文为空 | — | §4 |

**一句话**：分类口径的修复是确定的（两个方向的错都会被纠正，且已用纯函数单测钉死），
但它**只能解释约 3.4 个百分点**。剩下的 30% 误杀来自单次判活本身的假阴性，那不是改标签
能修的，是两个更深的结构问题——见 §5「本轮被证伪的假设」与「下一步」。

## 二、同批样本的误杀率对比（可复跑）

数据：prod `proxy_checks` 24h 内全部 82143 条观测，按 `(proxy_id, checked_at)` 排序后
逐代理重放判死状态机。两套口径**用同一份数据、同一条时间线**，差异只来自口径本身。

| 口径 | 判死代理 | 误杀（判死后 30min 内又活） | 误杀率 |
| --- | --- | --- | --- |
| 修复前 | 592 | 198 | **33.4%** |
| 修复后 | 650 | 195 | **30.0%** |
| 变化 | +58 条 | -3 条 | **-3.4 个百分点** |

逐代理拆分（解释 +58 条从哪来）：

| 归属 | 条数 | 含义 |
| --- | --- | --- |
| 两套都判死 | 588 | 其中「修复前误杀、修复后正确」= **15 条** |
| 仅修复前判死 | 4 | 全部是修复前误杀（限流被当成真死），修复后救回 |
| 仅修复后判死 | **62** | 修复前**漏记**的真死；其中修复后仍误杀 11 条 |

两个方向的错同时存在，正是两个 bug 互为镜像的证据：

- **漏记（62 条）**：`combinedKind` 让 egress 的 echo-reject 压过 general 的决定性失败，
  `Inconclusive = (worstKind == echo-reject)` 于是把「其实已经判定了」的失败写成「没结论」，
  `poolcheck.go` 的 Inconclusive 分支不计失败 → 真死的代理留在可用池。
- **误判（4+15 条）**：general 阶段真目标是 ip-api 的免费额度，`readBodyText` 故意不看
  状态码，429 的空正文 → 不含 nonce → 一律返回「目标未回显下发标记」→
  `Test` 再把它写死成 `ErrKindConnect` 决定性失败 → 限流被当成候选死亡。

## 三、失败分类的事实基础：哪类失败其实是「没死」

24h 内每一类失败，在 30 分钟内该代理是否又判活过（`proxy_checks` 自连接统计）：

| stage | error_kind | 24h 失败次数 | 30min 内又活 |
| --- | --- | --- | --- |
| egress | connect | 23148 | **30.4%** |
| egress | echo-reject | 4973 | 60.2% |
| general | echo-reject | 4232 | **70.3%** |
| general | connect | 1975 | **59.9%** |

`general/connect` 有 59.9% 在半小时内又活——这批是**限流混进了决定性失败**，与 §2 的
「误判」方向对上。`general/echo-reject` 70.3% 又活，说明把它改回「决定性失败」同样是错的。

## 四、ip-api 免费额度的实测边界（这条决定 general 阶段必须看状态码）

对 `http://208.95.112.1/json/<nonce>`（判据同款目标）从 vps-lax 直连：

| 项 | 实测 |
| --- | --- |
| 同一出口连续请求，第几次开始 429 | **第 7 次** |
| 加压 200 次的结果 | 110×200 + 90×429 |
| 429 的响应体 | **空**（不含 nonce） |
| 额度恢复 | 45s 后部分恢复 |
| 未限流时的正常响应 | `{"status":"fail","message":"invalid query","query":"<nonce>"}`，**含 nonce** |

所以判据本身靠 nonce 能过，**前提是没被限流**；而限流是分钟级、对所有共用出口的代理
同时发生。这解释了为什么「按小时看失败分布是平的、没有整批阶梯」——限流窗口比一小时短。

（本机曾为取证加压把额度打满，此后改为从 `journalctl` 与库内历史取证，不再打目标站。）

## 五、本轮被证伪的假设（都写清楚，避免下轮重复）

| 假设 | 结论 | 证据 |
| --- | --- | --- |
| A「重试预算没用上（runner 多留 2s）导致误杀」 | **否** | `Retry=true` 只是「失败后再试」、任一次 Alive 即止；prod 24h 每条失败记录都是连续 3 次败，与库里 `consecutive_failures>=3` 吻合。真误杀源头在分类，不在预算。 |
| B「慢代理被 egress 预算挤出」 | **否** | 判死点后 30min 内下一次成功的 speed：p50=829ms，≥1s 515 条、≥2s 209 条、≥4s 仅 27 条。 |
| C「提高 DeadThreshold 能压误杀」 | **反例** | 见下表：K=4 的误杀率 39.6% **高于** K=3 的 33.4%。 |
| D「socks4 空 userid 死锁是 prod socks4 误杀主因」 | **否** | 见 §5.2 现场 A/B：60 条在役代理上两套报文差异 0 条。 |
| E「把 general/echo-reject 改回决定性失败能修漏记」 | **否** | general/echo-reject 有 70.3% 在 30min 内又活，改回决定性失败会制造大量新误杀。修复后仍保留它「没结论」。 |

### 5.1 判死阈值扫描（K = 连续失败几次才判死）

| K | 判死代理 | 误杀 | 误杀率 | 判死耗时均值(min) | 判死耗时最大(min) |
| --- | --- | --- | --- | --- | --- |
| 1 | 935 | 545 | 58.3% | 0 | 0 |
| 2 | 728 | 385 | 52.9% | 15 | 97 |
| **3（prod 现值）** | **592** | **198** | **33.4%** | **29** | 93 |
| 4 | 381 | 151 | **39.6%** | 32 | 93 |

- K 从 1→3 确实在压误杀，但 **K=4 反而变差**：因为「连续 4 次失败」把样本筛向了长期掉线
  的代理，而它们本就更容易在更晚的某一刻又短暂可用。
- K=3 平均要 **29 分钟**才判死，且最大 93 分钟。也就是说死代理在池里滞留半小时量级。
- **结论：阈值不是杠杆。** 想再往下降，必须降「单次判活的假阴性」，而不是加轮次。

### 5.2 socks4 userid 的现场 A/B（证伪 D）

从 prod 取 60 条**在役** socks4，对同一批、同一时刻分别用两套报文握手到 `208.95.112.1:80`：

```
样本 socks4 代理：60 条
旧(空userid) 握手成功: 59/60 = 98.3%
新(占位userid) 握手成功: 59/60 = 98.3%
两边都成功: 59 ｜ 只有新成功: 0 ｜ 只有旧成功: 0
```

这个缺陷在假服务端上能稳定复现（回归测试 `socks_userid_test.go`），但在真实代理群体里
**没有触发**。修复仍然做了（协议正确性 + 对客网关攻击面，成本为零），但不能拿它解释误杀。
程序与产物见 `goal-evidence/2027-01-01-socks4-ab/`。

## 六、改动与验证

### 6.1 代码改动（`shared/liveness/`）

| 文件 | 改动 |
| --- | --- |
| `rawerrors.go` | 新增 `decisiveKind`；`combinedKind` 改为**决定性失败优先**，echo-reject 只在全部路径都停在回显站拒绝时才是结论 |
| `test.go` | 新增 `targetRejected` / `generalVerdict`（按状态码分类）；general 失败分支改为**照实沿用**分类（原来写死 `ErrKindConnect`）；`fetchBody`/`fetchBodyViaTunnel` 改为返回状态码 |
| `socks.go` | SOCKS4 userid 抽成 `socks4Userid`（无凭据时用非空占位 `"u"`）+ `buildSOCKS4Request`，消除空 userid 互锁 |
| `classify_test.go`（新） | 4 个纯函数单测锁死上面两条语义 |
| `egress_test.go` | 新增 `modeGeneralRateLimited` / `modeEchoThenNoForward` 两个假代理模式 + 2 个端到端用例 |
| `socks_userid_test.go`（新） | userid 非空断言 + 「循环读 userid」假服务端互锁复现 |

### 6.2 验证（全部真跑过）

```
$ cd shared && go vet ./liveness/ && go build ./...          → 通过
$ cd shared && go test ./...                                  → ipcheck ok / liveness ok(39.1s)
$ cd free-proxy-hunter-api-server && go test ./internal/probe/... → 4 包 ok（scheduler 6.2s）
$ cd free-proxy-scanner && go build ./...                     → ok（确认 shared 改动不破坏调用方）
```

红灯证据（把实现改回旧口径时实际失败的输出）：

```
--- FAIL: TestGeneralVerdictKeepsTargetRejectionInconclusive
    分类 = unspecified, want echo-reject   （429/429+正文/503 三条）
--- FAIL: TestCombinedKindGeneralFailureNotMaskedByEchoReject
    combinedKind(echo-reject,connect) = echo-reject, want connect
--- FAIL: TestTestVerdictGeneralTargetRateLimitIsInconclusive
    kind=connect stage=general （限流被当成决定性失败）
--- FAIL: TestTestVerdictGeneralDecisiveFailureNotInconclusive
    Inconclusive=true kind=echo-reject （真失败被当成没结论）
--- FAIL: TestSOCKS4HandshakeAgainstLoopUseridServer
    SOCKS4 响应失败: read tcp: i/o timeout   （旧实现卡满 deadline）
```

即两个 bug 互为镜像：一个把真失败写成「没结论」，另一个把限流写成「真失败」。

## 七、复跑

```bash
# 口径重放（只读，含判死阈值 K 扫描）
scp goal-evidence/2027-01-01-verdict-replay.sh vps-lax:/tmp/vr.sh
ssh vps-lax 'bash /tmp/vr.sh'

# socks4 userid 现场 A/B
cd goal-evidence/2027-01-01-socks4-ab && GOOS=linux GOARCH=amd64 go build -o /tmp/ab-bin .
scp goal-evidence/2027-01-01-socks4-ab/get-addrs.sh vps-lax:/tmp/get-addrs.sh
ssh vps-lax 'bash /tmp/get-addrs.sh > /tmp/addrs.json'
scp /tmp/ab-bin vps-lax:/tmp/ab-bin && ssh vps-lax 'chmod +x /tmp/ab-bin && /tmp/ab-bin < /tmp/addrs.json'
```

`goal-evidence/2027-01-01-verdict-replay.sh` 的输出与本文对应关系：其 §1 对应本文 §三
（失败分类倾向）、其 §3 对应 §二（两套口径对比与拆分）、其 §4 对应 §5.1（K 扫描）。

## 八、下一步（留给 T3/T4，不属本轮范围）

1. **误杀的剩余 30% 有两个结构性来源，本轮未动**：
   - **免费代理本身快速进出**：24h 里 90.9% 的 http 代理既活过也死过。对这类库存，
     任何「判死」都天然有高误杀率，正确做法是**按观测新鲜度做派发分层**而不是追求
     判死准确（这正是 T3 的 available 门槛与 L1/L2/L3 分档）。
   - **判据共用单一免费额度目标**（ip-api）。本轮已把限流标成「没结论」，但它仍然
     让整轮判定拿不到决定性证据。要根治得换/加一个不受免费额度约束的 nonce 回显目标，
     属判据架构改动，建议在 T4 部署验证后单独排一项。
2. **dead 阈值保持 K=3**：K=4 实测更差，不要改动。
3. 本轮修复进池的前提是部署（T4）：口径正确性对现网生效需要把 `shared` 的改动带到
   vps-lax 并重启 `fph-api`（含回滚步骤）。
