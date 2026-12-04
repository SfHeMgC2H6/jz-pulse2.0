// Package handlers 全部 HTTP 处理器。
// 本文件提供：模板初始化与渲染、会话判定（用户/管理员）、JSON 输出等公共设施。
package handlers

import (
	"bytes"
	"embed"
	"encoding/json"
	"html/template"
	"io/fs"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"clearlove/internal/config"
	"clearlove/internal/database"
	"clearlove/internal/middleware"
	"clearlove/internal/models"
	"clearlove/internal/plugin"
	"clearlove/internal/util"
)

// Tmpl 全局模板集（layout.html / admin_layout.html 为布局，其余为页面片段）。
// 读写在 tmplMu 保护下进行：渲染期间不允许重建模板。
var (
	Tmpl   *template.Template
	tmplMu sync.RWMutex
)

// tmplFuncs 模板函数表（插件模板渲染复用同一套函数）
var tmplFuncs template.FuncMap

// StaticFS 嵌入式静态资源（由 main 注入）
var StaticFS fs.FS

// translator 轻量模板翻译器：模板调用 {{.T.Do "中文" "English"}}。
type translator struct{ lang string }

func (t translator) Do(zh, en string) string {
	if t.lang == "en" {
		return en
	}
	return zh
}

// webTemplatesFS 内嵌模板源（插件覆盖时用于重新解析）
var (
	webTemplatesFS  embed.FS
	hasWebTemplates bool
)

// SetupTemplates 解析嵌入式模板并注册模板函数
func SetupTemplates(efs embed.FS) {
	funcs := template.FuncMap{
		// nl2br 转义 HTML 后将换行转为 <br>（安全展示用户文本）
		"nl2br": func(s string) template.HTML {
			return template.HTML(strings.ReplaceAll(template.HTMLEscapeString(s), "\n", "<br>"))
		},
		// datefmt RFC3339 -> 本地 "MM-DD HH:mm"
		"datefmt": func(s string) string {
			t, err := time.Parse(time.RFC3339, s)
			if err != nil {
				return s
			}
			return t.Local().Format("01-02 15:04")
		},
		"snippet": func(s string, n int) string {
			r := []rune(s)
			if len(r) > n {
				return string(r[:n]) + "..."
			}
			return s
		},
		// substr0 取首字符用于生成头像占位
		"substr0": func(s string) string {
			r := []rune(s)
			if len(r) == 0 {
				return "匿"
			}
			return string(r[0])
		},
		// 分页辅助
		"coins":  models.FormatCoins,
		"plus1":  func(n int) int { return n + 1 },
		"minus1": func(n int) int { return n - 1 },
	}
	// pageContent 按页面名动态渲染子模板（布局中调用，等价于动态 template 包含）
	funcs["pageContent"] = func(name string, data any) template.HTML {
		var buf bytes.Buffer
		if Tmpl == nil {
			return ""
		}
		if err := Tmpl.ExecuteTemplate(&buf, name, data); err != nil {
			util.Log("error", "页面模板 %s 渲染失败: %v", name, err)
			return template.HTML("<p>页面渲染失败</p>")
		}
		return template.HTML(buf.String())
	}
	tmplFuncs = funcs
	webTemplatesFS = efs
	hasWebTemplates = true
	RebuildTemplates()
	// 把模板能力反向注入插件运行时（应用型插件的页面渲染依赖它）
	plugin.SetViewProvider(pluginViewProvider{})
}

// RebuildTemplates 重新解析内核模板，并叠加插件目录中的同名覆盖模板。
// Go 模板的特性：后解析的同名模板会覆盖先前的，因此插件可精准替换某个片段。
func RebuildTemplates() {
	if !hasWebTemplates {
		return
	}
	// 先在局部变量中完成全部解析，最后一次性替换全局指针：
	// 若边执行边解析同一个 *template.Template，并发请求会触发数据竞争。
	tmpl := template.Must(template.New("clv").Funcs(tmplFuncs).ParseFS(webTemplatesFS, "web/templates/*.html"))
	for _, dir := range plugin.EnabledTemplateDirs() {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		hasHTML := false
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".html") {
				hasHTML = true
				break
			}
		}
		if !hasHTML {
			continue
		}
		if _, err := tmpl.ParseFS(os.DirFS(dir), "*.html"); err != nil {
			util.Log("warn", "插件模板覆盖失败 %s: %v", dir, err)
			continue
		}
		util.Log("info", "已应用插件模板覆盖: %s", dir)
	}
	tmplMu.Lock()
	Tmpl = tmpl
	tmplMu.Unlock()
}

