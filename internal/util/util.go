// Package util 通用工具：日志、随机串、bcrypt 密码、HMAC 会话、图形验证码、
// 图片转 WebP、上传保存、客户端 IP、HTML 清理等。
package util

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/jpeg" // 注册 JPEG 解码器
	"image/png"
	"io"
	"log"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	webpenc "github.com/HugoSmits86/nativewebp"
	"golang.org/x/crypto/bcrypt"
	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp" // 注册 WebP 解码器（帖子图/头像可上传 .webp）

	"clearlove/internal/config"
)

// ============ 日志 ============

// Log 统一日志输出（级别 + 时间前缀）
func Log(level, format string, args ...any) {
	log.SetFlags(log.Ldate | log.Ltime)
	log.Printf("[%s] %s", strings.ToUpper(level), fmt.Sprintf(format, args...))
}

// ============ 随机与密码 ============

// RandomHex 生成 n 字节的十六进制随机串
func RandomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// MaxPasswordBytes bcrypt 只接受 72 字节以内的输入；超长必须显式拒绝，
// 否则 GenerateFromPassword 返回错误、我们却写入了空哈希，账号将永远无法登录。
const MaxPasswordBytes = 72

// HashPassword bcrypt 加密密码。失败（空密码 / 超过 72 字节）返回空串，
// 调用方必须检查空串并提示用户，绝不能把空哈希写入数据库。
func HashPassword(p string) string {
	if p == "" || len(p) > MaxPasswordBytes {
		return ""
	}
	b, err := bcrypt.GenerateFromPassword([]byte(p), bcrypt.DefaultCost)
	if err != nil {
		return ""
	}
	return string(b)
}

// CheckPassword 校验密码
func CheckPassword(hash, p string) bool {
	if hash == "" || p == "" || len(p) > MaxPasswordBytes {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(p)) == nil
}

// ============ HMAC 签名会话（无状态，不依赖服务端存储） ============
//
// 用户与管理员会话使用不同的签名密钥（角色域分离），载荷中同时携带
// role + session_version。这样：
//   - 用户 Cookie 放进 clv_admin 也绝不会被识别为管理员；
//   - 修改/重置密码后递增 session_version，所有旧会话立即失效。

const (
	SessionRoleUser  = "user"
	SessionRoleAdmin = "admin"
)

type sessionClaims struct {
	UID  int64  `json:"uid"`
	Role string `json:"role"`
	Ver  int64  `json:"ver"`
	Exp  int64  `json:"exp"`
}

// sessionKey 按角色派生独立的 HMAC 密钥。
func sessionKey(role string) []byte {
	return []byte(config.Cfg.Secret + "|clearlove-session-v2|" + role)
}

// SignSessionRoleVersion 生成带角色与版本号的会话串。
func SignSessionRoleVersion(uid int64, role string, ver int64, dur time.Duration) string {
	if config.Cfg.Secret == "" || uid <= 0 || (role != SessionRoleUser && role != SessionRoleAdmin) || dur <= 0 {
		return ""
	}
	c := sessionClaims{UID: uid, Role: role, Ver: ver, Exp: time.Now().Add(dur).Unix()}
	payload, _ := json.Marshal(c)
	mac := hmac.New(sha256.New, sessionKey(role))
	mac.Write(payload)
	return base64.RawURLEncoding.EncodeToString(payload) + "." + hex.EncodeToString(mac.Sum(nil))
}

// SignSession 兼容旧测试/调用：生成普通用户角色、版本 0 的会话。
func SignSession(uid int64, dur time.Duration) string {
	return SignSessionRoleVersion(uid, SessionRoleUser, 0, dur)
}

// VerifySessionRoleVersion 校验会话签名、角色与有效期，返回用户 ID 与版本号。
func VerifySessionRoleVersion(val, role string) (int64, int64, bool) {
	if config.Cfg.Secret == "" || val == "" || (role != SessionRoleUser && role != SessionRoleAdmin) {
		return 0, 0, false
	}
	parts := strings.SplitN(val, ".", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return 0, 0, false
	}
	mac := hmac.New(sha256.New, sessionKey(role))
	mac.Write(payload)
	if !hmac.Equal([]byte(hex.EncodeToString(mac.Sum(nil))), []byte(parts[1])) {
		return 0, 0, false
	}
	var c sessionClaims
	if err := json.Unmarshal(payload, &c); err != nil || c.Exp < time.Now().Unix() ||
		c.UID <= 0 || c.Role != role {
		return 0, 0, false
	}
	return c.UID, c.Ver, true
}

