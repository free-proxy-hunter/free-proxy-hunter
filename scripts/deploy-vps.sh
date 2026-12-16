#!/usr/bin/env bash
# 免费代理猎手 —— 部署到国外 VPS（vps-lax）的一键脚本。
#
# ## 与 scanner 部署的区别（红线）
#
# 本脚本**只部署应用**（api-server + 前端静态站），**不部署 scanner**。
# vps-lax 同时是 scanner 的生产黑名单主机（见 scanner-supervisor.sh 的
# PROD_HOSTS_RE）——扫描流量对它的公网声誉/备案有真实封禁风险，那条红线
# 不变。这里部署的是「控制面板 + API + 本地数据库」，属正常业务负载。
#
# ## 形态
#
#   - 远端：Ubuntu 22.04，已装 MySQL 8.0（只监听 127.0.0.1:3306）、nginx
#   - api-server：/opt/fph/api-server（systemd 单元 fph-api，监听 0.0.0.0:53361）
#   - 前端静态站：/opt/fph/web（nginx 高位端口 18080，反代 /api/ 与 /health）
#   - 80/443 已被 myaigchub 主站占用，**绝不能动**；本应用一律走 18080。
#
# ## 用法
#
#   scripts/deploy-vps.sh                # 构建 + 分发 + 重启 + 健康检查
#   scripts/deploy-vps.sh --web-only     # 只更新前端
#   scripts/deploy-vps.sh --api-only     # 只更新 api-server
#   scripts/deploy-vps.sh --dump-db      # 额外用本机 K8s MySQL 重导远端库（覆盖！）
#
# 目标主机默认 vps-lax（~/.ssh/config 已有免密），可用 VPS_HOST 覆盖。
#
# ## 生产环境唯一性（2026-12-16 事故后新增红线）
#
# 本服务的 **prod 环境只有洛杉矶 vps-lax（192.238.245.22）一台**。
# 曾经把整站（api-server + MySQL + 前端）错放到阿里云 aigchub-001 上，
# 抢了 `fph.zhaixingren.cn:8443` 这个公网入口，是一件真实的生产事故；
# 该机部署已于 2026-12-16 全量拆除（systemd/容器/目录/安全组/DNS 均清理）。
# **aigchub-001 是既有业务机（托管几十个站点与容器），永远不得再放本服务。**
# 下面的白名单是机械防护：VPS_HOST 不在白名单内直接退出，不发起任何 SSH。

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
HOST="${VPS_HOST:-vps-lax}"
WEB_PORT="${VPS_WEB_PORT:-18080}"
SSH_OPTS=(-o BatchMode=yes -o ConnectTimeout=10)

# 允许部署的目标主机别名（唯一生产机）。
ALLOWED_HOSTS='vps-lax'
if [[ " $ALLOWED_HOSTS " != *" $HOST "* ]]; then
  printf '\033[1;31m✗ 拒绝部署：%s 不是本服务的生产机\033[0m\n' "$HOST" >&2
  printf '  允许的目标：%s（洛杉矶 192.238.245.22）\n' "$ALLOWED_HOSTS" >&2
  printf '  aigchub-001 等既有业务机禁止部署本服务。\n' >&2
  exit 1
fi

MODE="both"
DUMP_DB=0
for arg in "$@"; do
  case "$arg" in
    --web-only) MODE="web" ;;
    --api-only) MODE="api" ;;
    --dump-db)  DUMP_DB=1 ;;
    *) echo "未知参数: $arg" >&2; exit 2 ;;
  esac
done

step() { printf '\n\033[1;36m==> %s\033[0m\n' "$*"; }
fail() { printf '\033[1;31m✗ %s\033[0m\n' "$*" >&2; exit 1; }

step "预检：SSH 连通性"
ssh "${SSH_OPTS[@]}" "$HOST" 'sudo -n true' || fail "无法免密 SSH/sudo 到 $HOST"

# ------------------------------------------------------------------
# 构建（本机）
# ------------------------------------------------------------------
BUILD_DIR="$(mktemp -d)"
trap 'rm -rf "$BUILD_DIR"' EXIT

if [ "$MODE" != "web" ]; then
  step "构建 api-server（linux/amd64 静态二进制）"
  ( cd "$ROOT/free-proxy-hunter-api-server" &&
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
      go build -trimpath -o "$BUILD_DIR/api-server" ./cmd/server )
  ls -la "$BUILD_DIR/api-server"