// ReloadTemplates 插件启停后刷新模板（含覆盖），供 handlers 内部调用
func ReloadTemplates() { RebuildTemplates() }

// Render 渲染页面。公共数据（页面名、CSRF、站名、用户、插件注入）自动注入
func Render(w http.ResponseWriter, r *http.Request, layout, page string, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	data["Page"] = page
	data["csrf"] = middleware.CSRFToken(r)
	data["clvVersion"] = config.Version
	data["site"] = models.GetSetting("site_name")
	bg := models.GetSetting("theme_bg")
	if !safeBackgroundURL(bg) {
		bg = ""
	}
	data["bg"] = bg
	data["donate"] = models.GetSetting("donate_img")
	data["androidWeb"] = isAndroidWeb(r) && page != "pg_install"
	data["androidDownload"] = isAndroidClient(r) && page != "pg_install"
	data["appDownloadURL"] = "/download/jz-pulse.apk?v=1.0"
	u := CurrentUser(r)
	data["myLevel"] = models.LevelForExp(0)
	data["canFood"] = false
	data["tippedAuthors"] = []int64{}
	if u != nil {
		// 模板与插件模板覆盖都能读取 data；不要把密码哈希/邮箱交给模板。
		uu := *u
		uu.Password = ""
		uu.Email = ""
		data["user"] = &uu
		data["myLevel"] = models.LevelForExp(u.Exp)
		data["canFood"] = data["myLevel"].(models.LevelInfo).Num >= 2
		// 已投过币的作者（同一用户对同一作者永久只允许一次）
		ids := []int64{}
		if rows, err := database.DB.Query("SELECT DISTINCT to_user_id FROM coin_tips WHERE from_user_id=?", u.ID); err == nil {
			for rows.Next() {
				var id int64
				if rows.Scan(&id) == nil {
					ids = append(ids, id)
				}
			}
			rows.Close()
		}
		data["tippedAuthors"] = ids
	}
	// 个性化设置：登录用户从服务端读取，未登录用默认值（每次进入页面自动同步）
	prefs := models.DefaultPrefs()
	if u != nil {
		prefs = models.GetPrefs(u.ID)
	}
	data["prefs"] = prefs
	data["lang"] = prefs.Lang
	// 轻量双语：模板中用 {{.T.Do "中文" "English"}}，按用户偏好切换。
	data["T"] = translator{lang: prefs.Lang}
	data["unreadMessages"] = int64(0)
	if u != nil {
		data["unreadMessages"] = unreadMessageCount(u.ID)
	}
	// Open Graph 默认值（帖子详情等页面可覆盖）
	if _, ok := data["ogTitle"]; !ok {
		data["ogTitle"] = data["site"]
	}
	if _, ok := data["ogDesc"]; !ok {
		data["ogDesc"] = "记录校园里的每一份心动"
	}
	// 后台布局依赖 .admin 渲染侧边菜单与管理条，必须在此统一注入。
	// 同样使用去掉密码哈希的副本，防止插件模板覆盖读取凭据。
	adminCanSeePluginUI := false
	if a := CurrentAdmin(r); a != nil {
		aa := *a
		aa.Password = ""
		data["admin"] = &aa
		adminCanSeePluginUI = a.Role == "super" || a.HasPerm(models.PermPlugin)
	}

	// 插件 UI 注入点：A 型静态片段 + B 型（应用型）动态渲染
	slotData := pluginSlotData(r, page, data)
	data["header_html"] = template.HTML(plugin.SlotHTML("header_html", slotData))
	data["footer_html"] = template.HTML(plugin.SlotHTML("footer_html", slotData))
	data["head_end"] = template.HTML(plugin.SlotHTML("head.end", slotData))
	data["body_end"] = template.HTML(plugin.SlotHTML("body.end", slotData))
	// 后台插槽里的 HTML/脚本以管理员会话执行；只注入给拥有插件管理权限
	// （或超级管理员）的账号，避免低权限管理员被插件注入内容读取后台页面。
	adminSlot := func(name string) template.HTML {
		if !adminCanSeePluginUI {
			return ""
		}
		return template.HTML(plugin.SlotHTML(name, slotData))
	}
	data["admin_head_end"] = adminSlot("admin.head.end")
	data["admin_body_end"] = adminSlot("admin.body.end")
	data["admin_sidebar_after"] = adminSlot("admin.sidebar.after")
	data["admin_settings_after"] = adminSlot("admin.settings.after")
	data["admin_dashboard_after"] = adminSlot("admin.dashboard.after")
	data["comments_after"] = template.HTML(plugin.SlotHTML("comments.after", slotData))
	data["compose_after"] = template.HTML(plugin.SlotHTML("compose.after", slotData))
	data["profile_after"] = template.HTML(plugin.SlotHTML("profile.after", slotData))
	data["detail_actions_after"] = template.HTML(plugin.SlotHTML("post.detail.actions.after", slotData))
	data["detail_after"] = template.HTML(plugin.SlotHTML("post.detail.after", slotData))
	data["plugin_menus"] = plugin.AdminMenus()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// 持读锁执行渲染：重建模板会等待本次渲染结束，避免执行中被 ParseFS 修改。
	tmplMu.RLock()
	defer tmplMu.RUnlock()
	if Tmpl == nil {
		http.Error(w, "模板未初始化", http.StatusInternalServerError)
		return
	}
	if err := Tmpl.ExecuteTemplate(w, layout, data); err != nil {
		util.Log("error", "模板渲染失败 %s: %v", page, err)
	}
}

