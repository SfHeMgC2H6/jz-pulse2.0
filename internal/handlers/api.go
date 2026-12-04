// RESTful API（/api/v1）：覆盖帖子列表/详情/发布/上传/点赞/评论/话题/举报。
// 鉴权策略：
//   - 读取类接口（列表/详情/话题）与匿名互动（点赞/评论/举报）无需鉴权，与前台行为一致；
//   - 发布帖子与媒体上传需要 已登录会话 或 X-API-Key（供第三方客户端调用，防刷）。
package handlers

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"clearlove/internal/ai"
	"clearlove/internal/database"
	"clearlove/internal/middleware"
	"clearlove/internal/models"
	postnotify "clearlove/internal/notify"
	"clearlove/internal/plugin"
	"clearlove/internal/util"
)

// apiAuth 需鉴权的接口使用：API Key（第三方客户端）或已登录会话
func apiAuth(r *http.Request) (*models.User, bool) {
	if middleware.HasAPIKey(r) {
		return CurrentUser(r), true // Key 合法即放行（用户可为空=匿名身份）
	}
	if u := CurrentUser(r); u != nil {
		return u, true
	}
	return nil, false
}

// CaptchaJSON 获取人机验证码（内联 SVG）
func CaptchaJSON(w http.ResponseWriter, r *http.Request) {
	// 按 IP 限频，避免匿名批量生成验证码耗尽内存/CPU。
	if !util.RateAllow("captcha:"+util.ClientIP(r), 60, time.Minute) {
		fail(w, http.StatusTooManyRequests, "请求过于频繁，请稍后再试")
		return
	}
	id, svg := util.NewCaptcha()
	JSON(w, http.StatusOK, map[string]any{"id": id, "svg": svg})
}

// APIListPosts 帖子分页列表（瀑布流无限滚动数据源，公开访问）
func APIListPosts(w http.ResponseWriter, r *http.Request) {
	before := formInt64(r, "before")
	limit := int(formInt64(r, "limit"))
	if limit <= 0 || limit > 30 {
		limit = 10
	}
	var posts []Card
	if r.URL.Query().Get("sort") == "hot" {
		posts = hotCards(30)
	} else {
		posts = fetchCards(before, limit, r.URL.Query().Get("topic"))
	}
	// filter.post.visible 同样作用于列表，避免插件隐藏的内容仍出现在瀑布流。
	posts = filterVisibleCards(posts)
	okJSON(w, map[string]any{"posts": posts})
}

// APIGetPost 帖子详情（含全部评论，公开访问）
func APIGetPost(w http.ResponseWriter, r *http.Request) {
	id := pathInt64(r, "id")
	if !isVisible(id) {
		fail(w, http.StatusNotFound, "帖子不存在或不可见")
		return
	}
	comments, cursor, total, hasMore := commentPage(id, 0, commentPageSize)
	okJSON(w, map[string]any{
		"post":           singleCard(id),
		"comments":       comments,
		"comment_total":  total,
		"comment_cursor": cursor,
		"comment_more":   hasMore,
	})
}