fi

if [ "$MODE" != "api" ]; then
  step "构建前端（vite build）"
  ( cd "$ROOT/free-proxy-hunter-webpage" && npm run build )
  tar czf "$BUILD_DIR/web.tgz" -C "$ROOT/free-proxy-hunter-webpage/dist" .
  ls -la "$BUILD_DIR/web.tgz"
fi

if [ "$DUMP_DB" -eq 1 ]; then
  step "导出本机 K8s MySQL（会覆盖远端库，谨慎）"
  mysqldump -h local-server-002 -P 30306 -u root -p'nopasswd' \
    --single-transaction --quick --routines --triggers \
    free_proxy_hunter 2>/dev/null | gzip -1 > "$BUILD_DIR/dump.sql.gz"
  ls -la "$BUILD_DIR/dump.sql.gz"
fi

# ------------------------------------------------------------------
# 分发
# ------------------------------------------------------------------
step "分发产物到 $HOST:/tmp"
scp "${SSH_OPTS[@]}" "$BUILD_DIR"/* "$HOST:/tmp/" >/dev/null

# ------------------------------------------------------------------
# 远端安装
# ------------------------------------------------------------------
if [ -f "$BUILD_DIR/dump.sql.gz" ]; then
  step "远端重导数据库（覆盖）"
  ssh "${SSH_OPTS[@]}" "$HOST" \
    'zcat /tmp/dump.sql.gz | sudo -n mysql free_proxy_hunter && echo DB_IMPORTED'
fi

if [ "$MODE" != "web" ]; then
  step "安装 api-server 并重启 systemd 单元"
  ssh "${SSH_OPTS[@]}" "$HOST" '
    set -e
    sudo -n install -m755 /tmp/api-server /opt/fph/api-server/api-server
    sudo -n systemctl restart fph-api
    sleep 4
    sudo -n systemctl is-active fph-api'
fi

if [ "$MODE" != "api" ]; then
  step "更新前端静态站"
  ssh "${SSH_OPTS[@]}" "$HOST" '
    set -e
    rm -rf /tmp/fphweb && mkdir -p /tmp/fphweb
    tar xzf /tmp/web.tgz -C /tmp/fphweb
    sudo -n rm -rf /opt/fph/web/* && sudo -n cp -r /tmp/fphweb/. /opt/fph/web/
    sudo -n chown -R www-data:www-data /opt/fph/web'
fi

ssh "${SSH_OPTS[@]}" "$HOST" 'rm -f /tmp/api-server /tmp/web.tgz /tmp/dump.sql.gz; rm -rf /tmp/fphweb' || true

# ------------------------------------------------------------------
# 健康检查（从本机走公网）
# ------------------------------------------------------------------
step "健康检查"
API_IP="$(ssh "${SSH_OPTS[@]}" "$HOST" 'curl -s -m5 https://ifconfig.me' | tr -d '[:space:]')"
[ -n "$API_IP" ] || fail "拿不到 VPS 公网 IP"

health=$(curl -s -m10 "http://$API_IP:$WEB_PORT/health" || true)
[ "$health" = '{"status":"ok"}' ] || fail "健康检查失败：$health"

code=$(curl -s -m10 -o /dev/null -w '%{http_code}' "http://$API_IP:$WEB_PORT/")
[ "$code" = "200" ] || fail "前端首页异常 HTTP $code"

# 域名 HTTPS 入口（fph.zhaixingren.cn，nginx 443 直出）。本机出口可能有透明代理
# 干扰 TLS/SSH，失败只告警不阻断；以 IP:18080 的直连结果为准。
dom_code=$(curl -s -m15 -o /dev/null -w '%{http_code}' "https://fph.zhaixingren.cn/" || true)
dom_health=$(curl -s -m15 "https://fph.zhaixingren.cn/health" || true)
if [ "$dom_code" = "200" ] && [ "$dom_health" = '{"status":"ok"}' ]; then
  step "完成：https://fph.zhaixingren.cn/（域名 HTTPS 入口正常）"
else
  step "完成：http://$API_IP:$WEB_PORT（域名 HTTPS 入口未确认：HTTP $dom_code，可能本机出口代理干扰）"
fi
