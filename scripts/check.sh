#!/usr/bin/env bash
# 提交前门禁（本地与 CI 用同一套，见 docs/SCALING.md §4.1）。
#
# 用法：./scripts/check.sh [仓库名...]（默认检查全部子仓库）

set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

REPOS=("$@")
if [ ${#REPOS[@]} -eq 0 ]; then
  REPOS=(free-proxy-hunter-api-server free-proxy-scanner shared)
fi

fail=0
step() { printf '\n\033[1m== %s ==\033[0m\n' "$*"; }
bad()  { echo "  ✗ $*"; fail=1; }

step "架构约束"
# --strict：违规必须阻断提交。此前不带 --strict 时 arch-check 只打印清单、
# 恒返回 0，于是「单文件 471 行 / 单包 18 文件」这类违规可以一路通过门禁
# 回潮（2026-12-07 复核时确认了这一漏洞）。门禁的意义就在于违规即失败。
if ! ./scripts/arch-check.sh --strict; then bad "arch-check 有违规"; fi

for repo in "${REPOS[@]}"; do
  [ -d "$repo" ] || continue
  step "构建：$repo"
  (cd "$repo" && go build ./...) || bad "$repo 构建失败"

  step "静态检查：$repo"
  (cd "$repo" && go vet ./...) || bad "$repo vet 失败"

  step "import 卫生：$repo"
  if command -v goimports >/dev/null 2>&1; then
    out=$(cd "$repo" && goimports -l . 2>/dev/null | grep -v vendor)
    [ -n "$out" ] && { echo "$out"; bad "$repo 有未格式化的 import"; }
  else
    echo "  （未安装 goimports，跳过）"
  fi
done

echo
if [ "$fail" -eq 0 ]; then
  echo "✅ 门禁通过"
  exit 0
fi
echo "❌ 门禁未通过"
exit 1
