#!/usr/bin/env bash
# 架构约束自检（docs/ARCHITECTURE.md §2.2 / §5 的机器可执行版本）。
#
# 用法：./scripts/arch-check.sh [--strict]
#   默认只报告；--strict 时发现违规返回非零（可挂 CI / pre-commit）。
#
# 检查项：
#   1. 生产 Go 文件 ≤ 400 行
#   2. 单包生产 Go 文件 ≤ 15 个
#   3. 禁止含糊包名（utils / common / helpers / misc）
#   4. 跨仓库重复实现（同内容出现在两个子仓库且不在 shared/）

set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

STRICT=0
[ "${1:-}" = "--strict" ] && STRICT=1

MAX_LINES=400
MAX_FILES=15
REPOS="free-proxy-scanner free-proxy-hunter-api-server shared"
FOUND=0

say_list() { FOUND=1; }

GO_FILES() {
  for repo in $REPOS; do
    [ -d "$repo" ] || continue
    find "$repo" -name '*.go' ! -name '*_test.go' \
      -not -path '*/vendor/*' -not -path '*/node_modules/*'
  done 2>/dev/null
}

echo "== 1. 单文件行数 ≤ ${MAX_LINES} =="
while read -r f; do
  [ -n "$f" ] || continue
  n=$(wc -l < "$f")
  if [ "$n" -gt "$MAX_LINES" ]; then
    echo "  $n  $f"; say_list
  fi
done < <(GO_FILES)

echo "== 2. 单包生产文件 ≤ ${MAX_FILES} =="
while read -r cnt dir; do
  [ -n "$dir" ] || continue
  if [ "$cnt" -gt "$MAX_FILES" ]; then
    echo "  $cnt  $dir"; say_list
  fi
done < <(GO_FILES | sed 's|/[^/]*$||' | sort | uniq -c)

echo "== 3. 禁止含糊包名 =="
for repo in $REPOS; do
  [ -d "$repo" ] || continue
  while read -r d; do
    [ -n "$d" ] || continue
    echo "  $d"; say_list
  done < <(find "$repo" -type d \( -name utils -o -name common -o -name helpers -o -name misc \) \
    -not -path '*/vendor/*' -not -path '*/node_modules/*' \
    -not -path '*/src/utils' -not -path '*/src/utils/*' 2>/dev/null)
done

echo "== 4. 跨仓库重复实现 =="
if [ -d free-proxy-scanner ] && [ -d free-proxy-hunter-api-server ]; then
  while read -r f; do
    [ -n "$f" ] || continue
    b=$(basename "$f")
    other=$(find free-proxy-hunter-api-server -name "$b" ! -name '*_test.go' 2>/dev/null | head -1)
    [ -n "$other" ] || continue
    if cmp -s "$f" "$other"; then
      in_shared=$(find shared -name "$b" 2>/dev/null | head -1)
      if [ -z "$in_shared" ]; then
        echo "  $f == $other（应下沉 shared/）"; say_list
      fi
    fi
  done < <(find free-proxy-scanner -name '*.go' ! -name '*_test.go' 2>/dev/null)
fi

echo "== 5. 依赖方向（domain 不得依赖 infra/app/cmd）=="
for repo in $REPOS; do
  [ -d "$repo" ] || continue
  while read -r d; do
    [ -n "$d" ] || continue
    if grep -rqE '"github.com/free-proxy-hunter[^"]*/(infra|app|cmd)/' "$d" 2>/dev/null; then
      echo "  $d 引用了上层包"; say_list
    fi
  done < <(find "$repo" -type d -name domain 2>/dev/null)
done

echo "== 6. domain 必须零第三方依赖（只允许标准库）=="
for repo in $REPOS; do
  [ -d "$repo" ] || continue
  while read -r f; do
    [ -n "$f" ] || continue
    # 提取 import 块里带域名的路径（标准库无点号，第三方/free-proxy 内部包都有）。
    if grep -Eq '"[a-zA-Z0-9._-]+\.[a-zA-Z]{2,}/[^"]*"' "$f" 2>/dev/null; then
      echo "  $f 引用了非标准库包"; say_list
    fi
  done < <(find "$repo" \( -path '*/internal/domain/*' -o -path '*/internal/probe/availability/*' \) -name '*.go' ! -name '*_test.go' 2>/dev/null)
done

