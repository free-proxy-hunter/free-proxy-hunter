#!/usr/bin/env bash
# 提交前门禁（本地与 CI 用同一套，见 docs/SCALING.md §4.1）。
#
# 用法：./scripts/check.sh [仓库名...]（默认检查全部子仓库）

set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

REPOS=("$@")
if [ ${#REPOS[@]} -eq 0 ]; then
  # Go 侧逐个仓库检查；前端仓库没有 Go module，走 `tsc --noEmit`（见下）。
  REPOS=(free-proxy-hunter-api-server free-proxy-scanner shared goat-server)
fi

fail=0
step() { printf '\n\033[1m== %s ==\033[0m\n' "$*"; }
bad()  { echo "  ✗ $*"; fail=1; }

step "架构约束"
# --strict：违规必须阻断提交。此前不带 --strict 时 arch-check 只打印清单、
# 恒返回 0，于是「单文件 471 行 / 单包 18 文件」这类违规可以一路通过门禁
# 回潮（2026-12-07 复核时确认了这一漏洞）。门禁的意义就在于违规即失败。
if ! ./scripts/arch-check.sh --strict; then bad "arch-check 有违规"; fi

# 在仓库内跑 go 命令。仓库不在根 go.work 的 use 列表里时 go 会直接报错退出
# （"directory prefix . does not contain modules listed in go.work"），
# goat-server / dynamic-proxy-server 就属于这种情况——门禁曾把它误报成构建
# 失败，也曾在 `|| bad` 前被吞掉。这里检测到该错误就改用 GOWORK=off 重跑，
# 而不是让「没检查」看起来像「检查通过」。
go_in_repo() {
  local dir="$1"; shift
  local out rc
  out=$(cd "$dir" && "$@" 2>&1); rc=$?
  if printf '%s' "$out" | grep -q 'does not contain modules listed in go.work'; then
    out=$(cd "$dir" && GOWORK=off "$@" 2>&1); rc=$?
  fi
  [ -n "$out" ] && printf '%s\n' "$out"
  return "$rc"
}

for repo in "${REPOS[@]}"; do
  [ -d "$repo" ] || continue
  if [ ! -f "$repo/go.mod" ]; then
    echo "  （$repo 无 go.mod，跳过 Go 检查）"
    continue
  fi
  step "构建：$repo"
  go_in_repo "$repo" go build ./... || bad "$repo 构建失败"

  step "静态检查：$repo"
  go_in_repo "$repo" go vet ./... || bad "$repo vet 失败"

  step "import 卫生：$repo"
  if command -v goimports >/dev/null 2>&1; then
    out=$(cd "$repo" && goimports -l . 2>/dev/null | grep -v vendor)
    [ -n "$out" ] && { echo "$out"; bad "$repo 有未格式化的 import"; }
  else
    echo "  （未安装 goimports，跳过）"
  fi
done

# 前端：类型检查必须进提交门禁。
#
# 此前 arch-check 只看 Go 仓库，前端唯一的把关是「有人记得跑 npm run build」；
# 构建失败要等到部署或用户打开页面才暴露（2026-12-12 的详情页事故就是这么
# 埋下的——类型层面看不出来，但同类问题在 tsc 下会被拦住）。`tsc --noEmit`
# 与 `npm run build` 的 tsc 阶段等价，但不动 node_modules、不写 dist。
if [ -d free-proxy-hunter-webpage ] && [ -f free-proxy-hunter-webpage/package.json ]; then
  step "前端类型检查：tsc --noEmit"
  if [ ! -d free-proxy-hunter-webpage/node_modules ]; then
    echo "  （未安装 node_modules，跳过）"
  elif ! (cd free-proxy-hunter-webpage && npx --no-install tsc --noEmit 2>&1); then
    bad "前端类型检查失败"
  fi
fi

echo
if [ "$fail" -eq 0 ]; then
  echo "✅ 门禁通过"
  exit 0
fi
echo "❌ 门禁未通过"
exit 1
