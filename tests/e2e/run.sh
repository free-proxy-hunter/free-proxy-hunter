#!/usr/bin/env bash
# 池 API 黑盒回归的一键入口（供 CI / 每次改动后手动跑）。
#
# ## 它做什么
#
#   1. 探测 api-server / 网关 / SOCKS5 是否就绪；
#   2. 跑 tests/e2e/test_pool_api.py 的全部用例；
#   3. 打印汇总，用退出码表达结果（硬断言失败 = 非零）。
#
# ## 不做什么
#
#   - 不起/不停任何服务（服务由 pm2 托管，见 ecosystem.config.js / ADR-0006）；
#   - 不写数据库（所有 DB 访问都是 SELECT，取一把有效 API Key）。
#
# ## 用法
#
#   tests/e2e/run.sh                          # 本机生产实例
#   tests/e2e/run.sh --api http://127.0.0.1:53371 --gateway 53373 --socks 53374
#   FPH_DB_HOST=... tests/e2e/run.sh         # 换数据库
#
# 退出码：0 = 全部硬断言通过；1 = 有硬断言失败；2 = 环境未就绪。

set -uo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

API="${FPH_E2E_API:-http://127.0.0.1:53361}"
GATEWAY_PORT="${FPH_E2E_GATEWAY_PORT:-53363}"
SOCKS_PORT="${FPH_E2E_SOCKS_PORT:-53364}"

while [ $# -gt 0 ]; do
  case "$1" in
    --api)     API="$2"; shift 2 ;;
    --gateway) GATEWAY_PORT="$2"; shift 2 ;;
    --socks)   SOCKS_PORT="$2"; shift 2 ;;
    -h|--help)
      sed -n '2,22p' "$0" | sed 's/^# \{0,1\}//'
      exit 0 ;;
    *) echo "未知参数: $1" >&2; exit 2 ;;
  esac
done

step() { printf '\n\033[1m== %s ==\033[0m\n' "$*"; }

step "预检：实例健康"
if ! curl -fsS -m 5 "$API/health" >/dev/null 2>&1; then
  echo "  ✗ $API/health 不可达（api-server 没在跑？）" >&2
  exit 2
fi
echo "  ✓ $API/health 200"
# 网关只检查端口在监听，不发请求（探测本身会消耗一次上游拨号）。
if ! (exec 3<>"/dev/tcp/127.0.0.1/$GATEWAY_PORT") 2>/dev/null; then
  echo "  ✗ 网关端口 $GATEWAY_PORT 未监听" >&2
  exit 2
fi
echo "  ✓ 网关 $GATEWAY_PORT 在监听"

step "回归用例"
cd "$ROOT/tests/e2e"
FPH_E2E_API="$API" \
FPH_E2E_GATEWAY_PORT="$GATEWAY_PORT" \
FPH_E2E_SOCKS_PORT="$SOCKS_PORT" \
python3 test_pool_api.py
rc=$?

if [ "$rc" -eq 0 ]; then
  echo
  echo "✅ 池 API 回归通过"
else
  echo
  echo "❌ 池 API 回归失败（硬断言未通过，见上方明细）"
fi
exit "$rc"
