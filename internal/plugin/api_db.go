// Host API：数据层（clv.db.* / clv.table）。
//
// 安全策略：
//   - 声明式权限 db 是使用数据能力的前提
//   - 写操作默认只允许本插件前缀（pl_<slug>_）的表；内核表只读
//   - 声明 db.admin 权限可放开全库写（需管理员在后台显式授权）
//   - 查询行数设上限，防止插件拉爆内存
package plugin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/dop251/goja"

	"clearlove/internal/database"
)

// pluginDBTimeout 单次插件数据库调用的硬超时。
// 即使 SQLite 连接池被占满，插件也会在超时后收到错误，
// 而不是永久阻塞插件 Worker 与站点请求。
const pluginDBTimeout = 5 * time.Second

const maxQueryRows = 1000

func (rt *jsRuntime) installDB(clv *goja.Object) error {
	db := rt.vm.NewObject()

	_ = db.Set("dialect", rt.jsFn(func(call goja.FunctionCall) (any, error) {
		return database.Driver, nil
	}))

	_ = db.Set("table", rt.jsFn(func(call goja.FunctionCall) (any, error) {
		args := argsOf(call)
		if len(args) == 0 {
			return nil, errors.New("clv.db.table(name) 需要一个参数")
		}
		return rt.plugin.TableName(strOf(args[0])), nil
	}))

	_ = db.Set("query", rt.jsFn(rt.dbQuery))
	_ = db.Set("get", rt.jsFn(rt.dbGet))
	_ = db.Set("exec", rt.jsFn(rt.dbExec))
	_ = db.Set("tx", rt.jsFn(rt.dbTx))
	_ = clv.Set("db", db)

	// 建表：clv.table(name, columns, opts)
	_ = clv.Set("table", rt.jsFn(rt.createTable))
	return nil
}

// ---------- SQL 安全 ----------
//
// 不使用正则做安全边界：正则无法识别逗号连接、多表更新、MySQL 可执行注释、
// 字符串中的关键字等。这里改为轻量词法分析 + 表引用白名单。

type sqlToken struct {
	kind byte   // i 标识符 / q 引号标识符 / s 字符串 / n 数字 / p 标点
	val  string // 标识符为小写值
}

var sqlDangerousWords = map[string]bool{
	"pragma": true, "attach": true, "detach": true, "vacuum": true,
	"load_extension": true, "load_file": true, "readfile": true, "writefile": true,
	"sys_eval": true, "sys_exec": true, "outfile": true, "dumpfile": true,
	"call": true, "execute": true, "exec": true, "grant": true, "revoke": true,
	"shutdown": true, "kill": true, "trigger": true, "view": true,
	"procedure": true, "function": true, "database": true, "schema": true,
	"sequence": true, "sqlite_master": true, "sqlite_schema": true,
}

var sqlStopWords = map[string]bool{
	"where": true, "set": true, "values": true, "value": true, "on": true,
	"using": true, "order": true, "group": true, "limit": true, "offset": true,
	"having": true, "union": true, "select": true, "insert": true, "update": true,
	"delete": true, "into": true, "returning": true, "window": true, "for": true,
	"lock": true, "partition": true, "join": true, "left": true, "right": true,
	"inner": true, "outer": true, "cross": true, "natural": true, "straight_join": true,
	"as": true, "and": true, "or": true, "not": true, "null": true, "is": true,
}

var sqlTableIntros = map[string]bool{
	"from": true, "join": true, "straight_join": true, "update": true, "into": true, "table": true,
	"insert": true, "replace": true, "references": true,
}

// sqlInsertModifiers MySQL 在 INSERT/REPLACE/UPDATE 目标表前允许的修饰词。
var sqlInsertModifiers = map[string]bool{
	"low_priority": true, "delayed": true, "high_priority": true, "ignore": true,
}

// sqlConflictWords SQLite/MySQL 的冲突处理子句（UPDATE OR REPLACE 等）。
var sqlConflictWords = map[string]bool{
	"rollback": true, "abort": true, "replace": true, "fail": true, "ignore": true,
}

