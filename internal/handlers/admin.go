// 后台管理：登录、仪表盘、帖子管理（封禁）、网站设置、主题、举报与AI巡查、
// 用户、管理员（角色权限组）、公告与话题与守则、插件、API Key、关于、检查更新。
package handlers

import (
	"archive/zip"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"clearlove/internal/ai"
	"clearlove/internal/config"
	"clearlove/internal/database"
	"clearlove/internal/models"
	"clearlove/internal/plugin"
	"clearlove/internal/util"
)

// ---------- 登录 ----------

// AdminLoginPage 后台登录页
func AdminLoginPage(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if CurrentAdmin(r) != nil {
		http.Redirect(w, r, "/admin", http.StatusFound)
		return
	}
	Render(w, r, "admin_layout.html", "pg_admin_login", map[string]any{"err": r.URL.Query().Get("err")})
}

// AdminLoginSubmit 管理员登录（12 小时会话）
func AdminLoginSubmit(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	ip := util.ClientIP(r)
	username := strings.TrimSpace(r.FormValue("username"))
	// 与发帖守卫共用失败锁定：同一 IP 连续失败 5 次锁 10 分钟，防止后台账号被在线爆破
	if adminTryBlocked("login:"+ip) || !util.RateAllow("adminlogin:"+ip, 20, 10*time.Minute) ||
		!util.RateAllow("adminlogin-user:"+strings.ToLower(username)+"|"+ip, 10, 10*time.Minute) {
		Render(w, r, "admin_layout.html", "pg_admin_login", map[string]any{"err": "失败次数过多，请 10 分钟后再试"})
		return
	}
	password := r.FormValue("password")
	var id int64
	var hash string
	var ver int64
	err := database.DB.QueryRow("SELECT id,password,IFNULL(session_version,0) FROM admins WHERE username=?", username).
		Scan(&id, &hash, &ver)
	if err != nil {
		// 账号不存在也执行一次 bcrypt，避免用响应时间枚举管理员用户名。
		_ = util.CheckPassword(loginDummyHash, password)
		adminTryFail("login:" + ip)
		Render(w, r, "admin_layout.html", "pg_admin_login", map[string]any{"err": "用户名或密码错误"})
		return
	}
	if !util.CheckPassword(hash, password) {
		adminTryFail("login:" + ip)
		Render(w, r, "admin_layout.html", "pg_admin_login", map[string]any{"err": "用户名或密码错误"})
		return
	}
	adminTryReset("login:" + ip)
	setSessionCookie(w, r, "clv_admin", id, util.SessionRoleAdmin, ver, 12*time.Hour)
	rotateCSRFCookie(w, r)
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

// AdminLogout 管理员登出
func AdminLogout(w http.ResponseWriter, r *http.Request) {
	clearSessionCookie(w, r, "clv_admin")
	http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
}

// ---------- 仪表盘 ----------

// dayRange 仪表盘趋势的自然日区间（Start/End 为库内 UTC RFC3339）。
type dayRange struct{ Label, Start, End string }

// dailyCounts 用一条查询统计各自然日区间的行数；table 仅取内部常量。
func dailyCounts(table string, days []dayRange) []int64 {
	var b strings.Builder
	b.WriteString("SELECT ")
	args := make([]any, 0, len(days)*2)
	for i, d := range days {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString("IFNULL(SUM(CASE WHEN created_at>=? AND created_at<? THEN 1 ELSE 0 END),0)")
		args = append(args, d.Start, d.End)
	}
	b.WriteString(" FROM " + table)
	out := make([]int64, len(days))
	dest := make([]any, len(days))
	for i := range out {
		dest[i] = &out[i]
	}
	if err := database.DB.QueryRow(b.String(), args...).Scan(dest...); err != nil {
		return make([]int64, len(days))
	}
	return out
}

// AdminDashboard 统计：用户数、帖子数、今日新增、近7天活跃（发帖/评论去重身份）
func AdminDashboard(w http.ResponseWriter, r *http.Request) {
	a := requireAdmin(w, r, "")
	if a == nil {
		return
	}
	// “今日/近7天”按服务器本地时区计算，再转成库内统一的 UTC RFC3339。
	nowLocal := time.Now()
	startToday := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, nowLocal.Location())
	today := startToday.UTC().Format(time.RFC3339)
	week := startToday.AddDate(0, 0, -6).UTC().Format(time.RFC3339)
	// 近 7 天活跃：按 (user_id, ip) 组合去重（UNION 语法两种数据库通用）
	active := models.QueryInt(`
		SELECT COUNT(1) FROM (
			SELECT user_id, ip FROM posts WHERE created_at >= ?
			UNION
			SELECT user_id, ip FROM comments WHERE created_at >= ?
		) t`, week, week)
	// 近 7 天趋势（按本地自然日；每张表一次查询取回 7 天区间）
	type dayStat struct {
		Day      string
		Posts    int64
		Comments int64
		Users    int64
	}
	days := make([]dayRange, 0, 7)
	for i := 6; i >= 0; i-- {
		dayStart := startToday.AddDate(0, 0, -i)
		days = append(days, dayRange{
			Label: dayStart.Format("01-02"),
			Start: dayStart.UTC().Format(time.RFC3339),
			End:   dayStart.AddDate(0, 0, 1).UTC().Format(time.RFC3339),
		})
	}
	postsDaily := dailyCounts("posts", days)
	commentsDaily := dailyCounts("comments", days)
	usersDaily := dailyCounts("users", days)
	var daily []dayStat
	for i, d := range days {
		daily = append(daily, dayStat{Day: d.Label, Posts: postsDaily[i], Comments: commentsDaily[i], Users: usersDaily[i]})
	}
	type topPost struct {
		ID       int64
		Nickname string
		Content  string
		Likes    int64
		Comments int64
	}
	var topPosts []topPost
	if rows, err := database.DB.Query(
		`SELECT id,IFNULL(nickname,'匿名'),IFNULL(content,''),IFNULL(like_count,0),IFNULL(comment_count,0)
		 FROM posts WHERE status=1 ORDER BY (IFNULL(like_count,0)*3+IFNULL(comment_count,0)*2+IFNULL(coin_count,0)*5) DESC LIMIT 5`); err == nil {
		for rows.Next() {
			var p topPost
			if rows.Scan(&p.ID, &p.Nickname, &p.Content, &p.Likes, &p.Comments) == nil {
				if r := []rune(p.Content); len(r) > 40 {
					p.Content = string(r[:40]) + "…"
				}
				topPosts = append(topPosts, p)
			}
		}
		rows.Close()
	}
	data := map[string]any{
		"users":     models.QueryInt("SELECT COUNT(1) FROM users"),
		"posts":     models.QueryInt("SELECT COUNT(1) FROM posts"),
		"today":     models.QueryInt("SELECT COUNT(1) FROM posts WHERE created_at >= ?", today),
		"active7":   active,
		"comments":  models.QueryInt("SELECT COUNT(1) FROM comments"),
		"reports":   models.QueryInt("SELECT COUNT(1) FROM reports WHERE status=0"),
		"daily":     daily,
		"topPosts":  topPosts,
		"messages":  models.QueryInt("SELECT COUNT(1) FROM messages"),
		"auditLogs": models.QueryInt("SELECT COUNT(1) FROM audit_logs"),
	}
	// 应用型插件可改写仪表盘统计（filter.admin.stats）
	if plugin.HasApps() {
		if out := plugin.ApplyFilterValue("filter.admin.stats", data, nil); out != nil {
			if m, ok := out.(map[string]any); ok {
				data = m
			}
		}
	}
	Render(w, r, "admin_layout.html", "pg_dashboard", data)
}

// ---------- 帖子管理 ----------

