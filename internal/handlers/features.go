// 社区增强功能：关注、收藏、热榜、搜索、树洞、私信、学校榜、任务、徽章与商城。
package handlers

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"clearlove/internal/database"
	"clearlove/internal/models"
	"clearlove/internal/plugin"
	"clearlove/internal/util"
)

// ---------- 关注 / 收藏 ----------

func followerCount(uid int64) int64 {
	return models.QueryInt("SELECT COUNT(1) FROM follows WHERE target_id=?", uid)
}

func followingCount(uid int64) int64 {
	return models.QueryInt("SELECT COUNT(1) FROM follows WHERE user_id=?", uid)
}

func isFollowing(uid, target int64) bool {
	if uid <= 0 || target <= 0 {
		return false
	}
	return models.QueryInt("SELECT COUNT(1) FROM follows WHERE user_id=? AND target_id=?", uid, target) > 0
}

func favoriteCount(postID int64) int64 {
	return models.QueryInt("SELECT COUNT(1) FROM favorites WHERE post_id=?", postID)
}

func isFavorited(uid, postID int64) bool {
	if uid <= 0 || postID <= 0 {
		return false
	}
	return models.QueryInt("SELECT COUNT(1) FROM favorites WHERE user_id=? AND post_id=?", uid, postID) > 0
}

// APIToggleFollow 关注/取关作者。
func APIToggleFollow(w http.ResponseWriter, r *http.Request) {
	u := CurrentUser(r)
	if u == nil {
		fail(w, http.StatusUnauthorized, "请先登录")
		return
	}
	target := pathInt64(r, "id")
	if target <= 0 || target == u.ID {
		fail(w, http.StatusBadRequest, "不能关注自己")
		return
	}
	if models.GetUserByID(target) == nil {
		fail(w, http.StatusNotFound, "用户不存在")
		return
	}
	if !util.RateAllow("follow:"+int64ToStr(u.ID), 30, time.Minute) {
		fail(w, http.StatusTooManyRequests, "操作过于频繁")
		return
	}
	following := !isFollowing(u.ID, target)
	if following {
		_, _ = database.DB.Exec(
			"INSERT INTO follows(user_id,target_id,created_at) SELECT ?,?,? WHERE NOT EXISTS (SELECT 1 FROM follows WHERE user_id=? AND target_id=?)",
			u.ID, target, models.Now(), u.ID, target)
	} else {
		_, _ = database.DB.Exec("DELETE FROM follows WHERE user_id=? AND target_id=?", u.ID, target)
	}
	okJSON(w, map[string]any{"following": following, "followers": followerCount(target)})
}

// APIToggleFavorite 收藏/取消收藏帖子。
func APIToggleFavorite(w http.ResponseWriter, r *http.Request) {
	u := CurrentUser(r)
	if u == nil {
		fail(w, http.StatusUnauthorized, "请先登录")
		return
	}
	postID := pathInt64(r, "id")
	if postID <= 0 || !isVisible(postID) {
		fail(w, http.StatusNotFound, "帖子不存在或不可见")
		return
	}
	if !util.RateAllow("fav:"+int64ToStr(u.ID), 60, time.Minute) {
		fail(w, http.StatusTooManyRequests, "操作过于频繁")
		return
	}
	favorited := !isFavorited(u.ID, postID)
	if favorited {
		_, _ = database.DB.Exec(
			"INSERT INTO favorites(user_id,post_id,created_at) SELECT ?,?,? WHERE NOT EXISTS (SELECT 1 FROM favorites WHERE user_id=? AND post_id=?)",
			u.ID, postID, models.Now(), u.ID, postID)
	} else {
		_, _ = database.DB.Exec("DELETE FROM favorites WHERE user_id=? AND post_id=?", u.ID, postID)
	}
	okJSON(w, map[string]any{"favorited": favorited, "favorites": favoriteCount(postID)})
}

