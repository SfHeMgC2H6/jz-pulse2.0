package handlers

import (
	"strings"
	"testing"

	mysql "github.com/go-sql-driver/mysql"
)

func TestBuildMySQLDSNTLS(t *testing.T) {
	dsn, err := buildMySQLDSN("db.example.com", "3306", "clv", "u@x", "p:/?#", "true")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("DSN 无法解析: %v\n%s", err, dsn)
	}
	if cfg.TLSConfig != "true" {
		t.Fatalf("TLSConfig = %q, want true", cfg.TLSConfig)
	}
	if cfg.User != "u@x" || cfg.Passwd != "p:/?#" || cfg.DBName != "clv" {
		t.Fatalf("DSN 特殊字符未正确转义: %#v", cfg)
	}
	if cfg.Timeout == 0 || cfg.ReadTimeout == 0 || cfg.WriteTimeout == 0 {
		t.Fatal("DSN 缺少网络超时")
	}
	if _, err := buildMySQLDSN("h", "3306", "d", "u", "p", "bogus"); err == nil {
		t.Fatal("未知 TLS 模式应被拒绝")
	}
	off, err := buildMySQLDSN("h", "3306", "d", "u", "p", "false")
	if err != nil || strings.Contains(off, "tls=") {
		t.Fatalf("关闭 TLS 的 DSN 不应包含 tls: %q %v", off, err)
	}
}
