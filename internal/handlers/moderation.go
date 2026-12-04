// 后台内容中枢：评论、聊天、必吃榜、封禁与商城管理。
package handlers

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"clearlove/internal/database"
	"clearlove/internal/models"
	"clearlove/internal/util"
)

// ---------- 评论管理 ----------

// AdminComments 评论管理列表。
func AdminComments(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermPosts); a == nil {
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	sqlText := `SELECT c.id,c.post_id,IFNULL(c.nickname,'匿名'),IFNULL(c.content,''),IFNULL(c.status,1),IFNULL(c.created_at,'')
	            FROM comments c`
	var args []any
	if q != "" {
		sqlText += " WHERE c.content LIKE ? ESCAPE '!' OR c.nickname LIKE ? ESCAPE '!'"
		like := "%" + escapeLike(q) + "%"
		args = append(args, like, like)
	}
	sqlText += " ORDER BY c.id DESC LIMIT 200"
	rows, err := database.DB.Query(sqlText, args...)
	if err != nil {
		http.Error(w, "查询失败", http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type row struct {
		ID, PostID int64
		Nickname   string
		Content    string
		Status     int64
		CreatedAt  string
	}
	var list []row
	for rows.Next() {
		var it row
		if rows.Scan(&it.ID, &it.PostID, &it.Nickname, &it.Content, &it.Status, &it.CreatedAt) == nil {
			list = append(list, it)
		}
	}
	Render(w, r, "admin_layout.html", "pg_admin_comments", map[string]any{"comments": list, "q": q})
}

// AdminCommentHandle 隐藏/删除评论。
func AdminCommentHandle(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermPosts); a == nil {
		return
	}
	id := formInt64(r, "id")
	if id <= 0 {
		http.Error(w, "评论 ID 无效", http.StatusBadRequest)
		return
	}
	var postID int64
	_ = database.DB.QueryRow("SELECT post_id FROM comments WHERE id=?", id).Scan(&postID)
	switch r.FormValue("action") {
	case "hide":
		_, _ = database.DB.Exec("UPDATE comments SET status=0 WHERE id=?", id)
	case "show":
		_, _ = database.DB.Exec("UPDATE comments SET status=1 WHERE id=?", id)
	case "delete":
		_, _ = database.DB.Exec("DELETE FROM comments WHERE id=?", id)
	}
	if postID > 0 {
		recountComments(postID)
	}
	auditLog(r, "comment_"+r.FormValue("action"), int64ToStr(id), "帖子 #"+int64ToStr(postID))
	http.Redirect(w, r, "/admin/comments", http.StatusSeeOther)
}

// ---------- 聊天管理 ----------

// AdminChat 聊天室消息管理。
func AdminChat(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermPosts); a == nil {
		return
	}
	rows, err := database.DB.Query(`
		SELECT m.id,IFNULL(u.username,'匿名'),IFNULL(m.content,''),IFNULL(m.image,''),IFNULL(m.status,1),IFNULL(m.created_at,'')
		FROM chat_messages m LEFT JOIN users u ON u.id=m.user_id ORDER BY m.id DESC LIMIT 200`)
	if err != nil {
		http.Error(w, "查询失败", http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type row struct {
		ID        int64
		Username  string
		Content   string
		Image     string
		Status    int64
		CreatedAt string
	}
	var list []row
	for rows.Next() {
		var it row
		if rows.Scan(&it.ID, &it.Username, &it.Content, &it.Image, &it.Status, &it.CreatedAt) == nil {
			list = append(list, it)
		}
	}
	Render(w, r, "admin_layout.html", "pg_admin_chat", map[string]any{"messages": list})
}

// AdminChatDelete 删除聊天消息（含图片）。
func AdminChatDelete(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermPosts); a == nil {
		return
	}
	id := formInt64(r, "id")
	if id <= 0 {
		http.Error(w, "消息 ID 无效", http.StatusBadRequest)
		return
	}
	var image string
	_ = database.DB.QueryRow("SELECT IFNULL(image,'') FROM chat_messages WHERE id=?", id).Scan(&image)
	if _, err := database.DB.Exec("DELETE FROM chat_messages WHERE id=?", id); err == nil && image != "" {
		util.RemoveUpload(image)
	}
	auditLog(r, "chat_delete", int64ToStr(id), "")
	http.Redirect(w, r, "/admin/chat", http.StatusSeeOther)
}

// ---------- 必吃榜管理 ----------

// AdminFood 必吃榜店铺管理。
func AdminFood(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermPosts); a == nil {
		return
	}
	rows, err := database.DB.Query(`
		SELECT f.id,IFNULL(u.username,'匿名'),IFNULL(f.shop_name,''),IFNULL(f.location,''),
		       IFNULL(f.status,1),IFNULL(f.image,''),IFNULL(f.created_at,'')
		FROM food_places f LEFT JOIN users u ON u.id=f.user_id ORDER BY f.id DESC LIMIT 200`)
	if err != nil {
		http.Error(w, "查询失败", http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type row struct {
		ID        int64
		Username  string
		Shop      string
		Location  string
		Status    int64
		Image     string
		CreatedAt string
	}
	var list []row
	for rows.Next() {
		var it row
		if rows.Scan(&it.ID, &it.Username, &it.Shop, &it.Location, &it.Status, &it.Image, &it.CreatedAt) == nil {
			list = append(list, it)
		}
	}
	Render(w, r, "admin_layout.html", "pg_admin_food", map[string]any{"places": list})
}

// AdminFoodHandle 隐藏/删除店铺。
func AdminFoodHandle(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermPosts); a == nil {
		return
	}
	id := formInt64(r, "id")
	if id <= 0 {
		http.Error(w, "店铺 ID 无效", http.StatusBadRequest)
		return
	}
	switch r.FormValue("action") {
	case "hide":
		_, _ = database.DB.Exec("UPDATE food_places SET status=0 WHERE id=?", id)
	case "show":
		_, _ = database.DB.Exec("UPDATE food_places SET status=1 WHERE id=?", id)
	case "delete":
		var image string
		_ = database.DB.QueryRow("SELECT IFNULL(image,'') FROM food_places WHERE id=?", id).Scan(&image)
		for _, t := range []string{"food_ratings", "food_reviews"} {
			_, _ = database.DB.Exec("DELETE FROM "+t+" WHERE place_id=?", id)
		}
		if _, err := database.DB.Exec("DELETE FROM food_places WHERE id=?", id); err == nil && image != "" {
			util.RemoveUpload(image)
		}
	}
	auditLog(r, "food_"+r.FormValue("action"), int64ToStr(id), "")
	http.Redirect(w, r, "/admin/food", http.StatusSeeOther)
}

// ---------- 封禁管理 ----------

// AdminBans 封禁列表。
func AdminBans(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermUsers); a == nil {
		return
	}
	rows, err := database.DB.Query(
		"SELECT id,IFNULL(btype,''),IFNULL(bvalue,''),IFNULL(expires_at,''),IFNULL(created_at,'') FROM bans ORDER BY id DESC LIMIT 500")
	if err != nil {
		http.Error(w, "查询失败", http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	now := models.Now()
	type row struct {
		ID        int64
		Type      string
		Value     string
		ExpiresAt string
		CreatedAt string
		Expired   bool
	}
	var list []row
	for rows.Next() {
		var it row
		if rows.Scan(&it.ID, &it.Type, &it.Value, &it.ExpiresAt, &it.CreatedAt) == nil {
			it.Expired = it.ExpiresAt != "" && it.ExpiresAt < now
			list = append(list, it)
		}
	}
	Render(w, r, "admin_layout.html", "pg_admin_bans", map[string]any{"bans": list, "now": now})
}

// AdminBanAdd 新增封禁（小时为空表示永久）。
func AdminBanAdd(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermUsers); a == nil {
		return
	}
	btype := r.FormValue("btype")
	if btype != "ip" && btype != "fingerprint" {
		http.Error(w, "封禁类型无效", http.StatusBadRequest)
		return
	}
	value := strings.TrimSpace(r.FormValue("value"))
	if value == "" || len(value) > 128 {
		http.Error(w, "封禁值无效", http.StatusBadRequest)
		return
	}
	hours, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("hours")))
	expires := ""
	if hours > 0 {
		if hours > 24*365*10 {
			hours = 24 * 365 * 10
		}
		expires = time.Now().Add(time.Duration(hours) * time.Hour).UTC().Format(time.RFC3339)
	}
	_, _ = database.DB.Exec(
		"INSERT INTO bans(btype,bvalue,expires_at,created_at) SELECT ?,?,?,? WHERE NOT EXISTS (SELECT 1 FROM bans WHERE btype=? AND bvalue=?)",
		btype, value, expires, models.Now(), btype, value)
	auditLog(r, "ban_add", btype+":"+value, expires)
	http.Redirect(w, r, "/admin/bans", http.StatusSeeOther)
}

