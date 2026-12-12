#!/bin/bash

# Free Proxy Hunter 启动脚本（本机服务的**唯一入口**）。
#
# ## 托管模型（2026-12-13 起，见 docs/adr/0006-process-supervision-one-way.md）
#
# 本机 api-server 与前端由 **pm2** 托管（配置在 ecosystem.config.js）：
#
#   ./start.sh            # 构建缺失的二进制 + pm2 startOrReload（幂等）
#   ./start.sh stop       # pm2 stop free-proxy-web / free-proxy-hunter-api-server
#   ./start.sh status     # pm2 list + 远程扫描节点巡检
#   ./start.sh logs api   # pm2 logs <name>
#
# **本脚本不再 nohup 任何进程、不写 pids/*.pid、不跑 watchdog**。
# 此前它们与 pm2 并存，导致「状态查询看陈旧 pid 文件」「health 修复再拉起
# 一份抢端口」，三套主人互相打架。pm2 的 autorestart/max_restarts 已经覆盖
# 了 watchdog 的全部职责，且可被 arch-check §15 静态校验。
#
# 扫描节点**不在本机运行**（2026-12-08 架构调整）：后端仅在此机，扫描节点
# 在专用扫描机、由远端 systemd 常驻，本脚本只做跨机巡检（scripts/scanner-supervisor.sh）。
# 严禁部署到生产服务器（见 ARCHITECTURE-MAP §二十·13 与 supervisor 的 PROD_HOSTS_RE）。

set -uo pipefail

PROJECT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
API_DIR="$PROJECT_DIR/free-proxy-hunter-api-server"
WEB_DIR="$PROJECT_DIR/free-proxy-hunter-webpage"
SCANNER_DIR="$PROJECT_DIR/free-proxy-scanner"
LOG_DIR="$PROJECT_DIR/logs"

RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
NC='\033[0m'

mkdir -p "$LOG_DIR"

# 确保二进制存在；交给 manage.sh 的构建函数（与 ecosystem 的 script 名对齐）。
ensure_api_binary() {
    local bin="$API_DIR/free-proxy-hunter-api-server"
    if [ ! -x "$bin" ]; then
        echo -e "${YELLOW}api-server 二进制不存在，构建中...${NC}"
        "$PROJECT_DIR/manage.sh" build:api || return 1
    fi
}

# 启动/重载：pm2 startOrReload 对已存在的进程是 reload（零停机），否则新建。
start_pm2() {
    check_pm2 || return 1
    ensure_api_binary || return 1
    cd "$PROJECT_DIR"
    pm2 startOrReload ecosystem.config.js --update-env
    pm2 save >/dev/null 2>&1
}

check_pm2() {
    if ! command -v pm2 &>/dev/null; then
        echo -e "${RED}PM2 未安装：npm install -g pm2${NC}"
        return 1
    fi
}

stop_pm2() {
    check_pm2 || return 1
    pm2 stop free-proxy-hunter-api-server free-proxy-web >/dev/null 2>&1 || true
    # 只清本机残留 scanner（架构约束：本机不跑扫描），远程节点不碰。
    "$PROJECT_DIR/scripts/scanner-supervisor.sh" start >/dev/null 2>&1 || true
    echo -e "${GREEN}本机服务已停止（pm2 stop）${NC}"
}

status() {
    check_pm2 || return 1
    pm2 list | grep -E 'free-proxy|id|name' || pm2 list
    local n
    n=$(pgrep -f "$SCANNER_DIR/free-proxy-scanner" | wc -l)
    if [ "$n" -eq 0 ]; then
        echo -e "${GREEN}✓ 本机扫描器: 未运行（符合「扫描只在远程节点」）${NC}"
    else
        echo -e "${RED}✗ 本机扫描器: 发现 $n 个进程（应清理）${NC}"
    fi
    "$PROJECT_DIR/scripts/scanner-supervisor.sh" status 2>/dev/null || true
}

logs() {
    check_pm2 || return 1
    case "${1:-}" in
        api|api-server) pm2 logs free-proxy-hunter-api-server ;;
        web|frontend)   pm2 logs free-proxy-web ;;
        *)              pm2 logs ;;
    esac
}

case "${1:-}" in
    start)   start_pm2 ;;
    stop)    stop_pm2 ;;
    restart) stop_pm2; sleep 1; start_pm2 ;;
    status)  status ;;
    logs)    shift; logs "$@" ;;
    *)
        echo "Usage: $0 {start|stop|restart|status|logs [api|web]}"
        echo "  start    构建缺失二进制 + pm2 startOrReload（幂等）"
        echo "  status   pm2 list + 远程扫描节点巡检"
        exit 1
        ;;
esac
