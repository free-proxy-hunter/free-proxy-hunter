#!/bin/bash

# Free Proxy Hunter 启动脚本
# 使用 nohup 保持进程运行

# 由脚本自身位置推导，仓库换机器/换路径都不用改脚本。
PROJECT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
API_DIR="$PROJECT_DIR/free-proxy-hunter-api-server"
WEB_DIR="$PROJECT_DIR/free-proxy-hunter-webpage"
SCANNER_DIR="$PROJECT_DIR/free-proxy-scanner"
DP_DIR="$PROJECT_DIR/dynamic-proxy-server"
LOG_DIR="$PROJECT_DIR/logs"
PID_DIR="$PROJECT_DIR/pids"

# 创建必要的目录
mkdir -p $LOG_DIR $PID_DIR

# 颜色定义
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
NC='\033[0m' # No Color

# 启动 API 服务器
start_api() {
    echo -e "${GREEN}启动 API 服务器...${NC}"
    # 用绝对路径 + nohup exec：让 $! 记录 binary 自身 PID，而非子 shell PID
    nohup $API_DIR/free-proxy-hunter-api-server > $LOG_DIR/api-server.log 2>&1 &
    echo $! > $PID_DIR/api-server.pid
    echo -e "${GREEN}API 服务器已启动，PID: $!${NC}"
    sleep 2
}

# 启动前端
start_web() {
    echo -e "${GREEN}启动前端开发服务器...${NC}"
    cd $WEB_DIR
    nohup npm run dev > $LOG_DIR/web-server.log 2>&1 &
    echo $! > $PID_DIR/web-server.pid
    echo -e "${GREEN}前端服务器已启动，PID: $!${NC}"
    sleep 3
}

# 启动扫描节点：交给独立监督器，不再裸 nohup。
#
# 2026-12-07 起扫描节点统一由 scripts/scanner-supervisor.sh 监督（15s 轮询、
# pid 文件、健康端点确认），原因与 pm2 托管的事故见 docs/ARCHITECTURE-MAP.md
# §二十·12。这里调它的 start 即可，它会同时拉起 node1（公开列表发现）与
# node2（CIDR 任务型）。
start_scanner() {
    echo -e "${GREEN}启动代理扫描节点（监督器）...${NC}"
    "$SCANNER_DIR/../scripts/scanner-supervisor.sh" start
    echo -e "${GREEN}扫描节点已交由监督器托管${NC}"
}

# 启动代理池保活检测（可选的外部消费者）。
#
# 注意：api-server 内置 prober 已经按评分退避周期性复验（见
# docs/ARCHITECTURE-MAP.md §十九），库存新鲜度不依赖本进程。
# 本消费者从与内置 prober 相同的队列领取（取走即预占）并借用 api-server
# 的统一判据（/api/v1/scanner/probe），因此两者不会重复探测同一批代理；
# 它的价值是「用扫描节点的出口去看代理」，可选部署。
start_keepalive() {
    echo -e "${GREEN}启动代理池保活检测（外部消费者，可选）...${NC}"
    nohup $SCANNER_DIR/free-proxy-scanner keepalive --interval 60s --concurrent 20 --batch-size 100 > $LOG_DIR/keepalive.log 2>&1 &
    echo $! > $PID_DIR/keepalive.pid
    echo -e "${GREEN}保活检测已启动，PID: $!${NC}"
}

# 启动动态代理服务
start_dynamic_proxy() {
    echo -e "${GREEN}启动动态代理服务...${NC}"
    nohup $DP_DIR/dynamic-proxy-server > $LOG_DIR/dynamic-proxy-server.log 2>&1 &
    echo $! > $PID_DIR/dynamic-proxy-server.pid
    echo -e "${GREEN}动态代理服务已启动，PID: $!${NC}"
}