// VerifySession 兼容旧调用：只接受普通用户角色。
func VerifySession(val string) (int64, bool) {
	uid, _, ok := VerifySessionRoleVersion(val, SessionRoleUser)
	return uid, ok
}

// ============ 邮件退订令牌 ============

// UnsubscribeToken 生成邮件退订链接的一次性令牌（HMAC 防伪造）。
func UnsubscribeToken(uid int64) string {
	if uid <= 0 || config.Cfg.Secret == "" {
		return ""
	}
	payload := strconv.FormatInt(uid, 10)
	mac := hmac.New(sha256.New, []byte(config.Cfg.Secret+"|clearlove-unsubscribe"))
	mac.Write([]byte(payload))
	return payload + "." + hex.EncodeToString(mac.Sum(nil))
}

// ParseUnsubscribeToken 校验退订令牌，返回用户 ID。
func ParseUnsubscribeToken(token string) (int64, bool) {
	parts := strings.SplitN(strings.TrimSpace(token), ".", 2)
	if len(parts) != 2 || config.Cfg.Secret == "" {
		return 0, false
	}
	uid, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || uid <= 0 {
		return 0, false
	}
	mac := hmac.New(sha256.New, []byte(config.Cfg.Secret+"|clearlove-unsubscribe"))
	mac.Write([]byte(parts[0]))
	if !hmac.Equal([]byte(hex.EncodeToString(mac.Sum(nil))), []byte(parts[1])) {
		return 0, false
	}
	return uid, true
}

// ============ 路径与远程地址安全 ============

// SafePathSegment 校验一个名称可以安全地作为单层目录名使用。
// 拒绝空值、. / ..、路径分隔符、盘符、控制字符与隐藏前缀。
func SafePathSegment(name string) (string, bool) {
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return "", false
	}
	if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "-") {
		return "", false
	}
	if strings.ContainsAny(name, "/\\:\x00\r\n\t") {
		return "", false
	}
	if filepath.Base(name) != name {
		return "", false
	}
	if len([]byte(name)) > 100 {
		return "", false
	}
	return name, true
}

// IsMediaPath 判断路径是否为帖子媒体（/uploads/<日期>/<文件>）。
// 头像、名片封面、插件素材等目录不允许挂到帖子上，避免借删除帖子删除他人文件。
func IsMediaPath(p string) bool {
	const prefix = "/uploads/"
	if !strings.HasPrefix(p, prefix) {
		return false
	}
	rest := strings.TrimPrefix(p, prefix)
	if rest == "" || strings.Contains(rest, "..") || strings.Contains(rest, "\\") ||
		strings.Contains(rest, "\x00") || strings.Contains(rest, "//") {
		return false
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 2 {
		return false // 只允许 /uploads/<子目录>/<文件>，不允许多级或根目录文件
	}
	switch strings.ToLower(parts[0]) {
	case "avatars", "cards", "plugins", "themes", "bg":
		return false
	}
	ext := strings.ToLower(filepath.Ext(parts[1]))
	return IsImageExt(ext) || IsVideoExt(ext)
}

// SecureRemoteURL 校验后台可配置的远程地址：只允许 HTTPS（本机回环可 http），
// 且不允许 userinfo、控制字符等危险形态。
func SecureRemoteURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return errors.New("地址为空")
	}
	if strings.ContainsAny(raw, "\x00\r\n\t") {
		return errors.New("地址包含非法字符")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("地址格式无效")
	}
	if u.User != nil || u.Host == "" || u.Hostname() == "" {
		return errors.New("地址格式无效")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		host := strings.ToLower(u.Hostname())
		if host == "localhost" || host == "127.0.0.1" || host == "::1" {
			return nil
		}
		return errors.New("仅允许 HTTPS 地址")
	default:
		return errors.New("仅支持 http/https 地址")
	}
}

// ============ 图形验证码（纯数字4位，SVG 输出，内存过期存储） ============

type captchaEntry struct {
	Code string
	Exp  int64
}

var captchas sync.Map

func init() {
	// 定期回收过期验证码，防止匿名刷 /api/captcha 导致内存无限增长
	go func() {
		for {
			time.Sleep(5 * time.Minute)
			now := time.Now().Unix()
			captchas.Range(func(k, v any) bool {
				if e, ok := v.(captchaEntry); ok && e.Exp <= now {
					captchas.Delete(k)
				}
				return true
			})
		}
	}()
}

