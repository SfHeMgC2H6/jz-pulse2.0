// Package sharedlimit 基于数据库的共享限流器，供多实例部署使用。
// 通过环境变量 CLEARLOVE_SHARED_RATE_LIMIT=1 启用，避免各实例独立计数。
package sharedlimit

import (
	"math/rand"
	"strings"
	"time"

	"clearlove/internal/database"
)

// Allow 与 util.RateAllow 语义一致：在 window 内最多 limit 次。
func Allow(key string, limit int, window time.Duration) bool {
	if limit <= 0 || window <= 0 {
		return true
	}
	if database.DB == nil {
		return true
	}
	if len(key) > 200 {
		key = key[:200]
	}
	now := time.Now().UTC()
	reset := now.Add(window).Format(time.RFC3339)
	nowStr := now.Format(time.RFC3339)

	var err error
	if database.Driver == "mysql" {
		_, err = database.DB.Exec(`INSERT INTO rate_limits(k,count,reset) VALUES(?,1,?)
			ON DUPLICATE KEY UPDATE count=IF(reset<?,1,count+1), reset=IF(reset<?,VALUES(reset),reset)`,
			key, reset, nowStr, nowStr)
	} else {
		_, err = database.DB.Exec(`INSERT INTO rate_limits(k,count,reset) VALUES(?,1,?)
			ON CONFLICT(k) DO UPDATE SET
			  count=CASE WHEN rate_limits.reset<? THEN 1 ELSE rate_limits.count+1 END,
			  reset=CASE WHEN rate_limits.reset<? THEN excluded.reset ELSE rate_limits.reset END`,
			key, reset, nowStr, nowStr)
	}
	if err != nil {
		// 数据库异常时不阻断业务，退回放行（限流是辅助保护，不是权限校验）。
		return true
	}
	var count int
	if err := database.DB.QueryRow("SELECT count FROM rate_limits WHERE k=?", key).Scan(&count); err != nil {
		return true
	}
	// 小概率清理一小时前的过期记录，避免表无限增长。
	if rand.Intn(100) == 0 {
		_, _ = database.DB.Exec("DELETE FROM rate_limits WHERE reset<?",
			now.Add(-time.Hour).Format(time.RFC3339))
	}
	return count <= limit
}

// NormalizeKey 统一大小写，避免同一邮箱/用户名因大小写产生多份计数。
func NormalizeKey(parts ...string) string {
	for i := range parts {
		parts[i] = strings.ToLower(strings.TrimSpace(parts[i]))
	}
	return strings.Join(parts, ":")
}
