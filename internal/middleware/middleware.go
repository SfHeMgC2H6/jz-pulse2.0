// Package middleware 全局中间件：安全响应头、安装门禁、访问日志、
// CSRF 防护（双提交 Cookie）、发帖封禁检查。
package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"clearlove/internal/config"
	"clearlove/internal/database"
	"clearlove/internal/models"
	"clearlove/internal/plugin"
	"clearlove/internal/util"
)

type ctxKey string

const csrfKey ctxKey = "csrf"

// CSRFToken 从请求上下文取出 CSRF 令牌（handlers 渲染表单时使用）
func CSRFToken(r *http.Request) string {
	if v, ok := r.Context().Value(csrfKey).(string); ok {
		return v
	}
	return ""
}

// Use 全局中间件入口
func Use(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()

		// 安全响应头
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("X-Permitted-Cross-Domain-Policies", "none")
		w.Header().Set("Permissions-Policy", "geolocation=(), microphone=(), camera=(), payment=(), usb=()")
		w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
		// 不设 default-src/script-src，避免破坏模板内联脚本与插件 HTML；
		// 仅限制对象嵌入、base 标签、表单目标与框架祖先。
		w.Header().Set("Content-Security-Policy",
			"frame-ancestors 'self'; object-src 'none'; base-uri 'self'; form-action 'self'")
		if util.IsHTTPS(r) {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		}

		// 安装门禁：未安装只放行安装向导与页面所需静态资源
		// （theme.css 必须放行，否则主题变量缺失会导致按钮等样式失效）
		if !config.Cfg.Installed {
			p := r.URL.Path
			ok := p == "/install" || p == "/theme.css" || p == "/favicon.svg" || p == "/favicon.ico" ||
				strings.HasPrefix(p, "/static/") || strings.HasPrefix(p, "/uploads/")
			if !ok {
				http.Redirect(w, r, "/install", http.StatusFound)
				return
			}
		} else if r.URL.Path == "/install" {
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}

		// 静态资源不走 CSRF/Cookie/插件中间件：避免每个资源都 Set-Cookie，
		// 否则 Cloudflare 会判定为动态响应（cf-cache-status: BYPASS），
		// 浏览器和边缘节点都无法缓存 CSS/JS/图片。
		if isAssetPath(r.URL.Path) {
			setAssetCache(w, r)
			next.ServeHTTP(w, r)
			return
		}
		// 含个人会话/CSRF/插件数据的动态响应默认禁止任何缓存；
		// RSS/海报/主题等公开端点会在各自的 handler 中显式覆盖。
		w.Header().Set("Cache-Control", "no-store, private")

		// 应用型插件中间件（http.before）：在 CSRF 校验之前执行，可短路响应
		if plugin.HasApps() && !strings.HasPrefix(r.URL.Path, "/static/") && !strings.HasPrefix(r.URL.Path, "/uploads/") {
			if res := plugin.RunMiddlewareBefore(map[string]any{
				"method":      r.Method,
				"path":        r.URL.Path,
				"query":       firstValues(r.URL.Query()),
				"ip":          util.ClientIP(r),
				"fingerprint": util.FingerprintOf(r),
			}); res != nil {
				for k, v := range res.Headers {
					w.Header().Set(k, v)
				}
				switch {
				case res.Redirect != "":
					http.Redirect(w, r, res.Redirect, http.StatusFound)
				case res.JSON != nil:
					w.Header().Set("Content-Type", "application/json; charset=utf-8")
					w.WriteHeader(res.Status)
					_ = json.NewEncoder(w).Encode(res.JSON)
				case res.Body != "":
					w.WriteHeader(res.Status)
					_, _ = w.Write([]byte(res.Body))
				default:
					w.WriteHeader(res.Status)
				}
				return
			}
		}

		// CSRF 令牌：缺失则生成并写入 Cookie，同时放入上下文
		token := ""
		if c, err := r.Cookie("clv_csrf"); err == nil {
			token = c.Value
		}
		fresh := false
		if token == "" || len(token) != 32 {
			token = util.RandomHex(16)
			fresh = true
		}
		if fresh {
			http.SetCookie(w, &http.Cookie{
				Name: "clv_csrf", Value: token, Path: "/", MaxAge: 86400 * 30,
				HttpOnly: true, Secure: util.IsHTTPS(r), SameSite: http.SameSiteLaxMode,
			})
		}
		// 服务端签发签名指纹 Cookie，匿名点赞/封禁优先使用它，
		// 客户端 X-Fingerprint 只作为旧客户端兼容回退。
		if config.Cfg.Secret != "" {
			if fp := util.FingerprintOf(r); !strings.HasPrefix(fp, "s:") {
				if v := util.NewSignedFingerprint(); v != "" {
					http.SetCookie(w, &http.Cookie{
						Name: util.FingerprintCookie, Value: v, Path: "/", MaxAge: 86400 * 365,
						HttpOnly: true, Secure: util.IsHTTPS(r), SameSite: http.SameSiteLaxMode,
					})
				}
			}
		}
		r = r.WithContext(context.WithValue(r.Context(), csrfKey, token))

		// 写操作校验（安装向导同样必须校验，否则未安装实例可被跨站接管）
		if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodDelete {
			if !exemptCSRF(r) {
				v := r.Header.Get("X-CSRF-Token")
				if v == "" {
					// 兼容无 JS 的普通表单（含 multipart）：解析前先用 MaxBytesReader
					// 设定硬上限，避免在校验前无限制写临时文件。
					ct := strings.ToLower(r.Header.Get("Content-Type"))
					if strings.HasPrefix(ct, "multipart/form-data") {
						// 在读取/落盘整个 multipart 之前先做体积与身份门禁：
						// 未认证请求不能通过超大 body 把临时目录写满。
						if !multipartPreParseAllowed(r) {
							http.Error(w, "请求体过大或需要页面脚本，请刷新页面后重试", http.StatusRequestEntityTooLarge)
							return
						}
						r.Body = http.MaxBytesReader(w, r.Body, multipartCSRFLimit(r.URL.Path))
						if err := r.ParseMultipartForm(8 << 20); err != nil {
							if r.MultipartForm != nil {
								_ = r.MultipartForm.RemoveAll()
							}
							http.Error(w, "CSRF 校验失败或上传内容过大，请刷新页面重试", http.StatusForbidden)
							return
						}
					} else {
						r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
						_ = r.ParseForm()
					}
					v = r.PostFormValue("_csrf")
				}
				if v == "" || v != token {
					http.Error(w, "CSRF 校验失败，请刷新页面重试", http.StatusForbidden)
					return
				}
			}
			// 封禁检查（所有内容写入/互动入口）
			p := r.URL.Path
			bannedPath := p == "/compose" || p == "/chat/send" || p == "/food/new" ||
				p == "/profile/avatar" || p == "/api/v1/posts" || p == "/api/v1/upload" ||
				p == "/api/v1/comments" || p == "/api/v1/reports" ||
				isContentWritePath(p)
			if bannedPath && (isBanned(util.ClientIP(r)) || IsFingerprintBanned(util.FingerprintOf(r))) {
				http.Error(w, "您的网络环境已被封禁，无法发布内容", http.StatusForbidden)
				return
			}
		}

		// 应用型插件的 http.after：需要拿到最终状态码，这里包装一层 ResponseWriter
		var sw *statusWriter
		if plugin.HasApps() {
			sw = &statusWriter{ResponseWriter: w, status: http.StatusOK}
			w = sw
		}
		next.ServeHTTP(w, r)
		// 解析过 multipart 的请求在响应结束后立即清理内存/临时文件。
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
		if sw != nil {
			plugin.RunMiddlewareAfter(map[string]any{
				"method":      r.Method,
				"path":        r.URL.Path,
				"status":      sw.status,
				"ip":          util.ClientIP(r),
				"fingerprint": util.FingerprintOf(r),
				"duration_ms": time.Since(start).Milliseconds(),
			})
		}
		util.Log("info", "%s %s %s %s", r.Method, r.URL.Path, r.RemoteAddr, time.Since(start).Round(time.Millisecond))
	})
}