// AdminPosts 帖子列表（分页 + 封禁操作入口）
func AdminPosts(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermPosts); a == nil {
		return
	}
	page := int(formInt64(r, "page"))
	if page < 1 {
		page = 1
	}
	const size = 20
	total := models.QueryInt("SELECT COUNT(1) FROM posts")
	rows, err := database.DB.Query(`
		SELECT p.id, IFNULL(p.nickname,'匿名'), IFNULL(p.content,''), IFNULL(p.ip,''), IFNULL(p.fingerprint,''), p.status,
		       p.like_count, p.comment_count, IFNULL(p.created_at,''), IFNULL(t.name,'')
		FROM posts p LEFT JOIN topics t ON t.id=p.topic_id
		ORDER BY p.id DESC LIMIT ? OFFSET ?`, size, (page-1)*size)
	if err != nil {
		http.Error(w, "查询失败", http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type row struct {
		ID           int64
		Nickname     string
		Content      string
		IP           string
		Fingerprint  string
		Status       int64
		LikeCount    int64
		CommentCount int64
		CreatedAt    string
		Topic        string
	}
	var posts []row
	for rows.Next() {
		var it row
		_ = rows.Scan(&it.ID, &it.Nickname, &it.Content, &it.IP, &it.Fingerprint, &it.Status,
			&it.LikeCount, &it.CommentCount, &it.CreatedAt, &it.Topic)
		posts = append(posts, it)
	}
	pages := int((total + int64(size) - 1) / int64(size))
	if pages < 1 {
		pages = 1
	}
	Render(w, r, "admin_layout.html", "pg_admin_posts", map[string]any{
		"posts": posts, "page": page, "pages": pages, "total": total,
	})
}

// AdminPostDelete 删除指定帖子
func AdminPostDelete(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermPosts); a == nil {
		return
	}
	id := formInt64(r, "id")
	if id <= 0 || loadPost(id) == nil {
		http.Error(w, "帖子不存在", http.StatusNotFound)
		return
	}
	deletePostCascade(id)
	auditLog(r, "post_delete", int64ToStr(id), "")
	if isAJAX(r) {
		okJSON(w, nil)
		return
	}
	http.Redirect(w, r, "/admin/posts", http.StatusSeeOther)
}

// AdminPostBan 按 IP / 浏览器指纹封禁发帖者
func AdminPostBan(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermPosts); a == nil {
		return
	}
	id := formInt64(r, "id")
	if id <= 0 {
		http.Error(w, "帖子 ID 无效", http.StatusBadRequest)
		return
	}
	kind := r.FormValue("btype") // ip | fingerprint | both
	var ip, fp string
	_ = database.DB.QueryRow("SELECT ip, IFNULL(fingerprint,'') FROM posts WHERE id=?", id).Scan(&ip, &fp)
	if kind == "ip" || kind == "both" {
		if ip != "" {
			addBan("ip", ip)
		}
	}
	if kind == "fingerprint" || kind == "both" {
		if fp != "" {
			addBan("fingerprint", fp)
		}
	}
	auditLog(r, "post_ban", int64ToStr(id), "kind="+kind)
	if isAJAX(r) {
		okJSON(w, nil)
		return
	}
	http.Redirect(w, r, "/admin/posts", http.StatusSeeOther)
}

func addBan(btype, value string) {
	_, _ = database.DB.Exec(
		"INSERT INTO bans(btype,bvalue,created_at) SELECT ?,?,? WHERE NOT EXISTS"+
			" (SELECT 1 FROM bans WHERE btype=? AND bvalue=?)",
		btype, value, models.Now(), btype, value)
}

// ---------- 网站设置 ----------

// AdminSettings 设置页（基本信息/主题/开关/SMTP/AI）
func AdminSettings(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermSetting); a == nil {
		return
	}
	keys := []string{"site_name", "site_url", "new_post_mail", "theme", "theme_bg", "allow_register", "require_login_post",
		"smtp_host", "smtp_port", "smtp_user", "smtp_pass", "smtp_from",
		"ai_enabled", "ai_base", "ai_key", "ai_model", "ai_autopatrol", "ai_precheck",
		"ai_vision", "ai_precheck_fail", "ai_auto_delete", "ai_auto_ban",
		"update_url", "update_pubkey", "cdn_base", "video_transcode", "donate_img", "cloud_api", "admin_nicknames"}
	s := map[string]string{}
	for _, k := range keys {
		s[k] = models.GetSetting(k)
	}
	// 密钥永不进入模板数据（插件模板覆盖也读不到），只传“是否已设置”。
	smtpPassSet, aiKeySet := s["smtp_pass"] != "", s["ai_key"] != ""
	s["smtp_pass"], s["ai_key"] = "", ""
	Render(w, r, "admin_layout.html", "pg_admin_settings", map[string]any{
		"s": s, "themes": themeList(), "err": r.URL.Query().Get("err"),
		"smtpPassSet": smtpPassSet, "aiKeySet": aiKeySet,
	})
}

