#!/bin/bash
# 探活错误率基线：只读地量化「单次判活 vs 多轮收敛」的误判率与付费可用度。
#
# 用法（在 vps-lax 上以 root 运行，DB 口令从 api-server 配置读取，不打印）：
#   bash 2027-01-01-liveness-baseline.sh > out.txt 2>&1
#
# 设计约束：
#   - **只读**：不建表、不改池状态、不写 proxy_checks。所有聚合都用窗口函数现算。
#   - 判据唯一：所有「活/死」取 proxy_checks.alive（即 shared/liveness 的结论），
#     不引入第二套判定。
#   - 分母一律显式写出，便于别人按同一口径复核。
#
# 口径定义（写死在注释里，改口径先改这里）：
#   单次判定      = 只看第 1 次观测。
#   2/3 轮收敛    = 前 2/3 次观测**全部为死**才判死（prod DeadThreshold=3 即此口径）。
#   误杀率        = 判死点之后 30 分钟内出现下一次存活观测 的比例（分母 = 有后续观测的判死点）。
#   判活可靠性    = 连续 k 次观测全为活之后，下一次观测仍为活 的比例。
#   24h 真值      = 该代理在 24h 内至少有一次 alive（按代理计数，不是按观测计数）。
set -u

CFGW=${CFGW:-/opt/fph/api-server/configs/config.yaml}
PW=$(grep -o "password: .*" "$CFGW" | head -1 | sed 's/password: //;s/["]//g' | tr -d '\r\n')
CNF=$(mktemp); chmod 600 "$CNF"; printf '[client]\npassword=%s\n' "$PW" > "$CNF"
trap 'rm -f "$CNF"' EXIT
myq() { mysql --defaults-file="$CNF" free_proxy_hunter -N -B -e "$1" 2>/dev/null; }

sec() { printf '\n===== %s =====\n' "$1"; }

sec "0 采集时间与库版本"
date -u '+utc=%Y-%m-%dT%H:%M:%SZ'
myq "select concat('mysql=', @@version)"

sec "1 池状态与新鲜度"
myq "select concat('status=', status, ' n=', count(*)) from proxies group by status order by count(*) desc"
myq "select concat('available_fresh30m=', sum(last_check_time >= now()-interval 30 minute),
                  ' available_stale30m=', sum(last_check_time < now()-interval 30 minute))
      from proxies where status='available'"

sec "2 24h 复验规模（按来源/协议）"
myq "select concat('source=', source, ' checks=', count(*), ' alive=', sum(alive),
                  ' alive_pct=', round(100*sum(alive)/count(*),1))
      from proxy_checks where checked_at >= now()-interval 24 hour group by source"
myq "select concat('proto=', p.protocol, ' checks=', count(*), ' alive=', sum(alive),
                  ' alive_pct=', round(100*sum(alive)/count(*),1))
      from proxy_checks c join proxies p on p.id=c.proxy_id
      where c.checked_at >= now()-interval 24 hour and c.source='api-prober' and c.stage is not null
      group by p.protocol"

sec "3 失败分类（24h，含 Inconclusive 占比）"
myq "select concat('stage=', ifnull(stage,'-'), ' kind=', ifnull(error_kind,'-'),
                  ' n=', count(*), ' alive=', sum(alive))
      from proxy_checks where checked_at >= now()-interval 24 hour and alive=0
      group by stage, error_kind order by count(*) desc"
myq "select concat('inconclusive_share_24h=', round(100*sum(error_kind='echo-reject')/count(*),1), '%',
                  ' inconclusive_n=', sum(error_kind='echo-reject'), ' fail_n=', count(*))
      from proxy_checks where checked_at >= now()-interval 24 hour and alive=0"

