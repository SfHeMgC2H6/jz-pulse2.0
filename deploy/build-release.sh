#!/bin/sh
# 本地构建发布包：Linux amd64 服务端 + systemd/logrotate/Nginx 配置 + 安装脚本。
# 若本机有 JDK 与 ANDROID_SDK_ROOT，会顺带构建 Android APK。
set -eu

ROOT="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)"
OUT="${OUT_DIR:-$ROOT/dist}"
BIN_NAME="${BIN_NAME:-clearlove-linux-amd64}"
STAMP="$(date +%Y%m%d-%H%M%S)"
PKG="$OUT/jz-pulse-deploy-$STAMP"

command -v go >/dev/null 2>&1 || {
    echo "需要 Go 工具链：https://go.dev/dl/" >&2
    exit 1
}

mkdir -p "$PKG"

echo "== 编译 Linux amd64 服务端"
(
    cd "$ROOT"
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
        go build -trimpath -ldflags="-s -w" -o "$PKG/$BIN_NAME" .
)

for f in clearlove-jyzx.service clearlove-jyzx.logrotate nginx-jyzx.conf install.sh README.md; do
    cp "$ROOT/deploy/$f" "$PKG/"
done
printf 'BIN_NAME=%s\n' "$BIN_NAME" > "$PKG/release.env"

if [ -n "${ANDROID_SDK_ROOT:-}" ] && command -v javac >/dev/null 2>&1; then
    echo "== 编译 Android APK"
    (
        cd "$ROOT/android"
        OUT="$PKG/jz-pulse.apk" ./build.sh
    )
else
    echo "== 未检测到 JDK / ANDROID_SDK_ROOT，跳过 APK（可单独在 android/ 下构建）"
fi

if command -v sha256sum >/dev/null 2>&1; then
    (
        cd "$PKG"
        sha256sum "$BIN_NAME" > SHA256SUMS
        if [ -f jz-pulse.apk ]; then
            sha256sum jz-pulse.apk >> SHA256SUMS
        fi
    )
fi

chmod +x "$PKG/install.sh"
tar -C "$OUT" -czf "$OUT/jz-pulse-deploy-$STAMP.tar.gz" "jz-pulse-deploy-$STAMP"

echo
echo "发布包: $OUT/jz-pulse-deploy-$STAMP.tar.gz"
echo "内容: $PKG"
ls -lh "$PKG"
