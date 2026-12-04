package util

import (
	"sync"
	"time"
)

// 进程内滑动窗口限流器：用于登录、注册、评论、举报、验证码等无状态入口。
// 单实例部署足够；多实例部署应为每个实例配置合理的总量，或改用共享存储。

type rateEntry struct {
	count int
	reset time.Time
}

// maxRateEntries 限制内存态限流表的规模。key 中含有客户端可控字段
// （用户名、邮箱等），无上限时攻击者可用大量随机 key 把内存/CPU 拖垮。
const maxRateEntries = 65536

var (
	rateMu          sync.Mutex
	rateMap         = map[string]rateEntry{}
	lastRateCleanup time.Time

	sharedRateMu sync.RWMutex
	sharedRate   func(key string, limit int, window time.Duration) bool
)

// SetSharedRateLimiter 注册多实例共享限流器（由 main 在启用
// CLEARLOVE_SHARED_RATE_LIMIT 时注入数据库实现）。
func SetSharedRateLimiter(fn func(key string, limit int, window time.Duration) bool) {
	sharedRateMu.Lock()
	sharedRate = fn
	sharedRateMu.Unlock()
}

// RateAllow 判断 key 在 window 内是否未超过 limit 次。
// limit <= 0 表示不限制。超过限制返回 false，调用方应返回 429。
func RateAllow(key string, limit int, window time.Duration) bool {
	if limit <= 0 || window <= 0 {
		return true
	}
	sharedRateMu.RLock()
	shared := sharedRate
	sharedRateMu.RUnlock()
	if shared != nil {
		return shared(key, limit, window)
	}
	if len(key) > 256 {
		key = key[:256] // 防止超长用户名/伪造 key 把限流表撑爆
	}
	now := time.Now()
	rateMu.Lock()
	defer rateMu.Unlock()
	// 周期性清理过期项即可；若每次接近上限都全表扫描，反而会被随机 key 打成 CPU DoS。
	if now.Sub(lastRateCleanup) > time.Minute {
		for k, e := range rateMap {
			if now.After(e.reset) {
				delete(rateMap, k)
			}
		}
		lastRateCleanup = now
	}
	if _, exists := rateMap[key]; !exists && len(rateMap) >= maxRateEntries {
		// 仍满则淘汰任意一条旧记录，保证表大小有硬上限。
		for k := range rateMap {
			delete(rateMap, k)
			break
		}
	}
	e, ok := rateMap[key]
	if !ok || now.After(e.reset) {
		e = rateEntry{reset: now.Add(window)}
	}
	if e.count >= limit {
		return false
	}
	e.count++
	rateMap[key] = e
	return true
}

// RateReset 清除某个 key 的计数（例如登录成功后）。
func RateReset(key string) {
	if len(key) > 256 {
		key = key[:256]
	}
	rateMu.Lock()
	delete(rateMap, key)
	rateMu.Unlock()
}

// ---------- 上传字节配额（防止单个账号/IP 在一天内写满磁盘） ----------

const (
	// MaxDailyUserUpload 登录用户每 24 小时可上传的字节数。
	MaxDailyUserUpload int64 = 1 << 30 // 1 GiB
	// MaxDailyIPUpload 匿名访客每 IP 每 24 小时可上传的字节数。
	// 校园网/公司 NAT 下大量用户共享同一出口 IP，额度需要比单账号宽松。
	MaxDailyIPUpload int64 = 4 << 30 // 4 GiB
	// MaxRestoreUploadBytes 站点备份在线恢复包的上传大小上限。
	MaxRestoreUploadBytes int64 = 1 << 30 // 1 GiB
	// maxUploadQuotaEntries 配额表内存上限。
	maxUploadQuotaEntries = 32768
)

type uploadQuotaEntry struct {
	used  int64
	reset time.Time
}

var (
	uploadQuotaMu      sync.Mutex
	uploadQuotaMap     = map[string]uploadQuotaEntry{}
	uploadQuotaCleanup time.Time
)

// AllowUploadBytes 在写入前占用 key 的每日上传额度。n 为即将写入的字节数。
// 返回 false 时调用方应拒绝上传并提示稍后再试。
func AllowUploadBytes(key string, n, limit int64) bool {
	if n <= 0 || limit <= 0 {
		return true
	}
	if len(key) > 256 {
		key = key[:256]
	}
	now := time.Now()
	uploadQuotaMu.Lock()
	defer uploadQuotaMu.Unlock()
	if now.Sub(uploadQuotaCleanup) > time.Minute {
		for k, e := range uploadQuotaMap {
			if now.After(e.reset) {
				delete(uploadQuotaMap, k)
			}
		}
		uploadQuotaCleanup = now
	}
	if _, exists := uploadQuotaMap[key]; !exists && len(uploadQuotaMap) >= maxUploadQuotaEntries {
		for k := range uploadQuotaMap {
			delete(uploadQuotaMap, k)
			break
		}
	}
	e := uploadQuotaMap[key]
	if now.After(e.reset) {
		e = uploadQuotaEntry{reset: now.Add(24 * time.Hour)}
	}
	if e.used > limit-n { // 同时避免 int64 溢出
		return false
	}
	e.used += n
	uploadQuotaMap[key] = e
	return true
}