// isAssetPath 判断是否为无需会话/CSRF 的只读静态资源。
func isAssetPath(p string) bool {
	return strings.HasPrefix(p, "/static/") ||
		strings.HasPrefix(p, "/uploads/") ||
		strings.HasPrefix(p, "/download/") ||
		p == "/theme.css" || p == "/favicon.svg" || p == "/favicon.ico"
}

// setAssetCache 为静态资源设置浏览器/边缘缓存。
// /static/ 的资源在模板中带 ?v=版本号，可安全长缓存；未带版本时降为 1 天。
func setAssetCache(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case strings.HasPrefix(p, "/static/"):
		if r.URL.Query().Get("v") != "" {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "public, max-age=86400")
		}
	case strings.HasPrefix(p, "/uploads/"):
		// 上传文件名随机，内容不会原地变化，可长期缓存。
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	case strings.HasPrefix(p, "/download/"):
		// APK 同 URL 更新时最多 1 小时缓存；下载地址的 ?v= 用于主动刷新。
		w.Header().Set("Cache-Control", "public, max-age=3600")
	case p == "/theme.css":
		// 主题可在后台即时切换，使用短缓存。
		w.Header().Set("Cache-Control", "public, max-age=300")
	case p == "/favicon.svg" || p == "/favicon.ico":
		w.Header().Set("Cache-Control", "public, max-age=604800")
	}
}