// isAndroidClient 判断是否为 Android 网页访客（排除 App 自身和爬虫）。
func isAndroidClient(r *http.Request) bool {
	ua := strings.ToLower(r.UserAgent())
	if !strings.Contains(ua, "android") {
		return false
	}
	if strings.Contains(ua, "jzpulseapp/") {
		return false
	}
	if strings.Contains(ua, "bot") || strings.Contains(ua, "spider") || strings.Contains(ua, "crawler") {
		return false
	}
	return true
}

// isAndroidWeb 判断是否应在网页顶栏推荐 Android App。
// 除 App 自身外，也排除其他 App 内嵌 WebView（; wv），避免下载被宿主拦截。
func isAndroidWeb(r *http.Request) bool {
	return isAndroidClient(r) && !strings.Contains(strings.ToLower(r.UserAgent()), "; wv")
}

// JSON 输出 JSON 响应
func JSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// fail 输出错误 JSON
func fail(w http.ResponseWriter, code int, msg string) {
	JSON(w, code, map[string]any{"ok": false, "msg": msg})
}

// okJSON 输出成功 JSON（应用型插件可通过 filter.api.response 改写响应体）
func okJSON(w http.ResponseWriter, extra map[string]any) {
	m := map[string]any{"ok": true}
	for k, v := range extra {
		m[k] = v
	}
	if plugin.HasApps() {
		if out := plugin.ApplyFilterValue("filter.api.response", m, nil); out != nil {
			if mm, ok := out.(map[string]any); ok {
				m = mm
			}
		}
	}
	JSON(w, http.StatusOK, m)
}

// pathInt64 解析路径参数为 int64
func pathInt64(r *http.Request, name string) int64 {
	n, _ := strconv.ParseInt(r.PathValue(name), 10, 64)
	return n
}

// formInt64 解析表单整数值
func formInt64(r *http.Request, key string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue(key)), 10, 64)
	return n
}

var (
	dailyCoinMu   sync.Mutex
	dailyCoinDate string
	dailyCoinSeen map[int64]bool
)

// shouldCheckDailyCoin 每个用户每天只触发一次每日硬币检查。
// 聊天轮询等高频请求此前会在每次 CurrentUser 时查询并更新 coin_tip_day，
// SQLite 单连接下会造成不必要的写压力。按天缓存后，后续请求直接跳过。
func shouldCheckDailyCoin(uid int64) bool {
	today := models.Today()
	dailyCoinMu.Lock()
	defer dailyCoinMu.Unlock()
	if dailyCoinDate != today || dailyCoinSeen == nil {
		dailyCoinDate = today
		dailyCoinSeen = make(map[int64]bool)
	}
	if dailyCoinSeen[uid] {
		return false
	}
	dailyCoinSeen[uid] = true
	return true
}

