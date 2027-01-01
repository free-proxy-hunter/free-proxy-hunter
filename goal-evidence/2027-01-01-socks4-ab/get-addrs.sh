#!/bin/bash
# 取一批**在役** socks4 代理地址（JSON 数组），供 A/B 程序当输入。
#
# 只读。在 vps-lax 上运行：
#   bash get-addrs.sh > /tmp/socks4_addrs.json
#   /tmp/socks4ab-bin < /tmp/socks4_addrs.json
#
# DB 口令从 api-server 配置读取、写进 600 权限的临时 cnf，不打印。
set -u
CFGW=${CFGW:-/opt/fph/api-server/configs/config.yaml}
LIMIT=${LIMIT:-60}
PW=$(grep -o "password: .*" "$CFGW" | head -1 | sed 's/password: //;s/["]//g' | tr -d '\r\n')
CNF=$(mktemp); chmod 600 "$CNF"; printf '[client]\npassword=%s\n' "$PW" > "$CNF"
trap 'rm -f "$CNF"' EXIT
timeout 30 mysql --defaults-file="$CNF" free_proxy_hunter -N -B -e \
 "select concat(ip,':',port) from proxies
  where protocol='socks4' and status='available'
  order by rand() limit $LIMIT" 2>/dev/null \
 | awk '{printf "\"%s\",", $0}' | sed 's/,$//' | sed 's/.*/[&]/'