// NewCaptcha 生成验证码，返回 ID 与可直接插入 DOM 的图片标签。
// 编码为 PNG 而不是可直接解析的 SVG：旧实现把每个数字的七段路径原样返回，
// 脚本无需 OCR 就能还原答案，验证码形同虚设。
func NewCaptcha() (string, string) {
	b := make([]byte, 2)
	_, _ = rand.Read(b)
	code := fmt.Sprintf("%04d", (int(b[0])<<8|int(b[1]))%10000)
	id := RandomHex(8)
	captchas.Store(id, captchaEntry{Code: code, Exp: time.Now().Add(5 * time.Minute).Unix()})
	img := captchaPNG(code)
	tag := `<img src="data:image/png;base64,` + base64.StdEncoding.EncodeToString(img) +
		`" width="120" height="44" alt="验证码" draggable="false" style="display:block;border-radius:6px">`
	return id, tag
}

// VerifyCaptcha 校验并消费验证码（一次性；原子取出+删除，防并发重放）
func VerifyCaptcha(id, code string) bool {
	v, ok := captchas.LoadAndDelete(id)
	if !ok {
		return false
	}
	e := v.(captchaEntry)
	return e.Exp > time.Now().Unix() && e.Code == strings.TrimSpace(code)
}

// captchaSegments 七段数码管：每个数字由若干线段组成。
// 验证码用 <path> 绘制而不是 <text>，脚本无法直接从 SVG 中提取明文数字。
var captchaSegments = map[byte][]string{
	'0': {"a", "b", "c", "d", "e", "f"},
	'1': {"b", "c"},
	'2': {"a", "b", "g", "e", "d"},
	'3': {"a", "b", "g", "c", "d"},
	'4': {"f", "g", "b", "c"},
	'5': {"a", "f", "g", "c", "d"},
	'6': {"a", "f", "g", "e", "c", "d"},
	'7': {"a", "b", "c"},
	'8': {"a", "b", "c", "d", "e", "f", "g"},
	'9': {"a", "b", "c", "d", "f", "g"},
}

// segmentPoint 返回单个线段端点的局部坐标（宽 18、高 34 的数字单元）。
func segmentPoint(seg string, x, y float64) (float64, float64, float64, float64) {
	left, right := x, x+18
	top, mid, bottom := y, y+17, y+34
	switch seg {
	case "a":
		return left + 3, top, right - 3, top
	case "b":
		return right, top + 3, right, mid - 3
	case "c":
		return right, mid + 3, right, bottom - 3
	case "d":
		return left + 3, bottom, right - 3, bottom
	case "e":
		return left, mid + 3, left, bottom - 3
	case "f":
		return left, top + 3, left, mid - 3
	default: // g
		return left + 3, mid, right - 3, mid
	}
}