// statusWriter 记录响应状态码（http.after 使用）
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap 让 http.ResponseController 能取到底层 ResponseWriter
// （WebSocket/Flush/Hijack 等能力透传）。
func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// multipartPreParseAllowed 判断无 X-CSRF-Token 的 multipart 请求是否允许
// 在 CSRF 校验前完整解析。大文件上传（compose/后台表单）由页面脚本发送
// 请求头，或必须已登录管理员；其余请求只允许很小的表单。
func multipartPreParseAllowed(r *http.Request) bool {
	size := r.ContentLength
	small := size >= 0 && size <= 2<<20
	if strings.HasPrefix(r.URL.Path, "/admin/") {
		return validAdminSession(r) || small
	}
	switch r.URL.Path {
	case "/food/new", "/chat/send", "/profile/avatar", "/api/card/cover":
		return size >= 0 && size <= 16<<20
	default:
		// /compose 等大上传必须带 X-CSRF-Token（捆绑前端已这样做）
		return small
	}
}

// validAdminSession 仅供 middleware 判断请求是否携带有效管理员会话。
func validAdminSession(r *http.Request) bool {
	c, err := r.Cookie("clv_admin")
	if err != nil {
		return false
	}
	aid, ver, ok := util.VerifySessionRoleVersion(c.Value, util.SessionRoleAdmin)
	if !ok || aid <= 0 {
		return false
	}
	a := models.GetAdminByID(aid)
	return a != nil && a.SessionVersion == ver
}

// multipartCSRFLimit 为无请求头的 multipart 表单设置按路由的硬上限，
// 与各处理器自身的上传限制保持一致，避免解析阶段被超大请求耗尽磁盘。
func multipartCSRFLimit(path string) int64 {
	switch {
	case path == "/compose":
		return 360 << 20 // 15×10MB 图片 + 3×70MB 视频
	case path == "/admin/plugins/upload", path == "/admin/theme/upload":
		return 55 << 20
	case path == "/admin/migrate/start":
		return 210 << 20
	case path == "/admin/backup/restore":
		return util.MaxRestoreUploadBytes
	case path == "/admin/plugins/config", path == "/admin/background/upload":
		return 32 << 20
	case path == "/food/new", path == "/chat/send":
		return 12 << 20
	default:
		return 24 << 20
	}
}

// exemptCSRF API Key 请求（第三方客户端）无需 CSRF
func exemptCSRF(r *http.Request) bool {
	k := r.Header.Get("X-API-Key")
	if k == "" || database.DB == nil {
		return false
	}
	var n int64
	err := database.DB.QueryRow("SELECT COUNT(1) FROM apikeys WHERE api_key=? AND status=1", k).Scan(&n)
	return err == nil && n > 0
}

// firstValues 把 query 转成一维 map（供插件中间件使用）
func firstValues(v url.Values) map[string]string {
	out := make(map[string]string, len(v))
	for k, list := range v {
		if len(list) > 0 {
			out[k] = list[0]
		}
	}
	return out
}

// isContentWritePath 除发帖/评论外，私信、点赞、投币、评分等互动入口
// 同样禁止被封禁的 IP/指纹继续使用，避免封禁只挡住公开发布。
func isContentWritePath(p string) bool {
	if strings.HasPrefix(p, "/messages/") {
		return true
	}
	switch p {
	case "/shop/buy", "/poll/vote", "/api/card", "/profile/school":
		return true
	}
	if strings.HasPrefix(p, "/api/v1/posts/") {
		return strings.HasSuffix(p, "/like") || strings.HasSuffix(p, "/favorite") || strings.HasSuffix(p, "/tip")
	}
	if strings.HasPrefix(p, "/api/v1/users/") && strings.HasSuffix(p, "/follow") {
		return true
	}
	if strings.HasPrefix(p, "/api/food/") && strings.HasSuffix(p, "/rate") {
		return true
	}
	if strings.HasPrefix(p, "/food/") && strings.HasSuffix(p, "/review") {
		return true
	}
	return false
}

// isBanned 检查 IP 是否在封禁名单
func isBanned(ip string) bool {
	var n int64
	err := database.DB.QueryRow(
		"SELECT COUNT(1) FROM bans WHERE btype='ip' AND bvalue=? AND (IFNULL(expires_at,'')='' OR expires_at>?)",
		ip, models.Now()).Scan(&n)
	return err == nil && n > 0
}

// IsFingerprintBanned 供 handlers 检查浏览器指纹封禁（忽略已过期记录）
func IsFingerprintBanned(fp string) bool {
	if fp == "" {
		return false
	}
	var n int64
	err := database.DB.QueryRow(
		"SELECT COUNT(1) FROM bans WHERE btype='fingerprint' AND bvalue=? AND (IFNULL(expires_at,'')='' OR expires_at>?)",
		fp, models.Now()).Scan(&n)
	return err == nil && n > 0
}

// HasAPIKey 校验 API Key 并记录最近使用时间
func HasAPIKey(r *http.Request) bool {
	k := r.Header.Get("X-API-Key")
	if k == "" {
		return false
	}
	var n int64
	if err := database.DB.QueryRow("SELECT COUNT(1) FROM apikeys WHERE api_key=? AND status=1", k).Scan(&n); err != nil || n == 0 {
		return false
	}
	_, _ = database.DB.Exec("UPDATE apikeys SET last_used=? WHERE api_key=?", models.Now(), k)
	return true
}
