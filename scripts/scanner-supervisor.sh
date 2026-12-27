#!/usr/bin/env bash
# 扫描节点的跨机巡检器。
#
# ## 本机不再运行 scanner（2026-12-08 架构调整）
#
# 扫描是「对公网约 4.4 万候选并发拨号」的负载。放在家宽后面会同时吃掉三样
# 共享资源：路由器 NAT 表、本机内存、出口带宽。历史事故（2026-11-11/12 两次
# 整机 TCP 卡死）就是扫描风暴打满路由器；本机的 proxy-scan-guard 因此会在
# SYN-SENT > 800 时直接杀扫描进程。
#
# 因此部署纪律改为：**api-server / 前端 / 网关跑在 001，扫描节点一律跑在
# 具备独立公网出口的远程主机上**。本机任何「拉起 scanner」的路径都已删除
# （start.sh、manage.sh health、本脚本旧版的本机节点清单），并由
# scripts/arch-check.sh §14c 拦截回潮。
#
# ## 本脚本做什么
#
# 只做**跨机巡检**：SSH 到远程主机，看 systemd 单元是否 active、健康端点是否
# 2xx；不健康才 `systemctl restart`（带冷却与复验）。节点自身的常驻由远端
# systemd（Restart=always）负责，所以这里不需要 15s 常驻轮询——它只在
# 远端 systemd 也失效（例如单元被 stop、二进制损坏）时兜底。
#
# 用法：
#   scripts/scanner-supervisor.sh status    # 逐个打印远程节点状态
#   scripts/scanner-supervisor.sh check     # 机器可读：每行 "<名字> OK|FAIL"
#   scripts/scanner-supervisor.sh once      # 巡检一轮，不健康则重启（带冷却）
#   scripts/scanner-supervisor.sh start     # 清理本机残留 scanner + 巡检一轮
#   scripts/scanner-supervisor.sh stop      # 停远程节点（本机只清残留）
#   scripts/scanner-supervisor.sh deploy    # 把本机构建产物分发到远程节点
#
# 节点清单可用 FPH_SCANNER_NODES 覆盖（整段替换 nodes() 的输出），格式：
#   "名字|SSH 主机|systemd 单元|远端健康地址|远端安装目录"

set -uo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
LOG_DIR="$ROOT/logs"
STATE_DIR="$LOG_DIR/.scanner-fix"
mkdir -p "$LOG_DIR" "$STATE_DIR"

# 节点清单。健康地址是**远端本机视角**（节点只监听回环，不裸奔到公网）。
#
# ## 默认**空清单**（2026-12-08 起）
#
# 扫描是「对公网约 4.4 万候选并发拨号」。**严禁**把它放到任何生产服务器上：
# 2026-12-08 曾在一台对外业务服务器上部署过约 2 小时 38 分，对该机的公网声誉
# 与备案存在真实封禁风险（事故细节见 docs/ARCHITECTURE-MAP.md §二十·13）。
# 这条事故直接导致本清单清空。
#
# 所以默认不配任何节点：没显式声明就不巡检、不部署、不启动，宁可扫不了也不
# 误伤生产机。要启用节点，必须由运维显式提供 FPH_SCANNER_NODES（整段替换），
# 格式 `名字|SSH主机|systemd单元|远端健康地址|安装目录`；该主机应当是**专门**
# 的、可接受扫描流量的扫描机，不是承载业务的生产服务器。
nodes() {
  if [ -n "${FPH_SCANNER_NODES:-}" ]; then
    printf '%s\n' "$FPH_SCANNER_NODES"
  fi
}

# 生产服务器黑名单：即便被显式写进 FPH_SCANNER_NODES，也不是「任意主机都能当
# 扫描节点」。这里列出的是承载对外业务、扫描会带来封禁风险的主机；巡检/部署
# 遇到它们直接拒绝并报错。
#
# 2026-12-28 补：黑名单里补上 vps-lax 的公网 IP。节点清单第 2 列是 SSH 主机，
# 用 IP 与用别名指向同一台机；只按主机名匹配的话，换个写法就绕过了黑名单。
PROD_HOSTS_RE='^(aigchub-001|aigchub-wg|landui-001|leetcode-001|vps-lax|192\.238\.245\.22|local-server-00[12])$'

