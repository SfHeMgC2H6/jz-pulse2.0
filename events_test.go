package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"clearlove/internal/database"
	"clearlove/internal/middleware"
	"clearlove/internal/models"
	"clearlove/internal/util"
)

type apiEvent struct {
	ID      int64  `json:"id"`
	Type    string `json:"type"`
	PostID  int64  `json:"post_id"`
	ActorID int64  `json:"actor_id"`
	Actor   string `json:"actor"`
	RefID   int64  `json:"ref_id"`
	Excerpt string `json:"excerpt"`
}

type apiEventPage struct {
	OK     bool       `json:"ok"`
	UserID int64      `json:"user_id"`
	Cursor int64      `json:"cursor"`
	Events []apiEvent `json:"events"`
}

func eventTestUser(t *testing.T, name string) int64 {
	t.Helper()
	res, err := database.DB.Exec(
		"INSERT INTO users(username,email,password,status,created_at) VALUES(?,?,?,1,?)",
		name, name+"@example.test", "x", models.Now())
	if err != nil {
		t.Fatalf("创建用户失败: %v", err)
	}
	id, _ := res.LastInsertId()
	return id
}

func eventTestPost(t *testing.T, uid int64, content string, status int) int64 {
	t.Helper()
	res, err := database.DB.Exec(
		"INSERT INTO posts(user_id,nickname,content,status,created_at) VALUES(?,?,?,?,?)",
		uid, "nick", content, status, models.Now())
	if err != nil {
		t.Fatalf("创建帖子失败: %v", err)
	}
	id, _ := res.LastInsertId()
	return id
}

func eventTestSession(uid int64) string {
	return util.SignSessionRoleVersion(uid, util.SessionRoleUser, 0, time.Hour)
}

func eventTestGet(srv http.Handler, path string, uid int64) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if uid > 0 {
		req.AddCookie(&http.Cookie{Name: "clv_user", Value: eventTestSession(uid)})
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

func decodeEventPage(t *testing.T, body []byte) apiEventPage {
	t.Helper()
	var page apiEventPage
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatalf("解析事件响应失败: %v: %s", err, body)
	}
	return page
}

