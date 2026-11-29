package models

import (
	"clearlove/internal/database"
	"clearlove/internal/util"
)

// AddEvent 记录一条基础通知事件（无展示名/摘要）。
// toUserID=0 表示全站新帖；其余类型指向帖子作者。
// ref_id 在评论事件中为评论 ID，在投币事件中为硬币数。
// 需要展示名和内容摘要的调用方请使用 handlers 中的 add*Event 辅助函数。
func AddEvent(kind string, actorID, toUserID, postID, refID int64) {
	if database.DB == nil || postID <= 0 {
		return
	}
	_, err := database.DB.Exec(
		"INSERT INTO events(type,actor_id,to_user_id,post_id,ref_id,created_at) VALUES(?,?,?,?,?,?)",
		kind, actorID, toUserID, postID, refID, Now())
	if err != nil {
		util.Log("warn", "写入通知事件失败（%s #%d）: %v", kind, postID, err)
	}
}