// tokenizeSQL 把 SQL 切分为安全校验所需的词法单元。
// 检测到注释（--、/* */、#）或未闭合字符串时返回 false：插件 SQL 不需要注释，
// 直接拒绝可同时阻断 MySQL 版本注释 /*!50000 ... */ 与 --1 拆词绕过。
func tokenizeSQL(s string) ([]sqlToken, bool) {
	var out []sqlToken
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			i++
		case c == '\'':
			j := i + 1
			var b strings.Builder
			closed := false
			for j < len(s) {
				if s[j] == '\'' {
					if j+1 < len(s) && s[j+1] == '\'' {
						b.WriteByte('\'')
						j += 2
						continue
					}
					j++
					closed = true
					break
				}
				b.WriteByte(s[j])
				j++
			}
			if !closed {
				return nil, false
			}
			out = append(out, sqlToken{'s', b.String()})
			i = j
		case c == '"' || c == '`' || c == '[':
			closer := c
			if c == '[' {
				closer = ']'
			}
			j := i + 1
			var b strings.Builder
			closed := false
			for j < len(s) {
				if s[j] == closer {
					if closer != ']' && j+1 < len(s) && s[j+1] == closer {
						b.WriteByte(closer)
						j += 2
						continue
					}
					j++
					closed = true
					break
				}
				b.WriteByte(s[j])
				j++
			}
			if !closed {
				return nil, false
			}
			out = append(out, sqlToken{'q', strings.ToLower(b.String())})
			i = j
		case c == '-' && i+1 < len(s) && s[i+1] == '-':
			return nil, false
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			return nil, false
		case c == '#':
			return nil, false
		case isSQLIdentStart(c):
			j := i + 1
			for j < len(s) && isSQLIdentPart(s[j]) {
				j++
			}
			out = append(out, sqlToken{'i', strings.ToLower(s[i:j])})
			i = j
		case c >= '0' && c <= '9':
			j := i + 1
			for j < len(s) && (s[j] >= '0' && s[j] <= '9' || s[j] == '.') {
				j++
			}
			out = append(out, sqlToken{'n', s[i:j]})
			i = j
		default:
			out = append(out, sqlToken{'p', string(c)})
			i++
		}
	}
	return out, true
}

func isSQLIdentStart(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c >= 0x80
}

func isSQLIdentPart(c byte) bool {
	return isSQLIdentStart(c) || c >= '0' && c <= '9' || c == '$'
}

