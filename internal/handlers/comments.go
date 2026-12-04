// 评论分页、楼中楼回复与 @提醒。
package handlers

import (
	"net/http"
	"regexp"
	"strings"

	"clearlove/internal/database"
	"clearlove/internal/models"
)

const commentPageSize = 20

var mentionRe = regexp.MustCompile(`@([A-Za-z0-9_\x{4e00}-\x{9fa5}\-]{1,32})`)

// commentSelectCols 评论行查询列（顶层与回复共用，避免两处漂移）。
const commentSelectCols = `c.id,IFNULL(c.parent_id,0),IFNULL(c.user_id,0),IFNULL(c.nickname,'匿名'),
	IFNULL(c.content,''),IFNULL(c.created_at,''),IFNULL(u.avatar,''),IFNULL(u.exp,0)`

// rowScanner 抽象 *sql.Rows，便于共用扫描逻辑。
type rowScanner interface{ Scan(dest ...any) error }

// scanCommentRow 扫描一行评论并计算等级；扫描失败返回 nil。
func scanCommentRow(sc rowScanner) *commentRow {
	c := &commentRow{Replies: []*commentRow{}}
	var exp int
	if sc.Scan(&c.ID, &c.ParentID, &c.UserID, &c.Nickname, &c.Content,
		&c.CreatedAt, &c.Avatar, &exp) != nil {
		return nil
	}
	c.Level = models.LevelForExp(exp).Num
	// 匿名评论不公开真实账号、头像与等级，避免通过 user_id/主页链接去匿名化。
	// 真实 user_id 仍保存在库中，仅供删除与安全管理使用。
	if strings.TrimSpace(c.Nickname) == "匿名" {
		c.UserID = 0
		c.Avatar = ""
		c.Level = 0
	}
	return c
}

// commentRow 评论区展示结构（模板与 API 共用）
type commentRow struct {
	ID        int64         `json:"id"`
	ParentID  int64         `json:"parent_id"`
	UserID    int64         `json:"user_id"`
	Nickname  string        `json:"nickname"`
	Content   string        `json:"content"`
	Avatar    string        `json:"avatar"`
	Level     int           `json:"level"`
	CreatedAt string        `json:"created_at"`
	Replies   []*commentRow `json:"replies"`
}

// commentPage 拉取一页顶层评论及其全部回复。
// before>0 表示只取比该顶层评论更早的记录；返回新游标（下一页 before）。
func commentPage(postID, before int64, limit int) (rows []*commentRow, cursor int64, total int64, hasMore bool) {
	if postID <= 0 {
		return []*commentRow{}, 0, 0, false
	}
	if limit <= 0 || limit > 50 {
		limit = commentPageSize
	}
	total = models.QueryInt("SELECT COUNT(1) FROM comments WHERE post_id=? AND status=1", postID)
	q := `SELECT ` + commentSelectCols + `
	      FROM comments c LEFT JOIN users u ON u.id=c.user_id
	      WHERE c.post_id=? AND c.status=1 AND IFNULL(c.parent_id,0)=0`
	args := []any{postID}
	if before > 0 {
		q += " AND c.id<?"
		args = append(args, before)
	}
	q += " ORDER BY c.id DESC LIMIT ?"
	args = append(args, limit)
	dbRows, err := database.DB.Query(q, args...)
	if err != nil {
		return []*commentRow{}, 0, total, false
	}
	var order []int64
	byID := map[int64]*commentRow{}
	for dbRows.Next() {
		if c := scanCommentRow(dbRows); c != nil {
			order = append(order, c.ID)
			byID[c.ID] = c
		}
	}
	dbRows.Close()
	if len(order) == 0 {
		return []*commentRow{}, 0, total, false
	}
	hasMore = len(order) == limit
	// 顶层评论按时间正序展示
	rows = make([]*commentRow, 0, len(order))
	for i := len(order) - 1; i >= 0; i-- {
		rows = append(rows, byID[order[i]])
	}
	cursor = order[len(order)-1] // 本页最旧的顶层评论 ID
	ph, phArgs := buildIN(order)
	replyRows, err := database.DB.Query(
		`SELECT `+commentSelectCols+`
		 FROM comments c LEFT JOIN users u ON u.id=c.user_id
		 WHERE c.post_id=? AND c.status=1 AND c.parent_id IN (`+ph+`) ORDER BY c.id`,
		append([]any{postID}, phArgs...)...)
	if err != nil {
		return rows, cursor, total, hasMore
	}
	defer replyRows.Close()
	for replyRows.Next() {
		if c := scanCommentRow(replyRows); c != nil {
			if parent := byID[c.ParentID]; parent != nil {
				parent.Replies = append(parent.Replies, c)
			}
		}
	}
	return rows, cursor, total, hasMore
}

