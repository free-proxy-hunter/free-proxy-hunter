# 死库存复活链路：从「恒为 0」到按轮兑现（T4）

**日期**：2026-12-29  **状态**：已上线 vps-lax（api-server master `0adddd6`）

本文记录 T4 的最终根因、修复与线上兑现数据。三处机制缺一不可，任一处还按旧口径
都会让 revive 回到 0。

## 结论先说

| 机制 | 旧口径 | 新口径 | 位置 |
| --- | --- | --- | --- |
| 死库存领取排序 | 按 `next_probe_at` 到期先后（积压最久的先） | `ClaimOrderRecent`：`last_check_time DESC`（近期刚死的先），可配 `dead_claim_order` | `internal/probe/check/claim.go` `ClaimDueStatusOrdered` |
| 近期存量补货 | 只捞「`next_probe_at` 已到期或为 NULL」的近期 dead | 窗口内（`BackfillFresh`=12h）**不看兜底排期**，只跳过已在队列里的 | `internal/probe/check/claim.go` `BackfillRecentDead` |
| 补货缺口计算 | 到期死库存总量（线上 2.4 万条）≥ 配额 → 缺口恒为负、补货恒空转 | 只数**近期到期量**（`dueRecentDeadCount`） | `internal/probe/scheduler/prober_claim.go` `fillDeadQueueGap` |
| 跨消费者连续通过 | 三次重试的「连续」被 scan 上报夹断 → `RecentPasses` 恒 <2 | 上次通过在 24 分钟内即按「连续两次」计入 | `internal/probe/check/poolcheck.go`（`LastPassFresh`） |
| 死库存配额 | 固定 40 | 可用池 < `dead_quota_min_pool`（100）时抬到 `dead_quota_boost`（20，默认低，prod 配 40） | `internal/probe/scheduler/prober.go` `deadQuota` |

## 根因链（prod 实测，2026-12-29 13:0x–14:0x）

1. **判死写回把复查排到 24 小时后**：`BatchReport` 判死时写
   `next_probe_at = now + deadProbeInterval(24h)`。于是「12 小时内死的」9314 条
   dead 里——到期（`<=now`）**0 条**、`next_probe_at` 为 NULL **0 条**、全部在未来。
   `BackfillRecentDead` 旧条件 `(next_probe_at IS NULL OR next_probe_at <= now)`
   在线上**恒空转**。
2. **到期队列全是老条目**：due dead 24585 条，按 `last_check_time DESC` 取前 40
   也全是 >24h，`ClaimOrderRecent` 选不出任何近期条目。
3. **缺口按总量算恒为负**：`fillDeadQueueGap` 用 `dueDeadCount`（总量 2.4 万）
   减配额（40），`short <= 0` 每轮直接返回 0，补货路径根本不会执行。
4. **「连续两次通过」被采样打断**：3 次重试之间可能夹着 scan 上报的独立 check，
   `consecutivePasses` 只数相邻的 alive，`RecentPasses` 永远停在 1，
   `OnProbeSuccess` 不复活。7 天数据里「死代理连续两次存活」30999 次，一次也没复活。

## 修复后的同一批查询（部署后 13:5x）

```
dead_total 43716 | dead_recent(12h) 9244 | dead_pass1 2 | dead_pass1_due 0 | recent_due 0 | avail 423
```

`pass_streak>=1` 的只有 2 条，而且都是本进程 13:32/13:34 刚写出来的——说明
「待确认」状态本身在旧链路里几乎不可能出现。修复后它开始出现并被兑现（见下）。

## 线上兑现（重启 13:37:06 之后连续轮次）

```
13:38:06  到期不足配额，捞回 40 条近期 dead 进入复验队列
13:38:07  本轮 227 条 = 在役 187 + 死库存 40（配额 40，待确认 0，补货 40）
13:41:51  复验 116/227 存活（死库存 40 条里 0 条存活），写回 227 条，复活 0 条
13:44:52  本轮 234 条 = 在役 194 + 死库存 40（配额 40，待确认 1，补货 39）
13:51:52  复验 12/52 存活（死库存 40 条里 4 条存活），写回 52 条，复活 2 条
13:56:28  复验 135/226 存活（死库存 40 条里 2 条存活），写回 226 条，复活 2 条
13:57:59  复验 9/78 存活（死库存 40 条里 1 条存活），写回 78 条，复活 0 条
```

「复活 N 条」从恒 0 变成 0/2/2/0 交替；「补货」从恒 0 变成每轮 40/39。

## 前提与风险

- **死库存存活率是真实低**（不是 bug）：近 7 天 `api-prober` 对 dead 库存的
  check 里 alive 占 26%（37141/140892），近 24h 降到 25%（7342/29774）。
  修复把「可复活的」那 25% 从进不了队列变成进得了，revive 数量因此是
  「配额 × 存活率 × 确认率」的量级，不可能出现大量复活。
- **补货速率 = 缺口封顶**：每轮最多推进 `min(quota, ReviveBackfillPerRound)` 条，
  近期窗口 9 千条存量不会一次涌入。
- **回显站拒绝会制造假复活**：`echo-reject` 不记失败但 alive 结论来自更早的
  check，`LastPassFresh` 可能把「上一次通过的陈旧结论 + 疑似拒绝」拼成连续两次。
  线上 13:51 的 2 条复活已核对 `dead_reason` 为空（真通过）。若后续出现
  「复活后立即再判死」，优先怀疑这个窗口，见 `UnconfirmedPassFresh`。
- **配额联动默认不触发**：`dead_quota_min_pool=100` 而 prod 可用池 423，
  当前按固定 40 跑；池子掉到 100 以下才会放大。

## 复现命令

```bash
# 日志
ssh vps-lax 'sudo journalctl -u fph-api --since "1h ago" --no-pager | grep "prober:"'
# 数据（口令只取长度，不落屏）
ssh vps-lax 'bash -s' <<'EOF'
PW=$(awk '/^database:/{f=1;next} f&&/password:/{sub(/^[ \t]*password:[ \t]*/,"");gsub(/["\x27]/,"");print;exit}' /opt/fph/api-server/configs/config.yaml)
MYSQL_PWD="$PW" mysql -ufph --get-server-public-key -h127.0.0.1 free_proxy_hunter -t <<'SQL'
SELECT SUM(status='dead') dead_total,
       SUM(status='dead' AND last_check_time>=NOW()-INTERVAL 12 HOUR) dead_recent,
       SUM(status='dead' AND pass_streak>=1) pass1,
       SUM(status='dead' AND last_check_time>=NOW()-INTERVAL 12 HOUR AND next_probe_at<=NOW()) recent_due
FROM proxies;
SQL
EOF
# 单测
cd free-proxy-hunter-api-server && go test ./internal/probe/... -count=1
```

## 单测锚点

- `internal/probe/check/claim_test.go`：`TestBackfillRecentDeadIgnoresFutureSchedule`
  （兜底排到未来仍拉回）、`TestBackfillRecentDeadLimitByMostRecent`（超额按最新截断）、
  `TestClaimOrderRecentPrefersJustDied`、`TestCrossConsumerChainRevivesDead`。
- `internal/probe/scheduler/prober_claim_test.go`：`TestFillDeadQueueGapPrefersRecent`
  （缺口只由近期到期量算）、`TestDeadQuotaBoostByPoolSize`。
- `internal/probe/scheduler/prober_test.go`：`TestClaimRoundBackfillsOnlyGap`
  （1 到期 + 2 兜底未来 → 本轮 3 条全部领走，10 条远期存量一条不动）。
