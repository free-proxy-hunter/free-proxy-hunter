# 探活规则复杂化（T1~T4）：形态校验 / 失败分档 / 延迟评分 / 一致性矩阵

日期：2027-01-02
目标：在不降低判活精确率的前提下，把「一次探测结果」用得更细——同一句
「活/死」背后的事实差异（坏页、证书被换、慢、没测出来）分别产生不同后果。

## 一句话结论

四条规则全部落在**纯域 `internal/probe/availability`（零依赖、可单测）**，
写回路径（`internal/probe/check`）只调用、不内联；选池定序同步改为按评分。
全部改动无 prod 部署（本轮用户未授权），本地实测与全量回归绿。

## 改动清单

| 任务 | 规则 | 实现 | 效果 |
|---|---|---|---|
| T1 | 回显响应形态校验 + 跨站交叉确认**只记账** | `shared/liveness/egress.go`、`confirm.go`、`test.go` | 劫持页/坏页不再被当成「代理没通」→ 归 `echo-reject`（结论不可用），不再误杀 |
| T2 | 失败按 `error_kind` 分档 | `availability/severity.go` + `check/poolcheck.go` 失败分支 | connect 全额计数并判死；`tunnel-*` 折半扣分、永不计入连续失败、不清 `pass_streak`；`echo-reject` 零代价 |
| T3 | 延迟感知评分 | `availability/latency.go` + `check/poolcheck.go` 成功分支 | <1s +15 / 1~3s +10 / 3~6s +5 / ≥6s −5；速度真正进评分与选池排序 |
| T3b | 选池按评分定序 | `internal/pool/picker.go`、`picker_sample.go` | `ORDER BY availability_score DESC, last_check_time DESC, id DESC`，keyset 游标同构 |
| T4 | 明文 × `tunnel_kind` 一致性矩阵 | `availability/consistency.go` + `check/schedule.go` | `failed-chain` 5 分钟复查、`unknown` 10 分钟重探、`ok/unsupported` 沿用评分退避 |

## 关键设计决策（含被实测否决的假设）

### T1：为什么「两站 IP 必须相等」被否决

第一版设想是「两个回显站返回不同 IP 就说明有人篡改」。在 vps-lax 打 60 条
（每协议 20）实测：

```
both_ok=45  agree=45  disagree=0  agreement_pct=100.0
```

零分歧率 → 该规则**没有任何区分力**，纯属加预算。真正有区分力的是
「一站返回 HTML 坏页、另一站正常回显」（`ipcheck.LooksLikeIPEcho` 形态校验）。
因此 T1 收敛为：形态校验 + 交叉确认只写 `EchoChecks`/`EchoAgree`
（阈值/落库层测试锁死「不一致不改变 verdict 与 PassStreak」）。

证据：`goal-evidence/2027-01-01-two-site-agreement.{sh,txt}`。

### T2：为什么隧道失败不能判死

「明文可用、HTTPS 隧道证书链不可验证」是**真资产**（明文可用率实测
58%~84%），判死会整条抹掉。但也不能当没发生：`failed-chain` 是安全信号。
折半（`weightTunnel=0.5`，扣 13 分而非 25）是这两者之间的唯一折中：
分数会掉、不判死、不清 `pass_streak`。

`echo-reject` 零代价（`weightNoEvidence=0.0`）的理由是它**不构成失败证据**——
回显站限流（12-30 实测 ipinfo.io 65% 非 2xx）与代理好坏无关，记代价等于
把回显站的健康度记到代理头上。

### T3：延迟档位的边界是左闭右开

`<1000ms` fast、`[1000,3000)` normal、`[3000,6000)` slow、`≥6000ms` very-slow；
负值（外部上报缺失）按 fast 处理但**不加分超出 100**（`ScoreAfterProbeSuccess`
双层夹紧）。选池定序改成按评分后，T3 的延迟分立刻变成派发优先级——这是
「让规则真的有效果」的闭环点。

**一个隐蔽缺陷**：只改 `ORDER BY` 不改 keyset 谓词会漏行。游标必须带
`score` 并按同一顺序展开三段严格小于，否则同秒内的行整批被排除
（`TestPickScoreOrderSurvivesAcrossBatches` 红色现场：
`expected 0x2 actual 0xc`）。

### T4：为什么 `Interval=0` 表示「沿用评分退避」

矩阵层拿不到本次写回后的 score（延迟档位已进评分），硬给一个数会让高分稳定
代理被无谓频繁复验。`failed-chain`(5m) / `unknown`(10m) 两个非零值只为
**覆盖**评分退避，且两者都 ≤ 在役新鲜度上限（12 分钟），否则判定会先过期、
被派发门槛挡掉。

**死库存不套矩阵**（`successSchedule` 里先判 `statusAfter == dead`）：
dead 的探测预算只有每轮 `DeadQuotaPerRound` 条，让「死 + unknown」十分钟
回炉会把整格配额吃光——这正是 2026-12-27 prod 实测的死循环成因
（29 条 echo-reject 的 dead 条目与「一小时内到期 25 条」高度吻合）。

## 验证

```bash
cd free-proxy-hunter-api-server
go test ./internal/...                     # 31 包全 ok
bash ../scripts/arch-check.sh --strict     # ✅ 无违规（15 项）
```

各任务 RED→GREEN 的实际红输出均已留证（见 goal 证据），例如：
`alive+failed-chain 排得太晚：11m23s（矩阵要求 ≤ 7m）`、
`effective Failures(0,"tunnel-connect")=1，期望 0`。

## 遗留风险

1. **四条规则全部只在本地验证，prod 未部署**（用户本轮未授权）。部署前需按
   `fph-fixed-proxy-dispatch-gate-2027-01-01` 的教训复核消费侧是否读新字段。
2. **`firstK` 阈值仍是 2**：定序改进的最坏情况（前 8 条全死）未消除，需 T5
   的复合排序 + 或改用更大的首档窗口。
3. **T1 的交叉确认只记账不判定**：若后续想让「两站都不像 IP 回显」升级为
   独立死因，需要新开一个 ErrorKind 并同步 `FailureWeight` 表。
