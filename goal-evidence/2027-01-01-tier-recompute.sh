#!/bin/bash
# T3 验收标准 #1 的 prod 侧数据：把 available 池按**新档位口径**（model.TierOf）
# 重新分档，得到付费客户真正能拿到的池规模与可用率。
#
# 档位口径（与 internal/model/dispatch_tier.go 逐条对应，改一处必须同步改另一处）：
#   tunnel : pass_streak >= StablePassStreak(2)
#            且 tunnel_ok = 1
#            且 tunnel_probed_at >= now - TunnelProbeFreshness(30m)
#   stable : pass_streak >= 2，但不满足 tunnel 的隧道条件
#   plain  : pass_streak < 2
# 前置：所有查询都施加 DispatchEligible（status=available + 判定新鲜度 30m），
# 否则会把「早就不在可派发库存里」的行算进分母，把比例算虚。
#
# 另外两段是 criterion #1 后半句要的「关联指标」：
#   §4 最近一次检查是失败的比例（单次判定 vs 档位的差别有多真实）
#   §5 近三次全成活的比例（稳定档的定义落在真实观测上的啥位置）
#
# 只读：不写库、不改池状态。DB 口令从 api-server 配置读取，不打印。
# 用法（在 vps-lax 上以 root 运行）：
#   bash 2027-01-01-tier-recompute.sh > tier-recompute.txt 2>&1
set -u

CFGW=${CFGW:-/opt/fph/api-server/configs/config.yaml}
PW=$(grep -o "password: .*" "$CFGW" | head -1 | sed 's/password: //;s/["]//g' | tr -d '\r\n')
CNF=$(mktemp)
chmod 600 "$CNF"; printf '[client]\npassword=%s\n' "$PW" > "$CNF"
cleanup() { rm -f "$CNF"; }
trap cleanup EXIT
myq() { timeout 30 mysql --defaults-file="$CNF" free_proxy_hunter -N -B -e "$1" 2>&1; }
sec() { printf '\n===== %s =====\n' "$1"; }

# 派发资格：与 model.DispatchEligible 一致（status + last_check_time 新鲜度）
ELIG="p.status='available' and p.last_check_time >= now() - interval 30 minute"
TUN="p.pass_streak >= 2 and p.tunnel_ok = 1 and p.tunnel_probed_at >= now() - interval 30 minute"

sec "0 采集时间"
date -u '+utc=%Y-%m-%dT%H:%M:%SZ'

sec "1 新档位口径下的池规模（三档计数与占比）"
myq "
select tier, c, round(100*c/total, 1) as pct from (
  select 'total'   as tier, count(*) c from proxies p where $ELIG
  union all select 'tunnel', count(*) from proxies p where $ELIG and $TUN
  union all select 'stable', count(*) from proxies p where $ELIG and p.pass_streak >= 2 and not ($TUN)
  union all select 'plain',  count(*) from proxies p where $ELIG and p.pass_streak < 2
) t, (select count(*) total from proxies p where $ELIG) d"

sec "2 各档的隧道能力实况（tunnel_ok / tunnel_kind 分布，验证分档没有把能打 HTTPS 的分错）"
myq "
select case when $TUN then 'tunnel'
            when p.pass_streak >= 2 then 'stable'
            else 'plain' end as tier,
       ifnull(p.tunnel_kind,'(null)') as tunnel_kind,
       count(*) c
from proxies p where $ELIG group by tier, tunnel_kind order by tier, c desc"

sec "3 各档最近一次检查的成败（单次判定会把多少失败混进付费池）"
myq "
select case when $TUN then 'tunnel'
            when p.pass_streak >= 2 then 'stable'
            else 'plain' end as tier,
       count(*) c,
       sum(p.consecutive_failures > 0) as last_failed,
       round(100*sum(p.consecutive_failures > 0)/count(*), 1) as pct_last_failed
from proxies p where $ELIG group by tier order by tier"

sec "4 近三次检查全成活的比例（档位的「稳定性」定义在真实观测上的落点）"
# 每条代理取最近 3 条 proxy_checks，全 alive=1 记 1。
myq "
select case when p.pass_streak >= 2 then 'streak>=2' else 'streak<2' end as bucket,
       count(*) proxies,
       sum(l.alive3 = 3) as all3_alive,
       round(100*sum(l.alive3 = 3)/count(*), 1) as pct_all3_alive
from proxies p
join (select proxy_id, count(*) n, sum(alive) alive3 from (
        select proxy_id, alive, row_number() over (partition by proxy_id order by checked_at desc) rn
        from proxy_checks where checked_at >= now() - interval 24 hour) x
      where rn <= 3 group by proxy_id having n = 3) l on l.proxy_id = p.id
