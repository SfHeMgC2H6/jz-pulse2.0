// 用户个性化设置：主题 / 每行帖子数 / 字体大小，服务端持久化。
package handlers

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"clearlove/internal/models"
)

// APIPrefsGet 读取当前登录用户的设置；未登录返回默认值。
func APIPrefsGet(w http.ResponseWriter, r *http.Request) {
	u := CurrentUser(r)
	p := models.DefaultPrefs()
	saved := false
	if u != nil {
		p = models.GetPrefs(u.ID)
		saved = true
	}
	okJSON(w, map[string]any{"prefs": p, "saved": saved})
}

// APIPrefsSave 保存设置（需登录 + CSRF）。
func APIPrefsSave(w http.ResponseWriter, r *http.Request) {
	u := CurrentUser(r)
	if u == nil {
		fail(w, http.StatusUnauthorized, "请先登录后再保存个性化设置")
		return
	}
	// 以现有设置为基底，只覆盖本次提交的字段：
	// 避免旧客户端只提交主题/列数时把邮件通知开关误置为 0。
	p := models.GetPrefs(u.ID)
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var raw map[string]json.RawMessage
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&raw); err != nil {
			fail(w, http.StatusBadRequest, "参数格式错误")
			return
		}
		if v, ok := raw["theme"]; ok {
			_ = json.Unmarshal(v, &p.Theme)
		}
		if v, ok := raw["columns"]; ok {
			_ = json.Unmarshal(v, &p.Columns)
		}
		if v, ok := raw["font_scale"]; ok {
			_ = json.Unmarshal(v, &p.FontScale)
		}
		if v, ok := raw["email_new_post"]; ok {
			_ = json.Unmarshal(v, &p.EmailNewPost)
		}
		if v, ok := raw["email_comment"]; ok {
			_ = json.Unmarshal(v, &p.EmailComment)
		}
		if v, ok := raw["lang"]; ok {
			_ = json.Unmarshal(v, &p.Lang)
		}
	} else {
		_ = r.ParseForm()
		if r.Form.Has("theme") {
			p.Theme = r.FormValue("theme")
		}
		if r.Form.Has("columns") {
			p.Columns, _ = strconv.Atoi(r.FormValue("columns"))
		}
		if r.Form.Has("font_scale") {
			p.FontScale, _ = strconv.Atoi(r.FormValue("font_scale"))
		}
		if r.Form.Has("email_new_post") {
			p.EmailNewPost, _ = strconv.Atoi(r.FormValue("email_new_post"))
		}
		if r.Form.Has("email_comment") {
			p.EmailComment, _ = strconv.Atoi(r.FormValue("email_comment"))
		}
		if r.Form.Has("lang") {
			p.Lang = r.FormValue("lang")
		}
	}
	p = p.Normalize()
	if err := models.SavePrefs(u.ID, p); err != nil {
		fail(w, http.StatusInternalServerError, "保存失败，请稍后重试")
		return
	}
	okJSON(w, map[string]any{"prefs": p})
}