// captchaPNG 把 4 位数字渲染为带旋转/错切/噪声的 PNG。
// 与直接输出路径的 SVG 不同，答案不再以机器可分离的形式返回。
func captchaPNG(code string) []byte {
	const w, h = 128, 44
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	bg := color.RGBA{246, 247, 251, 255}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, bg)
		}
	}
	palette := []color.RGBA{
		{224, 85, 117, 255}, {91, 141, 239, 255}, {58, 166, 117, 255}, {199, 123, 63, 255},
	}
	seed := time.Now().UnixNano()
	noise := color.RGBA{170, 175, 195, 160}
	for i := 0; i < 6; i++ {
		x1, y1 := rand01(seed+int64(i)*17)*w, rand01(seed+int64(i)*3)*h
		x2, y2 := rand01(seed+int64(i)*11)*w, rand01(seed+int64(i)*13)*h
		drawThickLine(img, x1, y1, x2, y2, 1, noise)
	}
	for i := 0; i < 90; i++ {
		x := int(rand01(seed+int64(i)*29) * w)
		y := int(rand01(seed+int64(i)*31) * h)
		img.SetRGBA(x, y, noise)
	}
	for i := 0; i < 4 && i < len(code); i++ {
		x := 10 + float64(i)*29
		y := 5 + rand01(seed+int64(i)*5)*5
		angle := (rand01(seed+int64(i)*7) - 0.5) * 0.42
		shear := (rand01(seed+int64(i)*37) - 0.5) * 0.28
		cx, cy := x+9, y+17
		col := palette[i%len(palette)]
		for _, seg := range captchaSegments[code[i]] {
			x1, y1, x2, y2 := segmentPoint(seg, x, y)
			x1, y1 = captchaTransform(x1, y1, cx, cy, angle, shear, seed+int64(i))
			x2, y2 = captchaTransform(x2, y2, cx, cy, angle, shear, seed+int64(i))
			drawThickLine(img, x1, y1, x2, y2, 2.2, col)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

// captchaTransform 对单个数字的线段做旋转 + 错切 + 轻微抖动。
func captchaTransform(x, y, cx, cy, angle, shear float64, seed int64) (float64, float64) {
	dx, dy := x-cx, y-cy
	dx += dy * shear
	xr := dx*math.Cos(angle) - dy*math.Sin(angle)
	yr := dx*math.Sin(angle) + dy*math.Cos(angle)
	return cx + xr + (rand01(seed*13+int64(x*7)) - 0.5), cy + yr + (rand01(seed*17+int64(y*5)) - 0.5)
}

// drawThickLine 以圆点采样画一条指定粗细的线段（无抗锯齿，足够验证码使用）。
func drawThickLine(img *image.RGBA, x1, y1, x2, y2, radius float64, c color.RGBA) {
	dx, dy := x2-x1, y2-y1
	steps := int(math.Hypot(dx, dy)*2) + 1
	for i := 0; i <= steps; i++ {
		t := float64(i) / float64(steps)
		px, py := x1+dx*t, y1+dy*t
		r := int(math.Ceil(radius))
		for oy := -r; oy <= r; oy++ {
			for ox := -r; ox <= r; ox++ {
				if float64(ox*ox+oy*oy) > radius*radius {
					continue
				}
				img.SetRGBA(int(px)+ox, int(py)+oy, c)
			}
		}
	}
}

// rand01 由种子产生稳定的 [0,1) 伪随机数
func rand01(seed int64) float64 {
	h := sha256.Sum256([]byte(fmt.Sprint(seed)))
	n := int64(h[0])<<24 | int64(h[1])<<16 | int64(h[2])<<8 | int64(h[3])
	return math.Abs(float64(n)) / float64(1<<32)
}

// ============ HTML 清理（防 XSS：剥离全部标签与首尾空白） ============

var tagRe = regexp.MustCompile(`<[^>]*>`)
var ctrlRe = regexp.MustCompile(`[\x00-\x08\x0b\x0c\x0e-\x1f]`)

// StripHTML 移除 HTML 标签与控制字符，保留换行
func StripHTML(s string) string {
	s = ctrlRe.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.TrimSpace(tagRe.ReplaceAllString(s, ""))
}

// ============ 图片转 WebP 与上传保存 ============

const maxImageDim = 1600 // 图片最长边超过则等比缩小

// maxDecodePixels 单张图片允许解码的最大像素数。
// 先读图片头再解码，防止几 MB 的“解压炸弹”在解码阶段耗尽内存。
const maxDecodePixels int64 = 25_000_000

// checkImageConfig 只解析图片头，拒绝异常尺寸（含宽高乘积溢出）。
func checkImageConfig(data []byte) error {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("图片解码失败: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 ||
		int64(cfg.Width)*int64(cfg.Height) > maxDecodePixels {
		return fmt.Errorf("图片尺寸过大（最多 %d 万像素）", maxDecodePixels/10000)
	}
	return nil
}

// ImageToWebP 解码任意已注册格式图片，缩放后编码为 WebP（有损，质量80）
func ImageToWebP(data []byte) ([]byte, error) {
	if err := checkImageConfig(data); err != nil {
		return nil, err
	}
	img, err := decodeImageData(data)
	if err != nil {
		return nil, fmt.Errorf("图片解码失败: %w", err)
	}
	img = orientImage(data, img)
	b := img.Bounds()
	if b.Dx() > maxImageDim || b.Dy() > maxImageDim {
		scale := math.Min(float64(maxImageDim)/float64(b.Dx()), float64(maxImageDim)/float64(b.Dy()))
		dst := image.NewNRGBA(image.Rect(0, 0, int(float64(b.Dx())*scale), int(float64(b.Dy())*scale)))
		xdraw.CatmullRom.Scale(dst, dst.Bounds(), img, b, xdraw.Over, nil)
		img = dst
		b = img.Bounds()
	}
	// 统一转为 NRGBA 以满足编码器要求
	if n, ok := img.(*image.NRGBA); ok {
		// 直接复用
		var buf bytes.Buffer
		if err := webpenc.Encode(&buf, n, &webpenc.Options{UseExtendedFormat: false}); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}
	n := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(n, n.Bounds(), img, b.Min, draw.Src)
	var buf bytes.Buffer
	if err := webpenc.Encode(&buf, n, &webpenc.Options{UseExtendedFormat: false}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

var imageExts = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true}
var videoExts = map[string]bool{".mp4": true, ".webm": true, ".mov": true, ".m4v": true}

// 上传限制常量
const (
	MaxImageSize = 10 << 20 // 单张图片 10MB
	MaxVideoSize = 70 << 20 // 单个视频 70MB
	MaxImages    = 15       // 图片数量上限
	MaxVideos    = 3        // 视频数量上限
)

// IsImageExt 是否为受支持的图片扩展名
func IsImageExt(ext string) bool { return imageExts[strings.ToLower(ext)] }

// IsVideoExt 是否为受支持的视频扩展名
func IsVideoExt(ext string) bool { return videoExts[strings.ToLower(ext)] }

// VideoHeaderValid 校验视频文件头是否属于声明的容器格式。
// 仅凭扩展名保存会让 HTML/JS 以 .mp4 落盘，再借未知 MIME 映射被当作
// text/html 提供，形成同源存储型 XSS。
func VideoHeaderValid(head []byte, ext string) bool {
	if len(head) < 12 {
		return false
	}
	switch strings.ToLower(ext) {
	case ".webm":
		return head[0] == 0x1A && head[1] == 0x45 && head[2] == 0xDF && head[3] == 0xA3
	case ".mp4", ".m4v", ".mov":
		// ISO BMFF：前 4 字节为 box 长度，紧接着是 box 类型。
		box := string(head[4:8])
		switch box {
		case "ftyp", "moov", "mdat", "free", "wide", "skip":
			return true
		}
		return false
	default:
		return false
	}
}

// ValidImageReader 用图片头校验内容确实是受支持的图片（不完整解码）。
func ValidImageReader(r io.Reader) bool {
	_, _, err := image.DecodeConfig(r)
	return err == nil
}

// SaveImage 保存上传图片（自动转 WebP），返回可访问 URL 路径
func SaveImage(fh *multipart.FileHeader) (string, error) {
	if fh.Size > MaxImageSize {
		return "", fmt.Errorf("单张图片不能超过 10MB")
	}
	ext := strings.ToLower(filepath.Ext(fh.Filename))
	if !imageExts[ext] {
		return "", fmt.Errorf("不支持的图片格式: %s", ext)
	}
	f, err := fh.Open()
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io_ReadAll(f)
	if err != nil {
		return "", err
	}
	webp, err := ImageToWebP(data)
	if err != nil {
		return "", err
	}
	return writeToUpload(webp, ".webp")
}

// SaveImageBytes 保存内存中的图片数据（自动转 WebP），返回可访问 URL 路径。
// 供插件运行时（clv.media.saveImage）等无法拿到 multipart.FileHeader 的场景使用。
func SaveImageBytes(data []byte) (string, error) {
	if len(data) > MaxImageSize {
		return "", fmt.Errorf("单张图片不能超过 10MB")
	}
	webp, err := ImageToWebP(data)
	if err != nil {
		return "", err
	}
	return writeToUpload(webp, ".webp")
}

// SaveVideo 保存上传视频（校验大小与扩展名），返回可访问 URL 路径
func SaveVideo(fh *multipart.FileHeader) (string, error) {
	if fh.Size > MaxVideoSize {
		return "", fmt.Errorf("单个视频不能超过 70MB")
	}
	ext := strings.ToLower(filepath.Ext(fh.Filename))
	if !videoExts[ext] {
		return "", fmt.Errorf("不支持的视频格式: %s", ext)
	}
	f, err := fh.Open()
	if err != nil {
		return "", err
	}
	defer f.Close()
	head := make([]byte, 12)
	if _, err := io.ReadFull(f, head); err != nil || !VideoHeaderValid(head, ext) {
		return "", fmt.Errorf("视频文件内容与扩展名 %s 不匹配", ext)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	return saveStream(f, ext)
}

// SaveVideoBytes 保存内存中的视频数据（校验扩展名与大小），返回可访问 URL 路径。
// 供插件运行时（clv.media.saveVideo）使用。
func SaveVideoBytes(data []byte, filename string) (string, error) {
	if len(data) > MaxVideoSize {
		return "", fmt.Errorf("单个视频不能超过 70MB")
	}
	ext := strings.ToLower(filepath.Ext(filename))
	if !videoExts[ext] {
		return "", fmt.Errorf("不支持的视频格式: %s", ext)
	}
	head := data
	if len(head) > 12 {
		head = head[:12]
	}
	if !VideoHeaderValid(head, ext) {
		return "", fmt.Errorf("视频文件内容与扩展名 %s 不匹配", ext)
	}
	return writeToUpload(data, ext)
}

func saveStream(f multipart.File, ext string) (string, error) {
	sub := time.Now().UTC().Format("20060102")
	dir := filepath.Join(config.Cfg.UploadDir, sub)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	name := RandomHex(8) + ext
	dst, err := os.Create(filepath.Join(dir, name))
	if err != nil {
		return "", err
	}
	defer dst.Close()
	if _, err := dst.ReadFrom(f); err != nil {
		return "", err
	}
	return "/uploads/" + sub + "/" + name, nil
}

func writeToUpload(data []byte, ext string) (string, error) {
	sub := time.Now().UTC().Format("20060102")
	dir := filepath.Join(config.Cfg.UploadDir, sub)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	name := RandomHex(8) + ext
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
		return "", err
	}
	return "/uploads/" + sub + "/" + name, nil
}

// 头像统一输出尺寸（正方形，256px 足够 2x/3x 屏幕展示）
const avatarSize = 256

// maxAvatarPixels 头像源图最大像素数（与通用解码上限一致）
const maxAvatarPixels = maxDecodePixels

// SaveAvatar 保存用户头像：解码 -> 居中裁成正方形 -> 缩放 -> WebP。
// 前端虽然已经做过可视化裁剪，服务端仍再裁一次，防止绕过或比例不符。
func SaveAvatar(fh *multipart.FileHeader) (string, error) {
	if fh.Size > MaxImageSize {
		return "", fmt.Errorf("头像图片不能超过 10MB")
	}
	ext := strings.ToLower(filepath.Ext(fh.Filename))
	if !imageExts[ext] {
		return "", fmt.Errorf("不支持的图片格式: %s", ext)
	}
	f, err := fh.Open()
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io_ReadAll(f)
	if err != nil {
		return "", err
	}
	return SaveAvatarBytes(data)
}

// SaveAvatarBytes 把内存中的图片保存为正方形头像，返回 /uploads/avatars/xxx.webp。
// 供上传接口与测试复用。
func SaveAvatarBytes(data []byte) (string, error) {
	if len(data) > MaxImageSize {
		return "", fmt.Errorf("头像图片不能超过 10MB")
	}
	// 先只看头部尺寸，避免超大图片解码时把内存打满（解压炸弹）
	if err := checkImageConfig(data); err != nil {
		return "", err
	}
	img, err := decodeImageData(data)
	if err != nil {
		return "", fmt.Errorf("图片解码失败: %w", err)
	}
	img = orientImage(data, img)
	square := squareImage(img, avatarSize)
	var buf bytes.Buffer
	if err := webpenc.Encode(&buf, square, &webpenc.Options{UseExtendedFormat: false}); err != nil {
		return "", fmt.Errorf("头像编码失败: %w", err)
	}
	return writeAvatar(buf.Bytes())
}

// squareImage 居中裁出正方形并等比缩放到 dim×dim。
func squareImage(src image.Image, dim int) *image.NRGBA {
	b := src.Bounds()
	side := b.Dx()
	if b.Dy() < side {
		side = b.Dy()
	}
	if side <= 0 {
		side = 1
	}
	x0 := b.Min.X + (b.Dx()-side)/2
	y0 := b.Min.Y + (b.Dy()-side)/2
	dst := image.NewNRGBA(image.Rect(0, 0, dim, dim))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src,
		image.Rect(x0, y0, x0+side, y0+side), draw.Src, nil)
	return dst
}

// writeAvatar 写入 uploads/avatars/<random>.webp
func writeAvatar(data []byte) (string, error) {
	dir := filepath.Join(config.Cfg.UploadDir, "avatars")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	name := RandomHex(8) + ".webp"
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
		return "", err
	}
	return "/uploads/avatars/" + name, nil
}

// SaveBackground 保存站点背景图到独立目录 /uploads/bg/。
// 背景图与帖子媒体分目录存放，删除旧背景时不会误删用户帖子里的媒体文件。
func SaveBackground(fh *multipart.FileHeader) (string, error) {
	if fh.Size > MaxImageSize {
		return "", fmt.Errorf("背景图片不能超过 10MB")
	}
	ext := strings.ToLower(filepath.Ext(fh.Filename))
	if !imageExts[ext] {
		return "", fmt.Errorf("不支持的图片格式: %s", ext)
	}
	f, err := fh.Open()
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io_ReadAll(f)
	if err != nil {
		return "", err
	}
	webp, err := ImageToWebP(data)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(config.Cfg.UploadDir, "bg")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	name := RandomHex(8) + ".webp"
	if err := os.WriteFile(filepath.Join(dir, name), webp, 0o644); err != nil {
		return "", err
	}
	return "/uploads/bg/" + name, nil
}

// RemoveBackground 仅删除 /uploads/bg/ 下的单层文件，避免把 theme_bg
// 设置成任意用户媒体后通过“更换背景/重置背景”删除他人帖子附件。
func RemoveBackground(urlPath string) {
	const prefix = "/uploads/bg/"
	if !strings.HasPrefix(urlPath, prefix) {
		return
	}
	name := strings.TrimPrefix(urlPath, prefix)
	if name == "" || strings.Contains(name, "..") || strings.ContainsAny(name, "/\\") {
		return
	}
	_ = os.Remove(filepath.Join(config.Cfg.UploadDir, "bg", name))
}

// RemoveAvatar 删除旧头像文件。只允许 /uploads/avatars/ 下的单层文件名，
// 避免误删其它上传文件或穿越目录。
func RemoveAvatar(urlPath string) {
	const prefix = "/uploads/avatars/"
	if !strings.HasPrefix(urlPath, prefix) {
		return
	}
	name := strings.TrimPrefix(urlPath, prefix)
	if name == "" || strings.Contains(name, "..") || strings.ContainsAny(name, "/\\") {
		return
	}
	_ = os.Remove(filepath.Join(config.Cfg.UploadDir, "avatars", name))
}

// UploadPath 把 /uploads/... 的公开路径映射为磁盘路径；非法路径返回 false。
func UploadPath(urlPath string) (string, bool) {
	if !IsMediaPath(urlPath) {
		return "", false
	}
	rel := strings.TrimPrefix(urlPath, "/uploads/")
	return filepath.Join(config.Cfg.UploadDir, filepath.FromSlash(rel)), true
}

// RemoveUpload 删除一个帖子媒体文件（medias.path 形如 /uploads/<日期>/<名>）。
// 只允许 IsMediaPath 认可的路径：头像、名片、插件素材等目录不能通过删除帖子被误删。
func RemoveUpload(urlPath string) {
	if p, ok := UploadPath(urlPath); ok {
		_ = os.Remove(p)
	}
}

// io_ReadAll 局部封装避免额外命名冲突
func io_ReadAll(r interface{ Read([]byte) (int, error) }) ([]byte, error) {
	var buf bytes.Buffer
	_, err := buf.ReadFrom(r)
	return buf.Bytes(), err
}

// ============ 请求辅助 ============

// ClientIP 提取客户端真实 IP。
// 只有直连对端是「显式配置的可信代理」（默认仅回环）时才解析代理头，
// 且从右向左取第一个不可信地址，避免客户端自带 X-Forwarded-For 伪造 IP。
func ClientIP(r *http.Request) string {
	remote := remoteIP(r)
	if !isTrustedProxy(remote) {
		return remote
	}
	if v := r.Header.Get("X-Forwarded-For"); v != "" {
		parts := strings.Split(v, ",")
		// 右侧是最近的代理，逐跳向左；跳过可信代理，返回第一个不可信地址。
		for i := len(parts) - 1; i >= 0; i-- {
			ip := strings.TrimSpace(parts[i])
			if net.ParseIP(ip) == nil {
				continue
			}
			if i == 0 || !isTrustedProxy(ip) {
				return ip
			}
		}
	}
	if v := strings.TrimSpace(r.Header.Get("X-Real-IP")); net.ParseIP(v) != nil {
		return v
	}
	return remote
}

// remoteIP 取 TCP 连接的直连对端地址（去掉端口）
func remoteIP(r *http.Request) string {
	host := r.RemoteAddr
	if i := strings.LastIndex(host, ":"); i > 0 {
		host = host[:i]
	}
	// 去掉 IPv6  zone/方括号
	host = strings.Trim(host, "[]")
	return host
}

// isTrustedProxy 判断直连对端是否为可信反向代理。
// 默认仅信任回环地址；非本机代理必须在 CLEARLOVE_TRUSTED_PROXIES 中显式列出，
// 否则任何内网用户都能伪造 X-Forwarded-For 绕过封禁与限流。
func isTrustedProxy(ip string) bool {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return false
	}
	if parsed.IsLoopback() {
		return true
	}
	for _, entry := range config.Cfg.TrustedProxies {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			if _, cidr, err := net.ParseCIDR(entry); err == nil && cidr.Contains(parsed) {
				return true
			}
			continue
		}
		if trusted := net.ParseIP(entry); trusted != nil && trusted.Equal(parsed) {
			return true
		}
	}
	return false
}