# ## 生产主机豁免（默认关闭）
#
# 2026-12-28 起允许**唯一一台**生产主机承载扫描节点（这是显式放行，不是删黑名单：
# 该主机仍留在下面的黑名单里，靠独立开关放行）。放行对象是洛杉矶 VPS（只跑本项目
# api-server + 前端，不承载任何第三方业务）。它与 2026-12-08 事故里的「共享对外
# 业务机」性质不同——扫描流量只影响它自己，且它的出口 IP 是 eth0 直连公网（非 NAT），
# 出口比对有效。
#
# 豁免必须**显式**打开：FPH_SCANNER_PROD_EXEMPT 默认空，此时行为与旧版逐字节
# 一致（所有生产主机一律 REFUSED）。允许值**硬编码**只有 vps-lax——其余生产
# 主机即便写进这里也仍被拒绝，避免这个开关退化成「任意生产机可跑扫描」。
FPH_SCANNER_PROD_EXEMPT="${FPH_SCANNER_PROD_EXEMPT:-}"

# is_exempt_host 只认 exact 的放行目标：逐字全等、按空格切词比对，不做前缀/正则
# 匹配。放行目标的「主机名」与「公网 IP」两种写法都认（节点清单可能写别名，也可能
# 写 IP），但只限下面这一组字面值——名称相似的主机照旧被拒绝。
EXEMPT_TARGETS="vps-lax 192.238.245.22"  # 豁免白名单：黑名单仍覆盖它们，仅此处允许显式放行

is_exempt_host() {
  local host="$1" allowed
  [ -n "$FPH_SCANNER_PROD_EXEMPT" ] || return 1
  case " $EXEMPT_TARGETS " in
    *" $host "*) ;;
    *) return 1 ;;
  esac
  local IFS=','
  for allowed in $FPH_SCANNER_PROD_EXEMPT; do
    case " $EXEMPT_TARGETS " in
      *" $allowed "*) return 0 ;;
    esac
  done
  return 1
}

# is_prod_host：命中黑名单**且未被显式豁免**才算生产主机。
is_prod_host() {
  printf '%s' "$1" | grep -qE "$PROD_HOSTS_RE" || return 1
  is_exempt_host "$1" && return 1
  return 0
}

# ssh_ctl 复用一条 SSH 控制连接：巡检每轮都要连，裸连会在 8s 连接超时上
# 反复付代价，也会在 sshd 上堆出大量会话。
ssh_ctl() {
  local host="$1"; shift
  ssh -o BatchMode=yes -o ConnectTimeout=8 \
      -o ControlMaster=auto \
      -o "ControlPath=/tmp/fph-sup-%h-%p" \
      -o ControlPersist=180 \
      "$host" "$@"
}

# node_health 在远端判定：单元 active 且健康端点 2xx。
node_health() {
  local host="$1" unit="$2" url="$3"
  ssh_ctl "$host" \
    "systemctl is-active --quiet '$unit' && curl -fsS -m 3 '$url' >/dev/null 2>&1" \
    >/dev/null 2>&1
}

# cooldown_ok 同一节点 30 分钟内不因巡检被重启第二次：远端 systemd 的
# Restart=always 自己会拉起，巡检的二次重启只会掩盖真实故障（二进制损坏、
# 配置错误），并让日志分不清是谁干的。
cooldown_ok() {
  local name="$1" stamp="$STATE_DIR/$1"
  [ -f "$stamp" ] || return 0
  local age=$(( $(date +%s) - $(stat -c %Y "$stamp" 2>/dev/null || echo 0) ))
  [ "$age" -ge "${FPH_SCANNER_FIX_COOLDOWN:-1800}" ] && return 0
  echo "  $name 在冷却期内（${age}s），跳过自动重启"
  return 1
}

