// 管理员操作审计日志。
package handlers

import (
	"net/http"
	"strings"

	"clearlove/internal/database"
	"clearlove/internal/models"
	"clearlove/internal/util"
)

// auditLog 记录管理员敏感操作；失败只写服务端日志，不影响主操作。
func auditLog(r *http.Request, action, target, detail string) {
	a := CurrentAdmin(r)
	if a == nil || database.DB == nil {
		return
	}
	if len(detail) > 2000 {
		detail = string([]rune(detail)[:2000])
	}
	if _, err := database.DB.Exec(
		`INSERT INTO audit_logs(admin_id,admin_name,action,target,detail,ip,created_at)
		 VALUES(?,?,?,?,?,?,?)`,
		a.ID, a.Username, action, target, detail, util.ClientIP(r), models.Now()); err != nil {
		util.Log("warn", "写入审计日志失败: %v", err)
	}
}

// AdminAuditPage 审计日志页。
func AdminAuditPage(w http.ResponseWriter, r *http.Request) {
	if a := requireAdmin(w, r, models.PermAdmins); a == nil {
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	sqlText := `SELECT id,admin_id,IFNULL(admin_name,''),IFNULL(action,''),IFNULL(target,''),
	                   IFNULL(detail,''),IFNULL(ip,''),IFNULL(created_at,'')
	            FROM audit_logs`
	var args []any
	if q != "" {
		sqlText += " WHERE action LIKE ? ESCAPE '!' OR target LIKE ? ESCAPE '!' OR admin_name LIKE ? ESCAPE '!'"
		like := "%" + escapeLike(q) + "%"
		args = append(args, like, like, like)
	}
	sqlText += " ORDER BY id DESC LIMIT 300"
	rows, err := database.DB.Query(sqlText, args...)
	if err != nil {
		http.Error(w, "读取审计日志失败", http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type row struct {
		ID        int64
		AdminID   int64
		AdminName string
		Action    string
		Target    string
		Detail    string
		IP        string
		CreatedAt string
	}
	var logs []row
	for rows.Next() {
		var it row
		if rows.Scan(&it.ID, &it.AdminID, &it.AdminName, &it.Action, &it.Target,
			&it.Detail, &it.IP, &it.CreatedAt) == nil {
			logs = append(logs, it)
		}
	}
	Render(w, r, "admin_layout.html", "pg_admin_audit", map[string]any{"logs": logs, "q": q})
}
