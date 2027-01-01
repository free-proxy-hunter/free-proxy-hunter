#!/bin/bash
# T4 网关侧端到端验证：走 127.0.0.1:53363 网关发 HTTPS CONNECT 请求，
# 统计「首发是否能建立隧道」。只输出计数与状态码，**不打印 API key**。
#
# 用法（vps-lax 上以 root）：
#   bash gateway-e2e.sh [轮数] [目标URL]
# 默认 20 轮，目标 https://api.ipify.org/
set -u
ROUNDS=${1:-20}
TARGET=${2:-https://api.ipify.org/}
CFGW=${CFGW:-/opt/fph/api-server/configs/config.yaml}
GW=http://127.0.0.1:53363

# 从库读 active key 到变量，绝不 echo。
PW=$(grep -o "password: .*" "$CFGW" | head -1 | sed 's/password: //;s/["]//g' | tr -d '\r\n')
CNF=$(mktemp); chmod 600 "$CNF"
printf '[client]\npassword=%s\n' "$PW" > "$CNF"
KEY=$(timeout 20 mysql --defaults-file="$CNF" free_proxy_hunter -N -B \
        -e "select \`key\` from api_keys where status='active' limit 1" 2>/dev/null | tr -d '\r\n')
rm -f "$CNF"
[ -n "$KEY" ] || { echo "no active api key"; exit 1; }
echo "api_key_len=${#KEY}"

utc=$(date -u '+%Y-%m-%dT%H:%M:%SZ')
echo "rounds=$ROUNDS target=$TARGET utc=$utc"

ok=0; fail=0; codes=""
for i in $(seq 1 "$ROUNDS"); do
  # -x 走网关，-U key: 传 Basic（密码位是 options，空串即可）
  out=$(timeout 45 curl -s -m35 -o /dev/null \
        -w '%{http_code} %{time_total}' \
        -x "$GW" -U "$KEY:" "$TARGET" 2>&1)
  rc=$?
  code=$(echo "$out" | awk '{print $1}')
  t=$(echo "$out" | awk '{print $2}')
  if [ "$rc" -eq 0 ] && [ "$code" = "200" ]; then
    ok=$((ok+1)); codes="$codes $code($t)"
  else
    fail=$((fail+1)); codes="$codes ${code:-ERR$rc}"
  fi
done

total=$((ok+fail))
echo "first_attempt_ok=$ok/$total"
echo "first_attempt_fail=$fail/$total"
[ "$total" -gt 0 ] && awk -v o="$ok" -v t="$total" 'BEGIN{printf "pct_ok=%.1f\n", 100*o/t}'
echo "per_round:$(echo $codes | fold -w 200)"
