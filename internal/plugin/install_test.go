package plugin

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"clearlove/internal/database"
)

func makePluginZip(t *testing.T, manifest string, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("plugin.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(manifest)); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestInstallAtomicReplaceAndRemoveData(t *testing.T) {
	dataDir := setup(t)
	manifest := `{"kind":"app","name":"demo","slug":"demo","version":"1.0.0","runtime":{"engine":"js","entry":"main.js"},"permissions":["db"]}`
	first := makePluginZip(t, manifest, map[string]string{
		"main.js": "function setup(){}",
		"old.txt": "old",
	})
	if err := Install("demo.zip", first); err != nil {
		t.Fatalf("首次安装失败: %v", err)
	}
	target := filepath.Join(dataDir, "plugins", "demo")
	if _, err := os.Stat(filepath.Join(target, "old.txt")); err != nil {
		t.Fatalf("首次安装文件缺失: %v", err)
	}
	if err := os.WriteFile(filepath.Join(target, ".clv-installed"), []byte("marker"), 0o600); err != nil {
		t.Fatal(err)
	}

	second := makePluginZip(t, manifest, map[string]string{
		"main.js": "function setup(){}",
		"new.txt": "new",
	})
	if err := Install("demo.zip", second); err != nil {
		t.Fatalf("升级安装失败: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "old.txt")); !os.IsNotExist(err) {
		t.Fatal("原子替换后旧文件仍然存在")
	}
	if _, err := os.Stat(filepath.Join(target, "new.txt")); err != nil {
		t.Fatal("新文件缺失")
	}
	if b, err := os.ReadFile(filepath.Join(target, ".clv-installed")); err != nil || string(b) != "marker" {
		t.Fatalf("升级后安装标记丢失: %q %v", b, err)
	}

	SetEnabled("demo", true)
	if _, err := database.DB.Exec("CREATE TABLE pl_demo_log (id INTEGER PRIMARY KEY, v TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := database.DB.Exec("INSERT INTO settings(k,v) VALUES('plugin.demo.flag','1')"); err != nil {
		t.Fatal(err)
	}
	if err := RemoveWithData("demo", true); err != nil {
		t.Fatalf("卸载清库失败: %v", err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("插件目录未被删除")
	}
	var n int64
	_ = database.DB.QueryRow("SELECT COUNT(1) FROM sqlite_master WHERE type='table' AND name='pl_demo_log'").Scan(&n)
	if n != 0 {
		t.Fatal("插件数据表未被删除")
	}
	_ = database.DB.QueryRow("SELECT COUNT(1) FROM settings WHERE k='plugin.demo.flag'").Scan(&n)
	if n != 0 {
		t.Fatal("插件配置未被删除")
	}
}