// IsHTTPS 判断当前请求是否为 HTTPS（含可信代理终止 TLS 的场景）。
func IsHTTPS(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	if isTrustedProxy(remoteIP(r)) {
		return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
	}
	return false
}

// FingerprintCookie 服务端签发的浏览器标识 Cookie。
// 客户端提交的 X-Fingerprint 可随意轮换，只作为启发式；签名 Cookie 更难伪造，
// 用于点赞去重、匿名封禁等场景。
const FingerprintCookie = "clv_fp"

func fingerprintMAC(v string) string {
	mac := hmac.New(sha256.New, []byte(config.Cfg.Secret+"|clearlove-fingerprint"))
	mac.Write([]byte(v))
	return hex.EncodeToString(mac.Sum(nil))
}

// NewSignedFingerprint 生成新的已签名指纹值。
func NewSignedFingerprint() string {
	if config.Cfg.Secret == "" {
		return ""
	}
	v := RandomHex(16)
	return v + "." + fingerprintMAC(v)
}

// validSignedFingerprint 校验签名 Cookie。
func validSignedFingerprint(val string) (string, bool) {
	parts := strings.SplitN(val, ".", 2)
	if len(parts) != 2 || len(parts[0]) != 32 {
		return "", false
	}
	if !hmac.Equal([]byte(fingerprintMAC(parts[0])), []byte(parts[1])) {
		return "", false
	}
	return parts[0], true
}

