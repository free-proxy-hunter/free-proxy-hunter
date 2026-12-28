#!/usr/bin/env bash
# 发布 **rci 版** scanner（TLS 指纹后端）。
#
# 与 publish-scanner.sh 的关系：两者互不替代。
#   - publish-scanner.sh 是生产默认链，CGO_ENABLED=0 交叉编译所有平台，纯 Go；
#   - 本脚本只出 linux/amd64 一个产物（cgo 不能交叉编译），且**必须**带上
#     librust_curl_impersonate_ffi.so。默认链永不经过这里。
#
# 用法：
#   RCI_LIB_DIR=/path/to/lib ./scripts/publish-scanner-rci.sh
#
# 产物布局（解包即用，不依赖 LD_LIBRARY_PATH，rpath 是 $ORIGIN/lib）：
#   scanner-bin-rci/linux/amd64/free-proxy-scanner
#   scanner-bin-rci/linux/amd64/lib/librust_curl_impersonate_ffi.so
#
# 回滚：换回 publish-scanner.sh 的纯 Go 产物即可；rci 产物只是同一命令名的
# 另一个文件，配置里的 scan.download_backend 会随之变成「未带 rci 构建」。

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SCANNER_DIR="$ROOT/free-proxy-scanner"
OUT="$ROOT/free-proxy-hunter-api-server/data/scanner-bin-rci/linux/amd64"

RCI_LIB_DIR="${RCI_LIB_DIR:-}"
LIB_NAME="librust_curl_impersonate_ffi.so"

step() { printf '\n== %s ==\n' "$1"; }
die()  { printf '错误: %s\n' "$1" >&2; exit 1; }

step "检查共享库"
[ -n "$RCI_LIB_DIR" ] || die "必须设置 RCI_LIB_DIR 指向含 $LIB_NAME 的目录"
[ -f "$RCI_LIB_DIR/$LIB_NAME" ] || die "找不到 $RCI_LIB_DIR/$LIB_NAME"
echo "  $RCI_LIB_DIR/$LIB_NAME ($(du -h "$RCI_LIB_DIR/$LIB_NAME" | awk '{print $1}'))"

step "构建 rci 版 scanner"
mkdir -p "$OUT/lib"
# LDFLAGS 里不写 -Wl,-rpath：rpath 由 internal/outbound/rci/do_rci.go 的
# #cgo LDFLAGS 固定为 $ORIGIN/lib，保证产物无论从哪来都从同目录 lib/ 找库。
(
  cd "$SCANNER_DIR"
  CGO_ENABLED=1 GOOS=linux GOARCH=amd64 \
    CGO_LDFLAGS="-L$RCI_LIB_DIR -lrust_curl_impersonate_ffi" \
    go build -tags rci -trimpath -ldflags "-s -w" \
    -o "$OUT/free-proxy-scanner" ./cmd/scanner
)
cp "$RCI_LIB_DIR/$LIB_NAME" "$OUT/lib/$LIB_NAME"
printf 'ok (%s)\n' "$(du -h "$OUT/free-proxy-scanner" | awk '{print $1}')"

step "校验产物"
# 1) 不能是静态可执行：cgo 版必然动态链接 libc 与共享库。
file "$OUT/free-proxy-scanner" | grep -q 'dynamically linked' \
  || die "产物不是动态链接，rci 构建异常"
# 2) rpath 必须是 $ORIGIN/lib，不能是构建机的绝对路径（换机器就跑不起来）。
runpath="$(readelf -d "$OUT/free-proxy-scanner" | sed -n 's/.*RUNPATH.*\[\(.*\)\]/\1/p')"
[ "$runpath" = '$ORIGIN/lib' ] || die "RUNPATH = '$runpath'，期望 \$ORIGIN/lib"
echo "  RUNPATH: $runpath"
# 3) 依赖里必须能看到共享库名（且不能已被解析成绝对路径）。
ldd "$OUT/free-proxy-scanner" | grep -q "$LIB_NAME" \
  || die "静态依赖里没有 $LIB_NAME"
echo "  依赖: $(ldd "$OUT/free-proxy-scanner" | grep "$LIB_NAME" | awk '{print $1}')"
# 4) 冒烟：在本机从产物目录直接起，确认两端都不依赖外部环境变量。
if [ -x "$OUT/free-proxy-scanner" ]; then
  ( cd /tmp && "$OUT/free-proxy-scanner" version >/dev/null 2>&1 ) \
    || die "产物无法启动（多半是共享库查找路径失效）"
  echo "  冒烟: version 子命令可运行"
fi

step "完成"
echo "产物: $OUT"
echo "分发: 把 free-proxy-scanner 与 lib/ 一起拷到目标机的安装目录（保持同级）"
echo "启用: 配置 scan.download_backend: rci；启动日志应打印"
echo '      「下载后端: rust-curl-impersonate（rci 构建，TLS 指纹伪装生效）」'