// AdminSettingsSave 保存设置表单
func AdminSettingsSave(w http.ResponseWriter, r *http.Request) {
	a := requireAdmin(w, r, models.PermSetting)
	if a == nil {
		return
	}
	_ = r.ParseForm()
	textKeys := []string{"site_name", "site_url", "theme_bg", "smtp_host", "smtp_port", "smtp_user",
		"smtp_pass", "smtp_from", "ai_base", "ai_key", "ai_model", "update_url", "update_pubkey",
		"cdn_base", "donate_img", "cloud_api", "admin_nicknames"}
	vals := map[string]string{}
	for _, k := range textKeys {
		// 以“表单是否包含该字段”为准，允许管理员清空输入框来关闭 SMTP/AI/更新源。
		if !r.Form.Has(k) {
			continue
		}
		v := r.FormValue(k)
		if k == "smtp_pass" || k == "ai_key" {
			// 密钥输入框留空表示保持原值；需要清除时勾选对应复选框。
			if v == "" && r.FormValue(k+"_clear") != "1" {
				continue
			}
		} else {
			v = strings.TrimSpace(v)
		}
		vals[k] = v
	}
	// 密钥字段默认“留空保持原值”，需要清除时勾选对应复选框。
	if r.FormValue("smtp_pass_clear") == "1" {
		vals["smtp_pass"] = ""
	}
	if r.FormValue("ai_key_clear") == "1" {
		vals["ai_key"] = ""
	}
	// 只有声明 settings.write 权限的插件才能参与改写设置，防止仅 settings.read 的插件篡改站点配置。
	if plugin.HasApps() {
		if out := plugin.ApplyFilterValueForPerm("filter.settings.save", vals, nil, "settings.write"); out != nil {
			if m, ok := out.(map[string]any); ok {
				vals = map[string]string{}
				for k, v := range m {
					vals[k] = strOfAny(v)
				}
			}
		}
	}
	// 插件改写后仍只允许保存后台已知字段，避免插件注入任意 settings。
	allowed := map[string]bool{}
	for _, k := range textKeys {
		allowed[k] = true
	}
	for k := range vals {
		if !allowed[k] {
			delete(vals, k)
		}
	}
	// 更新源与站点地址可以间接导致代码执行（更新）或重置令牌泄露（site_url），
	// 只允许超级管理员修改；自定义 settings 管理员保存其它设置不受影响。
	if a.Role != "super" {
		delete(vals, "update_url")
		delete(vals, "update_pubkey")
		delete(vals, "site_url")
	}
	// 站外请求地址必须是 HTTPS，防止被配置成内网地址后触发 SSRF。
	for _, k := range []string{"update_url", "cloud_api", "cdn_base"} {
		if v := strings.TrimSpace(vals[k]); v != "" && util.SecureRemoteURL(v) != nil {
			delete(vals, k)
		}
	}
	valueOrCurrent := func(key string) string {
		if v, ok := vals[key]; ok {
			return v
		}
		return models.GetSetting(key)
	}
	// 更换 AI/SMTP 主机时不得沿用旧密钥：否则持有 settings 权限的账号
	// 可以把已保存的 Key/密码“验证”到自己的服务器上完成窃取。
	if oldBase, newBase := models.GetSetting("ai_base"), valueOrCurrent("ai_base"); oldBase != newBase &&
		r.FormValue("ai_key") == "" && r.FormValue("ai_key_clear") != "1" {
		msg := "修改 AI 接口地址后需重新输入 API Key（不会把旧 Key 发送到新地址）"
		if isAJAX(r) {
			fail(w, http.StatusBadRequest, msg)
			return
		}
		http.Redirect(w, r, "/admin/settings?err="+url.QueryEscape(msg), http.StatusSeeOther)
		return
	}
	if oldHost, newHost := models.GetSetting("smtp_host"), valueOrCurrent("smtp_host"); oldHost != newHost &&
		r.FormValue("smtp_pass") == "" && r.FormValue("smtp_pass_clear") != "1" {
		msg := "修改 SMTP 主机后需重新输入密码/授权码（不会把旧密码发送到新地址）"
		if isAJAX(r) {
			fail(w, http.StatusBadRequest, msg)
			return
		}
		http.Redirect(w, r, "/admin/settings?err="+url.QueryEscape(msg), http.StatusSeeOther)
		return
	}
	// 更新签名公钥必须是 32 字节 Ed25519 公钥的十六进制。
	if v := strings.TrimSpace(vals["update_pubkey"]); v != "" {
		if raw, err := hex.DecodeString(v); err != nil || len(raw) != 32 {
			delete(vals, "update_pubkey")
		}
	}
	// 保存 AI 配置前做一次真实连通性测试，避免把 /v4 之类的错误地址写进库。
	// 只在“启用 AI 或修改连接参数”时测试，日常改其它设置不会额外请求上游。
	if r.FormValue("ai_enabled") == "1" {
		base := valueOrCurrent("ai_base")
		key := valueOrCurrent("ai_key")
		model := valueOrCurrent("ai_model")
		featureTurnedOn := (r.FormValue("ai_precheck") == "1" && models.GetSetting("ai_precheck") != "1") ||
			(r.FormValue("ai_autopatrol") == "1" && models.GetSetting("ai_autopatrol") != "1")
		changed := models.GetSetting("ai_enabled") != "1" ||
			base != models.GetSetting("ai_base") ||
			key != models.GetSetting("ai_key") ||
			model != models.GetSetting("ai_model") ||
			featureTurnedOn
		if changed {
			if err := ai.ValidateConfig(base, key, model); err != nil {
				msg := "AI 配置校验失败：" + err.Error()
				if isAJAX(r) {
					fail(w, http.StatusBadRequest, msg)
					return
				}
				http.Redirect(w, r, "/admin/settings?err="+url.QueryEscape(msg), http.StatusSeeOther)
				return
			}
		}
	}

	for k, v := range vals {
		_ = models.SetSetting(k, v)
	}
	for _, k := range []string{"allow_register", "require_login_post", "new_post_mail", "ai_enabled", "ai_autopatrol", "ai_precheck",
		"ai_vision", "ai_auto_delete", "ai_auto_ban", "video_transcode"} {
		v := "0"
		if r.FormValue(k) == "1" {
			v = "1"
		}
		_ = models.SetSetting(k, v)
	}
	// 预审失败策略默认 closed：AI 异常时宁可拦截，也不静默放行。
	failMode := "closed"
	if r.FormValue("ai_precheck_fail") == "open" {
		failMode = "open"
	}
	_ = models.SetSetting("ai_precheck_fail", failMode)
	if v := strings.TrimSpace(r.FormValue("theme")); v != "" {
		v = filepath.Base(v)
		if v == "" || v == "." || v == ".." || strings.HasPrefix(v, ".") {
			v = "default"
		}
		if v != "default" {
			if st, err := os.Stat(filepath.Join(config.Cfg.DataDir, "themes", v)); err != nil || !st.IsDir() {
				v = "default"
			}
		}
		_ = models.SetSetting("theme", v)
	}
	// 背景地址只接受本站上传路径或 HTTPS 外链，防止写入 CSS/HTML 注入内容。
	if v, ok := vals["theme_bg"]; ok {
		if v != "" && !safeBackgroundURL(v) {
			_ = models.SetSetting("theme_bg", "")
		}
	}
	auditLog(r, "settings_save", "", strings.Join(keysOf(vals), ","))
	if isAJAX(r) {
		okJSON(w, nil)
		return
	}
	http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// safeBackgroundURL 校验背景图地址：仅允许本站上传目录或 HTTPS 外链，
// 并拒绝会截断 CSS url()/HTML 属性的字符。
func safeBackgroundURL(v string) bool {
	v = strings.TrimSpace(v)
	if v == "" {
		return true
	}
	if strings.ContainsAny(v, "'\"\\()<>\r\n\t ") {
		return false
	}
	if strings.HasPrefix(v, "/uploads/") {
		return !strings.Contains(v, "..")
	}
	return util.SecureRemoteURL(v) == nil
}

// ---------- 主题 ----------

// themeList 内置 default + data/themes 下的主题目录
func themeList() []map[string]any {
	out := []map[string]any{{"name": "default", "label": "默认主题"}}
	entries, err := os.ReadDir(filepath.Join(config.Cfg.DataDir, "themes"))
	if err != nil {
		return out
	}
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, map[string]any{"name": e.Name(), "label": e.Name()})
		}
	}
	return out
}

// ---------- 背景 ----------

// AdminBackground 背景设置页：上传后写入 theme_bg，全站立即生效。
func AdminBackground(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermSetting); a == nil {
		return
	}
	adminBackgroundPage(w, r, "")
}

// AdminBackgroundUpload 上传背景图并应用到全站
func AdminBackgroundUpload(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermSetting); a == nil {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 12<<20)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		adminBackgroundPage(w, r, "图片过大或上传表单无效")
		return
	}
	f, fh, err := r.FormFile("image")
	if err != nil {
		adminBackgroundPage(w, r, "请选择要上传的背景图片")
		return
	}
	defer f.Close()
	path, err := util.SaveBackground(fh)
	if err != nil {
		adminBackgroundPage(w, r, "上传失败："+err.Error())
		return
	}
	old := models.GetSetting("theme_bg")
	if err := models.SetSetting("theme_bg", path); err != nil {
		util.RemoveBackground(path)
		adminBackgroundPage(w, r, "保存失败，请稍后重试")
		return
	}
	// 只清理背景专用目录；绝不按 theme_bg 的值删除任意 /uploads/ 文件。
	if old != path {
		util.RemoveBackground(old)
	}
	http.Redirect(w, r, "/admin/background", http.StatusSeeOther)
}

// AdminBackgroundReset 移除当前背景
func AdminBackgroundReset(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermSetting); a == nil {
		return
	}
	old := models.GetSetting("theme_bg")
	_ = models.SetSetting("theme_bg", "")
	util.RemoveBackground(old)
	http.Redirect(w, r, "/admin/background", http.StatusSeeOther)
}

func adminBackgroundPage(w http.ResponseWriter, r *http.Request, errMsg string) {
	Render(w, r, "admin_layout.html", "pg_admin_background", map[string]any{
		"bg":  models.GetSetting("theme_bg"),
		"err": errMsg,
	})
}

