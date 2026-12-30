package store

import (
	"errors"
	"fmt"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 资源配额的两级账户：全站（user_id=0）与单用户。
const (
	CommunityQuotaScopeGlobal = "global"
	CommunityQuotaScopeUser   = "user"
)

// ErrCommunityQuotaExceeded 表示配额不足或参数非法（size/userID 无效）。
// 由 HTTP 层决定对应的响应码。
var ErrCommunityQuotaExceeded = errors.New("community resource quota exceeded")

// ReserveResourceQuota 为一次被接受的上传原子地预扣配额。
// 持久化行由数据库加锁，多个 API 进程不可能同时通过「先读再写」的 SUM 检查。
func ReserveResourceQuota(db *gorm.DB, userID int, size, userLimit, globalLimit int64) error {
	if userID < 1 || size < 1 {
		return ErrCommunityQuotaExceeded
	}
	return db.Transaction(func(tx *gorm.DB) error {
		return ReserveResourceQuotaTx(tx, userID, size, userLimit, globalLimit)
	})
}

// ReserveResourceQuotaTx 在既有事务内预扣配额，供控制器与资源落库同一事务提交。
// 返回错误时由调用方决定是否回滚外层事务（连同全局预留一起）。
func ReserveResourceQuotaTx(tx *gorm.DB, userID int, size, userLimit, globalLimit int64) error {
	if userID < 1 || size < 1 {
		return ErrCommunityQuotaExceeded
	}
	if err := ensureQuotaAccount(tx, CommunityQuotaScopeGlobal, 0, globalLimit); err != nil {
		return err
	}
	if err := ensureQuotaAccount(tx, CommunityQuotaScopeUser, userID, userLimit); err != nil {
		return err
	}
	// 条件更新即配额判定：影响行数为 0 说明剩余空间不足。
	global := tx.Model(&CommunityResourceQuotaAccount{}).Where("scope = ? AND user_id = ? AND used_bytes + reserved_bytes + ? <= ?", CommunityQuotaScopeGlobal, 0, size, globalLimit).UpdateColumn("reserved_bytes", gorm.Expr("reserved_bytes + ?", size))
	if global.Error != nil {
		return global.Error
	}
	if global.RowsAffected != 1 {
		return ErrCommunityQuotaExceeded
	}
	user := tx.Model(&CommunityResourceQuotaAccount{}).Where("scope = ? AND user_id = ? AND used_bytes + reserved_bytes + ? <= ?", CommunityQuotaScopeUser, userID, size, userLimit).UpdateColumn("reserved_bytes", gorm.Expr("reserved_bytes + ?", size))
	if user.Error != nil {
		return user.Error
	}
	if user.RowsAffected != 1 {
		return ErrCommunityQuotaExceeded
	}
	return nil
}

// CommitResourceQuota 把预留转为实占，须与资源元数据写入同一事务。
func CommitResourceQuota(tx *gorm.DB, userID int, size int64) error {
	if userID < 1 || size < 1 {
		return nil
	}
	for scope, id := range map[string]int{CommunityQuotaScopeGlobal: 0, CommunityQuotaScopeUser: userID} {
		result := tx.Model(&CommunityResourceQuotaAccount{}).Where("scope = ? AND user_id = ? AND reserved_bytes >= ?", scope, id, size).Updates(map[string]any{
			"reserved_bytes": gorm.Expr("reserved_bytes - ?", size),
			"used_bytes":     gorm.Expr("used_bytes + ?", size),
		})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrCommunityQuotaExceeded
		}
	}
	return nil
}

// ReleaseResourceReservation 上传失败时清退预留，不碰实占。
func ReleaseResourceReservation(tx *gorm.DB, userID int, size int64) error {
	if userID < 1 || size < 1 {
		return nil
	}
	for scope, id := range map[string]int{CommunityQuotaScopeGlobal: 0, CommunityQuotaScopeUser: userID} {
		if err := tx.Model(&CommunityResourceQuotaAccount{}).Where("scope = ? AND user_id = ?", scope, id).UpdateColumn("reserved_bytes", gorm.Expr("CASE WHEN reserved_bytes >= ? THEN reserved_bytes - ? ELSE 0 END", size, size)).Error; err != nil {
			return err
		}
	}
	return nil
}

// ReleaseResourceQuota 删除资源后归还实占，下限钳制为 0。
func ReleaseResourceQuota(tx *gorm.DB, userID int, size int64) error {
	if userID < 1 || size < 1 {
		return nil
	}
	for scope, id := range map[string]int{CommunityQuotaScopeGlobal: 0, CommunityQuotaScopeUser: userID} {
		if err := tx.Model(&CommunityResourceQuotaAccount{}).Where("scope = ? AND user_id = ?", scope, id).UpdateColumn("used_bytes", gorm.Expr("CASE WHEN used_bytes >= ? THEN used_bytes - ? ELSE 0 END", size, size)).Error; err != nil {
			return err
		}
	}
	return nil
}

// ensureQuotaAccount 首次使用时按资源元数据回填实占，避免搬迁数据后重复计费。
func ensureQuotaAccount(tx *gorm.DB, scope string, userID int, limit int64) error {
	var account CommunityResourceQuotaAccount
	if err := tx.Where("scope = ? AND user_id = ?", scope, userID).First(&account).Error; err == nil {
		return nil
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	var used int64
	query := tx.Model(&CommunityResource{}).Where("deleted_at IS NULL")
	if scope == CommunityQuotaScopeUser {
		query = query.Where("author_user_id = ?", userID)
	}
	if err := query.Select("COALESCE(SUM(size), 0)").Scan(&used).Error; err != nil {
		return err
	}
	if used > limit {
		used = limit
	}
	account = CommunityResourceQuotaAccount{Scope: scope, UserId: userID, UsedBytes: used}
	// 并发首建：另一个事务可能恰好先插入同一账户行，裸 INSERT 会收到
	// duplicate key 而把非配额错误冒泡成上传失败。改为幂等冲突写入：
	// 冲突时保持对方插入的原行（按同一元数据回填，值一致）。冲突写入会
	// 等待对方事务提交后才返回，因此随后的条件 UPDATE（按最新提交数据
	// 判定）要么命中对方建的行、要么命中本行，不会再漏判。
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&account).Error; err != nil {
		return fmt.Errorf("create quota account: %w", err)
	}
	return nil
}

// ReconcileResourceQuotas 从资源元数据重建实占并清零遗留预留，
// 用于进程崩溃后的自愈。幂等，只在主节点启动时执行。
func ReconcileResourceQuotas(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&CommunityResourceQuotaAccount{}).Where("scope = ?", CommunityQuotaScopeGlobal).Updates(map[string]any{
			"used_bytes":     gorm.Expr("COALESCE((SELECT SUM(size) FROM community_resources WHERE deleted_at IS NULL), 0)"),
			"reserved_bytes": 0,
		}).Error; err != nil {
			return err
		}
		return tx.Model(&CommunityResourceQuotaAccount{}).Where("scope = ?", CommunityQuotaScopeUser).Updates(map[string]any{
			"used_bytes":     gorm.Expr("COALESCE((SELECT SUM(size) FROM community_resources r WHERE r.author_user_id = community_resource_quota_accounts.user_id AND r.deleted_at IS NULL), 0)"),
			"reserved_bytes": 0,
		}).Error
	})
}
