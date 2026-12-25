#!/usr/bin/env bash
# 发布扫描器二进制到 api-server 的下载目录（一键接入的下载端）。
#
# 用法：
#   scripts/publish-scanner.sh                 # 交叉编译 4 个平台并落到默认目录
#   scripts/publish-scanner.sh --out /opt/fph/api-server/data/scanner-bin
#
# 目标目录与 api-server 的 server.bin_dir 一致（为空时默认 <cwd>/data/scanner-bin）。
# api-server 以只读路由 GET /api/v1/scanner/bin/<os>/<arch>/free-proxy-scanner
# 对外提供这些文件，接入命令因此不再需要 scp。
#
# 红线：只发布二进制，**不部署、不启动 scanner**。扫描节点的放置见
# scripts/scanner-supervisor.sh（生产机黑名单在这里同样生效，与发布无关）。
#
# 本机（cc11001100 的工作站）不得在其出口跑 scanner——发布脚本也不运行任何
# 扫描进程，只做 go build。

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SCANNER_DIR="$ROOT/free-proxy-scanner"
OUT="$ROOT/free-proxy-hunter-api-server/data/scanner-bin"
PLATFORMS="linux/amd64 linux/arm64 darwin/amd64 darwin/arm64"

while [ $# -gt 0 ]; do
  case "$1" in
    --out) [ -n "${2:-}" ] || { echo "--out 需要目录参数" >&2; exit 2; }; OUT="$2"; shift 2 ;;
    --out=*) OUT="${1#--out=}"; shift ;;
    -h|--help) sed -n '2,12p' "$0"; exit 0 ;;
    *) echo "未知参数: $1" >&2; exit 2 ;;
  esac
done

step() { printf '\n\033[1;36m==> %s\033[0m\n' "$*"; }
fail() { printf '\033[1;31m✗ %s\033[0m\n' "$*" >&2; exit 1; }

[ -d "$SCANNER_DIR" ] || fail "找不到 $SCANNER_DIR"

step "构建并发布扫描器二进制 → $OUT"
for pair in $PLATFORMS; do
  os="${pair%/*}"; arch="${pair#*/}"
  dest="$OUT/$os/$arch"
  mkdir -p "$dest"
  printf '  - %s/%s ... ' "$os" "$arch"
  ( cd "$SCANNER_DIR" &&
    CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath \
      -ldflags "-s -w" -o "$dest/free-proxy-scanner" ./cmd/scanner )
  printf 'ok (%s)\n' "$(du -h "$dest/free-proxy-scanner" | awk '{print $1}')"
done

# 校验：每个平台都必须是静态可执行文件（否则目标机缺 libc 会跑不起来）。
step "校验产物"
for pair in $PLATFORMS; do
  os="${pair%/*}"; arch="${pair#*/}"
  file "$OUT/$os/$arch/free-proxy-scanner"
done

step "完成"
echo "下载地址:"
for pair in $PLATFORMS; do
  echo "  http://<api-server>/api/v1/scanner/bin/$pair/free-proxy-scanner"
done
echo
echo "提示：api-server 的 server.bin_dir 为空时默认读取其工作目录下的 data/scanner-bin；"
echo "      生产机请把它指到本脚本 --out 的同一目录，并在配置里设 server.public_url。"