// AdminThemeUpload 上传主题 zip（内含 theme.json 与 style.css）
func AdminThemeUpload(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermSetting); a == nil {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 55<<20)
	f, _, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "请选择主题压缩包（最大 50MB）", http.StatusBadRequest)
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 50<<20))
	if err != nil || len(data) == 0 {
		http.Error(w, "读取主题压缩包失败", http.StatusBadRequest)
		return
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		http.Error(w, "无效的 zip 包", http.StatusBadRequest)
		return
	}
	// 定位最浅层的 theme.json（支持根目录或单层目录压缩）
	themeJSON := ""
	manifestPath := ""
	for _, zf := range zr.File {
		if zf.FileInfo().IsDir() {
			continue
		}
		clean := strings.ReplaceAll(zf.Name, "\\", "/")
		clean = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(clean)), "./")
		if clean == "" || strings.HasPrefix(clean, "..") || strings.HasPrefix(clean, "/") {
			continue
		}
		if zipBase(clean) == "theme.json" && (manifestPath == "" || strings.Count(clean, "/") < strings.Count(manifestPath, "/")) {
			rc, err := zf.Open()
			if err != nil {
				continue
			}
			b, _ := io.ReadAll(io.LimitReader(rc, 1<<20))
			rc.Close()
			themeJSON = string(b)
			manifestPath = clean
		}
	}
	if themeJSON == "" {
		http.Error(w, "theme.json 缺失", http.StatusBadRequest)
		return
	}
	var tj struct {
		Name string `json:"name"`
	}
	if json.Unmarshal([]byte(themeJSON), &tj) != nil {
		http.Error(w, "theme.json 解析失败", http.StatusBadRequest)
		return
	}
	name, ok := util.SafePathSegment(tj.Name)
	if !ok {
		http.Error(w, "主题名称不合法（不能包含路径分隔符或 . / ..）", http.StatusBadRequest)
		return
	}
	themesDir := filepath.Join(config.Cfg.DataDir, "themes")
	if err := os.MkdirAll(themesDir, 0o700); err != nil {
		http.Error(w, "创建主题目录失败", http.StatusInternalServerError)
		return
	}
	staging, err := os.MkdirTemp(themesDir, ".theme-")
	if err != nil {
		http.Error(w, "创建临时目录失败", http.StatusInternalServerError)
		return
	}
	moved := false
	defer func() {
		if !moved {
			_ = os.RemoveAll(staging)
		}
	}()
	rootPrefix := zipDir(manifestPath)
	files, total, actualTotal := 0, int64(0), int64(0)
	for _, zf := range zr.File {
		clean := strings.ReplaceAll(zf.Name, "\\", "/")
		clean = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(clean)), "./")
		if clean == "" || clean == "." || strings.HasPrefix(clean, "..") || strings.HasPrefix(clean, "/") {
			continue
		}
		if rootPrefix != "" {
			if clean == rootPrefix {
				continue
			}
			if !strings.HasPrefix(clean, rootPrefix+"/") {
				continue
			}
			clean = strings.TrimPrefix(clean, rootPrefix+"/")
		}
		if clean == "" || zf.Mode()&os.ModeSymlink != 0 {
			continue
		}
		dst := filepath.Join(staging, filepath.FromSlash(clean))
		rel, err := filepath.Rel(staging, dst)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if zf.FileInfo().IsDir() {
			_ = os.MkdirAll(dst, 0o755)
			continue
		}
		files++
		if files > 2000 {
			http.Error(w, "主题文件数量过多", http.StatusBadRequest)
			return
		}
		total += int64(zf.UncompressedSize64)
		if total > 50<<20 {
			http.Error(w, "主题解压后总大小超过 50MB", http.StatusBadRequest)
			return
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			http.Error(w, "写入主题失败", http.StatusInternalServerError)
			return
		}
		rc, err := zf.Open()
		if err != nil {
			continue
		}
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			rc.Close()
			http.Error(w, "写入主题失败", http.StatusInternalServerError)
			return
		}
		written, _ := io.Copy(out, io.LimitReader(rc, 10<<20))
		out.Close()
		rc.Close()
		actualTotal += written
		if actualTotal > 50<<20 {
			http.Error(w, "主题解压后总大小超过 50MB", http.StatusBadRequest)
			return
		}
	}
	if files == 0 {
		http.Error(w, "主题压缩包为空", http.StatusBadRequest)
		return
	}
	// 原子替换旧主题
	target := filepath.Join(themesDir, name)
	backup := ""
	if _, err := os.Stat(target); err == nil {
		backup = target + ".old-" + util.RandomHex(4)
		if err := os.Rename(target, backup); err != nil {
			http.Error(w, "替换旧主题失败", http.StatusInternalServerError)
			return
		}
	}
	if err := os.Rename(staging, target); err != nil {
		if backup != "" {
			_ = os.Rename(backup, target)
		}
		http.Error(w, "安装主题失败", http.StatusInternalServerError)
		return
	}
	moved = true
	if backup != "" {
		_ = os.RemoveAll(backup)
	}
	http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
}

// zipBase / zipDir 处理已规范化为 / 分隔的压缩包内路径。
func zipBase(name string) string {
	if i := strings.LastIndex(name, "/"); i >= 0 {
		return name[i+1:]
	}
	return name
}

func zipDir(name string) string {
	if i := strings.LastIndex(name, "/"); i >= 0 {
		return name[:i]
	}
	return ""
}

// AdminThemeSwitch 切换主题
func AdminThemeSwitch(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermSetting); a == nil {
		return
	}
	_ = models.SetSetting("theme", filepath.Base(r.FormValue("name")))
	http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
}

// AdminThemeDelete 删除自定义主题
func AdminThemeDelete(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermSetting); a == nil {
		return
	}
	name := filepath.Base(r.FormValue("name"))
	// 防路径穿越：拒绝 . / .. 等非法目录名，并确保解析后仍在 themes 目录内
	if name != "default" && name != "." && name != ".." && !strings.HasPrefix(name, ".") {
		themesDir := filepath.Clean(filepath.Join(config.Cfg.DataDir, "themes"))
		target := filepath.Clean(filepath.Join(themesDir, name))
		if target != themesDir && strings.HasPrefix(target, themesDir+string(os.PathSeparator)) {
			_ = os.RemoveAll(target)
			if models.GetSetting("theme") == name {
				_ = models.SetSetting("theme", "default")
			}
		}
	}
	http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
}

// ThemeCSS 动态输出当前主题 CSS（变量 + 样式文件）
func ThemeCSS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	name := filepath.Base(strings.TrimSpace(models.GetSetting("theme")))
	if name == "" || name == "." || name == ".." || strings.HasPrefix(name, ".") {
		name = "default"
	}
	var css string
	if name != "default" {
		themesDir := filepath.Clean(filepath.Join(config.Cfg.DataDir, "themes"))
		themeFile := filepath.Clean(filepath.Join(themesDir, name, "style.css"))
		// 只允许读取 themes/<单层目录>/style.css
		if strings.HasPrefix(themeFile, themesDir+string(os.PathSeparator)) {
			if b, err := os.ReadFile(themeFile); err == nil {
				css = string(b)
			}
		}
	}
	if css == "" {
		css = embeddedThemeCSS() // 主题缺失/损坏时回退默认主题
	}
	// 主题背景：后台设置的主题背景图优先（再次校验，防止旧数据/插件写入注入值）
	if bg := models.GetSetting("theme_bg"); bg != "" && safeBackgroundURL(bg) {
		css = fmt.Sprintf(":root{--clv-bg-image:url('%s');}\n", bg) + css
	}
	// 应用型插件可追加/改写全站样式（filter.theme.css）
	css = plugin.ApplyFilterStr("filter.theme.css", css)
	_, _ = w.Write([]byte(css))
}

// embeddedThemeCSS 内置默认主题
func embeddedThemeCSS() string {
	if StaticFS == nil {
		return ""
	}
	b, err := fs.ReadFile(StaticFS, "theme-default.css")
	if err != nil {
		return ""
	}
	return string(b)
}

// ---------- 举报管理与 AI ----------