// sqlAllowed 插件 SQL 管控：
//   - 声明 db.admin 权限的插件不受限（需管理员显式授权）
//   - 拒绝注释、多语句、危险关键字与 CREATE INDEX/TRIGGER 等绕过路径
//   - 所有被引用的表（含 INSERT/REPLACE 目标、括号表引用、逗号连接、
//     多表更新与子查询）必须属于本插件，且不能落入其它插件的嵌套前缀
func (rt *jsRuntime) sqlAllowed(sqlText string) bool {
	if rt.app != nil && rt.app.Plugin.HasPermission("db.admin") {
		return true
	}
	tokens, ok := tokenizeSQL(sqlText)
	if !ok || len(tokens) == 0 {
		return false
	}
	// 仅允许单条语句；允许结尾分号。
	stmtEnd := len(tokens)
	semi := -1
	for i, t := range tokens {
		if t.kind == 'p' && t.val == ";" {
			semi = i
			break
		}
	}
	if semi >= 0 {
		for _, t := range tokens[semi+1:] {
			if !(t.kind == 'p' && t.val == ";") {
				return false
			}
		}
		stmtEnd = semi
	}
	if stmtEnd == 0 {
		return false
	}
	stmts := tokens[:stmtEnd]
	first := stmts[0]
	if first.kind != 'i' {
		return false
	}
	switch first.val {
	case "select", "insert", "replace", "update", "delete", "with", "create", "drop", "alter":
	default:
		return false
	}
	for _, t := range stmts {
		if t.kind == 'i' && sqlDangerousWords[t.val] {
			// 允许列名/别名恰为 function 等词？这些词作为标识符极少见，安全优先直接拒绝。
			return false
		}
	}
	// CREATE/DROP/ALTER 只允许操作 TABLE（索引请在 clv.table 声明）。
	if first.val == "create" || first.val == "drop" || first.val == "alter" {
		hasTable := false
		for _, t := range stmts {
			if t.kind == 'i' && t.val == "table" {
				hasTable = true
			}
		}
		if !hasTable {
			return false
		}
	}
	// ALTER TABLE ... RENAME [TO|AS] new_table / RENAME new_table
	// RENAME 的目标同样必须是本插件表，防止改名为内核表或其它插件表。
	for i := 0; i < len(stmts); i++ {
		if stmts[i].kind != 'i' || stmts[i].val != "rename" {
			continue
		}
		j := i + 1
		if j < len(stmts) && stmts[j].kind == 'i' && (stmts[j].val == "to" || stmts[j].val == "as") {
			j++
		} else if j < len(stmts) && stmts[j].kind == 'i' &&
			(stmts[j].val == "column" || stmts[j].val == "index" || stmts[j].val == "constraint") {
			continue // 列/索引/约束改名，不涉及表
		}
		if j >= len(stmts) || (stmts[j].kind != 'i' && stmts[j].kind != 'q') ||
			!rt.tableAllowed(stmts[j].val) {
			return false
		}
	}
	// 扫描所有表引用。INSERT/REPLACE 的 INTO 在 MySQL 中可省略，
	// 因此必须像 UPDATE 一样显式解析目标表，而不能只依赖 INTO 关键字。
	for i := 0; i < len(stmts); i++ {
		t := stmts[i]
		if t.kind != 'i' || !sqlTableIntros[t.val] {
			continue
		}
		// ON DUPLICATE KEY UPDATE col=... / ON CONFLICT DO UPDATE SET ... / FOR UPDATE
		// 这里的 UPDATE 后面跟的是列名，不是表名。
		if t.val == "update" && i > 0 && stmts[i-1].kind == 'i' &&
			(stmts[i-1].val == "key" || stmts[i-1].val == "for" || stmts[i-1].val == "do") {
			continue
		}
		j := i + 1
		// CREATE/DROP TABLE IF [NOT] EXISTS 的目标表前有可选子句。
		if t.val == "table" && j < len(stmts) && stmts[j].kind == 'i' && stmts[j].val == "if" {
			if j+2 < len(stmts) && stmts[j+1].kind == 'i' && stmts[j+1].val == "not" &&
				stmts[j+2].kind == 'i' && stmts[j+2].val == "exists" {
				j += 3
			} else if j+1 < len(stmts) && stmts[j+1].kind == 'i' && stmts[j+1].val == "exists" {
				j += 2
			}
		}
		for j < len(stmts) && stmts[j].kind == 'i' {
			v := stmts[j].val
			// UPDATE OR REPLACE / INSERT OR IGNORE 等冲突子句
			if v == "or" && j+1 < len(stmts) && stmts[j+1].kind == 'i' && sqlConflictWords[stmts[j+1].val] {
				j += 2
				continue
			}
			if sqlInsertModifiers[v] {
				j++
				continue
			}
			if t.val == "insert" && v == "into" {
				j++
				continue
			}
			break
		}
		// SELECT ... INTO @var / OUTFILE：INTO 后不是表引用时跳过。
		if t.val == "into" && (j >= len(stmts) ||
			(stmts[j].kind != 'i' && stmts[j].kind != 'q' && stmts[j].val != "(")) {
			continue
		}
		if !rt.validateTableList(stmts, j) {
			return false
		}
	}
	// MySQL 多表 DELETE 的 USING 子句（DELETE FROM t1 USING t1 JOIN users ...）。
	// JOIN ... USING (col) 后跟括号，不是表引用，跳过即可。
	if first.val == "delete" {
		for i := 0; i < len(stmts); i++ {
			if stmts[i].kind != 'i' || stmts[i].val != "using" {
				continue
			}
			j := i + 1
			if j >= len(stmts) || (stmts[j].kind == 'p' && stmts[j].val == "(") {
				continue
			}
			if !rt.validateTableList(stmts, j) {
				return false
			}
		}
	}
	return true
}

// tableAllowed 判断表名是否属于当前插件，并排除其它插件的更长嵌套前缀。
// 例：插件 a（pl_a_）不能读写插件 a-b（pl_a_b_）的 pl_a_b_x；
// slug "demo-x" 与 "demo_x" 会折叠成同一前缀，此时两边都拒绝（fail closed），
// 避免两个插件共享数据表。
func (rt *jsRuntime) tableAllowed(name string) bool {
	own := strings.ToLower(rt.plugin.TablePrefix())
	t := strings.ToLower(strings.TrimSpace(name))
	if own == "" || len(t) <= len(own) || !strings.HasPrefix(t, own) {
		return false
	}
	same := 0
	for _, p := range cachedPlugins() {
		pref := strings.ToLower(p.TablePrefix())
		if pref == own {
			same++
			continue
		}
		if len(pref) > len(own) && strings.HasPrefix(t, pref) {
			return false
		}
	}
	return same <= 1
}