// latestComments 帖子卡片上的评论预览（只取顶层，最多 n 条）。
func latestComments(postID int64, n int) []CommentItem {
	if n <= 0 {
		n = 4
	}
	rows, err := database.DB.Query(
		`SELECT IFNULL(nickname,'匿名'),IFNULL(content,''),IFNULL(created_at,'')
		 FROM comments WHERE post_id=? AND status=1 AND IFNULL(parent_id,0)=0 ORDER BY id DESC LIMIT ?`,
		postID, n)
	if err != nil {
		return []CommentItem{}
	}
	defer rows.Close()
	out := []CommentItem{}
	for rows.Next() {
		var it CommentItem
		if rows.Scan(&it.Nickname, &it.Content, &it.CreatedAt) == nil {
			out = append(out, it)
		}
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// APIComments 评论游标分页接口。
// GET /api/v1/posts/{id}/comments?before=<cursor>&limit=20
func APIComments(w http.ResponseWriter, r *http.Request) {
	postID := pathInt64(r, "id")
	if postID <= 0 || !isVisible(postID) {
		fail(w, http.StatusNotFound, "帖子不存在或不可见")
		return
	}
	before := formInt64(r, "before")
	limit := int(formInt64(r, "limit"))
	if limit <= 0 || limit > 50 {
		limit = commentPageSize
	}
	rows, cursor, total, hasMore := commentPage(postID, before, limit)
	okJSON(w, map[string]any{"comments": rows, "cursor": cursor, "total": total, "has_more": hasMore})
}

// notifyMentions 解析评论中的 @用户名，给被提及的登录用户写入事件提醒。
func notifyMentions(postID, actorID int64, actorName, content string) {
	if postID <= 0 || database.DB == nil {
		return
	}
	matches := mentionRe.FindAllStringSubmatch(content, 6)
	if len(matches) == 0 {
		return
	}
	seen := map[int64]bool{}
	for _, m := range matches {
		name := strings.TrimSpace(m[1])
		if name == "" || strings.EqualFold(name, actorName) {
			continue
		}
		var uid int64
		if database.DB.QueryRow("SELECT id FROM users WHERE username=? AND status=1", name).Scan(&uid) != nil || uid <= 0 {
			continue
		}
		if uid == actorID || seen[uid] {
			continue
		}
		seen[uid] = true
		addEvent("mention", postID, actorID, uid, 0, actorName, content)
	}
}

// resolveCommentParent 校验回复目标：必须属于同一帖子；多级回复收敛到顶层，
// 防止无限嵌套与跨帖引用。
func resolveCommentParent(postID, parentID int64) int64 {
	if parentID <= 0 {
		return 0
	}
	var pid, rootID int64
	var status int
	if err := database.DB.QueryRow(
		"SELECT post_id,IFNULL(parent_id,0),IFNULL(status,1) FROM comments WHERE id=?", parentID).
		Scan(&pid, &rootID, &status); err != nil || pid != postID || status != 1 {
		return 0
	}
	if rootID > 0 {
		return rootID // 只保留两级：回复的回复挂到同一顶层
	}
	return parentID
}