// AdminReports 举报列表 + AI 日志 + 巡查入口
func AdminReports(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermReports); a == nil {
		return
	}
	// 注意：巡查只能由 POST /admin/reports/patrol 触发。
	// 历史版本的 ?run=1 会在每次刷新时重复触发，已移除该行为。
	type rep struct {
		ID         int64
		PostID     int64
		Reason     string
		Status     int64
		AIResult   string
		CreatedAt  string
		Content    string
		PostExists bool
	}
	rows, err := database.DB.Query(`
		SELECT r.id, r.post_id, IFNULL(r.reason,''), r.status, IFNULL(r.ai_result,''), r.created_at,
		       IFNULL(p.content,''), (p.id IS NOT NULL)
		FROM reports r LEFT JOIN posts p ON p.id=r.post_id ORDER BY r.id DESC LIMIT 200`)
	if err != nil {
		http.Error(w, "查询失败", http.StatusInternalServerError)
		return
	}
	var reports []rep
	for rows.Next() {
		var it rep
		_ = rows.Scan(&it.ID, &it.PostID, &it.Reason, &it.Status, &it.AIResult, &it.CreatedAt, &it.Content, &it.PostExists)
		reports = append(reports, it)
	}
	rows.Close()
	type logRow struct {
		ID        int64
		PostID    int64
		Action    string
		Reason    string
		Target    string
		CreatedAt string
	}
	var logs []logRow
	lrows, err := database.DB.Query("SELECT id,post_id,action,IFNULL(reason,''),IFNULL(target,'post'),created_at FROM ai_logs ORDER BY id DESC LIMIT 100")
	if err == nil {
		for lrows.Next() {
			var it logRow
			_ = lrows.Scan(&it.ID, &it.PostID, &it.Action, &it.Reason, &it.Target, &it.CreatedAt)
			logs = append(logs, it)
		}
		lrows.Close()
	}
	// 非 JS 提交后的错误提示
	errMsg := ""
	switch r.URL.Query().Get("err") {
	case "noai":
		errMsg = "尚未接入 AI 模型，请先在「网站设置 → AI 模型接入」中完成配置"
	case "running":
		errMsg = "已有一轮 AI 巡查正在进行中，请等待完成后再试"
	}
	Render(w, r, "admin_layout.html", "pg_admin_reports", map[string]any{
		"reports": reports, "logs": logs,
		"aiOn":     models.GetSetting("ai_enabled") == "1",
		"patrol":   models.GetSetting("ai_autopatrol") == "1",
		"precheck": models.GetSetting("ai_precheck") == "1",
		"aiReady":  ai.Enabled(),          // AI 配置完整可用
		"progress": ai.ProgressSnapshot(), // 进入页面时若巡查已在跑，直接展示进度
		"errMsg":   errMsg,
	})
}

// AdminPatrolStart 手动启动一轮 AI 巡查（异步执行，前端轮询进度展示动画）。
// 支持两种调用方式：
//   - AJAX（前端 fetch）：返回 JSON，页面用动画展示进度
//   - 普通表单 POST（无 JS 兜底）：303 重定向回举报页，避免刷新页面重复触发
func AdminPatrolStart(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermReports); a == nil {
		return
	}
	back := func(errCode string) {
		target := "/admin/reports"
		if errCode != "" {
			target += "?err=" + errCode
		}
		http.Redirect(w, r, target, http.StatusSeeOther)
	}
	if !ai.Enabled() {
		if isAJAX(r) {
			fail(w, 400, "尚未接入 AI 模型，请先在「网站设置 → AI 模型接入」中完成配置")
			return
		}
		back("noai")
		return
	}
	if !ai.StartAsync() {
		if isAJAX(r) {
			fail(w, 409, "已有一轮巡查正在进行中，请稍候")
			return
		}
		back("running")
		return
	}
	if isAJAX(r) {
		okJSON(w, nil)
		return
	}
	back("")
}

// AdminPatrolStatus 巡查进度查询（前端加载动画轮询）
func AdminPatrolStatus(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermReports); a == nil {
		return
	}
	p := ai.ProgressSnapshot()
	percent := 0
	if p.Total > 0 {
		percent = p.Done * 100 / p.Total
	} else if !p.Running {
		percent = 100
	}
	okJSON(w, map[string]any{"progress": p, "percent": percent})
}

// AdminReportHandle 人工处理举报（keep/hide/delete）
func AdminReportHandle(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermReports); a == nil {
		return
	}
	id := formInt64(r, "id")
	action := r.FormValue("action")
	var postID int64
	if err := database.DB.QueryRow("SELECT post_id FROM reports WHERE id=?", id).Scan(&postID); err != nil {
		http.Error(w, "举报不存在", http.StatusNotFound)
		return
	}
	switch action {
	case "keep":
		// 人工判定保留：标记已审，避免下一轮 AI 巡查再次推翻人工结论。
		_, _ = database.DB.Exec("UPDATE posts SET ai_reviewed=1 WHERE id=?", postID)
	case "hide":
		_, _ = database.DB.Exec("UPDATE posts SET status=0, ai_reviewed=1 WHERE id=?", postID)
	case "delete":
		deletePostCascade(postID)
	}
	_, _ = database.DB.Exec("UPDATE reports SET status=1, ai_result=? WHERE id=?", "人工处理: "+action, id)
	_, _ = database.DB.Exec("INSERT INTO ai_logs(post_id,action,reason,created_at) VALUES(?,?,?,?)",
		postID, action, "管理员人工处理", models.Now())
	auditLog(r, "report_handle", int64ToStr(id), action)
	http.Redirect(w, r, "/admin/reports", http.StatusSeeOther)
}

// ---------- 用户管理 ----------

