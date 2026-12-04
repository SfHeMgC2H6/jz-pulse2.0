// 账号密码：修改密码、忘记密码（邮件重置令牌）。
package handlers

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"strings"
	"time"

	"clearlove/internal/database"
	"clearlove/internal/mailer"
	"clearlove/internal/models"
	"clearlove/internal/util"
)

const (
	resetTokenTTL    = 30 * time.Minute
	resetTokenBytes  = 32
	minPasswordBytes = 6
	maxPasswordBytes = util.MaxPasswordBytes
)

// hashResetToken 只把重置令牌的 SHA-256 存入数据库，数据库泄露也无法直接重置密码。
func hashResetToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// passwordResetBaseURL 返回可写入重置邮件的站点地址。
// 只使用后台配置的 site_url，绝不采信请求 Host，避免 Host 头投毒把令牌发给攻击者。
func passwordResetBaseURL() string {
	raw := strings.TrimSpace(models.GetSetting("site_url"))
	if raw == "" || util.SecureRemoteURL(raw) != nil {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" ||
		u.Fragment != "" || strings.ContainsAny(raw, "\r\n") {
		return ""
	}
	return strings.TrimRight(raw, "/")
}

func validNewPassword(password, confirm string) string {
	if len(password) < minPasswordBytes {
		return "密码至少 6 位"
	}
	if len(password) > maxPasswordBytes {
		return "密码过长（最多 72 字节）"
	}
	if password != confirm {
		return "两次输入的密码不一致"
	}
	return ""
}

// ForgotPasswordPage 忘记密码页
func ForgotPasswordPage(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	Render(w, r, "layout.html", "pg_forgot_password", map[string]any{
		"sent":           r.URL.Query().Get("sent") == "1",
		"smtpConfigured": strings.TrimSpace(models.GetSetting("smtp_host")) != "",
		"siteConfigured": passwordResetBaseURL() != "",
	})
}

// ForgotPasswordSubmit 发送重置邮件；无论邮箱是否存在都返回相同的提示。
func ForgotPasswordSubmit(w http.ResponseWriter, r *http.Request) {
	ip := util.ClientIP(r)
	if !util.RateAllow("forgot:"+ip, 20, time.Hour) {
		http.Error(w, "操作过于频繁，请稍后再试", http.StatusTooManyRequests)
		return
	}
	email := strings.TrimSpace(r.FormValue("email"))
	if len(email) > 128 {
		email = ""
	}
	if email != "" && !util.RateAllow("forgotmail:"+strings.ToLower(email), 3, 10*time.Minute) {
		http.Redirect(w, r, "/forgot-password?sent=1", http.StatusSeeOther)
		return
	}
	base := passwordResetBaseURL()
	host := strings.TrimSpace(models.GetSetting("smtp_host"))
	// 不区分“邮箱不存在 / 未配置 / 发送失败”，防止邮箱枚举；失败只记服务端日志。
	if email != "" && host != "" && base != "" {
		var uid int64
		var status int
		if err := database.DB.QueryRow("SELECT id,status FROM users WHERE email=?", email).Scan(&uid, &status); err == nil {
			token := util.RandomHex(resetTokenBytes)
			now := time.Now().UTC()
			_, _ = database.DB.Exec("DELETE FROM password_resets WHERE expires < ? OR user_id=?",
				now.Format(time.RFC3339), uid)
			if _, err := database.DB.Exec(
				"INSERT INTO password_resets(user_id,email,token_hash,expires,used,created_at) VALUES(?,?,?,?,0,?)",
				uid, email, hashResetToken(token), now.Add(resetTokenTTL).Format(time.RFC3339), now.Format(time.RFC3339)); err != nil {
				util.Log("error", "创建密码重置令牌失败: %v", err)
			} else {
				link := base + "/reset-password?token=" + url.QueryEscape(token)
				body := "您正在重置 ClearLove 表白墙账号密码。\n\n请在 30 分钟内打开以下链接：" +
					link + "\n\n如非本人操作，请忽略本邮件。"
				// 异步发送，避免“邮箱存在时明显更慢”形成账号枚举侧信道。
				port, user, pass, from := models.GetSetting("smtp_port"),
					models.GetSetting("smtp_user"), models.GetSetting("smtp_pass"), models.GetSetting("smtp_from")
				go func() {
					if err := mailer.Send(host, port, user, pass, from, email,
						"重置您的站点密码", body); err != nil {
						util.Log("error", "密码重置邮件发送失败: %v", err)
					}
				}()
			}
		}
	} else if email != "" && (host == "" || base == "") {
		util.Log("warn", "忘记密码请求无法处理：SMTP 或 site_url 未配置")
	}
	http.Redirect(w, r, "/forgot-password?sent=1", http.StatusSeeOther)
}

// loadPasswordReset 校验令牌；过期或已使用返回 nil。
func loadPasswordReset(token string) (id, uid int64, email string, ok bool) {
	if len(token) < 32 || len(token) > 128 {
		return 0, 0, "", false
	}
	now := models.Now()
	err := database.DB.QueryRow(
		`SELECT pr.id,pr.user_id,IFNULL(pr.email,'') FROM password_resets pr
		 JOIN users u ON u.id=pr.user_id
		 WHERE pr.token_hash=? AND pr.used=0 AND pr.expires>? ORDER BY pr.id DESC LIMIT 1`,
		hashResetToken(token), now).Scan(&id, &uid, &email)
	if err != nil || uid <= 0 {
		return 0, 0, "", false
	}
	return id, uid, email, true
}

// ResetPasswordPage 重置密码页（校验令牌后展示表单）
func ResetPasswordPage(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	id, _, _, ok := loadPasswordReset(token)
	if !ok || id <= 0 {
		Render(w, r, "layout.html", "pg_reset_password", map[string]any{
			"token": token, "err": "重置链接无效或已过期，请重新申请。",
		})
		return
	}
	Render(w, r, "layout.html", "pg_reset_password", map[string]any{"token": token})
}

// ResetPasswordSubmit 使用一次性令牌设置新密码，并让该账号所有旧会话失效。
func ResetPasswordSubmit(w http.ResponseWriter, r *http.Request) {
	if !util.RateAllow("reset:"+util.ClientIP(r), 20, time.Hour) {
		http.Error(w, "操作过于频繁，请稍后再试", http.StatusTooManyRequests)
		return
	}
	token := strings.TrimSpace(r.FormValue("token"))
	password := r.FormValue("password")
	confirm := r.FormValue("confirm")
	if msg := validNewPassword(password, confirm); msg != "" {
		Render(w, r, "layout.html", "pg_reset_password", map[string]any{"token": token, "err": msg})
		return
	}
	id, uid, _, ok := loadPasswordReset(token)
	if !ok || id <= 0 {
		Render(w, r, "layout.html", "pg_reset_password", map[string]any{
			"token": token, "err": "重置链接无效或已过期，请重新申请。",
		})
		return
	}
	hash := util.HashPassword(password)
	if hash == "" {
		Render(w, r, "layout.html", "pg_reset_password", map[string]any{
			"token": token, "err": "密码处理失败，请更换密码后重试。",
		})
		return
	}
	tx, err := database.DB.Begin()
	if err != nil {
		http.Error(w, "重置失败，请稍后再试", http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()
	// 先原子占用令牌，确保并发提交时只有一个请求能重置。
	claim, err := tx.Exec("UPDATE password_resets SET used=1 WHERE id=? AND used=0", id)
	if err != nil {
		http.Error(w, "重置失败，请稍后再试", http.StatusInternalServerError)
		return
	}
	if n, _ := claim.RowsAffected(); n == 0 {
		Render(w, r, "layout.html", "pg_reset_password", map[string]any{
			"token": token, "err": "重置链接已被使用，请重新申请。",
		})
		return
	}
	upd, err := tx.Exec(
		"UPDATE users SET password=?, session_version=IFNULL(session_version,0)+1 WHERE id=?", hash, uid)
	if err != nil {
		http.Error(w, "重置失败，请稍后再试", http.StatusInternalServerError)
		return
	}
	if n, _ := upd.RowsAffected(); n == 0 {
		http.Error(w, "重置失败，请稍后再试", http.StatusInternalServerError)
		return
	}
	if _, err := tx.Exec("DELETE FROM password_resets WHERE user_id=?", uid); err != nil {
		http.Error(w, "重置失败，请稍后再试", http.StatusInternalServerError)
		return
	}
	if err := tx.Commit(); err != nil {
		http.Error(w, "重置失败，请稍后再试", http.StatusInternalServerError)
		return
	}
	clearSessionCookie(w, r, "clv_user")
	http.Redirect(w, r, "/login?reset=1", http.StatusSeeOther)
}

// ProfilePasswordSave 登录用户修改自己的密码。
func ProfilePasswordSave(w http.ResponseWriter, r *http.Request) {
	u := CurrentUser(r)
	if u == nil {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}
	if !util.RateAllow("pwchange:"+int64ToStr(u.ID), 10, time.Hour) {
		http.Redirect(w, r, "/u/"+int64ToStr(u.ID)+"?err="+url.QueryEscape("操作过于频繁，请稍后再试"), http.StatusSeeOther)
		return
	}
	current := r.FormValue("current_password")
	password := r.FormValue("password")
	confirm := r.FormValue("confirm")
	back := func(msg string) {
		http.Redirect(w, r, "/u/"+int64ToStr(u.ID)+"?err="+url.QueryEscape(msg), http.StatusSeeOther)
	}
	hash, ok := models.GetUserPassword(u.ID)
	if !ok || !util.CheckPassword(hash, current) {
		back("当前密码不正确")
		return
	}
	if msg := validNewPassword(password, confirm); msg != "" {
		back(msg)
		return
	}
	newHash := util.HashPassword(password)
	if newHash == "" {
		back("密码处理失败，请更换密码后重试")
		return
	}
	if _, err := database.DB.Exec("UPDATE users SET password=? WHERE id=?", newHash, u.ID); err != nil {
		back("保存失败，请稍后再试")
		return
	}
	// 改密后作废所有未使用的重置令牌，避免旧邮件里的链接仍然有效。
	_, _ = database.DB.Exec("DELETE FROM password_resets WHERE user_id=?", u.ID)
	ver, err := models.BumpUserSessionVersion(u.ID)
	if err != nil {
		clearSessionCookie(w, r, "clv_user")
		http.Redirect(w, r, "/login?err="+url.QueryEscape("密码已修改，请重新登录"), http.StatusSeeOther)
		return
	}
	setSessionCookie(w, r, "clv_user", u.ID, util.SessionRoleUser, ver, 30*24*time.Hour)
	rotateCSRFCookie(w, r)
	http.Redirect(w, r, "/u/"+int64ToStr(u.ID)+"?pw=1", http.StatusSeeOther)
}

// AdminPasswordPage 管理员修改密码页
func AdminPasswordPage(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, ""); a == nil {
		return
	}
	Render(w, r, "admin_layout.html", "pg_admin_password", map[string]any{
		"ok":  r.URL.Query().Get("ok") == "1",
		"err": r.URL.Query().Get("err"),
	})
}

// AdminPasswordSave 管理员修改自己的密码。
func AdminPasswordSave(w http.ResponseWriter, r *http.Request) {
	a := requireAdmin(w, r, "")
	if a == nil {
		return
	}
	if !util.RateAllow("adminpw:"+int64ToStr(a.ID), 10, time.Hour) {
		http.Error(w, "操作过于频繁，请稍后再试", http.StatusTooManyRequests)
		return
	}
	current := r.FormValue("current_password")
	password := r.FormValue("password")
	confirm := r.FormValue("confirm")
	renderErr := func(msg string, code int) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(code)
		Render(w, r, "admin_layout.html", "pg_admin_password", map[string]any{"err": msg})
	}
	hash, ok := models.GetAdminPassword(a.ID)
	if !ok || !util.CheckPassword(hash, current) {
		renderErr("当前密码不正确", http.StatusBadRequest)
		return
	}
	if msg := validNewPassword(password, confirm); msg != "" {
		renderErr(msg, http.StatusBadRequest)
		return
	}
	newHash := util.HashPassword(password)
	if newHash == "" {
		renderErr("密码处理失败，请更换密码后重试", http.StatusInternalServerError)
		return
	}
	if _, err := database.DB.Exec("UPDATE admins SET password=? WHERE id=?", newHash, a.ID); err != nil {
		renderErr("保存失败，请稍后再试", http.StatusInternalServerError)
		return
	}
	ver, err := models.BumpAdminSessionVersion(a.ID)
	if err != nil {
		clearSessionCookie(w, r, "clv_admin")
		http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
		return
	}
	setSessionCookie(w, r, "clv_admin", a.ID, util.SessionRoleAdmin, ver, 12*time.Hour)
	rotateCSRFCookie(w, r)
	http.Redirect(w, r, "/admin/password?ok=1", http.StatusSeeOther)
}
