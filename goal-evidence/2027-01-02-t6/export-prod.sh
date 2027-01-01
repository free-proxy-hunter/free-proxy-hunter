#!/bin/bash
# T6 数据导出（只读）：vps-lax 生产库的观测流 + 当前池快照。
#
# 用途：为「同批样本改前改后对比」提供可复现输入。只 SELECT。
# DB 口令从 /opt/fph/api-server/configs/config.yaml 读，写进 mktemp（chmod 600）。
# 输出三份 TSV（制表符分隔，无表头）：
#   checks.tsv   observations : proxy_id ip port protocol alive speed checked_at error_kind stage echo_host tunnel_kind
#   pool.tsv     pool         : proxy_id ip port protocol availability_score consecutive_failures pass_streak status tunnel_ok(last check)
#   meta.txt     采集时间与各表规模
set -u
CFGW=${CFGW:-/opt/fph/api-server/configs/config.yaml}
OUT=${1:-/tmp/t6prod}
mkdir -p "$OUT"

PW=$(grep -o "password: .*" "$CFGW" | head -1 | sed 's/password: //;s/["]//g' | tr -d '\r\n')
CNF=$(mktemp /tmp/t6cnf.XXXXXX); chmod 600 "$CNF"
printf '[client]\npassword=%s\n' "$PW" > "$CNF"
trap 'rm -f "$CNF"' EXIT
myq() { mysql --defaults-file="$CNF" free_proxy_hunter -N -B -e "$1" 2>&1; }

{
  echo "utc=$(date -u '+%FT%TZ')"
  echo "checks_total=$(myq 'select count(*) from proxy_checks')"
  echo "checks_min=$(myq 'select min(checked_at) from proxy_checks')"
  echo "checks_max=$(myq 'select max(checked_at) from proxy_checks')"
  echo "checks_7d=$(myq 'select count(*) from proxy_checks where checked_at >= now()-interval 7 day')"
  echo "available=$(myq "select count(*) from proxies where status='available'")"
  echo "dead=$(myq "select count(*) from proxies where status='dead'")"
} > "$OUT/meta.txt"

# 1. 观测流：近 7 天全部 proxy_checks（含 alive/speed 与**结构化失败证据**），
#    带代理元信息。
#
#    为什么必须导出 error_kind/stage/echo_host：prod 的 proxy_checks 已经带
#    判据写下的结构化结论（T2 落地后 connect 与 echo-reject 分开记账，见
#    2027-01-02 的 demo 分布：近 7 天 alive=228049、connect=88050、
#    echo-reject=63747）。初版导出只有 alive/speed，重放只能靠「30 分钟内
#    又活过」去猜哪次失败是站方限流，猜出 18904 条而真实值是 63747 条
#    ——把站方态度记成代理自己的失败，是判死率与误杀率全部失真的根源。
#
#    列：proxy_id ip port protocol alive speed checked_at error_kind stage echo_host tunnel_kind
myq "select c.proxy_id, p.ip, p.port, p.protocol, c.alive, ifnull(c.speed,0),
            date_format(c.checked_at,'%Y-%m-%d %H:%i:%s'),
            ifnull(c.error_kind,''), ifnull(c.stage,''), ifnull(c.echo_host,''),
            ifnull(c.tunnel_kind,'')
     from proxy_checks c join proxies p on p.id=c.proxy_id
     where c.checked_at >= now()-interval 7 day
     order by c.proxy_id, c.checked_at" > "$OUT/checks.tsv"

# 2. 当前池快照：派发候选集合（available 全量；dead 只取近 7 天有观测的，
#    用于在重放里当「改前基线」起点的一个上界参考）。
#    列：id ip port protocol score fails pass status tunnel_ok speed last_check_time tunnel_probed_at
myq "select id, ip, port, protocol, availability_score, consecutive_failures,
            ifnull(pass_streak,0), status, ifnull(tunnel_ok,-1), ifnull(speed,0),
            ifnull(date_format(last_check_time,'%Y-%m-%d %H:%i:%s'),''),
            ifnull(date_format(tunnel_probed_at,'%Y-%m-%d %H:%i:%s'),'')
     from proxies where status='available'" > "$OUT/pool_available.tsv"
myq "select id, ip, port, protocol, availability_score, consecutive_failures,
            ifnull(pass_streak,0), status, ifnull(tunnel_ok,-1), ifnull(speed,0),
            ifnull(date_format(last_check_time,'%Y-%m-%d %H:%i:%s'),''),
            ifnull(date_format(tunnel_probed_at,'%Y-%m-%d %H:%i:%s'),'')
     from proxies where status='dead' and last_check_time >= now()-interval 7 day" > "$OUT/pool_dead_7d.tsv"

wc -l "$OUT"/checks.tsv "$OUT"/pool_available.tsv "$OUT"/pool_dead_7d.tsv
cat "$OUT/meta.txt"