// 事件接口：游标自增、隐藏帖过滤、自己操作过滤、分页游标推进。
func TestAPIEventsCursorAndFiltering(t *testing.T) {
	setupSite(t)
	alice := eventTestUser(t, "alice")
	bob := eventTestUser(t, "bob")
	alicePost := eventTestPost(t, alice, "alice post", 1)
	hiddenPost := eventTestPost(t, alice, "hidden post", 0)
	bobPost := eventTestPost(t, bob, "bob post", 1)

	insertEvent := func(typ string, postID, actorID, toID, refID int64, actor, excerpt string) int64 {
		res, err := database.DB.Exec(
			`INSERT INTO events(type,post_id,actor_id,actor,to_user_id,ref_id,excerpt,created_at)
			 VALUES(?,?,?,?,?,?,?,?)`,
			typ, postID, actorID, actor, toID, refID, excerpt, models.Now())
		if err != nil {
			t.Fatalf("插入事件失败: %v", err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	insertEvent("post", bobPost, bob, 0, 0, "bob", "bob post")
	insertEvent("like", alicePost, bob, alice, 0, "bob", "alice post")
	insertEvent("comment", alicePost, bob, alice, 0, "bob", "nice")
	insertEvent("tip", alicePost, bob, alice, 2, "bob", "alice post")
	insertEvent("like", alicePost, alice, alice, 0, "alice", "alice post") // 自己赞自己
	insertEvent("post", alicePost, alice, 0, 0, "alice", "alice post")     // 自己的新帖
	insertEvent("post", hiddenPost, bob, 0, 0, "bob", "hidden post")       // 隐藏帖
	maxID := models.QueryInt("SELECT IFNULL(MAX(id),0) FROM events")

	srv := middleware.Use(buildMux())

	latest := eventTestGet(srv, "/api/v1/events?latest=1", alice)
	if latest.Code != http.StatusOK {
		t.Fatalf("latest 状态码异常: %d %s", latest.Code, latest.Body.String())
	}
	latestPage := decodeEventPage(t, latest.Body.Bytes())
	if !latestPage.OK || latestPage.UserID != alice || latestPage.Cursor != maxID {
		t.Fatalf("latest 基线异常: %+v (max=%d)", latestPage, maxID)
	}

	full := decodeEventPage(t, eventTestGet(srv, "/api/v1/events?after=0&limit=20", alice).Body.Bytes())
	if len(full.Events) != 4 {
		t.Fatalf("应返回 4 条可见事件，实际 %d: %+v", len(full.Events), full.Events)
	}
	if full.Cursor != maxID {
		t.Fatalf("游标应推进到 %d，实际 %d", maxID, full.Cursor)
	}
	seenTypes := map[string]bool{}
	for _, ev := range full.Events {
		seenTypes[ev.Type] = true
		if ev.Type == "tip" && ev.RefID != 2 {
			t.Fatalf("投币数量异常: %+v", ev)
		}
		if ev.ActorID == alice {
			t.Fatalf("自己的事件不应返回: %+v", ev)
		}
		if ev.PostID == hiddenPost {
			t.Fatalf("隐藏帖事件不应返回: %+v", ev)
		}
	}
	for _, typ := range []string{"post", "like", "comment", "tip"} {
		if !seenTypes[typ] {
			t.Fatalf("缺少事件类型 %s: %+v", typ, full.Events)
		}
	}

	empty := decodeEventPage(t, eventTestGet(
		srv, fmt.Sprintf("/api/v1/events?after=%d&limit=20", maxID), alice).Body.Bytes())
	if len(empty.Events) != 0 {
		t.Fatalf("游标之后不应再有事件: %+v", empty.Events)
	}

	// 小页游标应跨过自己/隐藏事件继续前进，最终拿到全部 4 条。
	after := int64(0)
	var ids []int64
	for i := 0; i < 10; i++ {
		page := decodeEventPage(t, eventTestGet(
			srv, fmt.Sprintf("/api/v1/events?after=%d&limit=2", after), alice).Body.Bytes())
		for _, ev := range page.Events {
			ids = append(ids, ev.ID)
		}
		if page.Cursor == after {
			break
		}
		after = page.Cursor
		if after >= maxID {
			break
		}
	}
	if len(ids) != 4 {
		t.Fatalf("分页游标异常，应累计 4 条，实际 %d: %v", len(ids), ids)
	}

	if w := eventTestGet(srv, "/api/v1/events?latest=1", 0); w.Code != http.StatusUnauthorized {
		t.Fatalf("未登录应返回 401，实际 %d", w.Code)
	}
}

// 真实动作 hooks：发帖/点赞/评论/投币都会写入事件表，自己的操作不写入。
func TestEventHooksCreateLikeCommentTip(t *testing.T) {
	setupSite(t)
	alice := eventTestUser(t, "alice")
	bob := eventTestUser(t, "bob")
	alicePost := eventTestPost(t, alice, "alice post", 1)
	if _, err := database.DB.Exec("UPDATE users SET coin_tenths=100 WHERE id=?", bob); err != nil {
		t.Fatalf("设置硬币余额失败: %v", err)
	}

	srv := middleware.Use(buildMux())
	csrf := "0123456789abcdef0123456789abcdef"
	do := func(method, path, contentType, body string, uid int64) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if uid > 0 {
			req.AddCookie(&http.Cookie{Name: "clv_user", Value: eventTestSession(uid)})
		}
		req.Header.Set("X-CSRF-Token", csrf)
		req.AddCookie(&http.Cookie{Name: "clv_csrf", Value: csrf})
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}

	// 1) 点赞
	if w := do(http.MethodPost, fmt.Sprintf("/api/v1/posts/%d/like", alicePost), "", "", bob); w.Code != http.StatusOK {
		t.Fatalf("点赞失败: %d %s", w.Code, w.Body.String())
	}
	var typ string
	var actorID, toID, refID int64
	if err := database.DB.QueryRow(
		"SELECT type,actor_id,to_user_id,ref_id FROM events WHERE post_id=? ORDER BY id DESC LIMIT 1", alicePost).
		Scan(&typ, &actorID, &toID, &refID); err != nil {
		t.Fatalf("未写入点赞事件: %v", err)
	}
	if typ != "like" || actorID != bob || toID != alice {
		t.Fatalf("点赞事件异常: type=%s actor=%d to=%d", typ, actorID, toID)
	}

	// 2) 评论
	form := url.Values{
		"post_id":  {strconv.FormatInt(alicePost, 10)},
		"content":  {"hello"},
		"nickname": {"bob"},
	}
	if w := do(http.MethodPost, "/api/v1/comments", "application/x-www-form-urlencoded", form.Encode(), bob); w.Code != http.StatusOK {
		t.Fatalf("评论失败: %d %s", w.Code, w.Body.String())
	}
	if err := database.DB.QueryRow(
		"SELECT type,actor_id,to_user_id FROM events WHERE post_id=? ORDER BY id DESC LIMIT 1", alicePost).
		Scan(&typ, &actorID, &toID); err != nil {
		t.Fatalf("未写入评论事件: %v", err)
	}
	if typ != "comment" || actorID != bob || toID != alice {
		t.Fatalf("评论事件异常: type=%s actor=%d to=%d", typ, actorID, toID)
	}

	// 3) 自己在自己帖子下评论，不产生事件
	before := models.QueryInt("SELECT COUNT(1) FROM events")
	form.Set("nickname", "alice")
	if w := do(http.MethodPost, "/api/v1/comments", "application/x-www-form-urlencoded", form.Encode(), alice); w.Code != http.StatusOK {
		t.Fatalf("自己评论失败: %d %s", w.Code, w.Body.String())
	}
	if after := models.QueryInt("SELECT COUNT(1) FROM events"); after != before {
		t.Fatalf("自己的评论不应写入事件: %d -> %d", before, after)
	}

	// 4) 投币
	if w := do(http.MethodPost, fmt.Sprintf("/api/v1/posts/%d/tip", alicePost),
		"application/json", `{"coins":1}`, bob); w.Code != http.StatusOK {
		t.Fatalf("投币失败: %d %s", w.Code, w.Body.String())
	}
	if err := database.DB.QueryRow(
		"SELECT type,actor_id,to_user_id,ref_id FROM events WHERE post_id=? ORDER BY id DESC LIMIT 1", alicePost).
		Scan(&typ, &actorID, &toID, &refID); err != nil {
		t.Fatalf("未写入投币事件: %v", err)
	}
	if typ != "tip" || actorID != bob || toID != alice || refID != 1 {
		t.Fatalf("投币事件异常: type=%s actor=%d to=%d ref=%d", typ, actorID, toID, refID)
	}

	// 5) 发帖
	// 显式昵称（非“匿名”）才会在广播事件中携带作者 ID
	w := do(http.MethodPost, "/api/v1/posts", "application/json", `{"content":"bob new post","nickname":"bob"}`, bob)
	if w.Code != http.StatusOK {
		t.Fatalf("发帖失败: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.ID <= 0 {
		t.Fatalf("发帖响应异常: %s", w.Body.String())
	}
	if err := database.DB.QueryRow(
		"SELECT type,actor_id,to_user_id FROM events WHERE post_id=? ORDER BY id DESC LIMIT 1", resp.ID).
		Scan(&typ, &actorID, &toID); err != nil {
		t.Fatalf("未写入发帖事件: %v", err)
	}
	if typ != "post" || actorID != bob || toID != 0 {
		t.Fatalf("发帖事件异常: type=%s actor=%d to=%d", typ, actorID, toID)
	}

	// 6) 自己赞自己的帖子，不产生事件
	before = models.QueryInt("SELECT COUNT(1) FROM events")
	if w := do(http.MethodPost, fmt.Sprintf("/api/v1/posts/%d/like", alicePost), "", "", alice); w.Code != http.StatusOK {
		t.Fatalf("自己点赞失败: %d %s", w.Code, w.Body.String())
	}
	if after := models.QueryInt("SELECT COUNT(1) FROM events"); after != before {
		t.Fatalf("自己的点赞不应写入事件: %d -> %d", before, after)
	}

	// 7) 事件接口对 alice 应返回 bob 的点赞、评论、投币和新帖
	page := decodeEventPage(t, eventTestGet(srv, "/api/v1/events?after=0&limit=20", alice).Body.Bytes())
	if len(page.Events) != 4 {
		t.Fatalf("应有 4 条 alice 的事件，实际 %d: %+v", len(page.Events), page.Events)
	}
}