# 停止所有服务
stop_all() {
    echo -e "${YELLOW}停止所有服务...${NC}"

    # 停止 API
    if [ -f $PID_DIR/api-server.pid ]; then
        kill $(cat $PID_DIR/api-server.pid) 2>/dev/null && echo -e "${GREEN}API 服务器已停止${NC}" || echo -e "${RED}API 服务器未运行${NC}"
        rm -f $PID_DIR/api-server.pid
    fi

    # 停止前端
    if [ -f $PID_DIR/web-server.pid ]; then
        kill $(cat $PID_DIR/web-server.pid) 2>/dev/null && echo -e "${GREEN}前端服务器已停止${NC}" || echo -e "${RED}前端服务器未运行${NC}"
        rm -f $PID_DIR/web-server.pid
    fi

    # 停止扫描器
    if [ -f $PID_DIR/scanner.pid ]; then
        kill $(cat $PID_DIR/scanner.pid) 2>/dev/null && echo -e "${GREEN}扫描器已停止${NC}" || echo -e "${RED}扫描器未运行${NC}"
        rm -f $PID_DIR/scanner.pid
    fi

    # 停止保活检测
    if [ -f $PID_DIR/keepalive.pid ]; then
        kill $(cat $PID_DIR/keepalive.pid) 2>/dev/null && echo -e "${GREEN}保活检测已停止${NC}" || echo -e "${RED}保活检测未运行${NC}"
        rm -f $PID_DIR/keepalive.pid
    fi

    # 停止动态代理服务
    if [ -f $PID_DIR/dynamic-proxy-server.pid ]; then
        kill $(cat $PID_DIR/dynamic-proxy-server.pid) 2>/dev/null && echo -e "${GREEN}动态代理服务已停止${NC}" || echo -e "${RED}动态代理服务未运行${NC}"
        rm -f $PID_DIR/dynamic-proxy-server.pid
    fi

    # 清理残留进程（仅本项目，精确匹配路径，避免误杀同机其他项目进程）
    pkill -f "$API_DIR/free-proxy-hunter-api-server" 2>/dev/null
    pkill -f "$WEB_DIR" 2>/dev/null
    pkill -f "$SCANNER_DIR/free-proxy-scanner" 2>/dev/null
    pkill -f "$DP_DIR/dynamic-proxy-server" 2>/dev/null    # 停止看门狗
    if [ -f $PID_DIR/watchdog.pid ]; then
        kill $(cat $PID_DIR/watchdog.pid) 2>/dev/null
        rm -f $PID_DIR/watchdog.pid
    fi
}

# 查看状态
status() {
    echo -e "${YELLOW}=== 服务状态 ===${NC}"

    # 检查 API
    if [ -f $PID_DIR/api-server.pid ] && kill -0 $(cat $PID_DIR/api-server.pid) 2>/dev/null; then
        echo -e "${GREEN}✓ API 服务器: 运行中 (PID: $(cat $PID_DIR/api-server.pid))${NC}"
    else
        echo -e "${RED}✗ API 服务器: 未运行${NC}"
    fi

    # 检查前端
    if [ -f $PID_DIR/web-server.pid ] && kill -0 $(cat $PID_DIR/web-server.pid) 2>/dev/null; then
        echo -e "${GREEN}✓ 前端服务器: 运行中 (PID: $(cat $PID_DIR/web-server.pid))${NC}"
    else
        echo -e "${RED}✗ 前端服务器: 未运行${NC}"
    fi

    # 检查扫描器
    if [ -f $PID_DIR/scanner.pid ] && kill -0 $(cat $PID_DIR/scanner.pid) 2>/dev/null; then
        echo -e "${GREEN}✓ 扫描器: 运行中 (PID: $(cat $PID_DIR/scanner.pid))${NC}"
    else
        echo -e "${RED}✗ 扫描器: 未运行${NC}"
    fi

    # 检查保活检测
    if [ -f $PID_DIR/keepalive.pid ] && kill -0 $(cat $PID_DIR/keepalive.pid) 2>/dev/null; then
        echo -e "${GREEN}✓ 保活检测: 运行中 (PID: $(cat $PID_DIR/keepalive.pid))${NC}"
    else
        echo -e "${RED}✗ 保活检测: 未运行${NC}"
    fi

    # 检查动态代理服务
    if [ -f $PID_DIR/dynamic-proxy-server.pid ] && kill -0 $(cat $PID_DIR/dynamic-proxy-server.pid) 2>/dev/null; then
        echo -e "${GREEN}✓ 动态代理服务: 运行中 (PID: $(cat $PID_DIR/dynamic-proxy-server.pid))${NC}"
    else
        echo -e "${RED}✗ 动态代理服务: 未运行${NC}"
    fi

    echo -e "${YELLOW}=== 端口监听 ===${NC}"
    netstat -an 2>/dev/null | grep -E "53361|53362|18000" || echo "未检测到端口监听"
}

