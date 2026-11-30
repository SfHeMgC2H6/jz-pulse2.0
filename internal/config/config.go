// Package config 负责全局配置的加载与持久化。
// 安装状态通过 data/config.json 标记，首次启动（无该文件）自动进入安装向导。
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Version 当前应用版本号，用于检查更新
const Version = "2.2.0"

// Cfg 全局配置单例
var Cfg Config

// Config 持久化到 data/config.json 的配置项
type Config struct {
	Installed       bool     `json:"installed"`         // 是否已完成安装
	DBType          string   `json:"db_type"`           // sqlite | mysql
	SQLitePath      string   `json:"sqlite_path"`       // SQLite 文件路径
	MySQLDsn        string   `json:"mysql_dsn"`         // MySQL DSN
	Secret          string   `json:"secret"`            // 会话签名密钥
	DataDir         string   `json:"data_dir"`          // 数据目录
	UploadDir       string   `json:"upload_dir"`        // 上传目录
	Version         string   `json:"version"`           // 安装时的程序版本
	TrustedProxies  []string `json:"trusted_proxies"`   // 可信反向代理 IP/CIDR（默认仅回环）
	InstallToken    string   `json:"-"`                 // 一次性安装令牌（环境变量注入，不落盘）
	SharedRateLimit bool     `json:"shared_rate_limit"` // 多实例部署时使用数据库共享限流
}

// dir 返回数据目录（默认 ./data）
func (c *Config) dir() string {
	if c.DataDir == "" {
		return "data"
	}
	return c.DataDir
}

// File 配置文件完整路径
func (c *Config) File() string {
	return filepath.Join(c.dir(), "config.json")
}

// Load 启动时加载配置；文件不存在则保持未安装状态。
// 目录可用环境变量覆盖，方便单二进制部署到任意位置：
//
//	CLEARLOVE_DATA_DIR   data 目录（默认 ./data）
//	CLEARLOVE_UPLOAD_DIR uploads 目录（默认 ./uploads）
func Load() {
	Cfg = Config{DataDir: "data", UploadDir: "uploads", Version: Version}
	// 先用环境变量确定目录，才能在正确的路径读取 config.json
	applyEnvDirs()
	if b, err := os.ReadFile(Cfg.File()); err == nil {
		if err := json.Unmarshal(b, &Cfg); err != nil {
			// 配置损坏时不能静默进入“未安装”状态，否则可能被重新安装覆盖。
			// 保留已读出的目录并标记已安装，让启动流程明确失败而不是降级。
			fmt.Fprintf(os.Stderr, "配置文件 %s 解析失败: %v（请修复或从备份恢复）\n", Cfg.File(), err)
			Cfg.Installed = true
			Cfg.Secret = ""
		}
	}
	if Cfg.DataDir == "" {
		Cfg.DataDir = "data"
	}
	if Cfg.UploadDir == "" {
		Cfg.UploadDir = "uploads"
	}
	applyEnvDirs() // 环境变量优先级最高
	Cfg.InstallToken = strings.TrimSpace(os.Getenv("CLEARLOVE_INSTALL_TOKEN"))
	if v := strings.TrimSpace(os.Getenv("CLEARLOVE_SHARED_RATE_LIMIT")); v == "1" || strings.EqualFold(v, "true") {
		Cfg.SharedRateLimit = true
	}
	if v := strings.TrimSpace(os.Getenv("CLEARLOVE_TRUSTED_PROXIES")); v != "" {
		Cfg.TrustedProxies = nil
		for _, part := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ';' }) {
			if part = strings.TrimSpace(part); part != "" {
				Cfg.TrustedProxies = append(Cfg.TrustedProxies, part)
			}
		}
	}
}

// applyEnvDirs 应用目录类环境变量
func applyEnvDirs() {
	if v := os.Getenv("CLEARLOVE_DATA_DIR"); v != "" {
		Cfg.DataDir = v
	}
	if v := os.Getenv("CLEARLOVE_UPLOAD_DIR"); v != "" {
		Cfg.UploadDir = v
	}
}

// Save 将配置写回磁盘（安装完成、升级等场景）
func Save() error {
	if err := os.MkdirAll(Cfg.dir(), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(&Cfg, "", "  ")
	if err != nil {
		return err
	}
	// 原子写入：先写临时文件再改名，避免断电/崩溃留下半截 config.json。
	tmp := Cfg.File() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, Cfg.File()); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