// MyFavoritesPage 我的收藏。
func MyFavoritesPage(w http.ResponseWriter, r *http.Request) {
	u := CurrentUser(r)
	if u == nil {
		http.Redirect(w, r, "/login?next=/favorites", http.StatusFound)
		return
	}
	rows, err := database.DB.Query(
		"SELECT post_id FROM favorites WHERE user_id=? ORDER BY id DESC LIMIT 100", u.ID)
	var ids []int64
	if err == nil {
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil {
				ids = append(ids, id)
			}
		}
		rows.Close()
	}
	cards := filterVisibleCards(cardsByIDs(ids))
	Render(w, r, "layout.html", "pg_favorites", map[string]any{"posts": cards})
}

// ---------- 热榜 / 搜索 ----------

// hotCache 缓存热榜 ID 列表：排序表达式无法走索引，每次请求都全表排序
// 会被匿名请求放大成数据库 CPU DoS。60 秒内复用同一份前 50 名。
var hotCache struct {
	sync.Mutex
	ids []int64
	exp time.Time
}

// hotIDs 返回热榜前 limit 个帖子 ID（带 60 秒进程内缓存）。
func hotIDs(limit int) []int64 {
	hotCache.Lock()
	defer hotCache.Unlock()
	if hotCache.ids == nil || time.Now().After(hotCache.exp) {
		recent := time.Now().Add(-7 * 24 * time.Hour).UTC().Format(time.RFC3339)
		rows, err := database.DB.Query(`
			SELECT id FROM posts
			WHERE status=1
			ORDER BY (IFNULL(like_count,0)*3 + IFNULL(comment_count,0)*2 + IFNULL(coin_count,0)*5
			          + CASE WHEN created_at>=? THEN 10 ELSE 0 END) DESC, id DESC
			LIMIT 50`, recent)
		if err == nil {
			ids := make([]int64, 0, 50)
			for rows.Next() {
				var id int64
				if rows.Scan(&id) == nil {
					ids = append(ids, id)
				}
			}
			rows.Close()
			hotCache.ids = ids
		} else if hotCache.ids == nil {
			hotCache.ids = []int64{}
		}
		hotCache.exp = time.Now().Add(time.Minute)
	}
	if limit > len(hotCache.ids) {
		limit = len(hotCache.ids)
	}
	return append([]int64(nil), hotCache.ids[:limit]...)
}

// hotCards 按互动热度排序（近 7 天新帖加权）。
func hotCards(limit int) []Card {
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	return cardsByIDs(hotIDs(limit))
}

// escapeLike 使用 '!' 作为 LIKE 转义符：MySQL 的字符串字面量会把反斜杠
// 当作转义符（ESCAPE '\' 甚至会语法错误），'!' 在 SQLite/MySQL 行为一致。
func escapeLike(s string) string {
	s = strings.ReplaceAll(s, "!", "!!")
	s = strings.ReplaceAll(s, "%", "!%")
	s = strings.ReplaceAll(s, "_", "!_")
	return s
}

// searchPostIDs 按内容/昵称/话题搜索帖子 ID。
func searchPostIDs(q string, limit int) ([]int64, int64) {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil, 0
	}
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	like := "%" + escapeLike(q) + "%"
	var total int64
	_ = database.DB.QueryRow(`
		SELECT COUNT(1) FROM posts p LEFT JOIN topics t ON t.id=p.topic_id
		WHERE p.status=1 AND (p.content LIKE ? ESCAPE '!' OR p.nickname LIKE ? ESCAPE '!' OR t.name LIKE ? ESCAPE '!')`,
		like, like, like).Scan(&total)
	rows, err := database.DB.Query(`
		SELECT p.id FROM posts p LEFT JOIN topics t ON t.id=p.topic_id
		WHERE p.status=1 AND (p.content LIKE ? ESCAPE '!' OR p.nickname LIKE ? ESCAPE '!' OR t.name LIKE ? ESCAPE '!')
		ORDER BY p.id DESC LIMIT ?`, like, like, like, limit)
	if err != nil {
		return nil, total
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	return ids, total
}

