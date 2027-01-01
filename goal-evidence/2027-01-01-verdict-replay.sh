#!/bin/bash
# T2 误杀率对比：用 prod 24h 的真实 proxy_checks 观测流，把「修复前 / 修复后」
# 两套判据口径各重放一遍判死状态机，得到**同一批样本**上的误杀率变化。
#
# 只读：不写库、不改池状态。DB 口令从 api-server 配置读取，不打印。
# 用法（在 vps-lax 上以 root 运行）：
#   bash 2027-01-01-verdict-replay.sh > replay.txt 2>&1
#
# 两套口径的差别（这就是本次修复的全部内容）：
#   修复前：general 阶段失败时分类写死 ErrKindConnect（决定性失败）；且
#           combinedKind 让 egress 的 echo-reject 压过它，落库时被改写成
#           general/echo-reject。Inconclusive 的唯一表达式是
#           worstKind==echo-reject，于是这批「其实已经判定了」的失败被当成
#           「没结论」不计失败（漏记）；而没被改写的 general/connect 里混着
#           目标站限流（ip-api 免费额度被打满，实测 60 次请求第 7 次就 429），
#           却被计成决定性失败（误杀）。
#   修复后：general 阶段按目标站状态码分类（429/403/5xx = 站方限流 → echo-reject，
#           没结论；200 却没回显 nonce = connect，真失败），且决定性失败优先于
#           echo-reject，不再被跨阶段污染。
#
# 历史行没有存 general 阶段的状态码，所以重放必须给「general 阶段失败」一个
# 可复核的归类规则。这里用**同一代理的时间连续性**作代理指标：目标站限流是
# 分钟级、对所有代理同时发生的，所以「30 分钟内该代理又判活」的 general 失败
# 归为限流类（新口径 → echo-reject，不计失败），「30 分钟内没再活」的归为真
# 失败（新口径 → connect，计失败）。该归类规则对两套口径同时适用，因此两边
# 差异**只来自口径本身**，不来自归类偏好。
#
# 判死规则（两边一致）：连续 3 次失败（availability.DeadThreshold=3）；
# 没结论的行既不累加也不清零（与 poolcheck.go 的 Inconclusive 早退一致）。
# 误杀定义（两边一致）：在**跨过阈值那一刻**看其后 30 分钟内是否出现 alive=1。
set -u

CFGW=${CFGW:-/opt/fph/api-server/configs/config.yaml}
PW=$(grep -o "password: .*" "$CFGW" | head -1 | sed 's/password: //;s/["]//g' | tr -d '\r\n')
CNF=$(mktemp); TMP=$(mktemp)
chmod 600 "$CNF"; printf '[client]\npassword=%s\n' "$PW" > "$CNF"
cleanup() { rm -f "$CNF" "$TMP"; }
trap cleanup EXIT
myq() { timeout 20 mysql --defaults-file="$CNF" free_proxy_hunter -N -B -e "$1" 2>&1; }

sec() { printf '\n===== %s =====\n' "$1"; }

sec "0 采集时间与输入规模"
date -u '+utc=%Y-%m-%dT%H:%M:%SZ'
myq "select concat('proxies_with_checks_24h=', count(distinct proxy_id),
                  '  checks=', count(*), '  alive=', sum(alive),
                  '  not_alive=', sum(1-alive))
      from proxy_checks where checked_at >= now()-interval 24 hour"

sec "1 各类失败的「30 分钟内又活」倾向（口径差异的全部事实基础）"
myq "
select stage, error_kind, count(*) as fails, round(100*avg(recovered),1) as pct_alive_30m
from (
  select c.stage, c.error_kind,
         exists(select 1 from proxy_checks n
                 where n.proxy_id=c.proxy_id and n.alive=1
                   and n.checked_at > c.checked_at
                   and n.checked_at <= c.checked_at + interval 30 minute) as recovered
  from proxy_checks c
  where c.alive=0 and c.checked_at >= now()-interval 24 hour
) t
group by stage, error_kind
order by fails desc"

sec "2 导出观测流"
timeout 60 mysql --defaults-file="$CNF" free_proxy_hunter -N -B -e "
  select proxy_id, alive, ifnull(stage,''), ifnull(error_kind,''), unix_timestamp(checked_at)
  from proxy_checks
  where checked_at >= now()-interval 24 hour
  order by proxy_id, checked_at" > "$TMP" 2>/dev/null
echo "导出观测行数: $(wc -l < "$TMP")"

