package handlers

import (
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"clearlove/internal/database"
	"clearlove/internal/models"
	"clearlove/internal/util"
)

// 站内通知事件：
//   - 新帖（to_user_id=0，广播给所有登录用户，排除作者自己）
//   - 点赞 / 评论 / 投币（to_user_id=帖子作者）
//
// 事件表只服务于 Android 等客户端的增量通知；写入失败不能影响主操作，
// 因此所有 addXxxEvent 都只记录日志并继续返回。
const (
	eventExcerptRunes = 80
	eventRetention    = 90 * 24 * time.Hour
)

var lastEventPrune atomic.Int64

// eventItem API 输出结构，字段与 Android 客户端约定一致。
type eventItem struct {
	ID      int64  `json:"id"`
	Type    string `json:"type"`
	PostID  int64  `json:"post_id"`
	ActorID int64  `json:"actor_id"`
	Actor   string `json:"actor"`
	RefID   int64  `json:"ref_id"`
	Excerpt string `json:"excerpt"`
}

// APIEvents 增量返回当前用户的通知事件。
// GET /api/v1/events?latest=1 只返回最大游标，供首次登录/切换账号建立基线。
// GET /api/v1/events?after=<cursor>&limit=20 返回游标之后的事件。
func APIEvents(w http.ResponseWriter, r *http.Request) {
	u := CurrentUser(r)
	if u == nil {
		fail(w, http.StatusUnauthorized, "请先登录")
		return
	}
	if !util.RateAllow("events:"+int64ToStr(u.ID), 120, time.Minute) {
		fail(w, http.StatusTooManyRequests, "请求过于频繁，请稍后再试")
		return
	}
	w.Header().Set("Cache-Control", "no-store")

	if r.URL.Query().Get("latest") == "1" {
		okJSON(w, map[string]any{
			"user_id": u.ID,
			"cursor":  models.QueryInt("SELECT IFNULL(MAX(id),0) FROM events"),
		})
		return
	}

	after := formInt64(r, "after")
	if after < 0 {
		after = 0
	}
	limit := int(formInt64(r, "limit"))
	if limit <= 0 || limit > 50 {
		limit = 20
	}

	// 不在这里过滤自己的事件：需要扫描并推进游标，否则连续的自操作事件会
	// 让客户端每次轮询都重复读取同一批行。过滤在读取后按 actor_id 完成。
	rows, err := database.DB.Query(
		`SELECT id,IFNULL(type,''),IFNULL(post_id,0),IFNULL(actor_id,0),IFNULL(actor,''),
		        IFNULL(ref_id,0),IFNULL(excerpt,'')
		 FROM events
		 WHERE id>? AND (type='post' OR to_user_id=?)
		 ORDER BY id ASC LIMIT ?`, after, u.ID, limit)
	if err != nil {
		fail(w, http.StatusInternalServerError, "读取通知失败")
		return
	}
	// 先把结果集读完并关闭，再做可见性查询：
	// 否则在遍历 Rows 期间发起新查询会占用第二条连接，SQLite 连接池小的时候会死锁。
	var raw []eventItem
	for rows.Next() {
		var item eventItem
		if err := rows.Scan(&item.ID, &item.Type, &item.PostID, &item.ActorID,
			&item.Actor, &item.RefID, &item.Excerpt); err == nil {
			raw = append(raw, item)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		fail(w, http.StatusInternalServerError, "读取通知失败")
		return
	}
	rows.Close()

	events := make([]eventItem, 0, limit)
	cursor := after
	visibleCache := make(map[int64]bool)
	for _, item := range raw {
		// 先推进游标再过滤：自己的操作、隐藏帖都不能让客户端反复拉取同一条事件。
		if item.ID > cursor {
			cursor = item.ID
		}
		if item.ActorID > 0 && item.ActorID == u.ID {
			continue
		}
		// 私信事件没有帖子，直接返回；其余事件都需要检查帖子可见性。
		if item.Type == "message" {
			events = append(events, item)
			continue
		}
		if item.PostID <= 0 {
			continue
		}
		visible, ok := visibleCache[item.PostID]
		if !ok {
			visible = isVisible(item.PostID)
			visibleCache[item.PostID] = visible
		}
		if !visible {
			continue
		}
		events = append(events, item)
	}
	okJSON(w, map[string]any{
		"user_id": u.ID,
		"cursor":  cursor,
		"events":  events,
	})
}

// addPostEvent 新帖事件（to_user_id=0 表示广播）。
func addPostEvent(postID, authorID int64, nickname, content string) {
	if postID <= 0 {
		return
	}
	// 匿名帖不广播真实作者 ID，避免客户端从事件流反推账号。
	if strings.TrimSpace(nickname) == "匿名" {
		authorID = 0
	}
	addEvent("post", postID, authorID, 0, 0, nickname, content)
}

// addLikeEvent 点赞事件：登录用户按指纹 "u<ID>" 解析；匿名点赞只显示访客。
func addLikeEvent(postID int64, fingerprint string) {
	var authorID int64
	var content string
	if err := database.DB.QueryRow(
		"SELECT user_id,IFNULL(content,'') FROM posts WHERE id=? AND status=1", postID).
		Scan(&authorID, &content); err != nil || authorID <= 0 {
		return
	}
	actorID := fingerprintUserID(fingerprint)
	if actorID > 0 && actorID == authorID {
		return // 过滤自己赞自己
	}
	actor := "访客"
	if actorID > 0 {
		if name := models.QueryStr("SELECT username FROM users WHERE id=?", actorID); name != "" {
			actor = name
		}
	}
	addEvent("like", postID, actorID, authorID, 0, actor, content)
}

// addCommentEvent 评论事件，评论区昵称作为展示名。
func addCommentEvent(postID int64, nickname, content string, actorID int64) {
	var authorID int64
	if err := database.DB.QueryRow(
		"SELECT user_id FROM posts WHERE id=? AND status=1", postID).Scan(&authorID); err != nil || authorID <= 0 {
		return
	}
	if actorID > 0 && actorID == authorID {
		return // 过滤自己评论自己
	}
	addEvent("comment", postID, actorID, authorID, 0, nickname, content)
}

// addTipEvent 投币事件，ref_id 保存硬币数量。
func addTipEvent(postID, fromID, toID int64, coins int, actor string) {
	if postID <= 0 || toID <= 0 || (fromID > 0 && fromID == toID) {
		return
	}
	content := models.QueryStr("SELECT IFNULL(content,'') FROM posts WHERE id=?", postID)
	addEvent("tip", postID, fromID, toID, int64(coins), actor, content)
}

// addEvent 写入事件；失败只记日志，不影响发帖/评论/点赞/投币。
func addEvent(eventType string, postID, actorID, toUserID, refID int64, actor, excerpt string) {
	// 私信事件没有关联帖子，post_id=0 是合法值。
	if database.DB == nil || eventType == "" || (postID <= 0 && eventType != "message") {
		return
	}
	_, err := database.DB.Exec(
		`INSERT INTO events(type,post_id,actor_id,actor,to_user_id,ref_id,excerpt,created_at)
		 VALUES(?,?,?,?,?,?,?,?)`,
		eventType, postID, actorID, strings.TrimSpace(actor), toUserID, refID,
		clipEventText(excerpt), models.Now())
	if err != nil {
		util.Log("warn", "写入通知事件失败: %v", err)
		return
	}
	pruneEvents()
}

// pruneEvents 每天最多执行一次，清理过期事件，避免事件表无限增长。
func pruneEvents() {
	now := time.Now().Unix()
	last := lastEventPrune.Load()
	if now-last < int64(24*time.Hour/time.Second) || !lastEventPrune.CompareAndSwap(last, now) {
		return
	}
	cutoff := time.Now().UTC().Add(-eventRetention).Format(time.RFC3339)
	_, _ = database.DB.Exec("DELETE FROM events WHERE created_at<?", cutoff)
}

// clipEventText 事件摘要只需展示用，限制长度避免事件表膨胀。
func clipEventText(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	runes := []rune(s)
	if len(runes) > eventExcerptRunes {
		return string(runes[:eventExcerptRunes]) + "…"
	}
	return s
}

// addMessageEvent 私信事件：没有帖子，to_user_id 为收件人。
func addMessageEvent(fromID, toID int64, actor, content string) {
	if fromID <= 0 || toID <= 0 || fromID == toID {
		return
	}
	addEvent("message", 0, fromID, toID, 0, actor, content)
}

// fingerprintUserID 登录用户点赞使用 "u<ID>" 指纹；匿名指纹返回 0。
func fingerprintUserID(fingerprint string) int64 {
	fingerprint = strings.TrimSpace(fingerprint)
	if len(fingerprint) < 2 || fingerprint[0] != 'u' {
		return 0
	}
	id, err := strconv.ParseInt(fingerprint[1:], 10, 64)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}
