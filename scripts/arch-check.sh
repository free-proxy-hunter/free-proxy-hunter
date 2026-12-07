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
KA=free-proxy-scanner/cmd/scanner/cmd/keepalive.go
if [ -f "$KA" ] && grep -q 'validator\.NewValidator\|validator\.NewPostValidator' "$KA" 2>/dev/null; then
  echo "  $KA 用 scanner Validator 做保活判据（应改走 api-server 统一判据）"; say_list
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
# 扫描节点；如果 supervisor 存在，它引用的命令文件必须存在。
if [ -f scripts/scanner-supervisor.sh ]; then
  if grep -q "name: 'free-proxy-scanner" ecosystem.config.js 2>/dev/null; then
    echo "  ecosystem.config.js 仍托管 free-proxy-scanner，会与 supervisor 抢节点"; say_list
  fi
  # 从节点清单里取 "相对 $ROOT/free-proxy-scanner 目录的二进制名"（首 token）。
  while read -r bin; do
    [ -n "$bin" ] || continue
    bin="${bin#./}"        # 去掉 ./ 前缀：清单里写的是 ./free-proxy-scanner
    case "$bin" in
      /*|*/*) continue ;;  # 绝对路径 / 外部脚本（如 ~/.fph-node2/run.sh）由运维自备
      *.sh) continue ;;
    esac
    if [ ! -x "free-proxy-scanner/$bin" ]; then
      echo "  supervisor 引用的 $bin 不存在或不可执行（先跑 ./manage.sh build:scanner）"; say_list
    fi
  done < <(grep -oE '\|\$ROOT/free-proxy-scanner\|[^|]+' scripts/scanner-supervisor.sh 2>/dev/null \
             | sed -E 's/.*\|(\S+).*/\1/' | sort -u)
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
      npm|\*) continue ;;   # 非二进制入口（npm 子命令、通配）不在此判据
    esac
    base=$(basename "$script")
    case "$base" in
      *api-server|free-proxy-scanner) ;;
      *) continue ;;
    esac
    if ! grep -q -- "-o $base" manage.sh 2>/dev/null; then
      echo "  ecosystem script=$script，但 manage.sh 没有 \`go build -o $base\`"; say_list
    fi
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

echo
if [ "$FOUND" -eq 0 ]; then
  echo "✅ 无违规。"
  exit 0
fi
echo "以上为待处理清单（对应 docs/ARCHITECTURE.md §2.2/§3/§6）。"
[ "$STRICT" -eq 1 ] && exit 1
exit 0
