# 部署与升级

本目录提供当前 `jz-wall.top` 生产布局的完整部署包：服务端二进制、systemd 单元、
logrotate、Nginx 反向代理示例和一键安装脚本。默认路径与现有线上部署一致：

```text
/www/wwwroot/jyzx.top/clearlove-linux-amd64
/www/wwwroot/jyzx.top/data
/www/wwwroot/jyzx.top/uploads
/www/wwwlogs/go/jyzx.log
```

## 文件

```text
deploy/
├── build-release.sh          # 本地构建 Linux 服务端 + 可选 APK 发布包
├── install.sh                # 服务器上以 root 安装/升级
├── clearlove-jyzx.service    # systemd 单元
├── clearlove-jyzx.logrotate  # 日志轮转（兼容两种日志路径）
├── nginx-jyzx.conf           # Nginx 反向代理示例
└── README.md
```

## 1. 本地构建发布包

在仓库根目录执行：

```bash
./deploy/build-release.sh
```

输出：

```text
dist/jz-pulse-deploy-<时间戳>.tar.gz
```

包内包含：

- Linux amd64 服务端二进制（默认名 `clearlove-linux-amd64`）
- systemd / logrotate / Nginx 配置
- `install.sh`
- 如果本机有 JDK 与 `ANDROID_SDK_ROOT`，还会包含 `android/jz-pulse.apk`

可选环境变量：

```bash
BIN_NAME=jz-pulse-linux-amd64 ./deploy/build-release.sh
OUT_DIR=/tmp/release ./deploy/build-release.sh
```

## 2. 服务器安装 / 升级

```bash
scp dist/jz-pulse-deploy-<时间戳>.tar.gz root@<服务器>:/tmp/
ssh root@<服务器>
cd /tmp
tar xzf jz-pulse-deploy-<时间戳>.tar.gz
cd jz-pulse-deploy-<时间戳>
sh install.sh
```

默认值已经对准当前生产目录。如需覆盖：

```bash
APP_DIR=/www/wwwroot/jyzx.top \
APP_USER=www APP_GROUP=www \
BIN_NAME=clearlove-linux-amd64 \
LOG_FILE=/www/wwwlogs/go/jyzx.log \
PORT=16868 \
TRUSTED_PROXIES=127.0.0.0/8,::1/128 \
sh install.sh
```

安装脚本会：

1. 创建数据/上传/日志目录，修正属主
2. 备份旧二进制（`*.bak.<时间戳>`）
3. 安装新二进制
4. 安装并启用 `clearlove-jyzx.service`
5. 安装 logrotate
6. 停止匹配到的旧手工 nohup 进程（如果存在）
7. 启动 systemd 服务并等待 `/` 就绪
8. 检查 `/api/v1/events` 已生效（未登录返回 401 属正常）
9. 可选安装 Nginx 配置（默认不覆盖线上配置）

`data/` 与 `uploads/` 不会被替换；数据库表结构会在服务启动时自动迁移，
`events` 表会自动创建，无需手工导入 SQL。

## 3. 验证

```bash
systemctl status clearlove-jyzx
journalctl -u clearlove-jyzx -n 50 --no-pager
curl -I http://127.0.0.1:16868/
curl -s -o /dev/null -w '%{http_code}\n' \
  'http://127.0.0.1:16868/api/v1/events?latest=1'
```

最后一条期望返回 `401`（未登录），说明新版事件接口已加载。登录后的 Android
客户端会自动使用 `/api/v1/events`，不再回退到帖子轮询。

## 4. Nginx（可选）

示例配置 `nginx-jyzx.conf` 包含：

- HTTP 跳 HTTPS
- 主域名 / www 统一
- `X-Forwarded-For` / `X-Forwarded-Proto` 正确传给 Go
- Cloudflare 真实 IP 网段（不用 Cloudflare 可删除）
- 拒绝 `.git` / `.env` / `data/` / `deploy/` / `*.log` / `*.db` 等敏感路径
- `client_max_body_size 400m`，覆盖 `/compose` 大文件上传
- 长超时、上传不落 Nginx 磁盘缓冲

默认不会自动覆盖线上 Nginx。示例适合新部署或与现有 vhost 对照合并；线上宝塔
配置可能还包含 `site_total` 统计、证书续签等 include，直接覆盖会丢失。

确认证书路径、`server_name`、Cloudflare 段后，可选择：

```bash
# 方式一：脚本安装（会先备份原 vhost，再 nginx -t）
INSTALL_NGINX=1 \
NGINX_BIN=/www/server/nginx/sbin/nginx \
sh install.sh

# 方式二（推荐线上）：手工对照合并 nginx-jyzx.conf 到现有 go_jyzx.conf
```

脚本会先备份原 vhost，再执行 `nginx -t`；校验失败不会 reload。

## 5. 日志

`clearlove-jyzx.service` 把 stdout/stderr 追加到：

```text
/www/wwwlogs/go/jyzx.log
```

logrotate 同时兼容该路径和旧 systemd 写法：

```text
/www/wwwroot/jyzx.top/server.log
```

不存在的路径由 `missingok` 跳过。`copytruncate` 让进程无需重启即可切割日志。

## 6. 回滚

安装脚本会保留旧二进制：

```text
/www/wwwroot/jyzx.top/clearlove-linux-amd64.bak.<时间戳>
```

回滚时：

```bash
systemctl stop clearlove-jyzx
cp -a /www/wwwroot/jyzx.top/clearlove-linux-amd64.bak.<时间戳> \
      /www/wwwroot/jyzx.top/clearlove-linux-amd64
systemctl start clearlove-jyzx
```

## 7. Android 客户端

发布包在有 JDK 与 Android SDK 时会自动带上 `jz-pulse.apk`；否则在
`android/` 目录按 `android/README.md` 构建。新版客户端优先使用事件接口；
只有连接尚未升级的旧服务端时才回退到帖子轮询。完成本部署后即可获得完整通知
能力，无需再手工修改任何路径。

## 8. 注意事项

- 安装脚本需要 root，且只能在服务器上执行；本仓库的构建过程不会远程连接服务器。
- 升级前仍建议备份 `data/` 与 `uploads/`；安装脚本只备份二进制，不替换用户数据。
- 如果 Nginx 不在本机，请把代理地址加入 systemd 单元的
  `CLEARLOVE_TRUSTED_PROXIES`，否则服务端取不到真实客户端 IP。
- 多实例部署建议设置 `CLEARLOVE_SHARED_RATE_LIMIT=1`，使用数据库共享限流；
  设置缓存已带 60 秒 TTL。
- 未安装实例暴露公网时，建议设置 `CLEARLOVE_INSTALL_TOKEN=<随机串>`，
  安装向导需填写相同令牌。
- 备份：后台「备份恢复」可下载 zip；SQLite 恢复需停服后执行
  `./clearlove restore data/pending-restore.zip`，再启动服务。
- 视频转码需服务器安装 `ffmpeg`，并在后台设置中开启「视频转码」。
- 使用 Cloudflare 时保留 `nginx-jyzx.conf` 的 real_ip 段；不用 Cloudflare 可删除。
  Cloudflare 网段更新后需同步维护。
- 证书路径、`server_name`、Nginx 日志路径请按实际服务器修改后再
  `nginx -t`，不要直接覆盖线上配置。
- 发布包中的 `SHA256SUMS` 可用于核对二进制/APK 完整性。
