package store

import "gorm.io/gorm"

// cloudBagSyncOpsKeepPerSubject 每个 (repo,user) 保留的 sync_ops 日志行数上限。
// 同步日志只服务幂等重放与冲突回看，保留窗口取客户端重试的合理上界即可，
// 否则每次 base 失配的 push 都会永久留行，形成无界增长（契约 §5.3 H2 纪律）。
const cloudBagSyncOpsKeepPerSubject = 50

// PruneCloudBagSyncOpsTx 清理超出保留窗口的旧同步日志（按 id 升序淘汰）。
// 仅保留事务内调用形态：冲突留痕与推版本主事务都在各自的事务里调用它，
// 非事务版本的导出入口没有任何生产调用点（只是纯测试面），已删除。
// 全程参数绑定，无任何字符串拼接；失败只降级为日志多留一段时间，不阻断主流程。
func PruneCloudBagSyncOpsTx(tx *gorm.DB, repoID, userID, keep int) error {
	return pruneCloudBagSyncOps(tx, repoID, userID, keep)
}

func pruneCloudBagSyncOps(db *gorm.DB, repoID, userID, keep int) error {
	if keep <= 0 {
		keep = cloudBagSyncOpsKeepPerSubject
	}
	// 先取保留窗口内的 id，再按显式 id 列表删除：MariaDB（以及 MySQL 8.0）同时拒绝
	// (1) 出现在 IN/NOT IN 子查询里的 LIMIT（"This version of MariaDB doesn't yet support
	// 'LIMIT & IN/ALL/ANY/SOME subquery'"），(2) 同一张表既作 DELETE 目标又作子查询来源
	// （"Table ... is specified twice, both as a target for DELETE and as a separate source"）。
	// SQLite 无此限制，单测全绿也掩盖不了 MariaDB 上整笔推版本事务回滚的问题。
	var keepIDs []int
	if err := db.Model(&CloudBagSyncOp{}).
		Where("repo_id = ? AND user_id = ?", repoID, userID).
		Order("id DESC").
		Limit(keep).
		Pluck("id", &keepIDs).Error; err != nil {
		return err
	}
	if len(keepIDs) == 0 {
		// 没有行留在窗口内 ⇒ 该 (repo,user) 没有可淘汰日志
		return nil
	}
	// 淘汰谓词用「id < 窗口内最小 id」而不是「id NOT IN (keepIDs)」：
	// Pluck 与 DELETE 是两步，两步之间提交的新行 id 必然大于窗口内所有 id，
	// NOT IN 会把并发 push 已提交的 applied 行一并删掉（MariaDB 下这不再是同一条
	// 快照/当前读可解释的行为），从而破坏 uniqueIndex(repo_id,user_id,client_op_id)
	// 的「同 client_op_id 重试返回首次结果」——重试会再建一个版本并二次自增 ref_count。
	// id 单调自增 ⇒ `id < min(keepIDs)` 与 NOT IN 在本 (repo,user) 范围内等价，且对并发新行天然安全。
	minKeepID := keepIDs[0]
	for _, id := range keepIDs {
		if id < minKeepID {
			minKeepID = id
		}
	}
	return db.Where("repo_id = ? AND user_id = ? AND id < ?", repoID, userID, minKeepID).
		Delete(&CloudBagSyncOp{}).Error
}
