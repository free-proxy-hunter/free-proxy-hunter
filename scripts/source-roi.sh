#!/usr/bin/env bash
# 代理发现路径的投入产出对比。
#
# 回答「公开列表 vs CIDR 盲扫，哪个更划算」——扫描算力该往哪条路径倾斜。
# 两条路径的 source 字段由扫描器显式上报（scan-list / scan-cidr），
# 见 docs/ARCHITECTURE.md 与 scanner 的 SourceScanList/SourceScanCIDR 常量。
#
# 用法：./scripts/source-roi.sh [数据库名]
# 依赖：mysql 客户端；连接参数从环境变量读（默认取自 api-server 配置）。

set -uo pipefail

DB="${1:-free_proxy_hunter}"
DB_HOST="${FPH_DB_HOST:-local-server-002}"
DB_PORT="${FPH_DB_PORT:-30306}"
DB_USER="${FPH_DB_USER:-root}"
: "${MYSQL_PWD:=${FPH_DB_PASS:-nopasswd}}"
export MYSQL_PWD

q() { mysql -h"$DB_HOST" -P"$DB_PORT" -u"$DB_USER" "$DB" -e "$1"; }

echo "=========== 按发现路径的库存与可用率 ==========="
q "
SELECT source,
       COUNT(*)                                   AS total,
       SUM(status='available')                    AS avail,
       ROUND(100*SUM(status='available')/COUNT(*),2) AS avail_pct,
       ROUND(AVG(speed))                          AS avg_ms,
       MIN(created_at)                            AS first_seen,
       MAX(created_at)                            AS last_new
FROM proxies
GROUP BY source
ORDER BY total DESC;
"

echo
echo "=========== 近 7 天新增（看哪条路径在持续产出）==========="
q "
SELECT source,
       DATE(created_at) AS day,
       COUNT(*) AS new_rows,
       SUM(status='available') AS avail
FROM proxies
WHERE created_at > NOW() - INTERVAL 7 DAY
GROUP BY source, DATE(created_at)
ORDER BY day DESC, source;
"

echo
echo "提示："
echo "  - CIDR 盲扫的真实 ROI 看近7天新增；历史库存（10月）不代表当前产出。"
echo "  - 若某路径近 7 天 new_rows=0，说明该路径已停止产出或算力被关掉。"
