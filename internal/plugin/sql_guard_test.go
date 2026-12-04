package plugin

import "testing"

func TestTableOwnedBy(t *testing.T) {
	own := "pl_a_"
	longer := []string{"pl_a_b_"}
	cases := map[string]bool{
		"pl_a_log":   true,
		"pl_a_b_log": false, // 属于嵌套插件 a-b，不能由 a 访问
		"pl_other_":  false,
		"users":      false,
	}
	for table, want := range cases {
		if got := tableOwnedBy(own, longer, table); got != want {
			t.Errorf("tableOwnedBy(%q) = %v, want %v", table, got, want)
		}
	}
}

func TestSQLAllowedKernelTables(t *testing.T) {
	rt := &jsRuntime{plugin: &Plugin{Name: "demo", Slug: "demo"}}

	allowed := []string{
		"SELECT * FROM pl_demo_log WHERE id=?",
		"INSERT INTO pl_demo_log(value) VALUES('users')", // 字符串里的 users 不应误判
		"UPDATE pl_demo_log SET value='settings' WHERE id=?",
		"DELETE FROM pl_demo_log WHERE id=?",
	}
	for _, q := range allowed {
		if !rt.sqlAllowed(q) {
			t.Errorf("应允许插件自己的表: %q", q)
		}
	}

	denied := []string{
		"SELECT * FROM pl_demo_log, users",
		"SELECT * FROM pl_demo_log JOIN settings ON 1=1",
		"UPDATE pl_demo_log, settings SET status=0",
		"INSERT INTO pl_demo_log SELECT * FROM users",
		"SELECT * FROM sqlite_master",
		"SELECT * FROM pl_other_log",
		"/*!50000 SELECT * FROM users */",
		"SELECT load_extension('/tmp/x')",
		"SELECT * INTO OUTFILE '/tmp/x' FROM pl_demo_log",
		"SELECT 1--1 FROM users",
		"SELECT * FROM pl_demo_log--1 UNION SELECT password FROM users",
		"CALL read_all_users()",
	}
	for _, q := range denied {
		if rt.sqlAllowed(q) {
			t.Errorf("应拒绝越权 SQL: %q", q)
		}
	}
}

// TestSQLAllowedSandboxBypasses 回归测试：审计确认过的插件沙箱绕过路径。
func TestSQLAllowedSandboxBypasses(t *testing.T) {
	rt := &jsRuntime{plugin: &Plugin{Name: "demo", Slug: "demo"}}

	denied := []string{
		// MySQL 允许省略 INTO
		"INSERT admins(username,password,role,perms) VALUES('x','h','super','[]')",
		"INSERT admins SET username='x'",
		"REPLACE admins(username,password) VALUES('x','h')",
		"INSERT LOW_PRIORITY IGNORE admins(username) VALUES('x')",
		// SQLite/MySQL 冲突子句
		"UPDATE OR REPLACE admins SET password='x'",
		"INSERT OR REPLACE INTO settings(k,v) VALUES('a','b')",
		"UPDATE OR IGNORE users SET status=0",
		// 括号表引用
		"SELECT * FROM (users)",
		"SELECT * FROM pl_demo_log, (users)",
		"SELECT * FROM (pl_demo_log), admins",
		"SELECT * FROM pl_demo_log JOIN (settings) ON 1=1",
		"INSERT INTO pl_demo_log SELECT password FROM (admins)",
		"CREATE TABLE pl_demo_copy AS SELECT * FROM (users)",
		"SELECT * FROM (SELECT password FROM admins) t",
		// USING / 多表删除
		"DELETE FROM pl_demo_log USING users",
		// 改名到内核表
		"ALTER TABLE pl_demo_log RENAME TO users",
		"ALTER TABLE pl_demo_log RENAME admins",
		// 其它插件表
		"SELECT * FROM pl_other_log",
		"INSERT INTO pl_other_log(a) VALUES(1)",
	}
	for _, q := range denied {
		if rt.sqlAllowed(q) {
			t.Errorf("应拒绝沙箱绕过 SQL: %q", q)
		}
	}

	allowed := []string{
		"CREATE TABLE IF NOT EXISTS pl_demo_log (id INTEGER PRIMARY KEY, v TEXT)",
		"DROP TABLE IF EXISTS pl_demo_log",
		"INSERT INTO pl_demo_log(a,b) VALUES(1,2) ON CONFLICT DO UPDATE SET b=3",
		"INSERT INTO pl_demo_log(a) VALUES(1) ON DUPLICATE KEY UPDATE a=1",
		"SELECT * FROM pl_demo_log l JOIN pl_demo_tags t ON t.id=l.id",
		"SELECT * FROM pl_demo_log WHERE id IN (SELECT id FROM pl_demo_tags)",
		"SELECT * FROM pl_demo_log WHERE name LIKE 'a%'",
		"UPDATE pl_demo_log SET v=? WHERE id=?",
		"SELECT * FROM pl_demo_log ORDER BY id DESC LIMIT 10",
	}
	for _, q := range allowed {
		if !rt.sqlAllowed(q) {
			t.Errorf("应允许合法插件 SQL: %q", q)
		}
	}
}