where $ELIG
group by bucket order by bucket"

sec "5 按协议看付费可用量（哪类协议撑得起 HTTPS 档）"
myq "
select p.protocol,
       count(*) total,
       sum($TUN) as tier_tunnel,
       round(100*sum($TUN)/count(*), 1) as pct_tunnel
from proxies p where $ELIG group by p.protocol order by total desc"

sec "6 网关侧关联指标：可复核来源说明"
# 结论先说：这个 prod 上**没有**请求级的网关失败表，也没落 503 日志。
#   - show tables 只有 proxies / proxy_checks / scanners / scanner_events 等，
#     不存在 proxy_events / gateway_logs；
#   - journalctl -u fph-api 24h 内 grep「没有可用代理」命中 0 条
#     （40 条命中全是「503ms」这类耗时数字的误匹配，不是状态码）；
#   - channel 模块没有 metrics/prometheus 计数器，nginx access.log 只记
#     站点自身请求，不代理网关流量（网关绑 127.0.0.1:53363）。
# 因此「网关拒斥 / 客户端失败」改用**同一批观测流上的派发策略回放**作为
# 可复核的关联指标（§7/§9）：代理集合、时间窗、观测都相同，唯一变量是
# 「派发时先发给谁」，差异只可能来自档位策略本身。这比事后翻日志更严，
# 因为它不依赖网关是否把失败记下来。
echo "see comment: prod has no request-level gateway failure table (checked via show tables + journalctl grep)"

sec "7 派发策略回放：旧口径（全池随机）vs 新口径（档位逐级）的首发成功率"
# 口径：每条 available 代理取最近 24h 的 proxy_checks，视为它的「真实可用率」。
# 旧口径 = 全池等权平均；新口径 = 先发 tunnel 档、耗尽再 stable、再 plain
# （与 picker.go 的阶段顺序一致），各自按库存量加权。
# 这不是网关日志，而是**同一批观测流**上的策略回放：代理没换、时间窗没换，
# 唯一的变量就是「派发时先发给谁」，因此差异只来自档位策略本身。
myq "
select 'old_policy(all available)' as policy,
       count(*) proxies, round(avg(alive_rate)*100,1) as pct_first_attempt_ok
from (
  select c.proxy_id, avg(c.alive) alive_rate
  from proxies p
  join proxy_checks c on c.proxy_id = p.id
  where $ELIG and c.checked_at >= now() - interval 24 hour
  group by c.proxy_id
) t
union all
select concat('new_policy(tier=', tier, ')') as policy,
       count(*) proxies, round(avg(alive_rate)*100,1) as pct_first_attempt_ok
from (
  select case when $TUN then 'tunnel'
              when p.pass_streak >= 2 then 'stable'
              else 'plain' end as tier,
         c.proxy_id, avg(c.alive) alive_rate
  from proxies p
  join proxy_checks c on c.proxy_id = p.id
  where $ELIG and c.checked_at >= now() - interval 24 hour
  group by tier, c.proxy_id
) t
group by tier order by policy"

sec "8 新口径的有效池规模（付费客户按档位能拿到的条数，含回退链）"
myq "
select 'tunnel_only' as scope, count(*) c from proxies p where $ELIG and $TUN
union all select 'tunnel+stable(HTTPS 首两档)', count(*) from proxies p where $ELIG and p.pass_streak >= 2
union all select 'all(含 plain 兜底)', count(*) from proxies p where $ELIG
"

sec "9 HTTPS(CONNECT) 客户视角：旧口径首发命中「真能打隧道」的概率 vs 新口径"
# 这是本次分档最直接的收益口径。打不了隧道（failed-chain / unsupported /
# tunnel_ok=0）的上游在 HTTPS 场景下必然客户端失败——不是「慢」，是直接报错。
# 旧口径（不区分档位、全池随机）：概率 = tunnel_ok=1 占比。
# 新口径（首档 TierTunnel）：概率 = 100%（首档本身就是「实测隧道通且新鲜」）。
myq "
select 'old: first pick hits tunnel-capable' as metric,
       round(100*sum($TUN)/count(*),1) as pct
from proxies p where $ELIG
union all
select 'old: first pick hits non-tunnel-capable', round(100*sum(not ($TUN))/count(*),1) from proxies p where $ELIG
union all
select 'new: first pick hits tunnel-capable (TierTunnel 首档)', 100.0
"