sec "3 两套口径的判死 / 误杀对比（同一批代理、同一条时间线）"
awk -F'\t' '
# 记忆：每条代理两套口径是否判死、是否误杀，用于第 4 段的拆分
function note(pid, da, wa, db, wb) {
  if (da && db) { both++; if (wa && !wb) fixedW++; if (wa) bothW++ }
  else if (da && !db) { onlyA++; if (wa) onlyAW++ }
  else if (!da && db) { onlyB++; if (wb) onlyBW++ }
}
function flush() {
  if (n == 0) return
  deadA = 0; deadB = 0; wrongAd = 0; wrongBd = 0
  pid0 = cur
  # 向前看 30 分钟：这一行之后是否有 alive=1
  for (i = 1; i <= n; i++) {
    rec[i] = 0
    for (j = i + 1; j <= n; j++) {
      if (ts[j] <= ts[i] + 1800) { if (a[j] == 1) { rec[i] = 1; break } }
      else break
    }
  }
  cntA = 0; cntB = 0
  for (i = 1; i <= n; i++) {
    if (a[i] == 1) { cntA = 0; cntB = 0; continue }
    # 口径 A（修复前）：只有 kind != echo-reject 的才算失败
    if (k[i] != "echo-reject") {
      cntA++
      if (cntA >= 3 && deadA == 0) { deadA = 1; wrongAd = rec[i] }
    }
    # 口径 B（修复后）：general 阶段按「30 分钟内是否又活」重新归类
    bIsFail = 0
    if (s[i] == "general") { if (rec[i] == 0) bIsFail = 1 }
    else { if (k[i] != "echo-reject") bIsFail = 1 }
    if (bIsFail) {
      cntB++
      if (cntB >= 3 && deadB == 0) { deadB = 1; wrongBd = rec[i] }
    }
  }
  # 记账：判死才算进分母；误杀才算进分子
  if (deadA) { totalA++; if (wrongAd) wrongA++ }
  if (deadB) { totalB++; if (wrongBd) wrongB++ }
  note(pid0, deadA, wrongAd, deadB, wrongBd)
  n = 0
}
{
  if ($1 != cur) { flush(); cur = $1 }
  n++
  a[n] = $2 + 0; s[n] = $3; k[n] = $4; ts[n] = $5 + 0
}
END {
  flush()
  printf "口径\t判死代理\t误杀(判死后30min内又活)\t判死误杀率\n"
  printf "修复前\t%d\t%d\t%.1f%%\n", totalA, wrongA, (totalA > 0 ? 100 * wrongA / totalA : 0)
  printf "修复后\t%d\t%d\t%.1f%%\n", totalB, wrongB, (totalB > 0 ? 100 * wrongB / totalB : 0)
  printf "变化\t%+d 条\t%+d 条\t%+.1f 个百分点\n", totalB - totalA, wrongB - wrongA, \
    (totalB > 0 ? 100 * wrongB / totalB : 0) - (totalA > 0 ? 100 * wrongA / totalA : 0)
  printf "\n各条代理的归属拆分（识别「修复补上了漏记」与「修复救回了限流」两股作用）：\n"
  printf "  两套口径都判死：%d 条（其中修复前误杀、修复后正确 = %d 条）\n", both, fixedW
  printf "  仅修复前判死（修复后救了回来）：%d 条，其中修复前属误杀 %d 条\n", onlyA, onlyAW
  printf "  仅修复后判死（修复前漏记了真死）：%d 条，其中修复后仍误杀 %d 条\n", onlyB, onlyBW
  printf "\n叙事：修复前判死 %d 条里有 %d 条是误杀(%.1f%%)；修复后判死 %d 条里有 %d 条误杀(%.1f%%)。\n", \
    totalA, wrongA, (totalA > 0 ? 100 * wrongA / totalA : 0), \
    totalB, wrongB, (totalB > 0 ? 100 * wrongB / totalB : 0)
}
' "$TMP"

sec "4 判死阈值扫描：DeadThreshold 提到 K 时，误杀率与「判死耗时」的取舍"
# 这一节回答 T2 的第二个问题：只改标签不够（误杀仍 30%），要不要同时提高判死门槛？
# 误杀率 = 判死那一刻之后 30 分钟内又活的比例；判死耗时 = 第 K 次失败距首次失败
# 累计失败的分钟数（只在连续失败段内累加）。K 越大，误杀越少，但死库存滞留越久。
awk -F'\t' '
function flush() {
  if (n == 0) return
  for (i = 1; i <= n; i++) {
    rec[i] = 0
    for (j = i + 1; j <= n; j++) {
      if (ts[j] <= ts[i] + 1800) { if (a[j] == 1) { rec[i] = 1; break } }
      else break
    }
  }
  for (K = 1; K <= 4; K++) {
    cnt = 0; dead = 0; first = 0
    for (i = 1; i <= n; i++) {
      if (a[i] == 1) { cnt = 0; first = 0; continue }
      if (k[i] == "echo-reject") continue
      if (cnt == 0) first = ts[i]
      cnt++
      if (cnt >= K && dead == 0) {
        dead = 1; T[K]++; if (rec[i] == 1) W[K]++
        dur = (ts[i] - first) / 60
        DSUM[K] += dur; DMAX[K] = (dur > DMAX[K] ? dur : DMAX[K])
      }
    }
  }
  n = 0
}
{ if ($1 != cur) { flush(); cur = $1 } n++; a[n]=$2+0; k[n]=$4; ts[n]=$5+0 }
END {
  flush()
  printf "K\t判死代理\t误杀\t误杀率\t判死耗时均值(min)\t判死耗时最大(min)\t较K=3多判死\n"
  for (K = 1; K <= 4; K++) {
    printf "%d\t%d\t%d\t%.1f%%\t%.0f\t%.0f\t%+d\n", K, T[K], W[K], \
      (T[K] > 0 ? 100 * W[K] / T[K] : 0), (T[K] > 0 ? DSUM[K] / T[K] : 0), DMAX[K], T[K] - T[3]
  }
}
' "$TMP"