// AdminBanDelete 解除封禁。
func AdminBanDelete(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermUsers); a == nil {
		return
	}
	id := formInt64(r, "id")
	if id <= 0 {
		http.Error(w, "封禁 ID 无效", http.StatusBadRequest)
		return
	}
	_, _ = database.DB.Exec("DELETE FROM bans WHERE id=?", id)
	auditLog(r, "ban_delete", int64ToStr(id), "")
	http.Redirect(w, r, "/admin/bans", http.StatusSeeOther)
}

// AdminUserSchool 设置/认证用户学校。
func AdminUserSchool(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermUsers); a == nil {
		return
	}
	id := formInt64(r, "id")
	if id <= 0 || models.GetUserByID(id) == nil {
		http.Error(w, "用户不存在", http.StatusNotFound)
		return
	}
	school := util.StripHTML(r.FormValue("school"))
	if len([]rune(school)) > 40 {
		school = string([]rune(school)[:40])
	}
	verified := int64(0)
	if r.FormValue("verified") == "1" {
		verified = 1
	}
	_, _ = database.DB.Exec("UPDATE users SET school=?, school_verified=? WHERE id=?", school, verified, id)
	auditLog(r, "user_school", int64ToStr(id), school)
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

// ---------- 商城管理 ----------

// AdminShop 商城管理。
func AdminShop(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermSetting); a == nil {
		return
	}
	rows, err := database.DB.Query(
		"SELECT id,name,IFNULL(description,''),cost_tenths,IFNULL(badge,''),IFNULL(enabled,1),IFNULL(created_at,'') FROM shop_items ORDER BY id DESC")
	type item struct {
		ID        int64
		Name      string
		Desc      string
		Cost      int
		Badge     string
		Enabled   int64
		CreatedAt string
	}
	var items []item
	if err == nil {
		for rows.Next() {
			var it item
			if rows.Scan(&it.ID, &it.Name, &it.Desc, &it.Cost, &it.Badge, &it.Enabled, &it.CreatedAt) == nil {
				items = append(items, it)
			}
		}
		rows.Close()
	}
	Render(w, r, "admin_layout.html", "pg_admin_shop", map[string]any{"items": items})
}

