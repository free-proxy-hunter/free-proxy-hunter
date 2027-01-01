#!/bin/bash
# 只读实测「同一候选经两个不同回显站取到的出口 IP 是否一致」。
#
# 目的：为「多站一致性判活」这条规则提供真实分布。判据目前一轮只信第一个
# 取成功的回显站；如果要把它改成「两站 IP 相同才判活」，就必须先知道：
#   1) 一致率到底有多高（接近 100% → 这条门槛没有区分力，只是白花预算）；
#   2) 不一致时是什么形态（站方返回错误页 IP / 候选侧改写 / 两者都正常但出口运营商级 NAT 轮换）。
#
# 口径：用 curl 经候选直取两个回显站，**不经过 shared/liveness**，避免把
# 判据自身的分类逻辑混进来。curl 支持 http / socks4 / socks5 三种上游。
#
# 用法（vps-lax 上以 root）：
#   bash 2027-01-01-two-site-agreement.sh [每协议条数] [输出文件]
# 只 SELECT；不写库、不改池。DB 口令从 api-server 配置读，写进 mktemp 的
# client 配置文件（chmod 600，用完即删），不打印。
set -u
PER_PROTO=${1:-20}
OUT=${2:-/tmp/two-site.tsv}
CFGW=${CFGW:-/opt/fph/api-server/configs/config.yaml}

PW=$(grep -o "password: .*" "$CFGW" | head -1 | sed 's/password: //;s/["]//g' | tr -d '\r\n')
CNF=$(mktemp); chmod 600 "$CNF"; printf '[client]\npassword=%s\n' "$PW" > "$CNF"
trap 'rm -f "$CNF"' EXIT
myq() { mysql --defaults-file="$CNF" free_proxy_hunter -N -B -e "$1" 2>/dev/null; }

SITE_A=${SITE_A:-http://ident.me}
SITE_B=${SITE_B:-http://ipv4.icanhazip.com}
TIMEOUT=${TIMEOUT:-10}

utc=$(date -u '+%Y-%m-%dT%H:%M:%SZ')
# 站点 URL 里只有 scheme://host，取 host 用于日志（不打印完整 URL 无所谓，都是公网站点）。
host_of() { echo "${1#*://}" | sed 's#/.*##'; }

# ---- 1. 抽样：available 池按协议分层随机 ----
: > "$OUT"
for proto in http socks4 socks5; do
  myq "select ip, port, protocol from proxies
       where status='available' and protocol='$proto' order by rand() limit $PER_PROTO" >> "$OUT"
done
echo "sample_rows=$(wc -l < "$OUT") utc=$utc site_a=$(host_of "$SITE_A") site_b=$(host_of "$SITE_B")"

# ---- 2. 逐条取两站 ----
: > "$OUT.result"
while IFS=$(printf '\t') read -r ip port proto; do
  [ -z "$ip" ] && continue
  case "$proto" in
    http)  px="http://$ip:$port" ;;
    socks4) px="socks4://$ip:$port" ;;
    socks5) px="socks5h://$ip:$port" ;;
    *) continue ;;
  esac
  a=$(timeout $((TIMEOUT+2)) curl -s -m "$TIMEOUT" -x "$px" "$SITE_A" 2>/dev/null | head -c 200 | tr -d '\r\n\t')
  b=$(timeout $((TIMEOUT+2)) curl -s -m "$TIMEOUT" -x "$px" "$SITE_B" 2>/dev/null | head -c 200 | tr -d '\r\n\t')
  printf '%s\t%s\t%s\t%s\t%s\n' "$proto" "$ip" "$port" "$a" "$b" >> "$OUT.result"
done < "$OUT"

echo "done_rows=$(wc -l < "$OUT.result")"

# ---- 3. 汇总 ----
python3 - "$OUT.result" <<'PY'
import re, sys
IPS = re.compile(r'\b(?:\d{1,3}\.){3}\d{1,3}\b')
def pick(s):
    # 与 ipcheck ParseIPFromResponse 同口径：先取 JSON 字段，再回退首个 IPv4。
    for m in re.finditer(r'"(?:ip|origin|query)"\s*:\s*"(\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3})', s):
        return m.group(1)
    m = IPS.search(s)
    return m.group(0) if m else ''

rows = [l.rstrip('\n').split('\t') for l in open(sys.argv[1])]
from collections import Counter
c = Counter(); by = {}
for proto, ip, port, a, b in rows:
    ia, ib = pick(a), pick(b)
    key = (proto, bool(ia), bool(ib), bool(ia) and ia == ib)
    c[key] += 1
    by.setdefault(proto, Counter())[key[1:]] += 1
print('total', len(rows))
print('--- 按协议：a_ok / b_ok / 两者都取到且 IP 相同 ---')
for proto, cc in sorted(by.items()):
    both = (1, 1, 1); one = (1, 1, 0)
    print(proto, 'both_ok_agree=%d' % cc.get(both, 0),
          'both_ok_disagree=%d' % cc.get(one, 0),
          'only_a=%d' % cc.get((1, 0, 0), 0),
          'only_b=%d' % cc.get((0, 1, 0), 0),
          'neither=%d' % cc.get((0, 0, 0), 0))
both_ok = sum(v for k, v in c.items() if k[1] and k[2])
agree = sum(v for k, v in c.items() if k[1] and k[2] and k[3])
print('both_ok=%d agree=%d disagree=%d' % (both_ok, agree, both_ok - agree))
if both_ok:
    print('agreement_pct=%.1f' % (100.0 * agree / both_ok))
PY
