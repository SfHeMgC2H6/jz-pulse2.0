// 公开内容扩展：投票、RSS、分享海报、PWA 清单/Service Worker、邮件退订。
package handlers

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"strings"
	"time"

	"clearlove/internal/database"
	"clearlove/internal/models"
	"clearlove/internal/plugin"
	"clearlove/internal/util"
)

// ---------- 投票 ----------

type pollView struct {
	ID       int64
	Question string
	Options  []string
	Counts   []int64
	Total    int64
	Voted    int
}

func loadActivePoll() *pollView {
	var id int64
	var question, options string
	if err := database.DB.QueryRow(
		"SELECT id,IFNULL(question,''),IFNULL(options,'[]') FROM polls WHERE active=1 ORDER BY id DESC LIMIT 1").
		Scan(&id, &question, &options); err != nil {
		return nil
	}
	var opts []string
	if json.Unmarshal([]byte(options), &opts) != nil || len(opts) == 0 {
		return nil
	}
	p := &pollView{ID: id, Question: question, Options: opts, Counts: make([]int64, len(opts)), Voted: -1}
	for i := range opts {
		p.Counts[i] = models.QueryInt("SELECT COUNT(1) FROM poll_votes WHERE poll_id=? AND option_index=?", id, i)
		p.Total += p.Counts[i]
	}
	return p
}

// PollPage 投票页。
func PollPage(w http.ResponseWriter, r *http.Request) {
	p := loadActivePoll()
	u := CurrentUser(r)
	if p != nil && u != nil {
		var idx int
		if database.DB.QueryRow("SELECT option_index FROM poll_votes WHERE poll_id=? AND user_id=?", p.ID, u.ID).Scan(&idx) == nil {
			p.Voted = idx
		}
	}
	Render(w, r, "layout.html", "pg_poll", map[string]any{
		"poll": p, "msg": r.URL.Query().Get("msg"),
	})
}

// PollVote 提交投票。
func PollVote(w http.ResponseWriter, r *http.Request) {
	u := CurrentUser(r)
	if u == nil {
		http.Redirect(w, r, "/login?next=/poll", http.StatusFound)
		return
	}
	p := loadActivePoll()
	if p == nil {
		http.Redirect(w, r, "/poll?msg="+urlQueryEscape("当前没有进行中的投票"), http.StatusSeeOther)
		return
	}
	idx := int(formInt64(r, "option"))
	if idx < 0 || idx >= len(p.Options) {
		http.Redirect(w, r, "/poll?msg="+urlQueryEscape("选项无效"), http.StatusSeeOther)
		return
	}
	if !util.RateAllow("poll:"+int64ToStr(u.ID), 10, time.Minute) {
		http.Redirect(w, r, "/poll?msg="+urlQueryEscape("操作过于频繁"), http.StatusSeeOther)
		return
	}
	_, _ = database.DB.Exec(
		"INSERT INTO poll_votes(poll_id,user_id,option_index,created_at) SELECT ?,?,?,? WHERE NOT EXISTS (SELECT 1 FROM poll_votes WHERE poll_id=? AND user_id=?)",
		p.ID, u.ID, idx, models.Now(), p.ID, u.ID)
	http.Redirect(w, r, "/poll?msg="+urlQueryEscape("投票成功"), http.StatusSeeOther)
}