// AdminShopCreate 新增商城物品。
func AdminShopCreate(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermSetting); a == nil {
		return
	}
	name := util.StripHTML(r.FormValue("name"))
	if name == "" || len([]rune(name)) > 30 {
		http.Error(w, "名称需为 1-30 字", http.StatusBadRequest)
		return
	}
	desc := util.StripHTML(r.FormValue("description"))
	badge := util.StripHTML(r.FormValue("badge"))
	if len([]rune(badge)) > 20 {
		badge = string([]rune(badge)[:20])
	}
	coins, err := strconv.ParseFloat(strings.TrimSpace(r.FormValue("cost")), 64)
	if err != nil || coins <= 0 || coins > 100000 {
		http.Error(w, "价格无效", http.StatusBadRequest)
		return
	}
	cost := int(coins*10 + 0.5)
	_, _ = database.DB.Exec(
		"INSERT INTO shop_items(name,description,cost_tenths,badge,enabled,created_at) VALUES(?,?,?,?,1,?)",
		name, desc, cost, badge, models.Now())
	auditLog(r, "shop_create", name, "")
	http.Redirect(w, r, "/admin/shop", http.StatusSeeOther)
}

// AdminShopDelete 删除商城物品。
func AdminShopDelete(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermSetting); a == nil {
		return
	}
	id := formInt64(r, "id")
	if id <= 0 {
		http.Error(w, "物品 ID 无效", http.StatusBadRequest)
		return
	}
	_, _ = database.DB.Exec("DELETE FROM shop_items WHERE id=?", id)
	auditLog(r, "shop_delete", int64ToStr(id), "")
	http.Redirect(w, r, "/admin/shop", http.StatusSeeOther)
}
