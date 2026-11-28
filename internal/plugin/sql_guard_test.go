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
