# 隧道探针协议预筛与死库存补货窗口两处修复（T7）

日期：2027-01-02（UTC）· 依据：[scanner-funnel-baseline.md](2027-01-02-scanner-funnel-baseline.md) §7 §8 的两条实测缺陷
改动：`free-proxy-scanner` main `50a3b4b` · `free-proxy-hunter-api-server` master `60a89df` · 装配仓 `57f2980`（注释）
部署状态：**代码已合入主分支，未部署 prod**（对照口径见 §4）

## 结论先行

1. **T4 的「http 系不探」被 prod 数据证伪，已删**。依据从「协议语义不支持 CONNECT」
   换成「真实拨号结果说话」：24h 新增的 http 条目 78.7%（122/155）能过 CONNECT + 证书
   校验，与 socks 系 72%~77% 同档；而 http 占可派发池 44.5%（226/508）、占
   verified-fresh 61.8%（76/123）。旧过滤等于把六成 HTTPS 供给挡在档案外。
   代价评估：http 条目也会进隧道探针分母，探针超时从 3s 起（`ProbeTunnel` 内部夹紧），
   但它是**准入通过之后**才跑，不影响扫描吞吐，只影响每轮收尾时间。
2. **死库存补货窗口从 `last_check_time` 换成 `last_alive_at`，破除自我锁定热集合**。
   旧判据选中的是一个会被自身写回不断刷新的列：24h 内 518 条死库存吃掉
   32707/72473（45%）的复验预算，166 条被复验 ≥100 次（最高 197 次，约每 7.3
   分钟一次），而其余 43910 条死库存 24h 内**零复验**。换成只在决定性判活时才前进的
   `last_alive_at` 后，反复被判死的条目会自然掉出窗口，名额回到历史存量。
3. **两处都补了能复现缺陷形态的回归用例**：`TestAttachTunnelVerdict_ProbesHTTPStyleProtocols`
   （5 种协议各探 1 次）与 `TestBackfillRecentDeadUsesLastAliveNotLastCheck`（反复被判死的
   条目即使 `last_check_time` 刚刷新也进不了窗口）。全量测试与门禁均通过。

## 1. 缺陷 A：隧道探针按协议预筛（scanner）

**改动**（`free-proxy-scanner/internal/scanner/ip_scanner_funnel.go`）：

- 删除 `attachTunnelVerdict` 里的 `if !s.tunnelCapable(p.Protocol) { return }`；
- 删除随之失去唯一调用方的 `tunnelCapable` 辅助函数（常量表 `shared/liveness.TunnelCapableProtocols`
  仍只有一份，仍在选池优先序里使用）；
- 函数头注释改成实测依据：为什么不能再按协议名代替探测，取证指向基线报告 §7。

**为什么旧依据不成立（三条，读代码即可复核）**：

| 旧依据 | 事实 |
|---|---|
| 「http 系协议语义不支持 CONNECT」 | `shared/liveness/dial.go:49` 的 `DialThroughProxy` 先查 `IsHTTPStyle`，http 走 `callTimeoutFor` 的合法 4s 分支，`handshake` 里走 `HTTPConnect`；`dial.go:73` 的报错分支只覆盖「既非 http 系也非 socks 系」的未知协议 |
| 「硬探只会记成一次没结论」 | 判据触发条件与协议无关（`shared/liveness/test.go:205` 只看剩余预算）；无结论只发生在超时，与协议名无关 |
| 「`TunnelCapableProtocols` 就是探针准入」 | 该表的注释自述是「按协议语义**保证**有隧道能力」的集合，全部现有调用点都是选池优先序（`picker.go:151` 的 `onlyTunnel`、`channel/socks5.go:162,230`、`pool/criteria.go:25`），只有 scanner 误当成了过滤器 |

**测试**：`TestAttachTunnelVerdict_SkipsHTTPStyleProtocols` 反转为
`TestAttachTunnelVerdict_ProbesHTTPStyleProtocols`，对 `http/https/socks4/socks4a/socks5`
五种协议分别断言「探 1 次、TunnelOK=true、TunnelKind=ok、进分母」。另修正
`scanOnceSocks` 的注释（已不存在的「只对 socks 系生效」）。

## 2. 缺陷 B：死库存补货窗口用错字段（api-server）

**改动**（`free-proxy-hunter-api-server`，三处必须同口径）：

| 位置 | 旧 | 新 |
|---|---|---|
| `internal/probe/check/claim.go` `BackfillRecentDead` | `last_check_time >= now-12h`，`ORDER BY last_check_time DESC` | `last_alive_at >= now-12h`，`ORDER BY last_alive_at DESC` |
| `internal/probe/scheduler/prober_claim.go` `dueRecentDeadCount` | `last_check_time >= now-12h` | `last_alive_at >= now-12h` |
| `internal/probe/check/claim.go` `tieBreakOrder(recent)` 第 3 键 | `last_check_time DESC` | `last_alive_at DESC`，**NULL 组内部仍按 `last_check_time DESC`** |

**为什么三处要一起改**：缺口按 `dueRecentDeadCount` 算、补货由 `BackfillRecentDead`
执行、领取按 `tieBreakOrder` 排序。任一处留旧字段，都会出现「算得出缺口、捞不到人」
或「捞进来了、领取时又被同一批抢走」的错位。

