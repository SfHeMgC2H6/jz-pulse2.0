// 视频转码：后台开启且服务器安装 ffmpeg 时，把上传视频统一转为 H.264 MP4。
package handlers

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"clearlove/internal/models"
	"clearlove/internal/util"
)

// maybeTranscodeVideo 尝试把 /uploads/... 视频转为 720p MP4。
// 未开启、未安装 ffmpeg 或转码失败时返回原路径，不影响发布。
func maybeTranscodeVideo(urlPath string) (string, error) {
	if models.GetSetting("video_transcode") != "1" {
		return urlPath, nil
	}
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		util.Log("warn", "已开启视频转码但未找到 ffmpeg，保留原始视频")
		return urlPath, nil
	}
	src, ok := util.UploadPath(urlPath)
	if !ok {
		return urlPath, nil
	}
	dir := filepath.Dir(src)
	tmp := filepath.Join(dir, ".tx-"+util.RandomHex(6)+".mp4")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-y", "-i", src,
		"-vf", "scale='min(1280,iw)':-2", "-c:v", "libx264", "-preset", "veryfast",
		"-crf", "23", "-c:a", "aac", "-movflags", "+faststart", tmp)
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(tmp)
		util.Log("warn", "视频转码失败（保留原视频）: %v %s", err, strings.TrimSpace(string(out)))
		return urlPath, nil
	}
	name := util.RandomHex(8) + ".mp4"
	dst := filepath.Join(dir, name)
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return urlPath, nil
	}
	rel, err := filepath.Rel(filepath.Join(filepath.Dir(filepath.Dir(src))), dst)
	if err != nil {
		_ = os.Remove(dst)
		return urlPath, nil
	}
	newURL := "/uploads/" + filepath.ToSlash(rel)
	if newURL != urlPath {
		util.RemoveUpload(urlPath)
	}
	return newURL, nil
}
