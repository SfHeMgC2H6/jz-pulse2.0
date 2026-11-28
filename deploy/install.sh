#!/bin/sh
# 在服务器上以 root 运行；默认路径与当前 jz-wall.top 生产部署一致。
# 可通过环境变量覆盖：
#   APP_DIR / APP_USER / APP_GROUP / BIN_NAME / LOG_FILE / SERVICE_NAME / PORT
#   INSTALL_NGINX=1 安装示例 Nginx 配置，NGINX_CONF/NGINX_BIN 指定路径
#   NGINX_CONF 默认 /www/server/panel/vhost/nginx/go_jyzx.conf
#   NGINX_BIN  默认 nginx（宝塔通常是 /www/server/nginx/sbin/nginx）
set -eu

PKG_DIR="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)"
if [ -z "${BIN_NAME:-}" ] && [ -f "$PKG_DIR/release.env" ]; then
    # 发布包由 build-release.sh 生成，记录实际二进制名；显式环境变量优先。
    . "$PKG_DIR/release.env"
fi
APP_DIR="${APP_DIR:-/www/wwwroot/jyzx.top}"
APP_USER="${APP_USER:-www}"
APP_GROUP="${APP_GROUP:-www}"
BIN_NAME="${BIN_NAME:-clearlove-linux-amd64}"
LOG_FILE="${LOG_FILE:-/www/wwwlogs/go/jyzx.log}"
SERVICE_NAME="${SERVICE_NAME:-clearlove-jyzx}"
PORT="${PORT:-16868}"
TRUSTED_PROXIES="${TRUSTED_PROXIES:-127.0.0.0/8,::1/128}"
INSTALL_NGINX="${INSTALL_NGINX:-0}"
NGINX_CONF="${NGINX_CONF:-/www/server/panel/vhost/nginx/go_jyzx.conf}"
NGINX_BIN="${NGINX_BIN:-nginx}"

if [ "$(id -u)" != "0" ]; then
    echo "请使用 root 运行该脚本" >&2
    exit 1
fi
if ! id "$APP_USER" >/dev/null 2>&1; then
    echo "运行用户不存在: $APP_USER（可用 APP_USER=... 覆盖）" >&2
    exit 1
fi

for f in "$BIN_NAME" "$SERVICE_NAME.service" "$SERVICE_NAME.logrotate" "nginx-jyzx.conf"; do
    if [ ! -f "$PKG_DIR/$f" ]; then
        echo "安装包缺少文件: $PKG_DIR/$f" >&2
        exit 1
    fi
done

echo "== 安装目录: $APP_DIR"
install -d -o "$APP_USER" -g "$APP_GROUP" -m 0755 "$APP_DIR" "$APP_DIR/uploads"
install -d -o "$APP_USER" -g "$APP_GROUP" -m 0700 "$APP_DIR/data"
install -d -o "$APP_USER" -g "$APP_GROUP" -m 0755 "$(dirname "$LOG_FILE")"

if [ -f "$APP_DIR/$BIN_NAME" ]; then
    BACKUP="$APP_DIR/$BIN_NAME.bak.$(date +%Y%m%d%H%M%S)"
    cp -a "$APP_DIR/$BIN_NAME" "$BACKUP"
    echo "== 已备份旧二进制: $BACKUP"
fi

# 先停止旧服务/手工进程，避免覆盖正在执行的二进制时出现 Text file busy。
systemctl stop "$SERVICE_NAME" 2>/dev/null || true
if command -v pgrep >/dev/null 2>&1; then
    OLD_PIDS="$(pgrep -f "^$APP_DIR/$BIN_NAME$" 2>/dev/null || true)"
    if [ -z "$OLD_PIDS" ]; then
        OLD_PIDS="$(pgrep -f "(^|/)$BIN_NAME$" 2>/dev/null || true)"
    fi
    if [ -n "$OLD_PIDS" ]; then
        echo "== 停止旧的手工进程: $OLD_PIDS"
        kill $OLD_PIDS 2>/dev/null || true
        sleep 2
        if kill -0 $OLD_PIDS 2>/dev/null; then
            kill -9 $OLD_PIDS 2>/dev/null || true
            sleep 1
        fi
    fi
fi

install -o "$APP_USER" -g "$APP_GROUP" -m 0755 "$PKG_DIR/$BIN_NAME" "$APP_DIR/$BIN_NAME"

# 先创建日志文件，保证 systemd append 与 logrotate 都有目标。
: >> "$LOG_FILE"
chown "$APP_USER:$APP_GROUP" "$LOG_FILE"
chmod 0640 "$LOG_FILE"