// FingerprintOf 获取请求的浏览器标识。优先使用服务端签名的 Cookie（前缀 "s:"），
// 否则回退到客户端提交的 X-Fingerprint / 表单字段（仅作启发式）。
func FingerprintOf(r *http.Request) string {
	if c, err := r.Cookie(FingerprintCookie); err == nil {
		if v, ok := validSignedFingerprint(c.Value); ok {
			return "s:" + v
		}
	}
	fp := r.Header.Get("X-Fingerprint")
	// 只读取已经解析过的表单，绝不在这里调用 FormValue/ParseForm：
	// 中间件对每个请求都会取指纹，提前解析 body 会让未认证请求无限制写临时文件。
	if fp == "" && r.Form != nil {
		fp = r.Form.Get("fingerprint")
	}
	fp = strings.TrimSpace(fp)
	if len(fp) > 128 {
		fp = fp[:128]
	}
	return fp
}

// 名片封面：按 3:1 居中裁切后压缩
const (
	cardCoverW = 1200
	cardCoverH = 400
)

// SaveCardCover 解码上传图片，居中裁成 3:1 并保存为 WebP。
func SaveCardCover(fh *multipart.FileHeader) (string, error) {
	if fh.Size > MaxImageSize {
		return "", fmt.Errorf("封面图片不能超过 10MB")
	}
	ext := strings.ToLower(filepath.Ext(fh.Filename))
	if !imageExts[ext] {
		return "", fmt.Errorf("不支持的图片格式: %s", ext)
	}
	f, err := fh.Open()
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io_ReadAll(f)
	if err != nil {
		return "", err
	}
	return SaveCardCoverBytes(data)
}

