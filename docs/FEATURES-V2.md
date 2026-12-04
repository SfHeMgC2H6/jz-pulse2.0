# v2 社区功能与运维能力

本文档汇总 2026-11 版本新增的社区、内容管理、运维与安全能力。

## 1. 评论区

- 游标分页：`GET /api/v1/posts/{id}/comments?before=<cursor>&limit=20`
- 一级楼中楼：评论提交增加 `parent_id`；回复的回复自动收敛到同一顶层评论。
- `@昵称` 提醒：评论内容中的 `@用户名` 会给对方写入 `mention` 事件。
- 前台详情页支持「加载更早评论」与「回复」按钮。

## 2. 关注 / 收藏 / 热榜 / 搜索

| 能力 | 接口 |
| --- | --- |
| 关注/取关 | `POST /api/v1/users/{id}/follow` |
| 收藏/取消 | `POST /api/v1/posts/{id}/favorite` |
| 我的收藏 | `GET /favorites` |
| 热榜 | `GET /hot`、`GET /api/v1/posts?sort=hot` |
| 搜索 | `GET /search?q=`、`GET /api/v1/search?q=` |
| 树洞 / 专题 | `GET /treehole`、`GET /topic/{name}` |

热榜分数：`点赞×3 + 评论×2 + 投币×5 + 近 7 天新帖加权`。

## 3. 私信

- 会话列表：`GET /messages`
- 会话详情：`GET /messages/{用户ID}`
- 发送：`POST /messages/{用户ID}`（登录、CSRF、每分钟 30 条限流）
- 私信会写入 `message` 事件，供 Android 客户端与浏览器通知使用。

## 4. 任务 / 徽章 / 商城

- 任务中心：`GET /tasks`（每日登录、发帖、点赞、评论）
- 徽章墙：等级、校园认证、活跃创作者、人气作者 + 商城徽章
- 商城：`GET /shop`、`POST /shop/buy`（扣除硬币、写入用户徽章）
- 后台商城管理：`/admin/shop`

## 5. 校园认证 / 校际榜 / 投票

- 用户填写学校：`POST /profile/school`
- 管理员认证：`POST /admin/users/school`
- 校际榜：`GET /schools`
- 投票：`GET /poll`、`POST /poll/vote`
- 管理员发起/结束投票：`/admin/notices`（`op=poll_create` / `poll_close`）

## 6. PWA / 通知 / 分享

- `GET /manifest.webmanifest`、`GET /sw.js`
- 个人设置中可开启浏览器通知（页面打开时轮询事件并弹出系统通知）。
- RSS：`GET /feed.xml`
- 分享海报：`GET /post/{id}/poster.svg`
- Open Graph 元信息自动注入帖子详情页。
- 用户可在个人设置切换 `中文 / English (beta)`，导航与登录注册等核心文案会切换。

## 7. 后台内容中枢

| 页面 | 权限组 |
| --- | --- |
| `/admin/comments` 评论管理 | posts |
| `/admin/chat` 聊天管理 | posts |
| `/admin/food` 必吃榜管理 | posts |
| `/admin/bans` 封禁管理（期限/解除） | users |
| `/admin/audit` 审计日志 | admins |
| `/admin/backup` 备份恢复 | 仅超级管理员（备份含会话密钥） |
| `/admin/migrate` 旧版迁移 | 仅超级管理员 |
| `/admin/update` 一键更新 | 仅超级管理员 |
| `/admin/shop` 商城管理 | settings |

插件上传/安装/启用、应用型插件重载与配置同样仅限超级管理员。
关键管理操作会写入 `audit_logs`。

## 8. 备份 / 恢复

- 下载：`GET /admin/backup/download`
  - SQLite：数据库 + `config.json` + `uploads/` 打包为 zip；
  - MySQL：调用 `mysqldump` 生成 `database.sql`。
- 恢复：
  - SQLite：后台上传 zip → 校验 → 停服执行
    `./clearlove restore data/pending-restore.zip` → 启动服务；
  - MySQL：使用 `mysql < database.sql`。

## 9. 媒体与 CDN

- 上传媒体写入 `media_uploads` 归属表；API 发帖只能挂载当前账号上传且未绑定的媒体。
- 后台可配置 `cdn_base`，`/uploads/` 请求自动 301 到 CDN。
- 后台可开启视频转码：服务器安装 `ffmpeg` 后，上传视频转为 720p H.264 MP4。

## 10. 多实例与供应链

- `CLEARLOVE_SHARED_RATE_LIMIT=1`：登录、评论、验证码等限流使用 `rate_limits` 表共享。
- 设置缓存 60 秒 TTL，多实例修改设置可在一分钟内生效。
- 后台可配置 `update_pubkey`（Ed25519 公钥十六进制）；配置后一键更新必须通过
  `sha256:<hex>` 签名校验。
- `CLEARLOVE_INSTALL_TOKEN`：未安装实例的安装向导令牌。
- 插件 `settings.secret` 权限：允许读取 SMTP 密码 / AI Key 等敏感设置。

## 11. 环境变量

| 变量 | 说明 |
| --- | --- |
| `CLEARLOVE_DATA_DIR` | 数据目录 |
| `CLEARLOVE_UPLOAD_DIR` | 上传目录 |
| `CLEARLOVE_TRUSTED_PROXIES` | 可信代理 IP/CIDR（逗号分隔） |
| `CLEARLOVE_INSTALL_TOKEN` | 一次性安装令牌 |
| `CLEARLOVE_SHARED_RATE_LIMIT` | `1` 启用数据库共享限流 |
| `PORT` / `CLEARLOVE_PORT` | 监听端口 |
