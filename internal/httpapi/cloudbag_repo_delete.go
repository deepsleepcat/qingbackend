package httpapi

import (
	"errors"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"net/http"
	"ohmytx/community/internal/store"
)

// DeleteCloudBagRepo DELETE /repos/:slug：owner 软删；root ?hard=1 硬删
// （CommunityModerationEvent 留痕，对象引用递减后由 GC 回收文件）。
func (s *Server) DeleteCloudBagRepo(c *gin.Context) {
	if c.Query("hard") == "1" {
		user := communityUserFromContext(c)
		if user == nil || !user.IsRoot() {
			cloudBagForbidden(c)
			return
		}
		var repo store.CloudBagRepository
		if err := s.deps.DB.Unscoped().Where("slug = ?", c.Param("slug")).First(&repo).Error; err != nil {
			cloudBagNotFound(c)
			return
		}
		s.cloudBagHardDeleteRepo(c, &repo)
		return
	}
	access, ok := s.cloudBagResolveRepo(c, c.Param("slug"), store.CloudBagRoleRank(store.CloudBagRoleViewer), false)
	if !ok {
		return
	}
	if access.rank() < store.CloudBagRoleRank(store.CloudBagRoleOwner) {
		cloudBagNotFound(c)
		return
	}
	if err := s.deps.DB.Delete(access.repo).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "仓库删除失败"})
		return
	}
	cloudBagOK(c, gin.H{"deleted": true})
}

// cloudBagHardDeleteRepo root 硬删：清元数据行、递减对象引用、整仓配额归还、
// 审核事件留痕。对象文件本身留给启动 GC（ref_count 归零 + 宽限期后回收）。
func (s *Server) cloudBagHardDeleteRepo(c *gin.Context, repo *store.CloudBagRepository) {
	userID := c.GetInt("id")
	// 整笔可重放：锁冲突/死锁/快照过期（1213/1205/1020/SQLITE_BUSY）整笔回滚后有界重试。
	err := store.RetryCloudBagLockConflict(4, func() error {
		return s.deps.DB.Transaction(func(tx *gorm.DB) error {
			var locked store.CloudBagRepository
			if err := tx.Unscoped().Clauses(clause.Locking{Strength: "UPDATE"}).First(&locked, repo.Id).Error; err != nil {
				return err
			}
			type objectRef struct {
				ObjectId int `gorm:"column:object_id"`
				Refs     int `gorm:"column:n"`
			}
			var refs []objectRef
			if err := tx.Table(store.CloudBagVersionFile{}.TableName()+" AS vf").
				Select("vf.object_id, COUNT(*) AS n").
				Joins("JOIN cloudbag_versions v ON v.id = vf.version_id").
				Where("v.repo_id = ?", repo.Id).
				Group("vf.object_id").
				// 按 object_id 升序加锁：与推版本路径同一顺序，避免两个硬删/硬删与推版本
				// 并发触及同一批对象时形成相反加锁顺序（MariaDB 死锁 1213）。
				Order("vf.object_id ASC").Scan(&refs).Error; err != nil {
				return err
			}
			for _, ref := range refs {
				result := tx.Model(&store.CloudBagObject{}).
					Where("id = ? AND ref_count >= ?", ref.ObjectId, ref.Refs).
					UpdateColumn("ref_count", gorm.Expr("ref_count - ?", ref.Refs))
				if result.Error != nil {
					return result.Error
				}
				if result.RowsAffected != 1 {
					return errors.New("对象引用计数异常")
				}
			}
			// cloudbag_version_files 没有 repo_id 列（只有 version_id）：必须经本仓版本 id
			// 列表删除。对无 repo_id 列的表拼 repo_id 谓词会让第一张表的删除直接报错、
			// 整笔事务回滚（root 硬删永远 500）。
			var versionIDs []int
			if err := tx.Model(&store.CloudBagVersion{}).Where("repo_id = ?", repo.Id).Pluck("id", &versionIDs).Error; err != nil {
				return err
			}
			if len(versionIDs) > 0 {
				if err := tx.Unscoped().Where("version_id IN ?", versionIDs).Delete(&store.CloudBagVersionFile{}).Error; err != nil {
					return err
				}
			}
			for _, table := range []any{
				&store.CloudBagVersion{}, &store.CloudBagRelease{},
				&store.CloudBagShareLink{}, &store.CloudBagSyncOp{}, &store.CloudBagRepoMember{},
			} {
				if err := tx.Unscoped().Where("repo_id = ?", repo.Id).Delete(table).Error; err != nil {
					return err
				}
			}
			usedBytes, err := s.cloudBagRepoUsedBytesInTx(tx, repo.Id)
			// An untouched empty repository has no quota account yet. A missing
			// account for any committed version is corruption and must roll back.
			if err != nil && !(errors.Is(err, gorm.ErrRecordNotFound) && locked.VersionCount == 0 && len(versionIDs) == 0) {
				return err
			}
			if err := store.ReleaseCloudBagRepoQuotaTx(tx, repo.Id, usedBytes); err != nil {
				return err
			}
			if err := tx.Unscoped().Delete(&store.CloudBagRepository{}, repo.Id).Error; err != nil {
				return err
			}
			event := store.CommunityModerationEvent{
				TargetType: store.CloudBagModerationTarget, TargetId: repo.Id,
				Action: "delete", Reason: "root 硬删仓库 " + repo.Slug, ModeratorUserId: userID,
			}
			return tx.Create(&event).Error
		})
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "仓库硬删失败"})
		return
	}
	cloudBagOK(c, gin.H{"deleted": true})
}

// cloudBagRepoUsedBytesInTx 事务内读仓库配额实占。
func (s *Server) cloudBagRepoUsedBytesInTx(tx *gorm.DB, repoID int) (int64, error) {
	var account store.CloudBagQuotaAccount
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("scope = ? AND user_id = ?", store.CloudBagQuotaScopeRepo, repoID).First(&account).Error; err != nil {
		return 0, err
	}
	return account.UsedBytes, nil
}