// SaveCardCoverBytes 内存图片 -> 1200×400 WebP，返回 /uploads/cards/xxx.webp。
func SaveCardCoverBytes(data []byte) (string, error) {
	if len(data) > MaxImageSize {
		return "", fmt.Errorf("封面图片不能超过 10MB")
	}
	if err := checkImageConfig(data); err != nil {
		return "", err
	}
	img, err := decodeImageData(data)
	if err != nil {
		return "", fmt.Errorf("图片解码失败: %w", err)
	}
	img = orientImage(data, img)
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	var sw, sh int
	if float64(w)/float64(h) > 3.0 {
		sh = h
		sw = int(float64(h) * 3.0)
	} else {
		sw = w
		sh = int(float64(w) / 3.0)
	}
	if sw < 1 {
		sw = 1
	}
	if sh < 1 {
		sh = 1
	}
	x0 := b.Min.X + (w-sw)/2
	y0 := b.Min.Y + (h-sh)/2
	dst := image.NewNRGBA(image.Rect(0, 0, cardCoverW, cardCoverH))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), img,
		image.Rect(x0, y0, x0+sw, y0+sh), draw.Src, nil)
	var buf bytes.Buffer
	if err := webpenc.Encode(&buf, dst, &webpenc.Options{UseExtendedFormat: false}); err != nil {
		return "", fmt.Errorf("封面编码失败: %w", err)
	}
	dir := filepath.Join(config.Cfg.UploadDir, "cards")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	name := RandomHex(8) + ".webp"
	if err := os.WriteFile(filepath.Join(dir, name), buf.Bytes(), 0o644); err != nil {
		return "", err
	}
	return "/uploads/cards/" + name, nil
}

// RemoveCardCover 删除旧封面，仅允许 /uploads/cards/ 下的单层文件名。
func RemoveCardCover(urlPath string) {
	const prefix = "/uploads/cards/"
	if !strings.HasPrefix(urlPath, prefix) {
		return
	}
	name := strings.TrimPrefix(urlPath, prefix)
	if name == "" || strings.Contains(name, "..") || strings.ContainsAny(name, "/\\") {
		return
	}
	_ = os.Remove(filepath.Join(config.Cfg.UploadDir, "cards", name))
}
