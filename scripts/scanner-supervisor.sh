#!/usr/bin/env bash
# scanner 节点的独立托管器（2026-12-07）。
#
# ## 为什么不用 pm2 托管 scanner
#
# pm2 v7 daemon 在一次长时间运行（>13h）后积累了上千条
# `pidusage: One of the pids provided is invalid` 与 `failed to kill` 记录，
# 并在这些节点上错误地触发 `Stopping app`（实测 18:19、18:21、18:25、18:35
# 连续把正常运行的 scanner 停掉，且不会按 autorestart 拉起）。同一污染也波及
# 本机其它项目的进程（paimian-backend），属于 daemon 级状态损坏，不应由本仓库
# 通过反复 pm2 delete/start 去对抗。
#
# ## 做法
#
# 一个极小的监督循环：**存活以健康端点为准**（`curl :21xx/healthz` 2xx）。
# 端点通就不动；不通且进程在则给一轮宽限；不通且进程不在才清端口并拉起。
# 不依赖 pm2 的 pidusage/内存采样，也绕开了 pid/setsid/ps 的全部不确定性。
# 日志与 pid 落在 logs/ 与 pids/（均已 ignore）。
#
# 用法：
#   scripts/scanner-supervisor.sh start     # 后台常驻（幂等）
#   scripts/scanner-supervisor.sh stop
#   scripts/scanner-supervisor.sh status
#
# 节点定义可用 FPH_SCANNER_NODES 覆盖，格式 "名字|工作目录|命令" 三条一行。

set -uo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
LOG_DIR="$ROOT/logs"
PID_DIR="$ROOT/pids"
SUP_PID="$PID_DIR/scanner-supervisor.pid"
mkdir -p "$LOG_DIR" "$PID_DIR"

# 节点清单（与 ecosystem.config.js 的 free-proxy-scanner、~/.fph-node2/run.sh 对应）
# 格式：名字|工作目录|命令|健康端口
nodes() {
  cat <<EOF
free-proxy-scanner|$ROOT/free-proxy-scanner|./free-proxy-scanner scan --cidr-tasks=false --shard 0/3|2112
free-proxy-scanner-2|$ROOT/free-proxy-scanner|/home/cc11001100/.fph-node2/run.sh|2113
EOF
}

node_pidfile() { echo "$PID_DIR/$1.pid"; }

# port_ok 探测节点健康端点。**这是存活的主判据**（比 pid 可靠）：
#   - pid 文件 / ps 命令行都会因 setsid、ps 权限、pid 复用出错；
#   - 而「端点在监听且返回 2xx」只可能由真正初始化完成的节点提供。
# 节点启动失败时会打 `健康检查服务启动失败: listen tcp :21xx: bind: already in use`
# 并退出——那时端口通常被上一轮没死透的残留进程占用。
port_ok() {
  local port="$1"
  curl -fsS -m 2 "http://127.0.0.1:${port}/healthz" >/dev/null 2>&1
}

# kill_port_owner 结束占用指定端口的**本仓库** scanner 进程（只匹配本项目路径）。
# 「bind: already in use」是拉起风暴的直接触发点：上一轮进程仍在优雅退出、
# 端口还占用时，新一轮启动立刻失败 → 监督器判定不在 → 再拉，环环相扣。
# 这里确保端口空闲后再启动，切断循环。
kill_port_owner() {
  local port="$1"
  local pids
  pids=$(ss -ltnp 2>/dev/null | awk -v p=":${port}" '$4 ~ p {print $NF}' \
    | grep -oE 'pid=[0-9]+' | cut -d= -f2)
  [ -n "$pids" ] || return 0
  for pid in $pids; do
    local cmdline; cmdline=$(ps -p "$pid" -o args= 2>/dev/null)
    case "$cmdline" in
      *"$ROOT/free-proxy-scanner"*|*"./free-proxy-scanner"*)
        kill "$pid" 2>/dev/null || true ;;
    esac
  done
  # 给优雅退出一点时间，仍未释放就 SIGKILL。
  local i
  for i in 1 2 3 4 5; do
    ss -ltn 2>/dev/null | awk -v p=":${port}" '$4 ~ p {exit 1}' || return 0
    sleep 1
  done
  for pid in $pids; do
    local cmdline; cmdline=$(ps -p "$pid" -o args= 2>/dev/null)
    case "$cmdline" in
      *"free-proxy-scanner"*) kill -9 "$pid" 2>/dev/null || true ;;
    esac
  done
}