// AdminUsers 用户列表与帖子数
func AdminUsers(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermUsers); a == nil {
		return
	}
	rows, err := database.DB.Query(`
		SELECT u.id, u.username, u.email, u.status, IFNULL(u.created_at,''),
		       (SELECT COUNT(1) FROM posts p WHERE p.user_id=u.id),
		       IFNULL(u.school,''), IFNULL(u.school_verified,0)
		FROM users u ORDER BY u.id DESC LIMIT 500`)
	if err != nil {
		http.Error(w, "查询失败", http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type row struct {
		ID             int64
		Username       string
		Email          string
		Status         int64
		CreatedAt      string
		Posts          int64
		School         string
		SchoolVerified int64
	}
	var users []row
	for rows.Next() {
		var it row
		_ = rows.Scan(&it.ID, &it.Username, &it.Email, &it.Status, &it.CreatedAt, &it.Posts,
			&it.School, &it.SchoolVerified)
		users = append(users, it)
	}
	Render(w, r, "admin_layout.html", "pg_admin_users", map[string]any{"users": users})
}

// AdminUserStatus 禁用/启用用户
func AdminUserStatus(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermUsers); a == nil {
		return
	}
	id := formInt64(r, "id")
	if id <= 0 {
		http.Error(w, "用户 ID 无效", http.StatusBadRequest)
		return
	}
	status := int64(1)
	if r.FormValue("status") == "0" {
		status = 0
	}
	if _, err := database.DB.Exec("UPDATE users SET status=? WHERE id=?", status, id); err != nil {
		http.Error(w, "操作失败", http.StatusInternalServerError)
		return
	}
	auditLog(r, "user_status", int64ToStr(id), fmt.Sprintf("status=%d", status))
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

// AdminUserDelete 删除用户及其全部帖子、评论、聊天、评分等关联数据
func AdminUserDelete(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermUsers); a == nil {
		return
	}
	id := formInt64(r, "id")
	// id=0 会匹配所有匿名内容（SELECT ... WHERE user_id=0），必须拒绝。
	if id <= 0 {
		http.Error(w, "用户 ID 无效", http.StatusBadRequest)
		return
	}
	u := models.GetUserByID(id)
	if u == nil {
		http.NotFound(w, r)
		return
	}
	avatar := u.Avatar
	rows, err := database.DB.Query("SELECT id FROM posts WHERE user_id=?", id)
	if err == nil {
		var ids []int64
		for rows.Next() {
			var pid int64
			_ = rows.Scan(&pid)
			ids = append(ids, pid)
		}
		rows.Close()
		for _, pid := range ids {
			deletePostCascade(pid)
		}
	}
	// 该用户在他帖下的评论：先记录受影响帖子，删除后重算计数。
	var affected []int64
	if rows, err := database.DB.Query("SELECT DISTINCT post_id FROM comments WHERE user_id=?", id); err == nil {
		for rows.Next() {
			var pid int64
			if rows.Scan(&pid) == nil {
				affected = append(affected, pid)
			}
		}
		rows.Close()
	}
	for _, table := range []string{"comments", "chat_messages", "food_places", "food_ratings", "food_reviews", "coin_tips", "contact_messages"} {
		if table == "coin_tips" {
			_, _ = database.DB.Exec("DELETE FROM coin_tips WHERE from_user_id=? OR to_user_id=?", id, id)
			continue
		}
		// contact_messages 可能不存在于旧库，忽略错误即可。
		_, _ = database.DB.Exec("DELETE FROM "+table+" WHERE user_id=?", id)
	}
	_, _ = database.DB.Exec("DELETE FROM likes WHERE fingerprint=?", "u"+int64ToStr(id))
	_, _ = database.DB.Exec("DELETE FROM user_prefs WHERE user_id=?", id)
	_, _ = database.DB.Exec("DELETE FROM user_cards WHERE user_id=?", id)
	_, _ = database.DB.Exec("DELETE FROM password_resets WHERE user_id=?", id)
	// 清理该账号上传但未绑定帖子的媒体文件与归属记录。
	if rows, err := database.DB.Query("SELECT path FROM media_uploads WHERE user_id=?", id); err == nil {
		var paths []string
		for rows.Next() {
			var p string
			if rows.Scan(&p) == nil {
				paths = append(paths, p)
			}
		}
		rows.Close()
		for _, p := range paths {
			util.RemoveUpload(p)
		}
	}
	_, _ = database.DB.Exec("DELETE FROM media_uploads WHERE user_id=?", id)
	if _, err := database.DB.Exec("DELETE FROM users WHERE id=?", id); err == nil {
		util.RemoveAvatar(avatar) // 用户删除后清理头像文件
		for _, pid := range affected {
			recountComments(pid)
		}
	}
	auditLog(r, "user_delete", int64ToStr(id), u.Username)
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

// ---------- 管理员管理 ----------

// AdminAdmins 管理员列表
func AdminAdmins(w http.ResponseWriter, r *http.Request) {
	a := requireAdmin(w, r, models.PermAdmins)
	if a == nil {
		return
	}
	rows, err := database.DB.Query(
		"SELECT id,username,role,IFNULL(perms,'[]'),IFNULL(created_at,'') FROM admins ORDER BY id")
	if err != nil {
		http.Error(w, "查询失败", http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type row struct {
		ID        int64
		Username  string
		Role      string
		Perms     string
		CreatedAt string
	}
	var admins []row
	for rows.Next() {
		var it row
		_ = rows.Scan(&it.ID, &it.Username, &it.Role, &it.Perms, &it.CreatedAt)
		admins = append(admins, it)
	}
	Render(w, r, "admin_layout.html", "pg_admin_admins", map[string]any{"admins": admins, "me": a.ID})
}

// AdminCreate 添加管理员（custom 角色按勾选的权限组授权）
func AdminCreate(w http.ResponseWriter, r *http.Request) {
	a := requireAdmin(w, r, models.PermAdmins)
	if a == nil {
		return
	}
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	role := r.FormValue("role")
	if !usernameRe.MatchString(username) || len(password) < 6 || len(password) > util.MaxPasswordBytes {
		http.Error(w, "用户名或密码不符合要求（密码 6-72 字节）", http.StatusBadRequest)
		return
	}
	hash := util.HashPassword(password)
	if hash == "" {
		http.Error(w, "密码处理失败，请更换密码后重试", http.StatusBadRequest)
		return
	}
	// 只有超级管理员能创建超级管理员；否则持有 admins 权限的自定义管理员
	// 可以立刻给自己开一个全权限账号，绕过权限组边界。
	if role == "super" && a.Role != "super" {
		http.Error(w, "只有超级管理员可以创建超级管理员", http.StatusForbidden)
		return
	}
	if role != "super" {
		role = "custom"
	}
	perms := "[]"
	if role == "custom" {
		var list []string
		for _, p := range []string{models.PermPosts, models.PermReports, models.PermUsers,
			models.PermSetting, models.PermNotice, models.PermPlugin, models.PermAPI, models.PermAdmins} {
			if r.FormValue("perm_"+p) != "1" {
				continue
			}
			// 不能授予自己都不拥有的权限（超级管理员除外）。
			if a.Role != "super" && !a.HasPerm(p) {
				continue
			}
			list = append(list, p)
		}
		b, _ := json.Marshal(list)
		perms = string(b)
	}
	if _, err := database.DB.Exec(
		"INSERT INTO admins(username,password,role,perms,created_at) VALUES(?,?,?,?,?)",
		username, hash, role, perms, models.Now()); err != nil {
		http.Error(w, "创建失败（用户名可能重复）", http.StatusBadRequest)
		return
	}
	auditLog(r, "admin_create", username, "role="+role)
	http.Redirect(w, r, "/admin/admins", http.StatusSeeOther)
}

// AdminDelete 删除管理员（不可删除自己；非超级管理员不能删除超级管理员）
func AdminDelete(w http.ResponseWriter, r *http.Request) {
	a := requireAdmin(w, r, models.PermAdmins)
	if a == nil {
		return
	}
	id := formInt64(r, "id")
	if id <= 0 {
		http.Error(w, "管理员 ID 无效", http.StatusBadRequest)
		return
	}
	if id == a.ID {
		http.Error(w, "不能删除当前登录的管理员", http.StatusBadRequest)
		return
	}
	target := models.GetAdminByID(id)
	if target == nil {
		http.NotFound(w, r)
		return
	}
	if target.Role == "super" {
		if a.Role != "super" {
			http.Error(w, "只有超级管理员可以删除超级管理员", http.StatusForbidden)
			return
		}
		if models.QueryInt("SELECT COUNT(1) FROM admins WHERE role='super'") <= 1 {
			http.Error(w, "站点至少需要保留一个超级管理员", http.StatusBadRequest)
			return
		}
	}
	_, _ = database.DB.Exec("DELETE FROM admins WHERE id=?", id)
	auditLog(r, "admin_delete", target.Username, "role="+target.Role)
	http.Redirect(w, r, "/admin/admins", http.StatusSeeOther)
}

// ---------- 公告 / 话题 / 守则 ----------

// AdminNotices 公告、话题、社区守则管理页
func AdminNotices(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermNotice); a == nil {
		return
	}
	var notices []map[string]any
	rows, err := database.DB.Query("SELECT id,IFNULL(title,''),IFNULL(content,''),IFNULL(created_at,'') FROM notices ORDER BY id DESC")
	if err == nil {
		for rows.Next() {
			var id int64
			var t, c, at string
			_ = rows.Scan(&id, &t, &c, &at)
			notices = append(notices, map[string]any{"id": id, "title": t, "content": c, "created_at": at})
		}
		rows.Close()
	}
	var polls []map[string]any
	if rows, err := database.DB.Query(
		"SELECT id,IFNULL(question,''),IFNULL(active,1),IFNULL(created_at,'') FROM polls ORDER BY id DESC LIMIT 50"); err == nil {
		for rows.Next() {
			var id, active int64
			var question, createdAt string
			_ = rows.Scan(&id, &question, &active, &createdAt)
			polls = append(polls, map[string]any{"id": id, "question": question, "active": active, "created_at": createdAt})
		}
		rows.Close()
	}
	Render(w, r, "admin_layout.html", "pg_admin_notices", map[string]any{
		"notices": notices, "topics": listTopics(),
		"rules": models.GetSetting("community_rules"),
		"polls": polls,
	})
}

// AdminNoticesSave 按操作类型分发：公告/话题/守则
func AdminNoticesSave(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermNotice); a == nil {
		return
	}
	switch r.FormValue("op") {
	case "notice_create":
		title := util.StripHTML(r.FormValue("title"))
		content := util.StripHTML(r.FormValue("content"))
		if title != "" {
			_, _ = database.DB.Exec("INSERT INTO notices(title,content,created_at) VALUES(?,?,?)",
				title, content, models.Now())
		}
	case "notice_delete":
		_, _ = database.DB.Exec("DELETE FROM notices WHERE id=?", formInt64(r, "id"))
	case "topic_create":
		if name := util.StripHTML(r.FormValue("name")); name != "" && len([]rune(name)) <= 30 {
			ensureTopic(name)
		}
	case "topic_delete":
		_, _ = database.DB.Exec("DELETE FROM topics WHERE id=?", formInt64(r, "id"))
	case "rules_save":
		_ = models.SetSetting("community_rules", util.StripHTML(r.FormValue("rules")))
	case "poll_create":
		question := util.StripHTML(r.FormValue("question"))
		var opts []string
		for _, line := range strings.Split(r.FormValue("options"), "\n") {
			if line = util.StripHTML(line); line != "" && len([]rune(line)) <= 60 {
				opts = append(opts, line)
			}
		}
		if question != "" && len([]rune(question)) <= 100 && len(opts) >= 2 && len(opts) <= 10 {
			b, _ := json.Marshal(opts)
			_, _ = database.DB.Exec("UPDATE polls SET active=0")
			_, _ = database.DB.Exec("INSERT INTO polls(question,options,active,created_at) VALUES(?,?,1,?)",
				question, string(b), models.Now())
			auditLog(r, "poll_create", question, "")
		}
	case "poll_close":
		_, _ = database.DB.Exec("UPDATE polls SET active=0 WHERE id=?", formInt64(r, "id"))
		auditLog(r, "poll_close", r.FormValue("id"), "")
	}
	http.Redirect(w, r, "/admin/notices", http.StatusSeeOther)
}

// ---------- 插件管理 ----------

// AdminPlugins 插件列表（含各插件声明的配置表单）
func AdminPlugins(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermPlugin); a == nil {
		return
	}
	list := plugin.List()
	configs := map[string]map[string]string{}
	infos := map[string]plugin.AppInfo{}
	for i := range list {
		if len(list[i].Config) > 0 {
			p := list[i].Plugin
			configs[p.Name] = plugin.GetConfig(&p)
		}
		if list[i].App {
			infos[list[i].Name] = plugin.AppInfoOf(list[i].Dir)
		}
	}
	Render(w, r, "admin_layout.html", "pg_admin_plugins", map[string]any{
		"plugins": list,
		"configs": configs,
		"infos":   infos,
		// 插件可通过 {"hook":"admin_plugins_top","type":"html"} 往本页顶部注入内容
		"adminTop": template.HTML(plugin.CallHTML("admin_plugins_top")),
	})
}