# clean_local 清理本机历史遗留的 scanner/keepalive 进程（只匹配本项目路径）。
# 不清理的话，旧脚本留下的进程会继续在本地跑扫描，违背本架构约束。
clean_local() {
  local killed=0
  for pat in \
    "$ROOT/free-proxy-scanner/free-proxy-scanner scan" \
    "$ROOT/free-proxy-scanner ./free-proxy-scanner" \
    "$ROOT/free-proxy-scanner/free-proxy-scanner keepalive" ; do
    if pkill -f "$pat" 2>/dev/null; then killed=1; fi
  done
  [ "$killed" -eq 1 ] && echo "  已清理本机遗留 scanner 进程"
  # 历史遗留的 pid 文件（pids/ 目录已于 2026-12-13 随「托管唯一走 pm2」移除，ADR-0006）；
  # 这里保留清理是因为旧部署可能还在别的机器上留着它们。
  rm -f "$ROOT/pids/free-proxy-scanner.pid" "$ROOT/pids/free-proxy-scanner-2.pid" \
        "$ROOT/pids/scanner.pid" "$ROOT/pids/keepalive.pid"
  return 0
}

supervise_once() {
  local name host unit url _dir
  while IFS='|' read -r name host unit url _dir; do
    [ -n "$name" ] || continue
    # 生产服务器一律拒绝：巡检也不做（SSH 进去本身就该避免）。
    if is_prod_host "$host"; then
      echo "  $name 拒绝：$host 在扫描黑名单里（生产服务器不得跑 scanner）"
      continue
    fi
    if node_health "$host" "$unit" "$url"; then
      echo "  $name OK"
      continue
    fi
    echo "  $name FAIL（$host 上 $unit 未运行或健康端点不可达）"
    if ! cooldown_ok "$name"; then continue; fi
    date +%s > "$STATE_DIR/$name"
    if ssh_ctl "$host" "sudo -n systemctl restart '$unit' 2>/dev/null || systemctl restart '$unit'" >/dev/null 2>&1; then
      echo "  已重启 $host:$unit"
    else
      echo "  重启 $host:$unit 失败（SSH 不可达或单元不存在）"
      continue
    fi
    # 重启后复验：最多 8 次 × 3s；恢复即算通过，不恢复只告警、绝不二次重启。
    local i
    for i in 1 2 3 4 5 6 7 8; do
      sleep 3
      node_health "$host" "$unit" "$url" && { echo "  $name 重启后已恢复"; break; }
    done
    [ "$i" -eq 8 ] && echo "  $name 重启后 24s 内仍未恢复，请人工介入"
  done < <(nodes)
}

# deploy 把本机构建产物分发到节点并重启单元，用于「本地构建、远程运行」闭环。
deploy_one() {
  local name="$1" host="$2" unit="$3" url="$4" dir="$5"
  local bin="$ROOT/free-proxy-scanner/free-proxy-scanner"
  # 部署是唯一会把 scanner 放进某台机器的动作，黑名单在这里最不能漏。
  if is_prod_host "$host"; then
    echo "  拒绝：$host 在扫描黑名单里（生产服务器不得部署 scanner，会招致封禁）"
    return 1
  fi
  [ -x "$bin" ] || { echo "  先跑 ./manage.sh build:scanner"; return 1; }
  ssh_ctl "$host" "mkdir -p '$dir'" || return 1
  if ! scp -o BatchMode=yes -o ConnectTimeout=8 "$bin" "$host:$dir/free-proxy-scanner.new" >/dev/null 2>&1; then
    echo "  分发到 $host 失败"; return 1
  fi
  # 用「写新文件再 rename」替换二进制：正在运行的进程持有旧 inode，
  # 直接覆盖会得到 ETXTBSY。
  ssh_ctl "$host" "chmod +x '$dir/free-proxy-scanner.new' && mv -f '$dir/free-proxy-scanner.new' '$dir/free-proxy-scanner'" || return 1
  ssh_ctl "$host" "systemctl restart '$unit'" || return 1
  local i
  for i in 1 2 3 4 5 6 7 8; do
    sleep 3
    node_health "$host" "$unit" "$url" && { echo "  $name 已更新并恢复"; return 0; }
  done
  echo "  $name 更新后 24s 内未恢复"
  return 1
}

