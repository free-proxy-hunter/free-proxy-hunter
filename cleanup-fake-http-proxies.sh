#!/bin/bash
# 清洗代理池里的 http「代理」误报（2026-11-19 事故）。
#
# 背景：准入判据曾等价于「端口能返回 2xx」+「出口 IP 变了」，导致 41% 的
# Cloudflare 边缘 IP 与大量不转发代理被收成 available。判据已在
# free-proxy-scanner 修复（forward_proof_real.go），但库存仍是脏的。
#
# 本脚本用修复后的二进制逐条复验，把无法通过转发证明的 http 记录置 dead。
#
# 用法：
#   ./cleanup-fake-http-proxies.sh scan  [数量]   # 只复验并出报告（默认 500）
#   ./cleanup-fake-http-proxies.sh apply [数量]   # 复验并把不合格记录置 dead
#
# 置 dead 而不是删除：保活机制会在 12 小时后重新复验 dead 记录
# （api-server keepaliveDeadRetryHours），误判可以自动复活。
set -euo pipefail

MODE="${1:-scan}"
LIMIT="${2:-500}"
DB_HOST="${FPH_DB_HOST:-local-server-002}"
DB_PORT="${FPH_DB_PORT:-30306}"
DB_USER="${FPH_DB_USER:-root}"
DB_PASS="${FPH_DB_PASS:-nopasswd}"
DB_NAME="${FPH_DB_NAME:-free_proxy_hunter}"
SCANNER_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/free-proxy-scanner"
OUT="$(mktemp /tmp/fph-cleanup-XXXXXX)"

MYSQL="mysql -h $DB_HOST -P $DB_PORT -u $DB_USER -p$DB_PASS $DB_NAME -N -B"

echo "[$(date '+%F %T')] 模式=$MODE 抽样上限=$LIMIT"

# 1) 取候选：status=available 的 http 代理
$MYSQL -e "SELECT CONCAT(ip,':',port,':http') FROM proxies
           WHERE protocol='http' AND status='available'
           ORDER BY last_check_time ASC LIMIT $LIMIT;" 2>/dev/null > "$OUT.cands"
TOTAL=$(wc -l < "$OUT.cands")
echo "候选 $TOTAL 条"
[ "$TOTAL" -eq 0 ] && { echo "没有待复验的 http 代理"; exit 0; }

# 2) 用与扫描器相同的判据复验
cd "$SCANNER_DIR"
go build -o "$OUT.bin" ./cmd/verify_proxies
echo "开始复验（并发 8，单条超时 10s）..."
"$OUT.bin" -list-file "$OUT.cands" -concurrency 8 -timeout 10s > "$OUT.result" 2> "$OUT.summary" || true
cat "$OUT.summary"

grep '^PASS' "$OUT.result" | cut -f2 > "$OUT.pass" || true
grep '^FAIL' "$OUT.result" | cut -f2 > "$OUT.fail" || true
PASS_N=$(wc -l < "$OUT.pass")
FAIL_N=$(wc -l < "$OUT.fail")
echo "复验结果：通过 $PASS_N，不通过 $FAIL_N"

if [ "$MODE" != "apply" ]; then
  echo
  echo "（scan 模式，未改动数据库）"
  echo "不通过样本（前 20 条）："
  head -20 "$OUT.fail" | sed 's/^/  /'
  echo
  echo "结果明细：$OUT.result"
  exit 0
fi

# 3) apply：不合格记录置 dead
echo
echo "开始把 $FAIL_N 条不合格记录置为 dead..."
while IFS=: read -r ip port proto; do
  [ -z "${ip:-}" ] && continue
  $MYSQL -e "UPDATE proxies SET status='dead', consecutive_failures=GREATEST(consecutive_failures,3),
             last_check_time=NOW(), updated_at=NOW()
             WHERE ip='$ip' AND port=$port AND protocol='$proto';" 2>/dev/null
done < "$OUT.fail"

LEFT=$($MYSQL -e "SELECT COUNT(*) FROM proxies WHERE protocol='http' AND status='available';" 2>/dev/null)
echo "[$(date '+%F %T')] 完成。http/available 剩余 $LEFT 条。"
echo "明细：$OUT.result"