// AdminPluginReload 手动重载应用型插件运行时（修改脚本后无需重启站点）
func AdminPluginReload(w http.ResponseWriter, r *http.Request) {
	a := requireAdmin(w, r, models.PermPlugin)
	if a == nil {
		return
	}
	name := r.FormValue("name")
	p := plugin.Find(name)
	if p == nil {
		http.Error(w, "插件不存在", http.StatusNotFound)
		return
	}
	if p.IsApp() && a.Role != "super" {
		http.Error(w, "只有超级管理员可以重载应用型插件", http.StatusForbidden)
		return
	}
	// 已禁用插件不应被“重载”意外启动
	set := plugin.Enabled(p.Name)
	if !set {
		plugin.UnloadApp(p.Dir)
		http.Redirect(w, r, "/admin/plugins", http.StatusSeeOther)
		return
	}
	if err := plugin.ReloadApp(p.Dir); err != nil {
		util.Log("error", "插件 %s 重载失败: %v", p.Name, err)
	}
	http.Redirect(w, r, "/admin/plugins", http.StatusSeeOther)
}

// AdminPluginLogs 插件运行日志页
func AdminPluginLogs(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermPlugin); a == nil {
		return
	}
	slug := strings.TrimSpace(r.URL.Query().Get("slug"))
	Render(w, r, "admin_layout.html", "pg_admin_plugin_logs", map[string]any{
		"logs": plugin.PluginLogs(slug, 200),
		"slug": slug,
	})
}

// AdminPluginLogsClear 清空插件运行日志
func AdminPluginLogsClear(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermPlugin); a == nil {
		return
	}
	if err := plugin.ClearPluginLogs(); err != nil {
		util.Log("error", "清空插件日志失败: %v", err)
	}
	http.Redirect(w, r, "/admin/plugin-logs", http.StatusSeeOther)
}

// AdminPluginConfig 保存插件配置（仅接受该插件声明过的字段）
func AdminPluginConfig(w http.ResponseWriter, r *http.Request) {
	a := requireAdmin(w, r, models.PermPlugin)
	if a == nil {
		return
	}
	// 音频上传会把请求变成 multipart，这里限制总大小并显式解析
	r.Body = http.MaxBytesReader(w, r.Body, 32<<20)
	if err := r.ParseMultipartForm(8 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		http.Error(w, "表单提交失败：文件超过 20MB 或格式错误", http.StatusBadRequest)
		return
	}
	p := plugin.Find(r.FormValue("plugin"))
	if p == nil {
		http.Redirect(w, r, "/admin/plugins", http.StatusSeeOther)
		return
	}
	// 应用型插件的配置会直接影响正在运行的第三方代码，仅超级管理员可修改。
	if p.IsApp() && a.Role != "super" {
		http.Error(w, "只有超级管理员可以修改应用型插件配置", http.StatusForbidden)
		return
	}
	name := p.Name
	old := plugin.ConfigOf(p.Name)
	values := map[string]string{}
	for _, f := range p.Config {
		if f.Key == "" {
			continue
		}
		switch f.Type {
		case "switch":
			values[f.Key] = "0"
			if r.FormValue("cfg_"+f.Key) == "1" {
				values[f.Key] = "1"
			}
		case "audio", "file":
			// 优先用新上传的文件，其次是"删除"，都没有则保留原值
			var fh *multipart.FileHeader
			if r.MultipartForm != nil {
				if list := r.MultipartForm.File["cfg_"+f.Key+"__file"]; len(list) > 0 {
					fh = list[0]
				}
			}
			switch {
			case fh != nil && fh.Size > 0:
				url, err := savePluginAsset(p.SlugOf(), fh)
				if err != nil {
					http.Error(w, "上传失败："+err.Error(), http.StatusBadRequest)
					return
				}
				removePluginAsset(old[f.Key])
				values[f.Key] = url
			case r.FormValue("cfg_"+f.Key+"__clear") == "1":
				removePluginAsset(old[f.Key])
				values[f.Key] = ""
			default:
				values[f.Key] = sanitizePluginAsset(r.FormValue("cfg_" + f.Key))
			}
		default:
			values[f.Key] = r.FormValue("cfg_" + f.Key)
		}
	}
	if err := plugin.SaveConfig(p, values); err != nil {
		http.Error(w, "保存失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	util.Log("info", "插件 %s 配置已更新", name)
	auditLog(r, "plugin_config", p.Name, "")
	// 应用型插件：仅在已启用时重载，确保 setup() 读到新配置；禁用插件不得被意外启动。
	if p.IsApp() && plugin.Enabled(p.Name) {
		if err := plugin.ReloadApp(p.Dir); err != nil {
			util.Log("error", "应用型插件 %s 重载失败: %v", p.Name, err)
		}
	}
	http.Redirect(w, r, "/admin/plugins", http.StatusSeeOther)
}

// pluginAssetExts 插件素材允许的音频扩展名
var pluginAssetExts = map[string]bool{
	".mp3": true, ".m4a": true, ".aac": true, ".ogg": true, ".oga": true,
	".opus": true, ".wav": true, ".flac": true, ".webm": true,
}

// savePluginAsset 保存插件上传的素材文件，返回可直接访问的 URL。
// 文件名由服务端生成，不使用用户提交的文件名，避免路径与注入问题。
func savePluginAsset(pluginName string, fh *multipart.FileHeader) (string, error) {
	if fh.Size > 20<<20 {
		return "", fmt.Errorf("文件不能超过 20MB")
	}
	ext := strings.ToLower(filepath.Ext(fh.Filename))
	if !pluginAssetExts[ext] {
		return "", fmt.Errorf("不支持的音频格式（支持 mp3 / m4a / aac / ogg / opus / wav / flac）")
	}
	sub, ok := util.SafePathSegment(pluginName)
	if !ok {
		return "", fmt.Errorf("插件标识不合法")
	}
	dir := filepath.Join(config.Cfg.UploadDir, "plugins", sub)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	src, err := fh.Open()
	if err != nil {
		return "", err
	}
	defer src.Close()
	name := "audio-" + util.RandomHex(8) + ext
	dst, err := os.Create(filepath.Join(dir, name))
	if err != nil {
		return "", err
	}
	defer dst.Close()
	if _, err := io.Copy(dst, io.LimitReader(src, 20<<20)); err != nil {
		return "", err
	}
	return "/uploads/plugins/" + sub + "/" + name, nil
}

// removePluginAsset 删除本插件此前上传的素材（重新上传或清除时调用）。
// 只处理 /uploads/plugins/ 下的路径，杜绝借配置值删除其他文件。
func removePluginAsset(url string) {
	const prefix = "/uploads/plugins/"
	url = strings.TrimSpace(url)
	if !strings.HasPrefix(url, prefix) || strings.Contains(url, "..") {
		return
	}
	// /uploads/plugins/bgm/x.mp3 -> <UploadDir>/plugins/bgm/x.mp3
	path := filepath.Join(config.Cfg.UploadDir, "plugins",
		filepath.FromSlash(strings.TrimPrefix(url, prefix)))
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		util.Log("warn", "清理旧素材失败 %s: %v", path, err)
	}
}

// sanitizePluginAsset 清理素材地址中的危险字符。
// 该值会被插件以 {config:key} 原样注入页面，必须保证不含引号与尖括号。
func sanitizePluginAsset(v string) string {
	v = strings.TrimSpace(util.StripHTML(v))
	return strings.Map(func(r rune) rune {
		switch r {
		case '"', '\'', '<', '>', '\\', '`':
			return -1
		}
		return r
	}, v)
}

// AdminPluginUpload 上传安装插件 zip
func AdminPluginUpload(w http.ResponseWriter, r *http.Request) {
	// 插件包可能包含应用型 JS 代码（db.admin 等能力），安装入口按超级管理员管理。
	if a := requireSuper(w, r, models.PermPlugin); a == nil {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 55<<20)
	f, _, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "请选择插件压缩包（最大 50MB）", http.StatusBadRequest)
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 50<<20))
	if err != nil || len(data) == 0 {
		http.Error(w, "读取插件压缩包失败", http.StatusBadRequest)
		return
	}
	if err := plugin.Install("upload.zip", data); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	auditLog(r, "plugin_install", "", fmt.Sprintf("%d bytes", len(data)))
	http.Redirect(w, r, "/admin/plugins", http.StatusSeeOther)
}

