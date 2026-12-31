#!/bin/bash
# 抽样实测 prod 池有效率 —— 在 vps-lax 上以 root 运行（2026-12-31 实测时用过的同一份流程）。
#
# 目的：只读地测出「status='available' 的代理里，真正能用的占多少」，不改库、不改池状态。
#      判据唯一：直接 POST 本机 api-server 的 /api/v1/scanner/probe（shared/liveness 三步判定：
#      egress 取回显 → 非 CDN 目标 nonce 回显 → 隧道能力探针，8s 预算）。
#
# 抽样规则（等量分层抽样，样本总量 = 6 个桶 × 每桶上限 25 条）：
#   来源集合 = proxies WHERE status='available'
#   分桶维度 = (protocol, ifnull(tunnel_ok,-1))
#              protocol 取 DB 原值（http / socks4 / socks5），tunnel_ok 取 1 / 0 / NULL(记 -1)
#   单桶条数 = min(25, 该桶实际条数)，桶内 ORDER BY rand() 随机
#   实测结果：131 条 = http(-1)=3, http/0=17, http/1=29, socks4/0=20, socks4/1=15,
#            socks5/0=24, socks5/1=23（http(-1) 与 http/0 桶不足 25 条，按实际条数取满）
#
# 用法：DB_PW_FILE=/root/.t5pw bash 2026-12-31-pool-sample-probe.sh /tmp/sample.tsv /tmp/results.tsv
#   $1 = 样本输出；$2 = 首轮结果输出
# 注意：DB 口令只从文件读进 mktemp 的 client 配置文件（chmod 600，用完即删），不打印、不入日志。
set -u
DB_PW_FILE=${DB_PW_FILE:-/root/.t5pw}
PER_BUCKET=${PER_BUCKET:-25}
SAMPLE=${1:-/tmp/pool-sample.tsv}
OUT=${2:-/tmp/pool-results.tsv}

PW=$(sed -e 's/^  password: *//' "$DB_PW_FILE" | tr -d '\r\n')
CNF=$(mktemp); chmod 600 "$CNF"; printf '[client]\npassword=%s\n' "$PW" > "$CNF"
trap 'rm -f "$CNF"' EXIT
myq() { mysql --defaults-file="$CNF" free_proxy_hunter -N -e "$1" 2>/dev/null; }

# ---- 1. 分桶 ----
: > "$SAMPLE"
for bucket in "http -1" "http 0" "http 1" "socks4 -1" "socks4 0" "socks4 1" "socks5 -1" "socks5 0" "socks5 1"; do
  set -- $bucket
  sql="select ip, port, protocol, ifnull(tunnel_ok,-1) from proxies
       where status='available' and protocol='$1' and ifnull(tunnel_ok,-1)=$2
       order by rand() limit $PER_BUCKET"
  myq "$sql" | awk -F'\t' '{print $1"\t"$2"\t"$3"\t"$4}' >> "$SAMPLE"
done
echo "sample_rows=$(wc -l < "$SAMPLE")"

# ---- 2. 逐条复验 ----
SID=${SID:-8903eb38-42c2-42ca-9907-b4985a08e456}
TOKEN=$(myq "select token from scanners where scanner_id='$SID' and status='online' order by last_seen_at desc limit 1")
[ -z "$TOKEN" ] && { echo "no scanner token for $SID"; exit 1; }

: > "$OUT"
while IFS=$(printf '\t') read -r ip port proto tok; do
  [ -z "$ip" ] && continue
  # 关键：protocol 必须原样透传。早期写成「http 系→none」，none 不是受支持的上游协议，
  # shared/liveness 在 egress 阶段直接返回「不支持的上游协议」，整批 http 代理被误判为死。
  body=$(printf '{"ip":"%s","port":%s,"protocol":"%s"}' "$ip" "$port" "$proto")
  resp=$(curl -s --max-time 25 -X POST http://127.0.0.1:53361/api/v1/scanner/probe \
    -H 'Content-Type: application/json' -H "X-API-Token: $TOKEN" -H "X-Scanner-ID: $SID" --data "$body")
  printf '%s\t%s\t%s\t%s\t%s\n' "$ip" "$port" "$proto" "$tok" "$resp" >> "$OUT"
done < "$SAMPLE"
echo "rows=$(wc -l < "$OUT")"
echo "汇总示例：python3 - <<'PY'
import json, collections
rows=[l.rstrip().split('\t') for l in open('$OUT')]
b=collections.defaultdict(lambda:[0,0])
for ip,port,proto,db,js in rows:
    d=json.loads(js)['data']; b[(proto,db)][0]+=1; b[(proto,db)][1]+=int(bool(d.get('alive')))
for k,v in sorted(b.items()): print(k, v[0], v[1], '%.1f%%'%(100*v[1]/v[0]))
PY"