// ---------- RSS ----------

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// RSSFeed 最新帖子 RSS。
func RSSFeed(w http.ResponseWriter, r *http.Request) {
	siteName := models.GetSetting("site_name")
	if siteName == "" {
		siteName = "ClearLove 表白墙"
	}
	siteURL := strings.TrimRight(strings.TrimSpace(models.GetSetting("site_url")), "/")
	rows, err := database.DB.Query(
		"SELECT id,IFNULL(nickname,'匿名'),IFNULL(content,''),IFNULL(created_at,'') FROM posts WHERE status=1 ORDER BY id DESC LIMIT 20")
	if err != nil {
		http.Error(w, "生成 RSS 失败", http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n<rss version=\"2.0\"><channel>")
	b.WriteString("<title>" + xmlEscape(siteName) + "</title>")
	b.WriteString("<link>" + xmlEscape(siteURL) + "</link>")
	b.WriteString("<description>" + xmlEscape(siteName+" 最新帖子") + "</description>")
	b.WriteString("<language>zh-CN</language>")
	for rows.Next() {
		var id int64
		var nickname, content, createdAt string
		if rows.Scan(&id, &nickname, &content, &createdAt) != nil {
			continue
		}
		if plugin.HasApps() &&
			!plugin.ApplyFilterBool("filter.post.visible", true, map[string]any{"post_id": id}) {
			continue
		}
		link := fmt.Sprintf("%s/post/%d", siteURL, id)
		b.WriteString("<item><title>" + xmlEscape(nickname+" 的帖子") + "</title>")
		b.WriteString("<link>" + xmlEscape(link) + "</link>")
		b.WriteString("<guid isPermaLink=\"true\">" + xmlEscape(link) + "</guid>")
		if t, err := time.Parse(time.RFC3339, createdAt); err == nil {
			b.WriteString("<pubDate>" + t.Format(time.RFC1123Z) + "</pubDate>")
		}
		b.WriteString("<description>" + xmlEscape(content) + "</description></item>")
	}
	b.WriteString("</channel></rss>")
	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_, _ = w.Write([]byte(b.String()))
}

// ---------- 分享海报 ----------

// PostPoster 生成帖子分享海报（SVG，无需外部依赖）。
func PostPoster(w http.ResponseWriter, r *http.Request) {
	if !util.RateAllow("poster:"+util.ClientIP(r), 120, time.Minute) {
		http.Error(w, "请求过于频繁", http.StatusTooManyRequests)
		return
	}
	id := pathInt64(r, "id")
	if !isVisible(id) {
		http.NotFound(w, r)
		return
	}
	card := singleCard(id)
	if card == nil {
		http.NotFound(w, r)
		return
	}
	siteName := models.GetSetting("site_name")
	if siteName == "" {
		siteName = "ClearLove 表白墙"
	}
	content := []rune(strings.TrimSpace(card.Content))
	const perLine = 20
	var lines []string
	for i := 0; i < len(content) && len(lines) < 9; i += perLine {
		end := i + perLine
		if end > len(content) {
			end = len(content)
		}
		lines = append(lines, string(content[i:end]))
	}
	var text strings.Builder
	for i, line := range lines {
		fmt.Fprintf(&text, `<text x="70" y="%d" font-size="34" fill="#3a2a33" font-family="sans-serif">%s</text>`, 380+i*52, xmlEscape(line))
	}
	topic := ""
	if card.Topic != "" {
		topic = "# " + card.Topic
	}
	svg := fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" width="900" height="1200" viewBox="0 0 900 1200">
<defs><linearGradient id="g" x1="0" y1="0" x2="1" y2="1"><stop offset="0" stop-color="#ffe3ec"/><stop offset="1" stop-color="#e8ecff"/></linearGradient></defs>
<rect width="900" height="1200" fill="url(#g)"/>
<rect x="40" y="40" width="820" height="1120" rx="32" fill="#ffffff" opacity="0.92"/>
<text x="70" y="130" font-size="30" fill="#ff7ba9" font-family="sans-serif" font-weight="bold">%s</text>
<text x="70" y="200" font-size="26" fill="#7a6a72" font-family="sans-serif">%s</text>
<text x="70" y="270" font-size="22" fill="#9a8a92" font-family="sans-serif">%s</text>
%s
<line x1="70" y1="980" x2="830" y2="980" stroke="#f0dbe3" stroke-width="2"/>
<text x="70" y="1040" font-size="24" fill="#9a8a92" font-family="sans-serif">长按识别 / 打开站点查看原文</text>
<text x="70" y="1090" font-size="28" fill="#ff7ba9" font-family="sans-serif" font-weight="bold">%s</text>
</svg>`, xmlEscape(siteName), xmlEscape(card.Nickname), xmlEscape(topic), text.String(), xmlEscape(siteName))
	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write([]byte(svg))
}

// ---------- PWA ----------

// WebManifest PWA 清单。
func WebManifest(w http.ResponseWriter, r *http.Request) {
	siteName := models.GetSetting("site_name")
	if siteName == "" {
		siteName = "ClearLove 表白墙"
	}
	m := map[string]any{
		"name":             siteName,
		"short_name":       siteName,
		"start_url":        "/",
		"display":          "standalone",
		"background_color": "#f6f7fb",
		"theme_color":      "#ff7ba9",
		"icons": []map[string]any{
			{"src": "/static/favicon-192x192.png", "sizes": "192x192", "type": "image/png", "purpose": "any maskable"},
			{"src": "/static/favicon-32x32.png", "sizes": "32x32", "type": "image/png"},
		},
	}
	w.Header().Set("Content-Type", "application/manifest+json")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_ = json.NewEncoder(w).Encode(m)
}

// ServiceWorker 离线缓存 + 通知点击处理。
func ServiceWorker(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write([]byte(serviceWorkerJS))
}

const serviceWorkerJS = `
const CACHE = 'clv-shell-v3';
// 绝不预缓存 "/"：首页按会话/CSRF/用户状态动态渲染，预缓存会把
// 某个用户的页面（含 CSRF 令牌）离线提供给之后的使用者。
const SHELL = ['/static/app.css', '/static/app.js', '/static/theme-default.css',
  '/static/favicon-32x32.png', '/static/favicon-192x192.png'];
const OFFLINE_HTML = '<!doctype html><html><head><meta charset="utf-8">' +
  '<meta name="viewport" content="width=device-width,initial-scale=1">' +
  '<title>离线</title></head><body style="font-family:sans-serif;padding:40px;text-align:center">' +
  '<h2>当前处于离线状态</h2><p>网络恢复后刷新页面即可继续浏览。</p></body></html>';
self.addEventListener('install', (e) => {
  e.waitUntil(caches.open(CACHE).then((c) => Promise.allSettled(SHELL.map((u) => c.add(u)))));
  self.skipWaiting();
});
self.addEventListener('activate', (e) => {
  e.waitUntil(caches.keys().then((keys) => Promise.all(keys.filter((k) => k !== CACHE).map((k) => caches.delete(k)))));
  self.clients.claim();
});
self.addEventListener('fetch', (e) => {
  const req = e.request;
  if (req.method !== 'GET') return;
  const url = new URL(req.url);
  if (url.origin !== location.origin) return;
  if (req.mode === 'navigate') {
    e.respondWith(fetch(req).catch(() => new Response(OFFLINE_HTML,
      { status: 503, headers: { 'Content-Type': 'text/html; charset=utf-8' } })));
    return;
  }
  if (url.pathname.startsWith('/static/') || url.pathname.startsWith('/uploads/')) {
    e.respondWith(caches.match(req).then((hit) => hit || fetch(req).then((res) => {
      if (res.ok) {
        const copy = res.clone();
        caches.open(CACHE).then((c) => c.put(req, copy)).catch(() => {});
      }
      return res;
    })));
  }
});
self.addEventListener('push', (e) => {
  let data = { title: 'ClearLove', body: '有新消息' };
  try { data = e.data.json(); } catch (_) {}
  e.waitUntil(self.registration.showNotification(data.title || 'ClearLove', {
    body: data.body || '', icon: '/static/favicon-192x192.png', data: { url: data.url || '/' }
  }));
});
self.addEventListener('notificationclick', (e) => {
  e.notification.close();
  const url = (e.notification.data && e.notification.data.url) || '/';
  e.waitUntil(clients.matchAll({ type: 'window' }).then((list) => {
    for (const c of list) { if (c.url.includes(url) && 'focus' in c) return c.focus(); }
    return clients.openWindow(url);
  }));
});
`

// ---------- 邮件退订 ----------

// UnsubscribePage 邮件退订：只接受邮件中的签名令牌。
// 不再允许“已登录直接退订”，否则任意第三方页面都能用 GET 请求
// 静默关闭当前用户的邮件提醒（CSRF）。
func UnsubscribePage(w http.ResponseWriter, r *http.Request) {
	uid, ok := util.ParseUnsubscribeToken(r.URL.Query().Get("token"))
	if ok && uid > 0 {
		p := models.GetPrefs(uid)
		p.EmailNewPost, p.EmailComment = 0, 0
		_ = models.SavePrefs(uid, p)
	}
	Render(w, r, "layout.html", "pg_unsubscribe", map[string]any{"ok": ok})
}