sec "4 隧道档位（24h 写库口径）"
# 注意：派生列必须放进子查询再分组，直接 group by ifnull(...) 在
# only_full_group_by 下会整条报错（表现为「这一段什么都没打印」）。
myq "select concat('tunnel_kind=', k, ' n=', n) from (
       select ifnull(nullif(tunnel_kind,''),'(未探)') k, count(*) n
       from proxy_checks where checked_at >= now()-interval 24 hour
       group by 1) t order by n desc"

sec "5 available 桶 24h 真值（按代理计数）"
myq "with agg as (select proxy_id, max(alive) anyalive, sum(alive) al, count(*) n
                  from proxy_checks where checked_at >= now()-interval 24 hour
                    and source='api-prober' and stage is not null group by proxy_id)
      select concat('available_proxies=', count(*),
                    ' alive_ever=', sum(a.anyalive=1),
                    ' always_dead=', sum(a.al=0),
                    ' alive_ever_pct=', round(100*sum(a.anyalive=1)/count(*),1))
      from agg a join proxies p on p.id=a.proxy_id where p.status='available'"
myq "with agg as (select proxy_id, max(alive) anyalive, sum(alive) al, count(*) n
                  from proxy_checks where checked_at >= now()-interval 24 hour
                    and source='api-prober' and stage is not null group by proxy_id)
      select concat('proto=', p.protocol,
                    ' always_dead=', sum(a.al=0), ' always_alive=', sum(a.al=a.n),
                    ' flapping=', sum(a.al>0 and a.al<a.n),
                    ' flapping_pct=', round(100*sum(a.al>0 and a.al<a.n)/count(*),1))
      from agg a join proxies p on p.id=a.proxy_id where p.status='available'
      group by p.protocol"

sec "6 误杀矩阵：1/2/3 轮口径（判死点后 30 分钟内是否又观测到活）"
for K in 1 2 3; do
  myq "
WITH w AS (
 SELECT c.proxy_id, c.checked_at, c.alive, p.protocol,
   COUNT(*) OVER (PARTITION BY c.proxy_id ORDER BY c.checked_at, c.id ROWS BETWEEN $((K-1)) PRECEDING AND CURRENT ROW) cnt,
   SUM(c.alive)   OVER (PARTITION BY c.proxy_id ORDER BY c.checked_at, c.id ROWS BETWEEN $((K-1)) PRECEDING AND CURRENT ROW) s
 FROM proxy_checks c JOIN proxies p ON p.id=c.proxy_id
 WHERE c.checked_at >= now()-interval 24 hour AND c.source='api-prober' AND p.status='available'),
kills AS (SELECT proxy_id, protocol, checked_at FROM w WHERE cnt=$K AND s=0),
nxt AS (SELECT k.proxy_id, k.protocol, (
   SELECT c2.alive FROM proxy_checks c2
   WHERE c2.proxy_id=k.proxy_id AND c2.checked_at > k.checked_at
     AND c2.checked_at <= k.checked_at + interval 30 minute
   ORDER BY c2.checked_at LIMIT 1) first_after
 FROM kills k)
SELECT concat('K=$K proto=', protocol, ' kills=', count(*), ' later_alive=', sum(first_after=1),
              ' no_obs=', sum(first_after IS NULL),
              ' kill_err_pct=', round(100*sum(first_after=1)/nullif(sum(first_after IS NOT NULL),0),1))
FROM nxt GROUP BY protocol"
done

sec "7 判活可靠性：连续 k 次全活后，下一次仍活的比例"
for K in 1 2 3 4; do
  myq "
WITH w AS (
 SELECT c.proxy_id, c.alive, p.protocol,
   COUNT(*) OVER (PARTITION BY c.proxy_id ORDER BY c.checked_at, c.id ROWS BETWEEN $((K-1)) PRECEDING AND CURRENT ROW) cnt,
   SUM(c.alive) OVER (PARTITION BY c.proxy_id ORDER BY c.checked_at, c.id ROWS BETWEEN $((K-1)) PRECEDING AND CURRENT ROW) s,
   LEAD(c.alive,1) OVER (PARTITION BY c.proxy_id ORDER BY c.checked_at, c.id) nxt
 FROM proxy_checks c JOIN proxies p ON p.id=c.proxy_id
 WHERE c.checked_at >= now()-interval 24 hour AND c.source='api-prober' AND c.stage IS NOT NULL
   AND p.status='available')