// APILike 点赞/取消点赞（匿名可用，按浏览器指纹去重）
func APILike(w http.ResponseWriter, r *http.Request) {
	postID := pathInt64(r, "id")
	if postID <= 0 || models.QueryInt("SELECT COUNT(1) FROM posts WHERE id=? AND status=1", postID) == 0 {
		fail(w, 404, "帖子不存在或不可见")
		return
	}
	if !util.RateAllow("like:"+util.ClientIP(r), 120, time.Minute) {
		fail(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
		return
	}
	// 点赞身份：登录用户以账号 ID 为准（客户端无法通过轮换指纹绕过去重）；
	// 匿名用户才使用服务端签名指纹 / 客户端指纹。
	u := CurrentUser(r)
	fp := util.FingerprintOf(r)
	if u != nil {
		fp = "u" + int64ToStr(u.ID)
	}
	// 匿名指纹不得占用登录用户的 "u<ID>" 命名空间，否则客户端可伪造
	// X-Fingerprint: u123 冒充任意账号的点赞身份。
	if fp == "" || (u == nil && fingerprintUserID(fp) > 0) {
		fail(w, 400, "无法识别点赞身份，请刷新页面后重试")
		return
	}
	n, liked := toggleLike(postID, fp)
	if liked {
		addLikeEvent(postID, fp)
		if u != nil {
			models.AwardDailyLike(u.ID)
		}
	}
	okJSON(w, map[string]any{"likes": n, "liked": liked})
}

// APICoins 当前用户的硬币余额（会触发每日自动 +1）。
func APICoins(w http.ResponseWriter, r *http.Request) {
	u := CurrentUser(r)
	if u == nil {
		fail(w, http.StatusUnauthorized, "请先登录")
		return
	}
	okJSON(w, map[string]any{
		"ok":             true,
		"balance_tenths": u.CoinTenths,
		"balance":        models.FormatCoins(u.CoinTenths),
	})
}

// APITip 给帖子作者投币，可同时点赞。
func APITip(w http.ResponseWriter, r *http.Request) {
	u := CurrentUser(r)
	if u == nil {
		fail(w, http.StatusUnauthorized, "请先登录")
		return
	}
	var body struct {
		Coins    int  `json:"coins"`
		WithLike bool `json:"with_like"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		fail(w, http.StatusBadRequest, "参数格式不正确")
		return
	}
	if body.Coins != 1 && body.Coins != 2 {
		fail(w, http.StatusBadRequest, "每次只能投 1 或 2 枚硬币")
		return
	}
	res, err := models.TipPost(pathInt64(r, "id"), u.ID, body.Coins, body.WithLike, "u"+int64ToStr(u.ID))
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	addTipEvent(pathInt64(r, "id"), u.ID, res.RecipientID, res.Coins, u.Username)
	okJSON(w, map[string]any{
		"ok":             true,
		"balance_tenths": res.BalanceTenths,
		"balance":        models.FormatCoins(res.BalanceTenths),
		"coins":          res.Coins,
		"sender_xp":      res.SenderXP,
		"recipient_xp":   res.RecipientXP,
		"recipient_id":   res.RecipientID,
		"likes":          res.Likes,
		"liked":          res.Liked,
		"post_coins":     res.PostCoins,
	})
}

// int64ToStr 快速整型转字符串
func int64ToStr(n int64) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// APIComment 发表评论（匿名可用）
func APIComment(w http.ResponseWriter, r *http.Request) {
	fp := util.FingerprintOf(r)
	if middleware.IsFingerprintBanned(fp) {
		fail(w, 403, "您的浏览器指纹已被封禁")
		return
	}
	if !util.RateAllow("comment:"+util.ClientIP(r), 20, 10*time.Minute) ||
		!util.RateAllow("comment-fp:"+fp, 20, 10*time.Minute) {
		fail(w, http.StatusTooManyRequests, "评论过于频繁，请稍后再试")
		return
	}
	postID := formInt64(r, "post_id")
	parentID := formInt64(r, "parent_id")
	content := plugin.ApplyFilterStr("filter.content", util.StripHTML(r.FormValue("content")))
	cid, errMsg := addComment(postID, parentID, util.StripHTML(r.FormValue("nickname")), content, util.FingerprintOf(r), CurrentUser(r))
	if errMsg != "" {
		fail(w, 400, errMsg)
		return
	}
	okJSON(w, map[string]any{"id": cid})
}

// APITopics 话题列表
func APITopics(w http.ResponseWriter, r *http.Request) {
	okJSON(w, map[string]any{"topics": listTopics()})
}

// APIReport 提交举报（匿名可用）
func APIReport(w http.ResponseWriter, r *http.Request) {
	if !util.RateAllow("report:"+util.ClientIP(r), 10, time.Hour) {
		fail(w, http.StatusTooManyRequests, "举报过于频繁，请稍后再试")
		return
	}
	postID := formInt64(r, "post_id")
	reason := util.StripHTML(r.FormValue("reason"))
	if len([]rune(reason)) > 500 {
		reason = string([]rune(reason)[:500])
	}
	if postID <= 0 || models.QueryInt("SELECT COUNT(1) FROM posts WHERE id=?", postID) == 0 {
		fail(w, 404, "帖子不存在")
		return
	}
	_, err := database.DB.Exec(
		"INSERT INTO reports(post_id,reason,reporter_ip,status,created_at) VALUES(?,?,?,0,?)",
		postID, reason, util.ClientIP(r), models.Now())
	if err != nil {
		fail(w, 500, "举报提交失败")
		return
	}
	plugin.Emit("report_created", map[string]any{"post_id": postID, "reason": reason})
	okJSON(w, map[string]any{"msg": "举报已提交，感谢您的监督"})
}

// APICreatePost API 发帖（JSON 体，供第三方客户端；媒体经 /api/v1/upload 预传）
func APICreatePost(w http.ResponseWriter, r *http.Request) {
	u, ok := apiAuth(r)
	if !ok {
		fail(w, http.StatusUnauthorized, "请先登录或携带 API Key")
		return
	}
	if middleware.IsFingerprintBanned(util.FingerprintOf(r)) {
		fail(w, 403, "您的浏览器指纹已被封禁")
		return
	}
	var body struct {
		Content  string   `json:"content"`
		Nickname string   `json:"nickname"`
		Topic    string   `json:"topic"`
		Images   []string `json:"images"`
		Videos   []string `json:"videos"`
		// 使用管理员专享昵称时必填
		AdminUser string `json:"admin_user"`
		AdminPass string `json:"admin_pass"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		fail(w, 400, "JSON 格式错误")
		return
	}
	content := plugin.ApplyFilterStr("filter.content", util.StripHTML(body.Content))
	if content == "" || len([]rune(content)) > 3000 {
		fail(w, 400, "帖子内容需为 1-3000 字")
		return
	}
	if len(body.Images) > 15 || len(body.Videos) > 3 {
		fail(w, 400, "图片最多15张、视频最多3个")
		return
	}
	if !util.RateAllow("apipost:"+util.ClientIP(r), 10, 10*time.Minute) {
		fail(w, http.StatusTooManyRequests, "发帖过于频繁，请稍后再试")
		return
	}
	// 只允许挂载帖子媒体目录下的文件，防止把他人头像/封面/插件素材挂到帖子后借删除帖子删文件。
	for _, p := range append(append([]string{}, body.Images...), body.Videos...) {
		if !util.IsMediaPath(p) {
			fail(w, 400, "媒体路径不合法")
			return
		}
		// 只能挂载自己通过 /api/v1/upload 上传、且尚未绑定到其它帖子的媒体。
		if models.QueryInt(
			"SELECT COUNT(1) FROM media_uploads WHERE path=? AND user_id=? AND IFNULL(post_id,0)=0",
			p, userIDOf(u)) == 0 {
			fail(w, 400, "媒体未上传或不属于当前账号，请重新上传")
			return
		}
	}
	// AI 预审（含图片，需多模态模型；失败按 ai_precheck_fail 策略：open 放行 / closed 拦截）
	if models.GetSetting("ai_precheck") == "1" {
		bad, reason, err := ai.Moderate(content, body.Images)
		if err != nil {
			ai.LogFailure("API 预审", err)
			if models.GetSetting("ai_precheck_fail") != "open" {
				fail(w, http.StatusServiceUnavailable, "自动审核服务暂时不可用，请稍后再试")
				return
			}
		} else if bad {
			fail(w, 422, "内容未通过自动审核："+reason)
			return
		}
	}
	nickname := util.StripHTML(body.Nickname)
	if nickname == "" {
		nickname = "匿名"
	}
	if len([]rune(nickname)) > 20 {
		nickname = string([]rune(nickname)[:20])
	}
	// 发帖守卫：内置「管理员专享昵称」+ 插件 compose_guard
	isAdmin, badgeList, code, gErr := guardCompose(nickname,
		strings.TrimSpace(body.AdminUser), body.AdminPass, util.ClientIP(r))
	if gErr != "" {
		fail(w, code, gErr)
		return
	}
	topicID := int64(0)
	if t := util.StripHTML(body.Topic); t != "" {
		topicID = ensureTopic(t)
	}
	// 发帖 + 媒体占用放在同一事务：UPDATE 带 post_id=0 条件，确保同一份
	// 预上传媒体只能被一个帖子认领（并发请求只有一个能成功）。
	tx, err := database.DB.Begin()
	if err != nil {
		fail(w, 500, "发布失败")
		return
	}
	defer tx.Rollback()
	res, err := tx.Exec(
		"INSERT INTO posts(user_id,nickname,content,topic_id,ip,fingerprint,status,is_admin,badges,created_at) VALUES(?,?,?,?,?,?,1,?,?,?)",
		userIDOf(u), nickname, content, topicID, util.ClientIP(r), util.FingerprintOf(r),
		isAdmin, models.BadgesJSON(badgeList), models.Now())
	if err != nil {
		fail(w, 500, "发布失败")
		return
	}
	pid, _ := res.LastInsertId()
	claim := func(path, typ string) bool {
		r, err := tx.Exec(
			"UPDATE media_uploads SET post_id=? WHERE path=? AND user_id=? AND IFNULL(post_id,0)=0",
			pid, path, userIDOf(u))
		if err != nil {
			return false
		}
		if n, _ := r.RowsAffected(); n == 0 {
			return false
		}
		_, err = tx.Exec("INSERT INTO medias(post_id,type,path,created_at) VALUES(?,?,?,?)",
			pid, typ, path, models.Now())
		return err == nil
	}
	for _, p := range body.Images {
		if util.IsMediaPath(p) && !claim(p, "image") {
			fail(w, 400, "媒体已失效或已绑定其它帖子，请重新上传")
			return
		}
	}
	for _, p := range body.Videos {
		if util.IsMediaPath(p) && !claim(p, "video") {
			fail(w, 400, "媒体已失效或已绑定其它帖子，请重新上传")
			return
		}
	}
	if err := tx.Commit(); err != nil {
		fail(w, 500, "发布失败")
		return
	}
	models.AwardDailyPost(userIDOf(u))
	addPostEvent(pid, userIDOf(u), nickname, content)
	plugin.Emit("post_created", map[string]any{
		"post_id": pid, "nickname": nickname, "content": content,
		"fingerprint": util.FingerprintOf(r), "ip": util.ClientIP(r),
	})
	postnotify.NewPost(pid, userIDOf(u), nickname, content)
	okJSON(w, map[string]any{"id": pid})
}

// APIUpload API 媒体上传（multipart，字段 file），返回可访问路径
func APIUpload(w http.ResponseWriter, r *http.Request) {
	if _, ok := apiAuth(r); !ok {
		fail(w, http.StatusUnauthorized, "请携带 API Key")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 75<<20)
	f, fh, err := r.FormFile("file")
	if err != nil {
		fail(w, 400, "缺少文件字段 file")
		return
	}
	f.Close()
	// 每日上传配额：防止单个账号/IP 反复上传写满磁盘。
	quotaKey, quotaLimit := "up-ip:"+util.ClientIP(r), util.MaxDailyIPUpload
	if u := CurrentUser(r); u != nil {
		quotaKey, quotaLimit = "up-user:"+int64ToStr(u.ID), util.MaxDailyUserUpload
	}
	if !util.AllowUploadBytes(quotaKey, fh.Size, quotaLimit) {
		fail(w, http.StatusTooManyRequests, "今日上传额度已用完，请明天再试")
		return
	}
	var path string
	switch {
	case strings.HasPrefix(fh.Header.Get("Content-Type"), "video/"):
		path, err = util.SaveVideo(fh)
		if err == nil {
			path = maybeTranscodeVideo(path)
		}
	default:
		path, err = util.SaveImage(fh)
	}
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	// 记录上传归属：发帖时只能挂载自己上传的媒体，避免知道他人文件名后删他人文件。
	owner := userIDOf(CurrentUser(r))
	mediaSQL := "INSERT INTO media_uploads(user_id,path,post_id,created_at) VALUES(?,?,0,?) ON CONFLICT(path) DO NOTHING"
	if database.Driver == "mysql" {
		mediaSQL = "INSERT IGNORE INTO media_uploads(user_id,path,post_id,created_at) VALUES(?,?,0,?)"
	}
	_, _ = database.DB.Exec(mediaSQL, owner, path, models.Now())
	okJSON(w, map[string]any{"url": path})
}