# node_alive 判断节点是否在跑。
#
# ## 为什么不能只信 pid 文件（2026-12-07 实测的坑）
#
# 第一版用 `setsid nohup bash -c "$cmd" & echo $! > pidfile`：`$!` 得到的是
# 那层 `bash -c` 的 pid，bash exec 成二进制后 pid 不变，看似没问题。但只要
# 那层 bash 没有 exec（命令含内建），pid 文件记的就已退出，`kill -0` 恒失败，
# 监督器 15 秒一次反复拉起，形成拉起风暴。
#
# ## 为什么命令行比对只能「证伪」不能「证真」
#
# 第二版：`ps -p <pid> -o args` 取到命令行才认为活着。实测在 `setsid` 脱离
# 会话的子进程上，`ps` 有时拿不到 args（空串），于是把**活着的**节点判死，
# 又变成拉起风暴（4 分钟 50 次）。
#
# 现在的判定：
#   - `kill -0` 失败 → 确定不在；
#   - `ps` 拿不到命令行 → **保留**（信息不足，不能判死）；
#   - 拿到命令行但与节点命令首 token 不符 → 确定不在（pid 已被别的进程复用）。
node_alive() {
  local name="$1"
  local pf; pf=$(node_pidfile "$name")
  [ -f "$pf" ] || return 1
  local pid; pid=$(cat "$pf" 2>/dev/null)
  [ -n "$pid" ] || return 1
  kill -0 "$pid" 2>/dev/null || return 1

  local want; want=$(nodes | awk -F'|' -v n="$name" '$1==n{print $3}' | awk '{print $1}')
  case "$want" in
    /*) return 0 ;;              # 绝对路径脚本（如 run.sh）：pid 存活即算在
  esac
  local base; base=$(basename "$want")
  local cmdline; cmdline=$(ps -p "$pid" -o args= 2>/dev/null)
  if [ -n "$cmdline" ]; then
    case "$cmdline" in
      *"$base"*) return 0 ;;     # 命令行含二进制名：确认是它
      *) return 1 ;;             # pid 被复用：确定不在
    esac
  fi
  return 0                       # 取不到命令行：保留，不判死
}

# refresh_pidfile 用端口占用者的真实 pid 刷新 pid 文件（status 展示用）。
refresh_pidfile() {
  local name="$1" port="$2" pf; pf=$(node_pidfile "$name")
  local pid
  pid=$(ss -ltnp 2>/dev/null | awk -v p=":${port}" '$4 ~ p {print $NF}' \
    | grep -oE 'pid=[0-9]+' | cut -d= -f2 | head -1)
  [ -n "$pid" ] || return 0
  if [ -f "$pf" ] && [ "$(cat "$pf" 2>/dev/null)" = "$pid" ]; then return 0; fi
  echo "$pid" > "$pf"
}

start_node() {
  local name="$1" cwd="$2" cmd="$3"
  local log="$LOG_DIR/$name.log"
  # ## 为什么用 nohup 而不是 setsid（2026-12-07 最终版）
  #
  # `setsid` 在「调用者不是进程组 leader」时会 **fork 一个新进程** 然后立即
  # 返回，于是 `$!` 记下的是那个 setsid 包装进程——它随即退出，pid 文件里
  # 就成了一个死 pid。监督器每 15 秒判定一次「不在」，反复拉起（实测 4 分钟
  # 50~80 次），而真正的节点其实一直在跑。这是本次「拉起风暴」的根因。
  #
  # `nohup` 是 **exec 不 fork**：`nohup bash -c "exec <二进制>"` 与最外层
  # 子 shell 全程保持同一个 pid，因此 `$!` 就是节点进程本身。SIGHUP 由
  # nohup 负责屏蔽（终端断开不会带走节点）。脱离终端会话由调用方（supervisor
  # 自身也由 nohup 启动）保证。
  (
    cd "$cwd" || exit 1
    exec nohup bash -c "exec $cmd" >>"$log" 2>&1 < /dev/null
  ) &
  local pid=$!
  echo "$pid" > "$(node_pidfile "$name")"
  # 等一小会儿确认它真的起来了（pid 存活），否则记下诊断信息。
  sleep 1
  if ! kill -0 "$pid" 2>/dev/null; then
    echo "$(date '+%F %T') $name 启动即退出，见 $log"
    return 1
  fi
  return 0
}

# supervise_once 检查一轮：哪个节点不在就拉起。可被 cron / 循环调用。
supervise_once() {
  while IFS='|' read -r name cwd cmd port; do
    [ -n "$name" ] || continue
    # 存活主判据 = 健康端点。端点通就不动，完全绕开 pid/ps 的不确定性。
    if port_ok "$port"; then
      # 端口通但 pid 文件可能陈旧：顺手刷新为当前占用者，保持 status 可读。
      refresh_pidfile "$name" "$port"
      continue
    fi
    # 端点不通：可能进程已死，也可能正被上一轮残留占用端口（bind 失败）。
    # 先清端口占用者，再拉起，避免「启动失败→再拉」的自激循环。
    if node_alive "$name"; then
      # pid 存活但端点迟迟不通：给一轮宽限（可能是刚启动还在初始化）。
      echo "$(date '+%F %T') 节点 $name 进程在但端点未就绪，本轮等待"
      continue
    fi
    kill_port_owner "$port"
    echo "$(date '+%F %T') 节点 $name 不在，拉起"
    start_node "$name" "$cwd" "$cmd"
  done < <(nodes)
}

case "${1:-}" in
  once)   supervise_once ;;
  start)
    if [ -f "$SUP_PID" ] && kill -0 "$(cat "$SUP_PID" 2>/dev/null)" 2>/dev/null; then
      echo "监督器已在运行 (pid $(cat "$SUP_PID"))"; exit 0
    fi
    setsid nohup bash -c "while true; do '$ROOT/scripts/scanner-supervisor.sh' once; sleep 15; done" \
      >>"$LOG_DIR/scanner-supervisor.log" 2>&1 < /dev/null &
    echo $! > "$SUP_PID"
    echo "监督器已启动 (pid $!)"
    ;;
  stop)
    # 先停监督循环再停节点，否则循环在 `kill` 与下一轮之间又拉起一个。
    if [ -f "$SUP_PID" ] && kill -0 "$(cat "$SUP_PID" 2>/dev/null)" 2>/dev/null; then
      kill "$(cat "$SUP_PID")" 2>/dev/null && echo "监督器已停止"
    else
      echo "监督器未运行"
    fi
    rm -f "$SUP_PID"
    # 父循环 pid 是 bash -c 包一层的 pid，只杀它会留下孤儿循环：按命令行兜底再清一次。
    pkill -f "scanner-supervisor.sh' once" 2>/dev/null || true
    while IFS='|' read -r name _ _ _; do
      [ -n "$name" ] || continue
      pf=$(node_pidfile "$name")
      if [ -f "$pf" ]; then
        kill "$(cat "$pf")" 2>/dev/null && echo "  $name 已停止"
      fi
      rm -f "$pf"
    done < <(nodes)
    # 兜底：按启动命令行清理任何漏网的节点进程（只匹配本项目路径）。
    pkill -f "$ROOT/free-proxy-scanner/free-proxy-scanner scan" 2>/dev/null || true
    pkill -f "$ROOT/free-proxy-scanner ./free-proxy-scanner" 2>/dev/null || true
    ;;
  status)
    while IFS='|' read -r name _ _ port; do
      [ -n "$name" ] || continue
      if port_ok "$port"; then echo "  $name  OK (:${port} healthy, pid $(cat "$(node_pidfile "$name")" 2>/dev/null || echo '?'))"
      else echo "  $name  DOWN (:${port} unreachable)"; fi
    done < <(nodes)
    [ -f "$SUP_PID" ] && kill -0 "$(cat "$SUP_PID")" 2>/dev/null && echo "监督器 OK (pid $(cat "$SUP_PID"))" || echo "监督器 DOWN"
    ;;
  *) echo "用法: $0 {start|stop|status|once}"; exit 2 ;;
esac