# 查看日志
logs() {
    case "$2" in
        api)
            tail -f $LOG_DIR/api-server.log
            ;;
        web)
            tail -f $LOG_DIR/web-server.log
            ;;
        scanner)
            tail -f $LOG_DIR/scanner.log
            ;;
        keepalive)
            tail -f $LOG_DIR/keepalive.log
            ;;
        dynamic-proxy)
            tail -f $LOG_DIR/dynamic-proxy-server.log
            ;;
        *)
            echo "Usage: $0 logs [api|web|scanner|keepalive|dynamic-proxy]"
            ;;
    esac
}

# 自动重启监控
watchdog() {
    while true; do
        # 检查 API
        if [ -f $PID_DIR/api-server.pid ]; then
            if ! kill -0 $(cat $PID_DIR/api-server.pid) 2>/dev/null; then
                echo -e "${YELLOW}[$(date)] API 服务器崩溃，正在重启...${NC}"
                start_api
            fi
        fi

        # 检查前端
        if [ -f $PID_DIR/web-server.pid ]; then
            if ! kill -0 $(cat $PID_DIR/web-server.pid) 2>/dev/null; then
                echo -e "${YELLOW}[$(date)] 前端服务器崩溃，正在重启...${NC}"
                start_web
            fi
        fi

        # 检查扫描器
        if [ -f $PID_DIR/scanner.pid ]; then
            if ! kill -0 $(cat $PID_DIR/scanner.pid) 2>/dev/null; then
                echo -e "${YELLOW}[$(date)] 扫描器崩溃，正在重启...${NC}"
                start_scanner
            fi
        fi

        # 检查保活检测
        if [ -f $PID_DIR/keepalive.pid ]; then
            if ! kill -0 $(cat $PID_DIR/keepalive.pid) 2>/dev/null; then
                echo -e "${YELLOW}[$(date)] 保活检测崩溃，正在重启...${NC}"
                start_keepalive
            fi
        fi

        # 检查动态代理服务
        if [ -f $PID_DIR/dynamic-proxy-server.pid ]; then
            if ! kill -0 $(cat $PID_DIR/dynamic-proxy-server.pid) 2>/dev/null; then
                echo -e "${YELLOW}[$(date)] 动态代理服务崩溃，正在重启...${NC}"
                start_dynamic_proxy
            fi
        fi

        sleep 10
    done
}

# 启动所有服务
start_all() {
    echo -e "${GREEN}=== 启动 Free Proxy Hunter ===${NC}"
    start_api
    start_web
    start_scanner
    start_keepalive
    start_dynamic_proxy
    echo -e "${GREEN}=== 所有服务已启动 ===${NC}"
    echo -e "前端: http://192.168.1.82:53362"
    echo -e "API:  http://192.168.1.82:53361"
    echo -e "动态代理: http://192.168.1.82:18000"
    echo ""
    echo -e "${YELLOW}启动看门狗监控...${NC}"
    # 输出重定向到 null，避免后台 watchdog 持有 stdout 管道导致脚本挂起（如 restart | tail）
    watchdog > /dev/null 2>&1 &
    echo $! > $PID_DIR/watchdog.pid
}

# 主命令
case "$1" in
    start)
        start_all
        ;;
    stop)
        stop_all
        ;;
    restart)
        stop_all
        sleep 2
        start_all
        ;;
    status)
        status
        ;;
    logs)
        logs "$@"
        ;;
    watchdog)
        watchdog
        ;;
    *)
        echo "Usage: $0 {start|stop|restart|status|logs [api|web|scanner|dynamic-proxy]}"
        exit 1
        ;;
esac