cmd="${1:-status}"
case "$cmd" in
  status)
    ok=0; bad=0; n=0
    while IFS='|' read -r name host unit url _dir; do
      [ -n "$name" ] || continue
      n=$((n+1))
      if is_prod_host "$host"; then
        echo "  $name  REFUSED（$host 在扫描黑名单里，生产服务器不得跑 scanner）"; bad=$((bad+1))
      elif printf '%s' "$host" | grep -qE "$PROD_HOSTS_RE"; then
        # 走到这里说明该主机在黑名单内、但被 FPH_SCANNER_PROD_EXEMPT 显式豁免。
        # 明确标出来，别让「已经放行」这件事静默发生。
        if node_health "$host" "$unit" "$url"; then
          echo "  $name  OK（$host:$unit，已豁免生产主机）"; ok=$((ok+1))
        else
          echo "  $name  DOWN（$host:$unit，已豁免生产主机）"; bad=$((bad+1))
        fi
      elif node_health "$host" "$unit" "$url"; then
        echo "  $name  OK（$host:$unit）"; ok=$((ok+1))
      else
        echo "  $name  DOWN（$host:$unit）"; bad=$((bad+1))
      fi
    done < <(nodes)
    [ "$n" -eq 0 ] && echo "  （未配置扫描节点：FPH_SCANNER_NODES 为空，这是默认且安全的状态）"
    echo "本机 scanner 进程：$(pgrep -af "$ROOT/free-proxy-scanner" | wc -l) 个（应为 0）"
    [ "$bad" -eq 0 ] && exit 0 || exit 1
    ;;
  check)
    fail=0; n=0
    while IFS='|' read -r name host unit url _dir; do
      [ -n "$name" ] || continue
      n=$((n+1))
      if is_prod_host "$host"; then echo "$name REFUSED"; fail=1
      elif printf '%s' "$host" | grep -qE "$PROD_HOSTS_RE"; then
        # 黑名单内但已豁免：结果照实报，不因「已放行」就谎报 OK。
        if node_health "$host" "$unit" "$url"; then echo "$name OK (exempt)"; else echo "$name FAIL (exempt)"; fail=1; fi
      elif node_health "$host" "$unit" "$url"; then echo "$name OK"
      else echo "$name FAIL"; fail=1; fi
    done < <(nodes)
    [ "$n" -eq 0 ] && echo "scanner NONE（未配置扫描节点）"
    exit "$fail"
    ;;
  once)
    supervise_once
    ;;
  start)
    clean_local
    supervise_once
    ;;
  stop)
    while IFS='|' read -r name host unit _url _dir; do
      [ -n "$name" ] || continue
      # stop 也要认得黑名单：绝不对生产服务器发 systemctl。
      if is_prod_host "$host"; then
        echo "  跳过 $host（生产服务器黑名单）"; continue
      fi
      ssh_ctl "$host" "systemctl stop '$unit'" >/dev/null 2>&1 \
        && echo "  已停止 $host:$unit" || echo "  停止 $host:$unit 失败"
    done < <(nodes)
    clean_local
    ;;
  deploy)
    want="${2:-}"
    fail=0
    while IFS='|' read -r name host unit url dir; do
      [ -n "$name" ] || continue
      [ -n "$want" ] && [ "$want" != "$name" ] && continue
      echo "  部署 $name → $host:$dir"
      deploy_one "$name" "$host" "$unit" "$url" "$dir" || fail=1
    done < <(nodes)
    exit "$fail"
    ;;
  *) echo "用法: $0 {status|check|once|start|stop|deploy [名字]}"; exit 2 ;;
esac