echo "== 7. probe 模块：外部只能 import internal/probe 门面，不得伸手进子包 =="
while read -r f; do
  [ -n "$f" ] || continue
  case "$f" in
    */internal/probe/*) continue ;;            # probe 模块内部互引不算
  esac
  if grep -q '"github.com/free-proxy-hunter/free-proxy-hunter-api-server/internal/probe/' "$f" 2>/dev/null; then
    echo "  $f 直接 import 了 probe 子包（应改用 internal/probe 门面）"; say_list
  fi
done < <(find free-proxy-hunter-api-server -name '*.go' ! -name '*_test.go' 2>/dev/null)

echo "== 8. 批量探测只能走 internal/probe（禁止手写 sem+wg 循环探测）=="
# 判据：「探测一批代理」的并发骨架（semaphore + WaitGroup + 调 TestFn）
# 只允许在 probe 模块内出现。此前的五份实现分别在上报、导入、体检、
# 调度、网关补货里，重试策略只在其中一份生效。
while read -r f; do
  [ -n "$f" ] || continue
  case "$f" in
    */internal/probe/*) continue ;;
    */vendor/*|*/node_modules/*) continue ;;
  esac
  if grep -Eq 'sem := make\(chan struct\{\}, .*\)' "$f" 2>/dev/null &&
     grep -Eq 'probe\.(TestFn|RunBatch|BatchTest)|\.probe\(' "$f" 2>/dev/null; then
    echo "  $f 手写了批量探测并发骨架（应改用 probe.RunBatch/BatchTest）"; say_list
  fi
done < <(find free-proxy-hunter-api-server -name '*.go' ! -name '*_test.go' 2>/dev/null)

echo "== 9. 出口 IP 解析只能有一份实现（scanner 与 api-server 共用 shared/ipcheck）=="
for repo in free-proxy-scanner free-proxy-hunter-api-server; do
  [ -d "$repo" ] || continue
  while read -r f; do
    [ -n "$f" ] || continue
    # 自己编译「JSON 字段 → IP」正则、或自行实现「公网 IPv4 判定」，都算重复实现。
    if grep -qE '"origin"|"ipaddress"|"client_ip"' "$f" 2>/dev/null &&
       grep -qE 'regexp\.MustCompile' "$f" 2>/dev/null &&
       ! grep -q 'free-proxy-shared/ipcheck' "$f" 2>/dev/null; then
      echo "  $f 自行实现了出口 IP 解析（应改用 shared/ipcheck）"; say_list
    fi
  done < <(find "$repo" -name '*.go' ! -name '*_test.go' 2>/dev/null)
done

echo "== 10. 保活消费者必须走统一队列与判据（禁止本地重新实现判活）=="
# 外部 keepalive 只能「领队列 + 上报」，不得在 scanner 里用 Validator/
# PostValidator 另起一套保活判据（历史上那样做导致「这边说活、网关超时」）。
#
# 2026-12-28 起判据下沉 shared/liveness，执行位置可以是 api-server（rpc）
# 也可以是扫描节点（local）。所以判据来源的判据也随之收紧：
#   10a 保活相关文件（keepalive*.go）不得出现 scanner 的 Validator；
#   10b 任一仓库不得出现第二套三步走判据（nonce 回显 + 通用目标可达）——
#       判据的唯一实现是 shared/liveness/test.go；
#   10c scanner 的 local 执行路径必须 import shared/liveness（不能自写判据）。
KA_DIR=free-proxy-scanner/cmd/scanner/cmd
for f in $KA_DIR/keepalive*.go; do
  [ -f "$f" ] || continue
  case "$f" in *_test.go) continue ;; esac
  if grep -q 'validator\.NewValidator\|validator\.NewPostValidator' "$f" 2>/dev/null; then
    echo "  $f 用 scanner Validator 做保活判据（应改走 shared/liveness）"; say_list
  fi
done

# 10b：三步走判据的指纹函数只允许出现在 shared/liveness。
# 指纹取 generalTargetIP / verifyGeneralTarget / randomNonce 三个内部符号，
# 它们同时出现才算「又写了一套判据」。
for repo in $REPOS; do
  [ -d "$repo" ] || continue
  while read -r f; do
    [ -n "$f" ] || continue
    case "$f" in *shared/liveness/*) continue ;; esac
    [ "$f" = "shared/liveness/test.go" ] && continue
    if grep -qE 'verifyGeneralTarget' "$f" 2>/dev/null && grep -qE 'generalTargetIP|randomNonce' "$f" 2>/dev/null; then
      echo "  $f 自实现三步走保活判据（应调用 shared/liveness.Test）"; say_list
    fi
  done < <(find "$repo" -name '*.go' ! -name '*_test.go' 2>/dev/null)
done

# 10c：local 执行路径的存在方式——有 --mode=local 就必须真的调 shared/liveness。
KL=free-proxy-scanner/cmd/scanner/cmd/keepalive_local.go
if [ -f "$KL" ]; then
  if ! grep -q 'free-proxy-shared/liveness' "$KL" 2>/dev/null; then
    echo "  $KL 声明了本地执行路径却没有 import shared/liveness"; say_list
  fi
  if grep -q 'client\.ProbeProxy' "$KL" 2>/dev/null; then
    echo "  $KL 本地执行路径又走 RPC（应直接调用 shared/liveness.Test）"; say_list
  fi
fi

echo "== 11. 回显站清单只能有一份（shared/ipcheck，禁止各仓库自维护回显站列表）=="
# 回显站清单的顺序直接决定「取回显」这一步早上花多少时间；历史上出现过 4 份
# 各自演化的清单（scanner ip_verifier、api-server verifier、cmd/restore、
# shared），顺序一旦分叉，同一代理在 scanner 判活、在 server 判死（2026-12-07
# 实测上报复验拒绝率 61.5%，修复后降到 ~30%）。
#
# 判据收窄到「声明了回显站列表」的文件：变量名/注释里出现「回显站」或
# EchoURLs 才能算。刻意用不同目标的二次验证（post_validator）与需要回显
# nonce 的转发证明（forward_proof）不是回显站清单，排除在外。
for repo in free-proxy-scanner free-proxy-hunter-api-server; do
  [ -d "$repo" ] || continue
  while read -r f; do
    [ -n "$f" ] || continue
    [ -f "$f" ] || continue
    grep -q 'free-proxy-shared/ipcheck' "$f" 2>/dev/null && continue
    grep -qiE '回显站|EchoURLs' "$f" 2>/dev/null || continue
    n=$(grep -oE 'myip\.ipip\.net|ip\.3322\.net|ident\.me|ifconfig\.me|ipinfo\.io|ip-api\.com' "$f" 2>/dev/null | sort -u | wc -l)
    if [ "$n" -ge 2 ]; then
      echo "  $f 自维护回显站清单（应改用 shared/ipcheck.EchoURLs）"; say_list
    fi
  done < <(find "$repo" -name '*.go' ! -name '*_test.go' 2>/dev/null)
done

echo "== 12. 子仓库不得跟踪二进制/调试残留（构建产物、pid、dump）=="
# 为什么需要这条：scanner 仓库历史上提交过 14 个二进制（Mac arm64 / Linux
# 可执行文件，合计 ~100MB），以及 4 个 .pid 文件。它们与源码混在一起，
# 令 git ls-files / 仓库体积 / 审计都失真；而 .gitignore 只挡住「新产生的」，
# 挡不住「已经进了 index 的」——只能靠门禁对 index 做检查。
# 判据：文件类型含 ELF/Mach-O/PE，或扩展名属于 .pid/.dump/core，且未被 ignore。
for repo in $REPOS; do
  [ -d "$repo" ] || continue
  [ -d "$repo/.git" ] || [ -f "$repo/.git" ] || continue
  while read -r f; do
    [ -n "$f" ] || continue
    case "$f" in
      *.pid|*.dump|core) echo "  $repo/$f（进程/调试残留不应入库）"; say_list; continue ;;
    esac
    kind=$(file -b "$repo/$f" 2>/dev/null)
    case "$kind" in
      ELF*|Mach-O*|PE32*) echo "  $repo/$f（构建产物不应入库：$kind）"; say_list ;;
    esac
  done < <(cd "$repo" && git ls-files 2>/dev/null)
done

echo "== 13. 子仓库不得含未声明的 gitlink（嵌套检出误当成子模块）=="
# api-server 里曾混进一份 webpage 的检出，被 Git 记成 mode 160000 的 gitlink：
# 没有 .gitmodules，没有任何代码引用它，却是版本库的一部分——克隆别处时
# 会既拉不到目标提交、又在工作区留下一个空目录。判据：有 160000 条目但
# 其路径没有对应的 .gitmodules 声明。
for repo in $REPOS; do
  [ -d "$repo" ] || continue
  [ -d "$repo/.git" ] || [ -f "$repo/.git" ] || continue
  declared=""
  if [ -f "$repo/.gitmodules" ]; then
    declared=$(git config -f "$repo/.gitmodules" --get-regexp path 2>/dev/null | awk '{print $2}')
  fi
  while read -r mode _ _ glpath; do
    [ "$mode" = "160000" ] || continue
    if ! printf '%s\n' "$declared" | grep -qx "$glpath"; then
      echo "  $repo/$glpath（未声明的 gitlink：无 .gitmodules 条目）"; say_list
    fi
  done < <(cd "$repo" && git ls-files -s 2>/dev/null | awk '$1=="160000"')
done

echo "== 14b. 扫描节点的托管方式必须唯一（要么 pm2，要么 supervisor）=="
# scanner 曾由 pm2 托管、也由 supervisor 托管，两边都会拉起 → 同一端口被抢，
# 且 pm2 daemon 的 pid 污染会把节点反复停掉。判据：ecosystem 里不得出现
# 扫描节点；supervisor 的节点清单必须是**远程**节点（2026-12-08 起本机不跑
# scanner，见 §14c）。
if [ -f scripts/scanner-supervisor.sh ]; then
  if grep -q "name: 'free-proxy-scanner" ecosystem.config.js 2>/dev/null; then
    echo "  ecosystem.config.js 仍托管 free-proxy-scanner，会与 supervisor 抢节点"; say_list
  fi
fi

echo "== 14c. 本机不得启动 scanner（扫描只在远程节点运行）=="
# 2026-12-08 架构约束：扫描是 4.4 万候选并发拨号，家宽后面会吃满路由器 NAT 表、
# 本机内存与出口带宽（历史上两次整机 TCP 卡死），本机 proxy-scan-guard 也会
# 在 SYN-SENT>800 时直接杀进程。因此本仓库的启动链必须**没有**任何「在本机
# 拉起 scanner/keepalive」的路径。判据（静态、不执行）：
#   1. start.sh 不得直接 nohup/后台启动 scanner 或 keepalive；
#   2. ecosystem.config.js 不得托管 scanner；
#   3. supervisor 的节点清单里，SSH 主机不得是 localhost/本机回环；
#   4. manage.sh 的 health 不得再探测本机 :21xx 并据此 pm2 restart。
if [ -f start.sh ]; then
  while read -r line; do
    [ -n "$line" ] || continue
    echo "  start.sh:${line%%:*}: 在本机启动 scanner/keepalive（应改为远程部署）"; say_list
  done < <(grep -nE '(nohup|&).*(free-proxy-scanner).*(scan|keepalive)|\$SCANNER_DIR/free-proxy-scanner' start.sh 2>/dev/null \
             | grep -vE 'pkill|pgrep|SCANNER_DIR=' )
fi
if grep -q "name: 'free-proxy-scanner" ecosystem.config.js 2>/dev/null; then
  echo "  ecosystem.config.js 仍托管 free-proxy-scanner（本机不运行 scanner）"; say_list
fi
if [ -f scripts/scanner-supervisor.sh ]; then
  # 节点清单第 2 列是 SSH 主机；必须不是本机/回环。
  while read -r host; do
    [ -n "$host" ] || continue
    case "$host" in
      localhost|127.*|::1|"$(hostname)") echo "  supervisor 节点清单指向本机 ($host)，应改为远程主机"; say_list ;;
    esac
  done < <(grep -oE "^\s*[a-zA-Z0-9_.-]+\|[^\|]+\|[^\|]+\|" scripts/scanner-supervisor.sh 2>/dev/null \
             | awk -F'|' '{print $2}' | sort -u)
fi
if [ -f manage.sh ] && grep -q "127.0.0.1:2112\|127.0.0.1:2113" manage.sh 2>/dev/null; then
  echo "  manage.sh 仍在探测本机 :2112/:2113 扫描端点（scanner 已移到远程）"; say_list
fi

echo "== 14d. 扫描节点不得落在生产服务器上（会招致封禁）=="
# 2026-12-08 事故：把 scanner 放到了 aigchub-001（对外业务服务器）上约 2h38m，
# 4.4 万候选的并发拨号对该机的公网声誉/备案构成真实封禁风险。这条是本仓库最
# 重要的部署红线，比「本机不跑」更硬。
#
# 判据：supervisor 的默认节点清单必须为空（要启用必须显式 FPH_SCANNER_NODES）；
# 生产主机只能出现在**黑名单定义**里，绝不能出现在节点清单/文档示例中（即
# 文档里点名“可部署到哪台机”）。生产主机名单与 supervisor 的 PROD_HOSTS_RE
# 保持同一份——“默认安全 + 显式黑名单”双保险。
PROD='aigchub-001|aigchub-wg|landui-001|leetcode-001|vps-lax|local-server-001|local-server-002'
if [ -f scripts/scanner-supervisor.sh ]; then
  # 默认清单（nodes() 里 heredoc 的内容）必须为空。
  default_nodes=$(awk '/^nodes\(\)/,/^\}/' scripts/scanner-supervisor.sh 2>/dev/null \
    | grep -E "^[a-zA-Z0-9_.-]+\|[^|]+\|[^|]+\|" | sort -u)
  if [ -n "$default_nodes" ]; then
    echo "  supervisor 默认节点清单非空（默认应为空，启用须显式 FPH_SCANNER_NODES）：$default_nodes"; say_list
  fi
  # 生产主机**只能**以三种形式出现：① supervisor 的 PROD_HOSTS_RE 黑名单定义；
  # ② 文档里明确标明“黑名单/严禁/封禁”的警示段落；③ 标明「豁免」的显式放行说明
  # （2026-12-28 起，唯一适用 vps-lax，且必须同时出现开关名 FPH_SCANNER_PROD_EXEMPT
  # 或 EXEMPT_TARGETS，由下面的豁免判据逐条核对）。除此之外（节点清单、部署示例、
  # 回连示例里把生产机当可用节点）都算违规。
  # 先剥掉黑名单定义行与上述警示/豁免行，剩下还命中生产主机就是“被当节点用”。
  while read -r f; do
    [ -n "$f" ] || continue
    # 注释行同样要检：最容易残留的就是「当前节点是 aigchub-001」这类注释
    # （下一个维护者会照着它去部署）。警示性的注释已被上面的关键词过滤掉，
    # 所以这里不再整行跳过 `#`。
    leaked=$(grep -vE 'PROD_HOSTS_RE|黑名单|严禁|封禁|禁止|不得|REFUSED|事故|red-line|红线|豁免|例外|EXEMPT' "$f" 2>/dev/null \
      | grep -E "$PROD")
    if [ -n "$leaked" ]; then
      echo "  $f 把生产主机当成可用扫描节点（必须显式 FPH_SCANNER_NODES 指向专用扫描机）："
      printf '%s\n' "$leaked" | sed 's/^/      /' | head -3
      say_list
    fi
  done < <(printf '%s\n' scripts/scanner-supervisor.sh manage.sh start.sh README.md docs/distributed-scanning.md)
  # 豁免关键词只给 vps-lax 用。任何一行把 vps-lax 以外的生产主机说成「豁免」，
  # 都算违规（否则「豁免」会变成把 aigchub-001 之类也当扫描机的后门）。
  # 判据收窄：只有「肯定语气」把其它生产机当豁免对象才算违规——说明文字里
  # 「写 aigchub-001 之类其它生产机不会被放行」这类**否定**表述应当放行。
  while read -r f; do
    [ -n "$f" ] || continue
    abuse=$(grep -nE '豁免' "$f" 2>/dev/null \
      | grep -E 'aigchub-001|aigchub-wg|landui-001|leetcode-001|local-server-00[12]' \
      | grep -vE '不会|仍|照旧|一律|拒绝|REFUSED|不在|以外|其它')
    if [ -n "$abuse" ]; then
      echo "  $f 把 vps-lax 以外的生产主机标为豁免（豁免只对 vps-lax 生效）："
      printf '%s\n' "$abuse" | sed 's/^/      /' | head -3
      say_list
    fi
  done < <(printf '%s\n' scripts/scanner-supervisor.sh manage.sh start.sh README.md docs/distributed-scanning.md)
  # supervisor 必须自带黑名单（否则显式配错就会直接连过去）。
  if ! grep -q "PROD_HOSTS_RE" scripts/scanner-supervisor.sh 2>/dev/null; then
    echo "  supervisor 缺少生产主机黑名单（PROD_HOSTS_RE），显式配错时会直接部署到生产机"; say_list
  fi
  if ! grep -q "is_prod_host" scripts/scanner-supervisor.sh 2>/dev/null; then
    echo "  supervisor 未在 deploy/once 路径调用 is_prod_host（黑名单形同虚设）"; say_list
  fi

  # --- 生产主机豁免开关（2026-12-28）---
  # 允许唯一一台生产主机 vps-lax 承载扫描节点，但必须同时满足三条，缺一即违规：
  #   a. 豁免变量存在且**默认展开为空**（默认情况下行为与旧版一致）；
  #   b. is_exempt_host 的正例只认 vps-lax / 其公网 IP，且函数体内不得出现其它
  #      生产主机名（不许退化成「任意生产机可跑扫描」）；
  #   c. 黑名单必须仍覆盖 PROD 列表的每一条（豁免不能靠删黑名单来实现）。
  if grep -q "FPH_SCANNER_PROD_EXEMPT" scripts/scanner-supervisor.sh 2>/dev/null; then
    # a. 默认值：只允许 `${FPH_SCANNER_PROD_EXEMPT:-}` 这种空展开。
    if grep -qE '^FPH_SCANNER_PROD_EXEMPT="[^$]' scripts/scanner-supervisor.sh 2>/dev/null; then
      echo "  supervisor 的 FPH_SCANNER_PROD_EXEMPT 默认值非空（豁免必须默认关闭）"; say_list
    fi

    # 豁免目标可能写成独立常量（EXEMPT_TARGETS）再由函数引用；两处一起看。
    exempt_fn=$(awk '/^is_exempt_host\(\)/,/^\}/' scripts/scanner-supervisor.sh 2>/dev/null)
    exempt_region=$(printf '%s\n%s\n' \
      "$(grep -E '^EXEMPT_TARGETS=' scripts/scanner-supervisor.sh 2>/dev/null)" "$exempt_fn")
    # b1. 正例：必须认 vps-lax。
    if ! printf '%s' "$exempt_region" | grep -q 'vps-lax'; then
      echo "  is_exempt_host 未把 vps-lax 作为豁免值（开关形同虚设）"; say_list
    fi
    # b2. 反例：除了 vps-lax 及其公网 IP，其它生产主机名不得出现在豁免定义里。
    while read -r h; do
      [ -n "$h" ] || continue
      [ "$h" = "vps-lax" ] && continue
      if printf '%s' "$exempt_region" | grep -qF "$h"; then
        echo "  is_exempt_host 把 vps-lax 以外的生产主机（$h）也放进了豁免"; say_list
      fi
    done < <(printf '%s\n' "$PROD" | tr '|' '\n')
    # 公网 IP 写法只允许 vps-lax 那一个。
    exempt_ips=$(printf '%s' "$exempt_region" | grep -oE '([0-9]{1,3}\.){3}[0-9]{1,3}' | sort -u)
    while read -r ip; do
      [ -n "$ip" ] || continue
      [ "$ip" = "192.238.245.22" ] && continue
      echo "  is_exempt_host 出现了非 vps-lax 的 IP（$ip）"; say_list
    done < <(printf '%s\n' "$exempt_ips")

    # c. 黑名单覆盖：PROD 每一条都必须仍被 PROD_HOSTS_RE 命中。
    sup_re=$(grep -oE "PROD_HOSTS_RE='[^']*'" scripts/scanner-supervisor.sh 2>/dev/null \
      | head -1 | sed "s/^PROD_HOSTS_RE='//; s/'\$//")
    if [ -z "$sup_re" ]; then
      echo "  supervisor 找不到 PROD_HOSTS_RE 定义"; say_list
    else
      while read -r h; do
        [ -n "$h" ] || continue
        if ! printf '%s' "$h" | grep -qE "$sup_re"; then
          echo "  supervisor 黑名单不再覆盖生产主机 $h（豁免不得靠删黑名单实现）"; say_list
        fi
      done < <(printf '%s\n' "$PROD" | tr '|' '\n')
    fi
  fi
fi

echo "== 14e. 业务部署只能落在 prod 主机（vps-lax），不得落到既有业务机 =="
# 2026-12-16 事故：整站（api-server + 容器 MySQL + 前端）被部署到 aigchub-001，
# 抢了 fph.zhaixingren.cn:8443 对外入口，那台机同时承载几十个站点与业务容器。
# 处置见 docs/vps-deployment.md §7。判据（静态）：
#   1. deploy-vps.sh 必须有主机白名单，且只允许 vps-lax；
#   2. server-url.txt 不得再把已拆除的入口当入口（文档里的警示性叙述不算）。
if [ -f scripts/deploy-vps.sh ]; then
  if ! grep -q "ALLOWED_HOSTS" scripts/deploy-vps.sh 2>/dev/null; then
    echo "  deploy-vps.sh 缺少主机白名单（须拒绝非 vps-lax 的目标）"; say_list
  else
    allowed=$(sed -n "s/^ALLOWED_HOSTS='\(.*\)'$/\1/p" scripts/deploy-vps.sh 2>/dev/null)
    if [ "$allowed" != "vps-lax" ]; then
      echo "  deploy-vps.sh 白名单不是唯一 prod（当前：'${allowed:-未定义}'）"; say_list
    fi
  fi
fi
if [ -f server-url.txt ]; then
  leaked=$(grep -nE 'fph\.zhaixingren\.cn:8443|8\.130\.35\.126' server-url.txt 2>/dev/null)
  if [ -n "$leaked" ]; then
    echo "  server-url.txt 仍在声明已拆除的 aigchub-001 入口（prod 应为 vps-lax：18080）："
    printf '%s\n' "$leaked" | sed 's/^/      /' | head -3
    say_list
  fi
fi

echo "== 14. 部署脚本与 pm2 配置必须一致（构建产物名 / 进程名）=="
# 2026-12-07 实测两处不一致：
#   1. manage.sh build:scanner 输出 `scanner`，而 pm2 加载 `./free-proxy-scanner`
#      → 构建"成功"但重启的仍是旧二进制，部署形同虚设；
#   2. ecosystem.config.js 的 app 名是 `free-proxy-api`，而实际进程名与
#      manage.sh health 的重启目标是 `free-proxy-hunter-api-server`。
# 判据（静态、不执行）：
#   - ecosystem 引用的 script 必须已被某个构建命令产出；
#   - ecosystem 里的每个 name 必须出现在 manage.sh（health 重启名单）。
if [ -f ecosystem.config.js ] && [ -f manage.sh ]; then
  # 用进程替换而不是管道：管道会起子 shell，子 shell 里设置的 FOUND 传不回
  # 父 shell，门禁会「报了违规却仍判定通过」（本检查项首次写入时踩过）。
  while read -r line; do
    [ -n "$line" ] || continue
    name=$(printf '%s' "$line" | sed -E 's/.*"name":"([^"]*)".*/\1/')
    script=$(printf '%s' "$line" | sed -E 's/.*"script":"([^"]*)".*/\1/')
    case "$script" in
      npm|\*) 
        # npm 入口（前端 dev server 等）没有健康端点、也没有按名字重启的修复
        # 动作，只要它由 `pm2 <cmd> ecosystem.config.js` 整体托管即可。
        grep -q -- "ecosystem.config.js" manage.sh 2>/dev/null || say_list
        continue ;;
    esac
    base=$(basename "$script")
    # **不设白名单**：任何非 npm 的二进制入口都必须有对应的构建命令。
    # 此前这里是 `case "$base" in *api-server|free-proxy-scanner)` 的白名单，
    # 于是 script 写错（如 ./bogus-binary）时命中不到分支、被 continue 跳过，
    # 门禁打印 ✅ 而实际不拦截（2026-12-08 注入 `./bogus-binary` 实测确认）。
    if ! grep -q -- "-o $base" manage.sh 2>/dev/null; then
      echo "  ecosystem script=$script，但 manage.sh 没有 \`go build -o $base\`"; say_list
    fi
    if [ ! -d "$(dirname "$script")" ] && [ -n "$(dirname "$script")" ]; then
      # 相对路径的 script 必须在 cwd 下真实存在（绝对路径由运维自备，跳过）。
      case "$script" in
        /*) : ;;
        *) if [ ! -e "${base}" ] && ! find . -maxdepth 3 -name "$base" -quit 2>/dev/null | grep -q .; then
             echo "  ecosystem script=$script 在当前仓库内不存在（构建产物名/路径写错？）"; say_list
           fi ;;
      esac
    fi
    # 二进制入口（api-server 等）：name 必须出现在 manage.sh —— 它正是
    # `manage.sh health` 自动修复时 `pm2 restart <name>` 的目标。名字不一致
    # 会让修复重启另一个对象（2026-12-07 的 free-proxy-api 事故）。
    if ! grep -q -- "$name" manage.sh 2>/dev/null; then
      echo "  ecosystem name=$name，但 manage.sh 未引用该进程名（health 修复会重启错对象）"; say_list
    fi
    # stop_exit_codes 会让「优雅退出（exit 0）」被 pm2 当成主动停止、不再拉起。
    # 本项目的 scanner 正是 SIGTERM → 缓冲落盘 → exit 0，因此禁止使用该项
    # （详见 ecosystem.config.js 内注释与 ARCHITECTURE-MAP §二十·12）。
    if node -e '
const apps = require("./ecosystem.config.js").apps;
const bad = apps.filter(a => a.stop_exit_codes && a.stop_exit_codes.length);
if (bad.length) { console.log(bad.map(a => a.name).join(",")); process.exit(1); }
process.exit(0);
' >/dev/null 2>&1; then :; else
      echo "  ecosystem 设置了 stop_exit_codes（优雅退出 exit 0 会被当成主动停止而不再拉起）"; say_list
    fi
  done < <(node -e '
const apps = require("./ecosystem.config.js").apps;
for (const a of apps) {
  console.log(JSON.stringify({name:a.name, script:String(a.script||"")}));
}' 2>/dev/null)
fi

echo "== 15. 本机进程托管唯一走 pm2（禁止 nohup/pidfile/watchdog 另起一套）=="
# 2026-12-13 复核：api-server 与前端同时被三套机制争夺——pm2（真正在跑）、
# start.sh 的 nohup + pids/*.pid（从未运行、pid 全是陈旧值）、manage.sh health
# 按 pidfile 判定并重启（判「不存在」→ 再拉起一份抢 53361）。详见 ADR-0006。
# 判据（静态，针对**本仓库自身**；子仓库的 pid 文件由 §12 管）：
#   1. 仓库内不得有被跟踪的 pids/ 文件；
#   2. start.sh 不得出现 nohup / pkill / watchdog 等自建托管；
#   3. manage.sh 不得以 pids/*.pid 作为进程存活判据。
if [ -n "$(git ls-files pids 2>/dev/null)" ]; then
  echo "  pids/ 下有被跟踪的 pid 文件（陈旧 pid 会误导状态查询与 health 修复）"; say_list
fi
if [ -f start.sh ]; then
  leaked=$(grep -nE '(^|[^#])\b(nohup|pkill)\b' start.sh 2>/dev/null | grep -vE '^\s*[0-9]+:\s*#' || true)
  if [ -n "$leaked" ]; then
    echo "  start.sh 自建进程托管（本机托管唯一走 pm2，见 ADR-0006）："
    printf '%s\n' "$leaked" | sed 's/^/      /' | head -3
    say_list
  fi
  if grep -qE '^\s*watchdog\(\)|pids/watchdog' start.sh 2>/dev/null; then
    echo "  start.sh 仍带 watchdog 循环（pm2 的 autorestart 已覆盖该职责）"; say_list
  fi
fi
if [ -f manage.sh ]; then
  if grep -nE 'pids/api-server\.pid|pidfile=.*pids/' manage.sh 2>/dev/null | grep -qE 'kill -0|cat '; then
    echo "  manage.sh 以 pids/*.pid 判定进程存活（陈旧 pid 会导致双实例）"; say_list
  fi
  # dynamic-proxy-server 已被内置网关取代（18000 无监听），不得回到启动链。
  if grep -nE '^start_dynamic_proxy\(\)|DP_DIR/dynamic-proxy-server' start.sh 2>/dev/null | grep -q .; then
    echo "  start.sh 仍在启动 dynamic-proxy-server（已被 api-server 内置网关取代）"; say_list
  fi
fi

echo
if [ "$FOUND" -eq 0 ]; then
  echo "✅ 无违规。"
  exit 0
fi
echo "以上为待处理清单（对应 docs/ARCHITECTURE.md §2.2/§3/§6）。"
[ "$STRICT" -eq 1 ] && exit 1
exit 0
