// 数据备份与恢复（SQLite 全量 zip；MySQL 使用 mysqldump）。
package handlers

import (
	"archive/zip"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	mysql "github.com/go-sql-driver/mysql"
	_ "modernc.org/sqlite"

	"clearlove/internal/config"
	"clearlove/internal/database"
	"clearlove/internal/models"
	"clearlove/internal/util"
)

// backupDBEntry 返回备份包中的 clearlove.db 条目，不存在时返回 nil。
func backupDBEntry(files []*zip.File) *zip.File {
	for _, f := range files {
		if strings.TrimPrefix(f.Name, "./") == "clearlove.db" {
			return f
		}
	}
	return nil
}

// AdminBackupPage 备份页。
func AdminBackupPage(w http.ResponseWriter, r *http.Request) {
	if a := requireSuper(w, r, models.PermSetting); a == nil {
		return
	}
	pending := filepath.Join(config.Cfg.DataDir, "pending-restore.zip")
	_, err := os.Stat(pending)
	Render(w, r, "admin_layout.html", "pg_admin_backup", map[string]any{
		"driver":      database.Driver,
		"pending":     err == nil,
		"sqlite":      database.Driver == "sqlite",
		"restored":    r.URL.Query().Get("restored") == "1",
		"pendingPath": pending,
	})
}

// AdminBackupDownload 下载备份 zip。
func AdminBackupDownload(w http.ResponseWriter, r *http.Request) {
	if a := requireSuper(w, r, models.PermSetting); a == nil {
		return
	}
	auditLog(r, "backup_download", "", "下载站点备份")
	name := "clearlove-backup-" + time.Now().Format("20060102-150405") + ".zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
	zw := zip.NewWriter(w)
	defer zw.Close()

	if database.Driver == "sqlite" {
		// 先把 WAL 合并进主库，保证备份文件自洽。
		_, _ = database.DB.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		if err := addZipFile(zw, database.SQLitePath(), "clearlove.db"); err != nil {
			util.Log("error", "备份数据库失败: %v", err)
		}
		if err := addZipFile(zw, config.Cfg.File(), "config.json"); err != nil && !os.IsNotExist(err) {
			util.Log("warn", "备份配置失败: %v", err)
		}
		if err := addZipDir(zw, config.Cfg.UploadDir, "uploads"); err != nil {
			util.Log("warn", "备份上传目录失败: %v", err)
		}
		_ = addZipText(zw, "README.txt", "恢复：停止服务后运行 ./clearlove restore <本压缩包>，再启动服务。\n配置文件包含站点密钥，请妥善保管。\n")
		return
	}
	// MySQL：调用 mysqldump，避免自行拼装 SQL 造成转义错误。
	if err := dumpMySQL(zw); err != nil {
		util.Log("error", "MySQL 备份失败: %v", err)
		_ = addZipText(zw, "ERROR.txt", err.Error())
	}
}

// AdminBackupRestore 上传备份包，验证后保存为待恢复文件（需停服执行 CLI）。
func AdminBackupRestore(w http.ResponseWriter, r *http.Request) {
	if a := requireSuper(w, r, models.PermSetting); a == nil {
		return
	}
	if database.Driver != "sqlite" {
		http.Error(w, "在线恢复目前仅支持 SQLite；MySQL 请使用 mysqldump/mysql 命令行恢复", http.StatusBadRequest)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, util.MaxRestoreUploadBytes)
	f, fh, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "请选择备份压缩包", http.StatusBadRequest)
		return
	}
	defer f.Close()
	tmp, err := os.CreateTemp(config.Cfg.DataDir, "restore-*.zip")
	if err != nil {
		http.Error(w, "创建临时文件失败", http.StatusInternalServerError)
		return
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := io.Copy(tmp, io.LimitReader(f, util.MaxRestoreUploadBytes)); err != nil {
		tmp.Close()
		http.Error(w, "读取备份包失败", http.StatusBadRequest)
		return
	}
	tmp.Close()
	if fh.Size > util.MaxRestoreUploadBytes {
		http.Error(w, "备份包不能超过 1GB", http.StatusBadRequest)
		return
	}
	if err := validateBackupZip(tmpPath); err != nil {
		http.Error(w, "备份包校验失败："+err.Error(), http.StatusBadRequest)
		return
	}
	pending := filepath.Join(config.Cfg.DataDir, "pending-restore.zip")
	if err := os.Rename(tmpPath, pending); err != nil {
		http.Error(w, "保存待恢复文件失败", http.StatusInternalServerError)
		return
	}
	auditLog(r, "backup_restore_upload", pending, "上传待恢复备份包")
	http.Redirect(w, r, "/admin/backup?restored=1", http.StatusSeeOther)
}

const (
	maxBackupEntries      = 20000
	maxBackupFileBytes    = 256 << 20 // 单个条目
	maxBackupTotalBytes   = 2 << 30   // 解压后总量（防 zip 炸弹）
	maxBackupDatabaseSize = 512 << 20
)

// checkZipLimits 限制备份包条目数量与解压后体积，防止 zip 炸弹拖垮磁盘/内存。
func checkZipLimits(files []*zip.File) error {
	if len(files) > maxBackupEntries {
		return fmt.Errorf("压缩包条目过多")
	}
	var total uint64
	for _, f := range files {
		if f.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("压缩包内含符号链接")
		}
		if f.FileInfo().IsDir() {
			continue
		}
		if f.UncompressedSize64 > maxBackupFileBytes {
			return fmt.Errorf("压缩包内文件 %s 过大", f.Name)
		}
		total += f.UncompressedSize64
		if total > maxBackupTotalBytes {
			return fmt.Errorf("压缩包解压后总大小超过上限")
		}
	}
	return nil
}