// matchParen 返回与 start 处 '(' 匹配的 ')' 下标（含嵌套）。
func matchParen(tokens []sqlToken, start int) int {
	depth := 0
	for i := start; i < len(tokens); i++ {
		if tokens[i].kind != 'p' {
			continue
		}
		switch tokens[i].val {
		case "(":
			depth++
		case ")":
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// validateTableList 校验一个（逗号分隔的）表引用列表，返回是否合法。
// 派生表（FROM (SELECT ...)）允许通过，其内部表引用由外层全量扫描覆盖；
// 直接的括号表引用（FROM (users)）无法可靠判定别名/列引用，直接拒绝。
func (rt *jsRuntime) validateTableList(tokens []sqlToken, j int) bool {
	for j < len(tokens) {
		if tokens[j].kind == 'p' && tokens[j].val == "(" {
			k := j + 1
			for k < len(tokens) && tokens[k].kind == 'p' && tokens[k].val == "(" {
				k++
			}
			if k >= len(tokens) || tokens[k].kind != 'i' ||
				(tokens[k].val != "select" && tokens[k].val != "with" && tokens[k].val != "values") {
				return false
			}
			end := matchParen(tokens, j)
			if end < 0 {
				return false
			}
			j = end + 1
		} else if tokens[j].kind == 'i' || tokens[j].kind == 'q' {
			if !rt.tableAllowed(tokens[j].val) {
				return false
			}
			j++
		} else {
			return false
		}
		// 跳过别名（AS x / x）
		if j < len(tokens) && tokens[j].kind == 'i' && tokens[j].val == "as" {
			j += 2
		} else if j < len(tokens) && tokens[j].kind == 'i' &&
			!sqlStopWords[tokens[j].val] && !sqlTableIntros[tokens[j].val] &&
			tokens[j].val != "use" && tokens[j].val != "force" &&
			tokens[j].val != "ignore" && tokens[j].val != "partition" {
			j++
		}
		// 跳过 USE/FORCE/IGNORE INDEX (...)
		if j < len(tokens) && tokens[j].kind == 'i' &&
			(tokens[j].val == "use" || tokens[j].val == "force" || tokens[j].val == "ignore") &&
			j+1 < len(tokens) && tokens[j+1].kind == 'i' && tokens[j+1].val == "index" {
			j += 2
			if j < len(tokens) && tokens[j].kind == 'p' && tokens[j].val == "(" {
				end := matchParen(tokens, j)
				if end < 0 {
					return false
				}
				j = end + 1
			}
		}
		if j < len(tokens) && tokens[j].kind == 'p' && tokens[j].val == "," {
			j++
			continue
		}
		return true
	}
	return true
}

func (rt *jsRuntime) sqlDeniedErr(sqlText string) error {
	return fmt.Errorf("插件 %s 只能访问自己的数据表（%s*）；读取内核数据请用 clv.site，如需访问其它表请声明 db.admin 权限。SQL: %.100s",
		rt.plugin.SlugOf(), rt.plugin.TablePrefix(), strings.TrimSpace(sqlText))
}

// ---------- db.query / db.get / db.exec ----------

func (rt *jsRuntime) dbQuery(call goja.FunctionCall) (any, error) {
	if err := rt.requirePerm("db"); err != nil {
		return nil, err
	}
	args := argsOf(call)
	if len(args) == 0 || strOf(args[0]) == "" {
		return nil, errors.New("clv.db.query(sql, ...args) 需要 SQL")
	}
	sqlText := strOf(args[0])
	if !rt.sqlAllowed(sqlText) {
		return nil, rt.sqlDeniedErr(sqlText)
	}
	if database.DB == nil {
		return nil, errors.New("数据库未连接")
	}
	ctx, cancel := context.WithTimeout(context.Background(), pluginDBTimeout)
	defer cancel()
	return queryMapsCtx(ctx, database.DB, sqlText, args[1:])
}

func (rt *jsRuntime) dbGet(call goja.FunctionCall) (any, error) {
	if err := rt.requirePerm("db"); err != nil {
		return nil, err
	}
	args := argsOf(call)
	if len(args) == 0 || strOf(args[0]) == "" {
		return nil, errors.New("clv.db.get(sql, ...args) 需要 SQL")
	}
	sqlText := strOf(args[0])
	if !rt.sqlAllowed(sqlText) {
		return nil, rt.sqlDeniedErr(sqlText)
	}
	if database.DB == nil {
		return nil, errors.New("数据库未连接")
	}
	ctx, cancel := context.WithTimeout(context.Background(), pluginDBTimeout)
	defer cancel()
	rows, err := queryMapsCtx(ctx, database.DB, sqlText, args[1:])
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return rows[0], nil
}

func (rt *jsRuntime) dbExec(call goja.FunctionCall) (any, error) {
	if err := rt.requirePerm("db"); err != nil {
		return nil, err
	}
	args := argsOf(call)
	if len(args) == 0 || strOf(args[0]) == "" {
		return nil, errors.New("clv.db.exec(sql, ...args) 需要 SQL")
	}
	sqlText := strOf(args[0])
	if !rt.sqlAllowed(sqlText) {
		return nil, rt.sqlDeniedErr(sqlText)
	}
	if database.DB == nil {
		return nil, errors.New("数据库未连接")
	}
	ctx, cancel := context.WithTimeout(context.Background(), pluginDBTimeout)
	defer cancel()
	return execResultCtx(ctx, database.DB, sqlText, args[1:])
}

// dbTx 事务：clv.db.tx(function (tx) { tx.exec(...); tx.get(...); })
func (rt *jsRuntime) dbTx(call goja.FunctionCall) (any, error) {
	if err := rt.requirePerm("db"); err != nil {
		return nil, err
	}
	fn, ok := goja.AssertFunction(call.Argument(0))
	if !ok {
		return nil, errors.New("clv.db.tx(fn) 需要传入函数")
	}
	if database.DB == nil {
		return nil, errors.New("数据库未连接")
	}
	txCtx, txCancel := context.WithTimeout(context.Background(), pluginDBTimeout)
	tx, err := database.DB.BeginTx(txCtx, nil)
	if err != nil {
		txCancel()
		return nil, fmt.Errorf("开启事务失败: %w", err)
	}
	defer txCancel()
	txObj := rt.vm.NewObject()
	_ = txObj.Set("exec", rt.jsFn(func(c goja.FunctionCall) (any, error) {
		a := argsOf(c)
		if len(a) == 0 {
			return nil, errors.New("tx.exec(sql, ...args) 需要 SQL")
		}
		s := strOf(a[0])
		if !rt.sqlAllowed(s) {
			return nil, rt.sqlDeniedErr(s)
		}
		return execResultCtx(txCtx, tx, s, a[1:])
	}))
	_ = txObj.Set("get", rt.jsFn(func(c goja.FunctionCall) (any, error) {
		a := argsOf(c)
		if len(a) == 0 {
			return nil, errors.New("tx.get(sql, ...args) 需要 SQL")
		}
		s := strOf(a[0])
		if !rt.sqlAllowed(s) {
			return nil, rt.sqlDeniedErr(s)
		}
		rows, err := queryMapsCtx(txCtx, tx, s, a[1:])
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			return nil, nil
		}
		return rows[0], nil
	}))
	_ = txObj.Set("query", rt.jsFn(func(c goja.FunctionCall) (any, error) {
		a := argsOf(c)
		if len(a) == 0 {
			return nil, errors.New("tx.query(sql, ...args) 需要 SQL")
		}
		s := strOf(a[0])
		if !rt.sqlAllowed(s) {
			return nil, rt.sqlDeniedErr(s)
		}
		return queryMapsCtx(txCtx, tx, s, a[1:])
	}))

	v, err := fn(goja.Undefined(), txObj)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("提交事务失败: %w", err)
	}
	return exportJS(v), nil
}

// ---------- 建表 ----------

// createTable clv.table(name, columns, opts) —— 幂等建表
func (rt *jsRuntime) createTable(call goja.FunctionCall) (any, error) {
	if err := rt.requirePerm("db"); err != nil {
		return nil, err
	}
	if database.DB == nil {
		return nil, errors.New("数据库未连接")
	}
	name := NormalizeSlug(strOf(call.Argument(0)))
	if name == "" {
		return nil, errors.New("clv.table(name, columns, opts) 需要表名（字母/数字/下划线）")
	}
	cols := mapOfAny(call.Argument(1))
	if len(cols) == 0 {
		return nil, errors.New("clv.table 需要列定义对象，例如 { user_id: 'int', day: 'string' }")
	}
	opts := mapOfAny(call.Argument(2))

	table := rt.plugin.TableName(name)
	ddl := buildCreateTable(database.Driver, table, cols, opts)
	if _, err := database.DB.Exec(ddl); err != nil {
		return nil, fmt.Errorf("建表 %s 失败: %w", table, err)
	}
	for _, ix := range buildIndexes(table, opts) {
		_, _ = database.DB.Exec(ix) // MySQL 不支持 IF NOT EXISTS，重复创建的错误忽略
	}
	return table, nil
}

func sqlType(driver, t string) string {
	t = strings.ToLower(strings.TrimSpace(t))
	if driver == "mysql" {
		switch t {
		case "int":
			return "INT"
		case "bigint":
			return "BIGINT"
		case "float", "number":
			return "DOUBLE"
		case "bool":
			return "TINYINT"
		case "text":
			return "MEDIUMTEXT"
		case "json":
			return "MEDIUMTEXT"
		case "time":
			return "VARCHAR(40)"
		default:
			return "VARCHAR(255)"
		}
	}
	switch t {
	case "int", "bigint", "bool":
		return "INTEGER"
	case "float", "number":
		return "REAL"
	case "time":
		return "TEXT"
	default:
		return "TEXT"
	}
}

func buildCreateTable(driver, table string, cols map[string]any, opts map[string]any) string {
	var b strings.Builder
	b.WriteString("CREATE TABLE IF NOT EXISTS " + table + " (")
	if driver == "mysql" {
		b.WriteString("id BIGINT UNSIGNED PRIMARY KEY AUTO_INCREMENT")
	} else {
		b.WriteString("id INTEGER PRIMARY KEY AUTOINCREMENT")
	}
	names := make([]string, 0, len(cols))
	for k := range cols {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		col := strings.ReplaceAll(NormalizeSlug(k), "-", "_")
		if col == "" || col == "id" {
			continue
		}
		b.WriteString(", " + col + " " + sqlType(driver, strOf(cols[k])))
	}
	for _, u := range listOfLists(opts["unique"]) {
		b.WriteString(", UNIQUE(" + strings.Join(u, ",") + ")")
	}
	b.WriteString(")")
	return b.String()
}

func buildIndexes(table string, opts map[string]any) []string {
	var out []string
	for i, cols := range listOfLists(opts["indexes"]) {
		out = append(out, fmt.Sprintf("CREATE INDEX idx_%s_%d ON %s (%s)",
			table, i, table, strings.Join(cols, ",")))
	}
	return out
}

// ---------- 通用查询辅助 ----------

// queryMaps 无 context 的历史调用：等价于 queryMapsCtx(context.Background(), ...)。
func queryMaps(q ctxQuerier, sqlText string, args []any) ([]map[string]any, error) {
	return queryMapsCtx(context.Background(), q, sqlText, args)
}

type ctxQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

type ctxExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func queryMapsCtx(ctx context.Context, q ctxQuerier, sqlText string, args []any) ([]map[string]any, error) {
	rows, err := q.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, 16)
	for rows.Next() {
		if len(out) >= maxQueryRows {
			return nil, fmt.Errorf("查询结果超过 %d 行上限，请加 LIMIT", maxQueryRows)
		}
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		m := make(map[string]any, len(cols))
		for i, c := range cols {
			m[c] = normalizeSQLValue(vals[i])
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func execResultCtx(ctx context.Context, e ctxExecer, sqlText string, args []any) (map[string]any, error) {
	res, err := e.ExecContext(ctx, sqlText, args...)
	if err != nil {
		return nil, err
	}
	lastID, _ := res.LastInsertId()
	affected, _ := res.RowsAffected()
	return map[string]any{"lastId": lastID, "rowsAffected": affected}, nil
}

// normalizeSQLValue 统一驱动差异（[]byte -> string 等）
func normalizeSQLValue(v any) any {
	switch t := v.(type) {
	case []byte:
		return string(t)
	default:
		return v
	}
}

// mapOfAny 取 goja 对象参数为 map
func mapOfAny(v goja.Value) map[string]any {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil
	}
	if m, ok := v.Export().(map[string]any); ok {
		return m
	}
	return nil
}

// listOfLists 解析 [["a","b"],["c"]] 结构
func listOfLists(v any) [][]string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([][]string, 0, len(arr))
	for _, item := range arr {
		inner, ok := item.([]any)
		if !ok {
			continue
		}
		row := make([]string, 0, len(inner))
		for _, c := range inner {
			if col := strings.ReplaceAll(NormalizeSlug(strOf(c)), "-", "_"); col != "" {
				row = append(row, col)
			}
		}
		if len(row) > 0 {
			out = append(out, row)
		}
	}
	return out
}