// SearchPage 搜索结果页（服务端渲染，便于无 JS 使用）。
func SearchPage(w http.ResponseWriter, r *http.Request) {
	if !util.RateAllow("searchpage:"+util.ClientIP(r), 30, time.Minute) {
		http.Error(w, "搜索过于频繁，请稍后再试", http.StatusTooManyRequests)
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	ids, total := searchPostIDs(q, 20)
	type result struct {
		ID        int64
		Nickname  string
		Content   string
		Topic     string
		CreatedAt string
	}
	results := make([]result, 0, len(ids))
	if len(ids) > 0 {
		ph, args := buildIN(ids)
		rows, err := database.DB.Query(`SELECT p.id,IFNULL(p.nickname,'匿名'),IFNULL(p.content,''),
			IFNULL(t.name,''),IFNULL(p.created_at,'')
			FROM posts p LEFT JOIN topics t ON t.id=p.topic_id
			WHERE p.status=1 AND p.id IN (`+ph+`)`, args...)
		if err == nil {
			byID := map[int64]result{}
			for rows.Next() {
				// 插件 filter.post.visible 同样作用于服务端搜索页。
				var it result
				if rows.Scan(&it.ID, &it.Nickname, &it.Content, &it.Topic, &it.CreatedAt) == nil {
					byID[it.ID] = it
				}
			}
			rows.Close()
			for _, id := range ids {
				it, ok := byID[id]
				if !ok {
					continue
				}
				if plugin.HasApps() &&
					!plugin.ApplyFilterBool("filter.post.visible", true, map[string]any{"post_id": id}) {
					continue
				}
				content := []rune(it.Content)
				if len(content) > 160 {
					content = append(content[:160], '…')
				}
				it.Content = string(content)
				results = append(results, it)
			}
		}
	}
	Render(w, r, "layout.html", "pg_search", map[string]any{
		"q": q, "results": results, "total": total,
	})
}

// APISearch 搜索接口（JSON）。
func APISearch(w http.ResponseWriter, r *http.Request) {
	if !util.RateAllow("search:"+util.ClientIP(r), 60, time.Minute) {
		fail(w, http.StatusTooManyRequests, "搜索过于频繁，请稍后再试")
		return
	}
	ids, total := searchPostIDs(r.URL.Query().Get("q"), 20)
	okJSON(w, map[string]any{"posts": filterVisibleCards(cardsByIDs(ids)), "total": total})
}

// TreeHolePage 树洞频道（复用首页瀑布流，限定话题）。
func TreeHolePage(w http.ResponseWriter, r *http.Request) {
	ensureTopic("树洞")
	Render(w, r, "layout.html", "pg_index", map[string]any{
		"topics": listTopics(), "topic": "树洞", "treehole": true,
	})
}

// TopicPage 话题/节日专题页（可分享的独立 URL）。
func TopicPage(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PathValue("name"))
	if name == "" {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	Render(w, r, "layout.html", "pg_index", map[string]any{
		"topics": listTopics(), "topic": name,
	})
}

// HotPage 热榜页（复用首页瀑布流，前端按 sort=hot 拉取）。
func HotPage(w http.ResponseWriter, r *http.Request) {
	Render(w, r, "layout.html", "pg_index", map[string]any{
		"topics": listTopics(), "topic": r.URL.Query().Get("topic"), "sort": "hot",
	})
}

// ---------- 私信 ----------

// convItem 会话列表项
type convItem struct {
	PeerID    int64
	PeerName  string
	Avatar    string
	Excerpt   string
	Unread    int64
	UpdatedAt string
}

func unreadMessageCount(uid int64) int64 {
	if uid <= 0 {
		return 0
	}
	return models.QueryInt("SELECT COUNT(1) FROM messages WHERE to_user_id=? AND IFNULL(read_at,'')=''", uid)
}

// MessagesPage 私信会话列表。
func MessagesPage(w http.ResponseWriter, r *http.Request) {
	u := CurrentUser(r)
	if u == nil {
		http.Redirect(w, r, "/login?next=/messages", http.StatusFound)
		return
	}
	rows, err := database.DB.Query(
		`SELECT id,from_user_id,to_user_id,IFNULL(content,''),IFNULL(read_at,''),IFNULL(created_at,'')
		 FROM messages WHERE from_user_id=? OR to_user_id=? ORDER BY id DESC LIMIT 500`, u.ID, u.ID)
	if err != nil {
		http.Error(w, "读取私信失败", http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	byPeer := map[int64]*convItem{}
	var order []int64
	for rows.Next() {
		var id, from, to int64
		var content, readAt, createdAt string
		if rows.Scan(&id, &from, &to, &content, &readAt, &createdAt) != nil {
			continue
		}
		peer := to
		if from != u.ID {
			peer = from
		}
		if _, ok := byPeer[peer]; !ok {
			byPeer[peer] = &convItem{PeerID: peer, Excerpt: content, UpdatedAt: createdAt}
			order = append(order, peer)
		}
		if to == u.ID && readAt == "" {
			byPeer[peer].Unread++
		}
	}
	// 批量查会话对方资料，避免每个会话一次用户查询。
	peers := map[int64][2]string{}
	if len(order) > 0 {
		ph, args := buildIN(order)
		if urows, err := database.DB.Query(
			"SELECT id,IFNULL(username,''),IFNULL(avatar,'') FROM users WHERE id IN ("+ph+")", args...); err == nil {
			for urows.Next() {
				var id int64
				var name, avatar string
				if urows.Scan(&id, &name, &avatar) == nil {
					peers[id] = [2]string{name, avatar}
				}
			}
			urows.Close()
		}
	}
	var convs []convItem
	for _, peer := range order {
		it := byPeer[peer]
		if p, ok := peers[peer]; ok {
			it.PeerName, it.Avatar = p[0], p[1]
		} else {
			it.PeerName = "已注销用户"
		}
		convs = append(convs, *it)
	}
	Render(w, r, "layout.html", "pg_messages", map[string]any{
		"conversations": convs, "unread": unreadMessageCount(u.ID),
	})
}

// MessageThreadPage 与某个用户的私信会话。
func MessageThreadPage(w http.ResponseWriter, r *http.Request) {
	u := CurrentUser(r)
	if u == nil {
		http.Redirect(w, r, "/login?next=/messages", http.StatusFound)
		return
	}
	peerID := pathInt64(r, "id")
	peer := models.GetUserByID(peerID)
	if peer == nil || peerID == u.ID {
		http.NotFound(w, r)
		return
	}
	_, _ = database.DB.Exec(
		"UPDATE messages SET read_at=? WHERE to_user_id=? AND from_user_id=? AND IFNULL(read_at,'')=''",
		models.Now(), u.ID, peerID)
	rows, err := database.DB.Query(
		`SELECT id,from_user_id,IFNULL(content,''),IFNULL(created_at,'') FROM messages
		 WHERE (from_user_id=? AND to_user_id=?) OR (from_user_id=? AND to_user_id=?)
		 ORDER BY id DESC LIMIT 200`, u.ID, peerID, peerID, u.ID)
	if err != nil {
		http.Error(w, "读取私信失败", http.StatusInternalServerError)
		return
	}
	type msg struct {
		ID      int64
		Mine    bool
		Content string
		At      string
	}
	var msgs []msg
	for rows.Next() {
		var id, from int64
		var content, at string
		if rows.Scan(&id, &from, &content, &at) == nil {
			msgs = append(msgs, msg{ID: id, Mine: from == u.ID, Content: content, At: at})
		}
	}
	rows.Close()
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
	Render(w, r, "layout.html", "pg_message_thread", map[string]any{
		"peer": peer, "messages": msgs,
	})
}

// MessageSend 发送私信。
func MessageSend(w http.ResponseWriter, r *http.Request) {
	u := CurrentUser(r)
	if u == nil {
		http.Redirect(w, r, "/login?next=/messages", http.StatusFound)
		return
	}
	peerID := pathInt64(r, "id")
	peer := models.GetUserByID(peerID)
	if peer == nil || peerID == u.ID {
		http.NotFound(w, r)
		return
	}
	if !util.RateAllow("msg:"+int64ToStr(u.ID), 30, time.Minute) {
		http.Error(w, "发送过于频繁，请稍后再试", http.StatusTooManyRequests)
		return
	}
	content := util.StripHTML(r.FormValue("content"))
	if content == "" || len([]rune(content)) > 1000 {
		http.Redirect(w, r, fmt.Sprintf("/messages/%d?err=%s", peerID, "私信需为 1-1000 字"), http.StatusSeeOther)
		return
	}
	if _, err := database.DB.Exec(
		"INSERT INTO messages(from_user_id,to_user_id,content,created_at) VALUES(?,?,?,?)",
		u.ID, peerID, content, models.Now()); err != nil {
		http.Error(w, "发送失败，请稍后重试", http.StatusInternalServerError)
		return
	}
	addMessageEvent(u.ID, peerID, u.Username, content)
	http.Redirect(w, r, "/messages/"+int64ToStr(peerID), http.StatusSeeOther)
}

// ---------- 学校认证 / 校际榜 ----------

// ProfileSchoolSave 用户填写学校（需管理员认证后展示认证标识）。
func ProfileSchoolSave(w http.ResponseWriter, r *http.Request) {
	u := CurrentUser(r)
	if u == nil {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}
	school := util.StripHTML(r.FormValue("school"))
	if len([]rune(school)) > 40 {
		school = string([]rune(school)[:40])
	}
	if !util.RateAllow("school:"+int64ToStr(u.ID), 5, time.Hour) {
		http.Redirect(w, r, "/u/"+int64ToStr(u.ID)+"?err="+urlQueryEscape("操作过于频繁"), http.StatusSeeOther)
		return
	}
	_, _ = database.DB.Exec("UPDATE users SET school=?, school_verified=0 WHERE id=?", school, u.ID)
	http.Redirect(w, r, "/u/"+int64ToStr(u.ID), http.StatusSeeOther)
}

// SchoolsPage 校际榜：按学校统计用户与帖子。
type schoolRow struct {
	Name     string
	Users    int64
	Verified int64
	Posts    int64
}

// schoolCache 校际榜聚合较重，公开页面按 60 秒缓存结果集（不含用户个性化数据）。
var schoolCache struct {
	sync.Mutex
	list []schoolRow
	exp  time.Time
}

func computeSchools() []schoolRow {
	byName := map[string]*schoolRow{}
	order := []string{}
	get := func(name string) *schoolRow {
		if s, ok := byName[name]; ok {
			return s
		}
		s := &schoolRow{Name: name}
		byName[name] = s
		order = append(order, name)
		return s
	}
	if rows, err := database.DB.Query(
		`SELECT IFNULL(school,''), COUNT(1),
		        SUM(CASE WHEN IFNULL(school_verified,0)=1 THEN 1 ELSE 0 END)
		 FROM users WHERE IFNULL(school,'')<>'' GROUP BY school`); err == nil {
		for rows.Next() {
			var name string
			var users, verified int64
			if rows.Scan(&name, &users, &verified) == nil {
				s := get(name)
				s.Users, s.Verified = users, verified
			}
		}
		rows.Close()
	}
	// 帖数单独聚合，避免 users × posts 交叉连接造成的行放大。
	if rows, err := database.DB.Query(
		`SELECT IFNULL(u.school,''), COUNT(1)
		 FROM posts p JOIN users u ON u.id=p.user_id
		 WHERE p.status=1 AND IFNULL(u.school,'')<>''
		 GROUP BY u.school`); err == nil {
		for rows.Next() {
			var name string
			var posts int64
			if rows.Scan(&name, &posts) == nil {
				get(name).Posts = posts
			}
		}
		rows.Close()
	}
	list := make([]schoolRow, 0, len(order))
	for _, name := range order {
		list = append(list, *byName[name])
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Posts != list[j].Posts {
			return list[i].Posts > list[j].Posts
		}
		return list[i].Users > list[j].Users
	})
	if len(list) > 100 {
		list = list[:100]
	}
	return list
}

func SchoolsPage(w http.ResponseWriter, r *http.Request) {
	if !util.RateAllow("schools:"+util.ClientIP(r), 60, time.Minute) {
		http.Error(w, "请求过于频繁，请稍后再试", http.StatusTooManyRequests)
		return
	}
	schoolCache.Lock()
	if schoolCache.list == nil || time.Now().After(schoolCache.exp) {
		schoolCache.list = computeSchools()
		schoolCache.exp = time.Now().Add(time.Minute)
	}
	list := schoolCache.list
	schoolCache.Unlock()
	Render(w, r, "layout.html", "pg_schools", map[string]any{"schools": list})
}

// ---------- 任务中心 / 徽章 / 商城 ----------

// TaskItem 任务中心条目
type TaskItem struct {
	Name   string
	Desc   string
	Done   bool
	Reward string
	Link   string
}

// TasksPage 每日任务中心（复用现有经验/硬币奖励）。
func TasksPage(w http.ResponseWriter, r *http.Request) {
	u := CurrentUser(r)
	if u == nil {
		http.Redirect(w, r, "/login?next=/tasks", http.StatusFound)
		return
	}
	today := models.Today()
	startLocal := time.Now()
	start := time.Date(startLocal.Year(), startLocal.Month(), startLocal.Day(), 0, 0, 0, 0, startLocal.Location()).UTC().Format(time.RFC3339)
	var loginDay, postDay, likeDay string
	var likeCount int
	_ = database.DB.QueryRow(
		"SELECT IFNULL(exp_login_day,''),IFNULL(exp_post_day,''),IFNULL(exp_like_day,''),IFNULL(exp_like_count,0) FROM users WHERE id=?", u.ID).
		Scan(&loginDay, &postDay, &likeDay, &likeCount)
	todayPosts := models.QueryInt("SELECT COUNT(1) FROM posts WHERE user_id=? AND created_at>=?", u.ID, start)
	todayComments := models.QueryInt("SELECT COUNT(1) FROM comments WHERE user_id=? AND created_at>=?", u.ID, start)
	tasks := []TaskItem{
		{Name: "每日登录", Desc: "今天登录站点即可获得经验", Done: loginDay == today, Reward: "+5 经验", Link: "/"},
		{Name: "发布一条帖子", Desc: "分享今天的心情或故事", Done: postDay == today, Reward: "+10 经验", Link: "/compose"},
		{Name: "给喜欢的帖子点赞", Desc: "点赞 3 条帖子", Done: likeDay == today && likeCount >= 3, Reward: "+3 经验", Link: "/hot"},
		{Name: "参与评论", Desc: "在任意帖子下留下评论", Done: todayComments > 0, Reward: "+5 经验", Link: "/hot"},
	}
	Render(w, r, "layout.html", "pg_tasks", map[string]any{
		"tasks": tasks, "todayPosts": todayPosts, "todayComments": todayComments,
	})
}

// DisplayUserBadges 计算用户徽章墙（等级/认证/活跃/人气 + 商城徽章）。
func DisplayUserBadges(u *models.User) []string {
	if u == nil {
		return nil
	}
	var built []string
	lv := models.LevelForExp(u.Exp)
	if lv.Num > 1 {
		built = append(built, fmt.Sprintf("Lv%d", lv.Num))
	}
	if u.SchoolVerified == 1 {
		built = append(built, "校园认证")
	}
	posts := models.QueryInt("SELECT COUNT(1) FROM posts WHERE user_id=? AND status=1", u.ID)
	if posts >= 10 {
		built = append(built, "活跃创作者")
	}
	likes := models.QueryInt("SELECT IFNULL(SUM(like_count),0) FROM posts WHERE user_id=? AND status=1", u.ID)
	if likes >= 100 {
		built = append(built, "人气作者")
	}
	return models.MergeBadges(built, models.ParseBadges(u.BadgesRaw))
}

// ShopPage 硬币商城。
func ShopPage(w http.ResponseWriter, r *http.Request) {
	u := CurrentUser(r)
	if u == nil {
		http.Redirect(w, r, "/login?next=/shop", http.StatusFound)
		return
	}
	// 购买状态放进主查询，绝不能在 rows.Next() 循环内再查数据库：
	// SQLite 只有 4 条连接，循环内查询会耗尽连接池并造成全站死锁。
	rows, err := database.DB.Query(
		`SELECT s.id,s.name,IFNULL(s.description,''),s.cost_tenths,IFNULL(s.badge,''),
		        (SELECT COUNT(1) FROM shop_purchases p WHERE p.user_id=? AND p.item_id=s.id)
		 FROM shop_items s WHERE s.enabled=1 ORDER BY s.cost_tenths, s.id`, u.ID)
	type item struct {
		ID    int64
		Name  string
		Desc  string
		Cost  int
		Badge string
		Owned bool
	}
	var items []item
	if err == nil {
		for rows.Next() {
			var it item
			var owned int64
			if rows.Scan(&it.ID, &it.Name, &it.Desc, &it.Cost, &it.Badge, &owned) == nil {
				it.Owned = owned > 0
				items = append(items, it)
			}
		}
		rows.Close()
	}
	Render(w, r, "layout.html", "pg_shop", map[string]any{
		"items": items, "balance": models.FormatCoins(u.CoinTenths), "badges": DisplayUserBadges(u),
		"msg": r.URL.Query().Get("msg"),
	})
}

// ShopBuy 购买商城物品（扣除硬币并写入徽章）。
func ShopBuy(w http.ResponseWriter, r *http.Request) {
	u := CurrentUser(r)
	if u == nil {
		http.Redirect(w, r, "/login?next=/shop", http.StatusFound)
		return
	}
	id := formInt64(r, "id")
	if id <= 0 {
		http.Error(w, "物品不存在", http.StatusNotFound)
		return
	}
	var name, badge string
	var cost int
	if err := database.DB.QueryRow(
		"SELECT name,IFNULL(badge,''),cost_tenths FROM shop_items WHERE id=? AND enabled=1", id).
		Scan(&name, &badge, &cost); err != nil || cost <= 0 {
		http.Error(w, "物品不存在或已下架", http.StatusNotFound)
		return
	}
	if models.QueryInt("SELECT COUNT(1) FROM shop_purchases WHERE user_id=? AND item_id=?", u.ID, id) > 0 {
		http.Redirect(w, r, "/shop?msg="+urlQueryEscape("你已经拥有该物品"), http.StatusSeeOther)
		return
	}
	tx, err := database.DB.Begin()
	if err != nil {
		http.Error(w, "购买失败", http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()
	// 先原子占用购买记录再扣款：唯一索引 (user_id,item_id) 让并发请求只有
	// 一个能插入成功，失败方回滚且不会重复扣币。
	claim, err := tx.Exec(
		`INSERT INTO shop_purchases(user_id,item_id,cost_tenths,created_at)
		 SELECT ?,?,?,? WHERE NOT EXISTS (
		   SELECT 1 FROM shop_purchases WHERE user_id=? AND item_id=?)`,
		u.ID, id, cost, models.Now(), u.ID, id)
	if err != nil {
		http.Redirect(w, r, "/shop?msg="+urlQueryEscape("你已经拥有该物品"), http.StatusSeeOther)
		return
	}
	if n, _ := claim.RowsAffected(); n == 0 {
		http.Redirect(w, r, "/shop?msg="+urlQueryEscape("你已经拥有该物品"), http.StatusSeeOther)
		return
	}
	res, err := tx.Exec(
		"UPDATE users SET coin_tenths=coin_tenths-? WHERE id=? AND IFNULL(coin_tenths,0)>=?", cost, u.ID, cost)
	if err != nil {
		http.Error(w, "购买失败", http.StatusInternalServerError)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		http.Redirect(w, r, "/shop?msg="+urlQueryEscape("硬币不足，先去互动赚取吧"), http.StatusSeeOther)
		return
	}
	if badge != "" {
		var raw string
		_ = tx.QueryRow("SELECT IFNULL(badges,'') FROM users WHERE id=?", u.ID).Scan(&raw)
		list := models.MergeBadges(models.ParseBadges(raw), []string{badge})
		_, _ = tx.Exec("UPDATE users SET badges=? WHERE id=?", models.BadgesJSON(list), u.ID)
	}
	if err := tx.Commit(); err != nil {
		http.Error(w, "购买失败", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/shop?msg="+urlQueryEscape("购买成功："+name), http.StatusSeeOther)
}