// validateBackupZip 校验 zip 内存在可打开的 SQLite 数据库。
func validateBackupZip(zipPath string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("不是有效的 zip")
	}
	defer zr.Close()
	if err := checkZipLimits(zr.File); err != nil {
		return err
	}
	dbFile := backupDBEntry(zr.File)
	if dbFile == nil {
		return fmt.Errorf("压缩包中缺少 clearlove.db")
	}
	if dbFile.UncompressedSize64 > maxBackupDatabaseSize {
		return fmt.Errorf("数据库文件过大")
	}
	rc, err := dbFile.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	head := make([]byte, 16)
	if _, err := io.ReadFull(rc, head); err != nil || string(head) != "SQLite format 3\x00" {
		return fmt.Errorf("clearlove.db 不是有效的 SQLite 数据库")
	}
	return nil
}

func addZipFile(zw *zip.Writer, src, name string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	h, err := zip.FileInfoHeader(info)
	if err != nil {
		return err
	}
	h.Name = name
	h.Method = zip.Deflate
	dst, err := zw.CreateHeader(h)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, f)
	return err
}

func addZipDir(zw *zip.Writer, root, prefix string) error {
	if _, err := os.Stat(root); err != nil {
		return nil // 目录不存在视为空
	}
	return filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() {
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		return addZipFile(zw, p, prefix+"/"+filepath.ToSlash(rel))
	})
}

func addZipText(zw *zip.Writer, name, text string) error {
	w, err := zw.Create(name)
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, text)
	return err
}

// dumpMySQL 使用 mysqldump 导出数据库到 zip。
func dumpMySQL(zw *zip.Writer) error {
	bin, err := exec.LookPath("mysqldump")
	if err != nil {
		return fmt.Errorf("未找到 mysqldump，请在服务器安装 MySQL 客户端后重试")
	}
	cfg, err := mysql.ParseDSN(config.Cfg.MySQLDsn)
	if err != nil {
		return fmt.Errorf("解析数据库连接失败: %w", err)
	}
	host, port := cfg.Addr, "3306"
	if i := strings.LastIndex(host, ":"); i > 0 {
		host, port = host[:i], host[i+1:]
	}
	args := []string{
		"--host=" + host, "--port=" + port, "--user=" + cfg.User,
		"--single-transaction", "--default-character-set=utf8mb4", cfg.DBName,
	}
	cmd := exec.Command(bin, args...)
	if cfg.Passwd != "" {
		cmd.Env = append(os.Environ(), "MYSQL_PWD="+cfg.Passwd)
	}
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("mysqldump 执行失败: %v", err)
	}
	w, err := zw.Create("database.sql")
	if err != nil {
		return err
	}
	_, err = w.Write(out)
	return err
}

// RestoreFromZip 在服务停止后由 CLI 调用：替换 SQLite 数据库并恢复上传目录。
func RestoreFromZip(zipPath string) error {
	if config.Cfg.DBType != "sqlite" && config.Cfg.DBType != "" {
		return fmt.Errorf("当前配置使用 MySQL，请用 mysql 命令行恢复 database.sql")
	}
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("打开备份包失败: %w", err)
	}
	defer zr.Close()
	if err := checkZipLimits(zr.File); err != nil {
		return err
	}
	dbFile := backupDBEntry(zr.File)
	if dbFile == nil {
		return fmt.Errorf("备份包中缺少 clearlove.db")
	}
	if dbFile.UncompressedSize64 > maxBackupDatabaseSize {
		return fmt.Errorf("数据库文件过大")
	}
	dbPath := database.SQLitePath()
	backup := dbPath + ".before-restore-" + time.Now().Format("20060102-150405")
	if _, err := os.Stat(dbPath); err == nil {
		if err := os.Rename(dbPath, backup); err != nil {
			return fmt.Errorf("备份现有数据库失败: %w", err)
		}
	}
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")
	rc, err := dbFile.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return err
	}
	dst, err := os.OpenFile(dbPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, io.LimitReader(rc, maxBackupDatabaseSize+1)); err != nil {
		dst.Close()
		return err
	}
	dst.Close()
	// 校验恢复后的数据库可读
	test, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return err
	}
	var n int
	if err := test.QueryRow("SELECT COUNT(1) FROM sqlite_master").Scan(&n); err != nil {
		test.Close()
		return fmt.Errorf("恢复后的数据库无法读取: %w", err)
	}
	test.Close()
	// 恢复上传目录（仅写 uploads/ 前缀，拒绝路径穿越）
	base := filepath.Clean(config.Cfg.UploadDir)
	var restoredBytes int64
	for _, f := range zr.File {
		name := filepath.ToSlash(strings.TrimPrefix(f.Name, "./"))
		if !strings.HasPrefix(name, "uploads/") || f.FileInfo().IsDir() || strings.Contains(name, "..") {
			continue
		}
		target := filepath.Join(base, filepath.FromSlash(strings.TrimPrefix(name, "uploads/")))
		if rel, err := filepath.Rel(base, target); err != nil || rel == ".." ||
			strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			continue
		}
		out, err := os.Create(target)
		if err == nil {
			n, _ := io.Copy(out, io.LimitReader(rc, 100<<20))
			out.Close()
			restoredBytes += n
			if restoredBytes > maxBackupTotalBytes {
				rc.Close()
				return fmt.Errorf("恢复内容超过大小上限")
			}
		}
		rc.Close()
	}
	return nil
}