**为什么 NULL 组仍按 `last_check_time`**（这条是本次改动的关键边界）：`last_alive_at`
为 NULL 的是「零证据」组（历史存量 + 刚 park 的行）。若让它们无条件沉到最底并内部无序，
`ParkInconclusiveInBatch` 落的行（`next_probe_at=now+5m`、从未判活过）会被 4 万多条
更早到期的存量埋掉——那正是 T3 用 `ClaimOrderRecent` 解决过的问题
（`TestParkInconclusive_BeatsBacklogUnderRecentOrder` 当场抓到）。该组**不会**形成热集合：
进到期队列的只有 park 行（5 分钟）与 `reviveBackfill` 每轮按 id 升序推进的 40 条，
判死后各自排 24 小时，不像「已判活」组那样每次复验都刷新窗口。

**顺手修掉的邻近测试**：`claim_test.go` / `prober_test.go` / `prober_claim_test.go` 里
表达「近期死库存」的夹具补上 `LastAliveAt`（语义上这两列在夹具里本就同值），
并改掉「按最近死排序」的注释口径——排序键现在是「最近活过」。

## 3. 验证证据

```bash
# scanner：构建 + 全量单测（含反转后的探针用例）
cd free-proxy-scanner && go build ./... && go test ./internal/scanner/... ./pkg/... -count=1
# → ok internal/scanner 46.7s / validator 57.0s / probe 18.1s / proxyscan 15.7s / source 9.7s …全部 ok

# api-server：构建 + 全量单测
cd free-proxy-hunter-api-server && go build ./... && go test ./... -count=1
# → 无 FAIL（probe/check、probe/scheduler、handler、upstream、pool 全 ok）

# 装配仓：判据包单测 + 架构门禁
cd shared && go test ./... -count=1        # liveness 44.0s ok / ipcheck ok
cd .. && bash scripts/arch-check.sh --strict   # ✅ 无违规（15 条检查全过）
```

新增/反转的三条用例：

- `TestAttachTunnelVerdict_ProbesHTTPStyleProtocols`（scanner）：http 系不再被跳过。
- `TestBackfillRecentDeadUsesLastAliveNotLastCheck`（check）：`last_check_time` 刚刷新但
  最后一次判活在窗口外的条目**不得**进补货窗口；额度 1 时按 `last_alive_at` 取最近活过的。
- `TestParkInconclusive_BeatsBacklogUnderRecentOrder`（check，既有用例）：改成 last_alive_at
  排序后仍通过——它就是 NULL 组内排序那条边界的守卫。

## 4. 部署后的对照口径（未部署，先记着怎么量）

| 指标 | 修复前基线（2027-01-02 24h） | 期望 | 取数 |
|---|---|---|---|
| 24h 内被复验的死库存去重条数 | 518 / 44428 | 显著上升（名额回到历史存量） | `SELECT COUNT(DISTINCT proxy_id) FROM proxy_checks c JOIN proxies p ON p.id=c.proxy_id WHERE p.status='dead' AND c.source='api-prober' AND c.checked_at>=NOW()-INTERVAL 24 HOUR` |
| 单条最高复验次数 | 197（≈7.3 分钟一次） | 降到个位数~十几（受 24h 复查排期约束） | 同上的 `GROUP BY c.proxy_id` 取 max |
| 死库存复验预算集中度 | 45%（32707/72473） | 降到 ≤20% | 分子分母同上 |
| 新条目隧道结论滞后 | http 308min / socks5 412min / socks4 318min | http 侧降到秒级（扫描后即回填） | `SELECT protocol,AVG(TIMESTAMPDIFF(MINUTE,created_at,tunnel_probed_at)) …` |
| 复活占比 | 2.0%（383/19080） | 上升（`last_alive_at` 窗口内条目更容易被及时确认第二次） | prober 轮次日志「复活 N 条」聚合 |
| 可派发隧道供给 | verified-fresh 123 / 508 | http 段（76 条）的档案随扫描刷新，`tunnel_probed_at` 新鲜度不再靠 prober 抽签 | `./scripts/funnel-report.sh` |

**回滚**：两处都是单点判断改动，回滚即 `git revert 50a3b4b` / `git revert 60a89df` 后重新构建；
无数据迁移、无字段变更（`last_alive_at` 早已有值并建有索引 `model/proxy_domain.go:126`）。
唯一的数据侧影响是修复上线后会有一批「此前长期占据配额」的 dead 行被排到更后面，回滚后自动恢复原顺序。

**部署注意**：`last_alive_at` 在历史数据上 NULL 率极高（44,428 条 dead 里 43,348 条为 NULL）。
换成新窗口后，若 12h 窗口内 `last_alive_at` 非空的条目少于每轮配额（40），
缺口会由 `reviveBackfill`（按 id 升序推进历史存量）接住——这条路径本来就在跑，
所以不会出现「配额空转」，但**前几轮会明显偏向历史存量**，属预期行为，不是回归。

## 5. 遗留

- 两处修复均**未部署 prod**；本报告的对照表是部署前后的验收依据。
- `failed-chain`（可用池 229 条、占 45%）的解密中间人风险仍未被单独统计：判据只验
  「证书链能不能过」，不验「证书是谁签的」。这是产品取舍，需单独立项。
- T1~T6 的历史改动同样未部署（scanner 二进制 `2026-12-29 14:49:09`、api-server
  `2027-01-01 13:31:00`），部署顺序建议：api-server 先（判据/调度侧向后兼容）→ scanner 后。