SELECT concat('K=$K proto=', protocol, ' after_k_pass=', count(*), ' still_alive=', sum(nxt=1),
              ' no_obs=', sum(nxt IS NULL),
              ' next_alive_pct=', round(100*sum(nxt=1)/nullif(count(*)-sum(nxt IS NULL),0),1))
FROM w WHERE cnt=$K AND s=$K GROUP BY protocol"
done

sec "8 回显站维度：egress 阶段失败是否集中在某一站（限流 vs 候选自身）"
myq "select concat('echo_host=', ifnull(echo_host,'-'), ' fail_n=', count(*))
      from proxy_checks where checked_at >= now()-interval 24 hour and alive=0 and stage='egress'
      group by echo_host order by count(*) desc"

sec "9 Inconclusive 语义核查：general 阶段 echo-reject 的代理是否其实有决定性失败证据"
myq "with ge as (select distinct proxy_id from proxy_checks
                 where checked_at >= now()-interval 24 hour and alive=0 and stage='general' and error_kind='echo-reject'),
      gc as (select distinct proxy_id from proxy_checks
             where checked_at >= now()-interval 24 hour and alive=0 and stage='general' and error_kind='connect'),
      al as (select distinct proxy_id from proxy_checks
             where checked_at >= now()-interval 24 hour and alive=1)
select concat('ge_proxies=', count(*), ' also_general_connect=', sum(gc.proxy_id is not null),
              ' also_alive=', sum(al.proxy_id is not null))
from ge left join gc on gc.proxy_id=ge.proxy_id left join al on al.proxy_id=ge.proxy_id"

sec "10 死库存：判死原因、24h 探测覆盖与捞回缺口"
myq "select concat('dead_n=', count(*)) from proxies where status='dead'"
myq "select concat('dead_reason_class=',
                  case when dead_reason like '[connect%' then 'connect'
                       when dead_reason like '[echo%' then 'echo-reject'
                       when dead_reason like '[tunnel%' then 'tunnel'
                       when dead_reason is null or dead_reason='' then '(空)'
                       else left(dead_reason,16) end,
                  ' n=', count(*))
      from proxies where status='dead' group by 1 order by count(*) desc limit 8"
myq "select concat('dead_probed_24h=', count(distinct c.proxy_id), ' probes=', count(*), ' alive=', sum(c.alive))
      from proxy_checks c join proxies p on p.id=c.proxy_id
      where p.status='dead' and c.checked_at >= now()-interval 24 hour"
myq "select concat('dead_due_now=', sum(next_probe_at <= now()), ' dead_future=', sum(next_probe_at > now()))
      from proxies where status='dead'"

sec "11 当前派发资格（available + 30min 新鲜 + 最后一次 alive）"
myq "with lastc as (select c.proxy_id, c.alive, c.checked_at from (
       select proxy_id, max(checked_at) mx from proxy_checks group by proxy_id) m
       join proxy_checks c on c.proxy_id=m.proxy_id and c.checked_at=m.mx)
      select concat('proto=', p.protocol, ' avail=', count(*),
                    ' fresh30m=', sum(l.checked_at >= now()-interval 30 minute),
                    ' fresh_and_alive=', sum(l.checked_at >= now()-interval 30 minute and l.alive=1))
      from proxies p left join lastc l on l.proxy_id=p.id where p.status='available'
      group by p.protocol"

sec "12 探测密度：30min 窗口内同一代理被探测次数"
myq "select concat('probes_in_30m=', cnt, ' proxies=', count(*))
      from (select proxy_id, count(*) cnt from proxy_checks
            where checked_at >= now()-interval 30 minute group by proxy_id) x
      group by cnt order by cnt"
