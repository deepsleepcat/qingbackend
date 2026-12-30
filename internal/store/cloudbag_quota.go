package store

import (
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 云书包配额：独立于社区资源配额（契约 J7，不触碰 community_resource_quota_accounts
// 与 User.Quota）。三级 scope：global / user / repo；判定沿用现有
// 「used_bytes + reserved_bytes + delta <= limit 条件 UPDATE、按 RowsAffected 判定」
// 模式（quota.go:45-58），两引擎行为一致。所有 delta 同时写入只追加账本。

// 云书包配额 scope 与账本 reason 取值。
const (
	CloudBagQuotaScopeGlobal = "global"
	CloudBagQuotaScopeUser   = "user"
	CloudBagQuotaScopeRepo   = "repo"

	CloudBagLedgerReserve     = "reserve"
	CloudBagLedgerCommit      = "commit"
	CloudBagLedgerRelease     = "release"
	CloudBagLedgerDelete      = "delete"
	CloudBagLedgerAdminAdjust = "admin_adjust"
)

// ErrCloudBagQuotaExceeded 表示云书包配额不足或参数非法。
var ErrCloudBagQuotaExceeded = errors.New("cloudbag quota exceeded")

// cloudBagAppendLedger 在事务内追加一笔配额流水（只追加，失败即回滚）。
func cloudBagAppendLedger(tx *gorm.DB, scope string, userID, repoID int, delta int64, reason, refType string, refID int) error {
	row := CloudBagQuotaLedger{Scope: scope, UserId: userID, DeltaBytes: delta, Reason: reason, RefType: refType, RefId: refID}
	if repoID > 0 {
		row.RepoId = &repoID
	}
	return tx.Create(&row).Error
}

// ensureCloudBagAccount 首次使用时补建账户行：**单条原子 insert-or-noop**，不做
// COUNT 预读。旧实现的 COUNT 一致读会在事务里先建立快照，紧随其后的并发写同一行
// 在 MariaDB 触发 1020（Record has changed since last read），并发首建+预留时
// 重试预算内仍可能失败（E2E D-B）。一条 OnConflict DoNothing（引擎各自落到
// `ON DUPLICATE KEY UPDATE pk=pk` / `ON CONFLICT DO NOTHING`）即完成幂等建户，
// 无预读快照、无 RETURNING 回填；真实 DB 错误原样上抛（只有锁冲突类由调用方有界重试）。
func ensureCloudBagAccount(tx *gorm.DB, scope string, subjectID int) error {
	account := CloudBagQuotaAccount{Scope: scope, UserId: subjectID}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&account).Error; err != nil {
		return fmt.Errorf("create cloudbag quota account: %w", err)
	}
	return nil
}