// AdminPluginToggle 启用/禁用插件。
// 应用型插件（kind=app）在启用时加载运行时、禁用时卸载；
// 声明式插件无需加载，按请求即时解析。
func AdminPluginToggle(w http.ResponseWriter, r *http.Request) {
	a := requireAdmin(w, r, models.PermPlugin)
	if a == nil {
		return
	}
	p := plugin.Find(r.FormValue("name"))
	if p == nil {
		http.Error(w, "插件不存在", http.StatusNotFound)
		return
	}
	on := r.FormValue("on") == "1"
	// 启用插件会执行第三方代码或向页面注入 HTML/脚本（可影响管理员会话），
	// 统一只允许超级管理员操作；自定义插件管理员可以查看、禁用与卸载。
	if on && a.Role != "super" {
		http.Error(w, "只有超级管理员可以启用插件", http.StatusForbidden)
		return
	}
	plugin.SetEnabled(p.Name, on)
	if on {
		if p.IsApp() {
			if err := plugin.LoadApp(p.Dir); err != nil {
				util.Log("error", "应用型插件 %s 加载失败: %v", p.Name, err)
			}
		}
	} else {
		plugin.UnloadApp(p.Dir)
	}
	ReloadTemplates() // 插件可能带有模板覆盖
	auditLog(r, "plugin_toggle", p.Name, fmt.Sprintf("on=%v", on))
	http.Redirect(w, r, "/admin/plugins", http.StatusSeeOther)
}

// AdminPluginDelete 卸载插件
func AdminPluginDelete(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermPlugin); a == nil {
		return
	}
	p := plugin.Find(r.FormValue("name"))
	if p == nil {
		http.Error(w, "插件不存在", http.StatusNotFound)
		return
	}
	plugin.UnloadApp(p.Dir) // 应用型插件先停止运行时再删除目录
	if err := plugin.Remove(p.Name); err != nil {
		util.Log("error", "删除插件 %s 失败: %v", p.Name, err)
		http.Error(w, "删除插件失败", http.StatusInternalServerError)
		return
	}
	ReloadTemplates()
	auditLog(r, "plugin_delete", p.Name, "")
	http.Redirect(w, r, "/admin/plugins", http.StatusSeeOther)
}

// ---------- API Key ----------

// AdminAPIKeys API 密钥列表
func AdminAPIKeys(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermAPI); a == nil {
		return
	}
	rows, err := database.DB.Query("SELECT id,name,api_key,status,IFNULL(last_used,''),created_at FROM apikeys ORDER BY id DESC")
	if err != nil {
		http.Error(w, "查询失败", http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type row struct {
		ID        int64
		Name      string
		Key       string
		Status    int64
		LastUsed  string
		CreatedAt string
	}
	var keys []row
	for rows.Next() {
		var it row
		_ = rows.Scan(&it.ID, &it.Name, &it.Key, &it.Status, &it.LastUsed, &it.CreatedAt)
		keys = append(keys, it)
	}
	Render(w, r, "admin_layout.html", "pg_admin_apikeys", map[string]any{"keys": keys})
}

// AdminAPIKeyCreate 生成新密钥
func AdminAPIKeyCreate(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermAPI); a == nil {
		return
	}
	name := util.StripHTML(r.FormValue("name"))
	if name == "" {
		name = "未命名"
	}
	_, _ = database.DB.Exec("INSERT INTO apikeys(name,api_key,created_at) VALUES(?,?,?)",
		name, util.RandomHex(24), models.Now())
	http.Redirect(w, r, "/admin/apikeys", http.StatusSeeOther)
}

// AdminAPIKeyDelete 删除密钥
func AdminAPIKeyDelete(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermAPI); a == nil {
		return
	}
	_, _ = database.DB.Exec("DELETE FROM apikeys WHERE id=?", formInt64(r, "id"))
	http.Redirect(w, r, "/admin/apikeys", http.StatusSeeOther)
}

// ---------- 关于与更新 ----------

// AdminAbout 关于页面
func AdminAbout(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, ""); a == nil {
		return
	}
	Render(w, r, "admin_layout.html", "pg_admin_about", nil)
}

// AdminUpdate 检查云端最新版本
func AdminUpdate(w http.ResponseWriter, r *http.Request) {
	a := requireSuper(w, r, models.PermSetting)
	if a == nil {
		return
	}
	url := models.GetSetting("update_url")
	result := map[string]any{"current": config.Version, "url": url}
	if url != "" && util.SecureRemoteURL(url) != nil {
		result["error"] = "更新接口地址不安全（必须为 HTTPS）"
	} else if url != "" {
		client := &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("重定向次数过多")
				}
				return util.SecureRemoteURL(req.URL.String())
			},
		}
		if resp, err := client.Get(url); err == nil {
			var info struct {
				Version  string `json:"version"`
				Notes    string `json:"notes"`
				Download string `json:"download"`
				SHA256   string `json:"sha256"`
			}
			if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&info) == nil {
				result["latest"] = info.Version
				result["notes"] = info.Notes
				result["download"] = info.Download
				result["sha256"] = info.SHA256
				result["upToDate"] = info.Version == "" || compareVersions(info.Version, config.Version) <= 0
			}
			resp.Body.Close()
		} else {
			result["error"] = "无法连接更新服务器"
		}
	} else {
		result["error"] = "未配置更新接口地址"
	}
	Render(w, r, "admin_layout.html", "pg_admin_update", map[string]any{
		"result":        result,
		"platform":      runtime.GOOS + "/" + runtime.GOARCH,
		"canSelfUpdate": runtime.GOOS == "linux" && runtime.GOARCH == "amd64",
	})
}