// setSessionCookie 写入带角色与版本号的签名会话 Cookie。
// HTTPS（含可信代理终止 TLS）时自动加 Secure。
func setSessionCookie(w http.ResponseWriter, r *http.Request, name string, uid int64, role string, ver int64, dur time.Duration) {
	value := util.SignSessionRoleVersion(uid, role, ver, dur)
	if value == "" {
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: int(dur / time.Second),
		HttpOnly: true, Secure: util.IsHTTPS(r), SameSite: http.SameSiteLaxMode,
	})
}

// clearSessionCookie 清除会话 Cookie。
func clearSessionCookie(w http.ResponseWriter, r *http.Request, name string) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: util.IsHTTPS(r), SameSite: http.SameSiteLaxMode,
	})
}

// rotateCSRFCookie 登录/改密后轮换 CSRF 令牌，防止令牌固定。
func rotateCSRFCookie(w http.ResponseWriter, r *http.Request) {
	token := util.RandomHex(16)
	http.SetCookie(w, &http.Cookie{
		Name: "clv_csrf", Value: token, Path: "/", MaxAge: 86400 * 30,
		HttpOnly: true, Secure: util.IsHTTPS(r), SameSite: http.SameSiteLaxMode,
	})
}

// noStore 认证/后台页面禁止缓存，避免含密钥或会话信息的页面被中间缓存保留。
func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store, private")
	w.Header().Set("Pragma", "no-cache")
}

// CurrentUser 从签名 Cookie 解析当前登录用户
func CurrentUser(r *http.Request) *models.User {
	c, err := r.Cookie("clv_user")
	if err != nil {
		return nil
	}
	uid, ver, ok := util.VerifySessionRoleVersion(c.Value, util.SessionRoleUser)
	if !ok || uid <= 0 {
		return nil
	}
	u := models.GetUserByID(uid)
	if u == nil || u.Status != 1 || u.SessionVersion != ver {
		return nil
	}
	// 每日自动 +1 硬币；多天未访问时在本次访问补齐。
	// 用进程内按天标记避免聊天轮询等请求反复查/写数据库。
	if shouldCheckDailyCoin(u.ID) {
		if n := models.AwardDailyCoin(u.ID); n > 0 {
			u.CoinTenths += n
		}
	}
	return u
}

// CurrentAdmin 从签名 Cookie 解析当前管理员（与用户会话角色/密钥完全隔离）
func CurrentAdmin(r *http.Request) *models.Admin {
	c, err := r.Cookie("clv_admin")
	if err != nil {
		return nil
	}
	aid, ver, ok := util.VerifySessionRoleVersion(c.Value, util.SessionRoleAdmin)
	if !ok || aid <= 0 {
		return nil
	}
	a := models.GetAdminByID(aid)
	if a == nil || a.SessionVersion != ver {
		return nil
	}
	return a
}

// requireAdmin 后台权限门禁：未登录跳登录页，权限不足返回 403
func requireAdmin(w http.ResponseWriter, r *http.Request, perm string) *models.Admin {
	a := CurrentAdmin(r)
	if a == nil {
		http.Redirect(w, r, "/admin/login", http.StatusFound)
		return nil
	}
	if perm != "" && !a.HasPerm(perm) {
		http.Error(w, "没有操作权限", http.StatusForbidden)
		return nil
	}
	noStore(w)
	return a
}

// requireSuper 高风险操作（备份/迁移/自更新/插件代码执行）只允许超级管理员：
// 自定义管理员即使拥有 settings/plugins 权限，也不能通过这些入口接管站点。
func requireSuper(w http.ResponseWriter, r *http.Request, perm string) *models.Admin {
	a := requireAdmin(w, r, perm)
	if a == nil {
		return nil
	}
	if a.Role != "super" {
		http.Error(w, "仅超级管理员可执行此操作", http.StatusForbidden)
		return nil
	}
	return a
}