// reserveCloudBagScope 对单个 scope 做条件预留；RowsAffected=0 即空间不足。
// 同时刷新 reserved_at：启动对账据此区分「在途预扣」（毫秒级，绝不清零）与
// 「崩溃遗留预扣」（超过恢复阈值后自动回收）。
func reserveCloudBagScope(tx *gorm.DB, scope string, subjectID int, size, limit int64) error {
	result := tx.Model(&CloudBagQuotaAccount{}).
		Where("scope = ? AND user_id = ? AND used_bytes + reserved_bytes + ? <= ?", scope, subjectID, size, limit).
		Updates(map[string]any{
			"reserved_bytes": gorm.Expr("reserved_bytes + ?", size),
			"reserved_at":    time.Now().Unix(),
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrCloudBagQuotaExceeded
	}
	return nil
}

// ReserveCloudBagQuotaTx 为一次对象写入预扣 user + global 两级配额。
// repo 级配额在推版本事务里按「版本新增引用字节」单独结算（见
// ReserveCloudBagRepoQuotaTx），因为对象是全局内容寻址的，与仓库无一一对应。
func ReserveCloudBagQuotaTx(tx *gorm.DB, userID int, size, userLimit, globalLimit int64) error {
	if userID < 1 || size < 1 {
		return ErrCloudBagQuotaExceeded
	}
	if err := ensureCloudBagAccount(tx, CloudBagQuotaScopeGlobal, 0); err != nil {
		return err
	}
	if err := ensureCloudBagAccount(tx, CloudBagQuotaScopeUser, userID); err != nil {
		return err
	}
	if err := reserveCloudBagScope(tx, CloudBagQuotaScopeGlobal, 0, size, globalLimit); err != nil {
		return err
	}
	if err := reserveCloudBagScope(tx, CloudBagQuotaScopeUser, userID, size, userLimit); err != nil {
		return err
	}
	if err := cloudBagAppendLedger(tx, CloudBagQuotaScopeUser, userID, 0, size, CloudBagLedgerReserve, "cloudbag_object", 0); err != nil {
		return err
	}
	return cloudBagAppendLedger(tx, CloudBagQuotaScopeGlobal, 0, 0, size, CloudBagLedgerReserve, "cloudbag_object", 0)
}

// CommitCloudBagQuotaTx 把 user+global 预留转为实占，须与对象登记同一事务。
func CommitCloudBagQuotaTx(tx *gorm.DB, userID int, size int64) error {
	if userID < 1 || size < 1 {
		return nil
	}
	for _, scope := range []string{CloudBagQuotaScopeGlobal, CloudBagQuotaScopeUser} {
		subject := int64(0)
		if scope == CloudBagQuotaScopeUser {
			subject = int64(userID)
		}
		result := tx.Model(&CloudBagQuotaAccount{}).
			Where("scope = ? AND user_id = ? AND reserved_bytes >= ?", scope, subject, size).
			Updates(map[string]any{
				"reserved_bytes": gorm.Expr("reserved_bytes - ?", size),
				"used_bytes":     gorm.Expr("used_bytes + ?", size),
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrCloudBagQuotaExceeded
		}
		if err := cloudBagAppendLedger(tx, scope, int(subject), 0, size, CloudBagLedgerCommit, "cloudbag_object", 0); err != nil {
			return err
		}
	}
	return nil
}

// ReleaseCloudBagReservationTx 上传失败时清退预留，不碰实占。
func ReleaseCloudBagReservationTx(tx *gorm.DB, userID int, size int64) error {
	if userID < 1 || size < 1 {
		return nil
	}
	for _, scope := range []string{CloudBagQuotaScopeGlobal, CloudBagQuotaScopeUser} {
		subject := int64(0)
		if scope == CloudBagQuotaScopeUser {
			subject = int64(userID)
		}
		if err := tx.Model(&CloudBagQuotaAccount{}).
			Where("scope = ? AND user_id = ?", scope, subject).
			UpdateColumn("reserved_bytes", gorm.Expr("CASE WHEN reserved_bytes >= ? THEN reserved_bytes - ? ELSE 0 END", size, size)).Error; err != nil {
			return err
		}
		if err := cloudBagAppendLedger(tx, scope, int(subject), 0, -size, CloudBagLedgerRelease, "cloudbag_object", 0); err != nil {
			return err
		}
	}
	return nil
}

// ReleaseCloudBagQuotaTx 归还实占（GC 删除对象时），下限钳制为 0。
func ReleaseCloudBagQuotaTx(tx *gorm.DB, userID int, size int64) error {
	if userID < 1 || size < 1 {
		return nil
	}
	for _, scope := range []string{CloudBagQuotaScopeGlobal, CloudBagQuotaScopeUser} {
		subject := int64(0)
		if scope == CloudBagQuotaScopeUser {
			subject = int64(userID)
		}
		if err := tx.Model(&CloudBagQuotaAccount{}).
			Where("scope = ? AND user_id = ?", scope, subject).
			UpdateColumn("used_bytes", gorm.Expr("CASE WHEN used_bytes >= ? THEN used_bytes - ? ELSE 0 END", size, size)).Error; err != nil {
			return err
		}
		if err := cloudBagAppendLedger(tx, scope, int(subject), 0, -size, CloudBagLedgerDelete, "cloudbag_object", 0); err != nil {
			return err
		}
	}
	return nil
}

// ReserveCloudBagRepoQuotaTx 在推版本事务内为仓库结算「本次版本新增引用的
// 字节」。仓库 delta 与版本元数据同事务提交（事务整体原子，无需预留/提交两段），
// 因此直接走条件自增实占：影响行数为 0 即空间不足并回滚整个版本事务。
// 对象已按 uploader 计入 user/global，仓库级只统计内容增量，避免双轨计费；
// delta ≤ 0 直接放行（回滚复制的树可能全部复用已有对象）。
func ReserveCloudBagRepoQuotaTx(tx *gorm.DB, repoID int, delta, limit int64) error {
	if repoID < 1 {
		return ErrCloudBagQuotaExceeded
	}
	if delta <= 0 {
		return nil
	}
	if err := ensureCloudBagAccount(tx, CloudBagQuotaScopeRepo, repoID); err != nil {
		return err
	}
	result := tx.Model(&CloudBagQuotaAccount{}).
		Where("scope = ? AND user_id = ? AND used_bytes + ? <= ?", CloudBagQuotaScopeRepo, repoID, delta, limit).
		UpdateColumn("used_bytes", gorm.Expr("used_bytes + ?", delta))
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrCloudBagQuotaExceeded
	}
	return cloudBagAppendLedger(tx, CloudBagQuotaScopeRepo, repoID, repoID, delta, CloudBagLedgerCommit, "cloudbag_version", 0)
}

// ReleaseCloudBagRepoQuotaTx 归还仓库实占（root 硬删仓库时整仓归还）。
func ReleaseCloudBagRepoQuotaTx(tx *gorm.DB, repoID int, delta int64) error {
	if repoID < 1 || delta <= 0 {
		return nil
	}
	if err := tx.Model(&CloudBagQuotaAccount{}).
		Where("scope = ? AND user_id = ?", CloudBagQuotaScopeRepo, repoID).
		UpdateColumn("used_bytes", gorm.Expr("CASE WHEN used_bytes >= ? THEN used_bytes - ? ELSE 0 END", delta, delta)).Error; err != nil {
		return err
	}
	return cloudBagAppendLedger(tx, CloudBagQuotaScopeRepo, repoID, repoID, -delta, CloudBagLedgerRelease, "cloudbag_repo", repoID)
}