echo "== 安装 systemd 单元"
sed \
    -e "s#^WorkingDirectory=.*#WorkingDirectory=$APP_DIR#" \
    -e "s#^ExecStart=.*#ExecStart=$APP_DIR/$BIN_NAME#" \
    -e "s#^User=.*#User=$APP_USER#" \
    -e "s#^Group=.*#Group=$APP_GROUP#" \
    -e "s#^Environment=CLEARLOVE_DATA_DIR=.*#Environment=CLEARLOVE_DATA_DIR=$APP_DIR/data#" \
    -e "s#^Environment=CLEARLOVE_UPLOAD_DIR=.*#Environment=CLEARLOVE_UPLOAD_DIR=$APP_DIR/uploads#" \
    -e "s#^Environment=PORT=.*#Environment=PORT=$PORT#" \
    -e "s#^Environment=CLEARLOVE_TRUSTED_PROXIES=.*#Environment=CLEARLOVE_TRUSTED_PROXIES=$TRUSTED_PROXIES#" \
    -e "s#^StandardOutput=append:.*#StandardOutput=append:$LOG_FILE#" \
    "$PKG_DIR/$SERVICE_NAME.service" > "/etc/systemd/system/$SERVICE_NAME.service"
chmod 0644 "/etc/systemd/system/$SERVICE_NAME.service"

echo "== 安装 logrotate"
sed "s#/www/wwwlogs/go/jyzx.log#$LOG_FILE#" "$PKG_DIR/$SERVICE_NAME.logrotate" \
    > "/etc/logrotate.d/$SERVICE_NAME"
chmod 0644 "/etc/logrotate.d/$SERVICE_NAME"
if command -v logrotate >/dev/null 2>&1; then
    logrotate -d "/etc/logrotate.d/$SERVICE_NAME" >/dev/null 2>&1 || true
fi

systemctl daemon-reload
systemctl enable "$SERVICE_NAME" >/dev/null
systemctl restart "$SERVICE_NAME"

echo "== 等待服务就绪"
READY=0
i=0
while [ "$i" -lt 20 ]; do
    if command -v curl >/dev/null 2>&1; then
        if [ "$(curl -s -o /dev/null -w '%{http_code}' \
            "http://127.0.0.1:$PORT/" 2>/dev/null || true)" = "200" ]; then
            READY=1
            break
        fi
    else
        READY=1
        break
    fi
    i=$((i + 1))
    sleep 1
done
if [ "$READY" != "1" ]; then
    echo "服务未就绪，最近日志：" >&2
    journalctl -u "$SERVICE_NAME" -n 50 --no-pager >&2 || true
    exit 1
fi

if command -v curl >/dev/null 2>&1; then
    CODE="$(curl -s -o /dev/null -w '%{http_code}' \
        "http://127.0.0.1:$PORT/api/v1/events?latest=1" || true)"
    if [ "$CODE" != "401" ] && [ "$CODE" != "200" ]; then
        echo "警告: /api/v1/events 返回 $CODE，请检查服务端是否为本次构建版本" >&2
    else
        echo "== 事件接口已生效（未登录返回 $CODE）"
    fi
fi

if [ "$INSTALL_NGINX" = "1" ]; then
    if ! command -v "$NGINX_BIN" >/dev/null 2>&1; then
        echo "找不到 Nginx 可执行文件: $NGINX_BIN" >&2
        exit 1
    fi
    if [ -f "$NGINX_CONF" ]; then
        cp -a "$NGINX_CONF" "$NGINX_CONF.bak.$(date +%Y%m%d%H%M%S)"
    fi
    install -m 0644 "$PKG_DIR/nginx-jyzx.conf" "$NGINX_CONF"
    if "$NGINX_BIN" -t; then
        "$NGINX_BIN" -s reload
        echo "== Nginx 配置已安装并重载"
    else
        echo "Nginx 配置校验失败，请检查 server_name、证书路径和 Cloudflare 网段" >&2
        exit 1
    fi
fi

echo
echo "部署完成: $SERVICE_NAME"
echo "  状态: systemctl status $SERVICE_NAME"
echo "  日志: journalctl -u $SERVICE_NAME -f 或 $LOG_FILE"
echo "  健康: curl -I http://127.0.0.1:$PORT/"
if [ "$INSTALL_NGINX" != "1" ]; then
    echo "  Nginx 示例未自动安装；确认后可用 INSTALL_NGINX=1 重新运行，或手工复制 nginx-jyzx.conf。"
fi
