package httpapi

import (
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"net/http"
	"ohmytx/community/internal/store"
	"strings"
)

type cloudBagModerationRequest struct {
	Status   string `json:"status"`
	Reason   string `json:"reason"`
	Featured *bool  `json:"featured"`
	Pinned   *bool  `json:"pinned"`
}

// validCloudBagModerationReason 云书包审核原因校验：非空且 ≤500 字节
// （与 community_moderation.go:308/331/354 同一口径，防止 MariaDB 严格模式 1406）。
func validCloudBagModerationReason(raw string) bool {
	reason := strings.TrimSpace(raw)
	return reason != "" && len([]byte(reason)) <= 500
}

// ModerateCloudBagRepo PUT /cloudbag/moderation/repos/:slug（role≥10）：隐藏/恢复。
func (s *Server) ModerateCloudBagRepo(c *gin.Context) {
	if !requireCommunityAdmin(c) {
		return
	}
	var body cloudBagModerationRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		cloudBagFail(c, http.StatusOK, "", "请求体无效")
		return
	}
	status := strings.ToLower(strings.TrimSpace(body.Status))
	if status != store.CloudBagRepoStatusVisible && status != store.CloudBagRepoStatusHidden {
		cloudBagFail(c, http.StatusOK, "", "审核状态无效")
		return
	}
	// 长度上限与 community_moderation.go 的既有审核处理器一致（CommunityModerationEvent.Reason
	// 为 size:500）：SQLite 不校验 varchar 长度，部署目标 MariaDB 严格模式下 >500 字节
	// 会报 1406 并使事务回滚 → 管理员操作 500。
	if !validCloudBagModerationReason(body.Reason) {
		cloudBagFail(c, http.StatusOK, "", "审核原因不能为空且不能超过 500 字节")
		return
	}
	var repo store.CloudBagRepository
	if err := s.deps.DB.Where("slug = ? AND deleted_at IS NULL", c.Param("slug")).First(&repo).Error; err != nil {
		cloudBagNotFound(c)
		return
	}
	err := s.deps.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&store.CloudBagRepository{}).Where("id = ?", repo.Id).Update("status", status).Error; err != nil {
			return err
		}
		event := store.CommunityModerationEvent{
			TargetType: store.CloudBagModerationTarget, TargetId: repo.Id,
			Action: status, Reason: strings.TrimSpace(body.Reason), ModeratorUserId: c.GetInt("id"),
		}
		return tx.Create(&event).Error
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "审核操作失败"})
		return
	}
	cloudBagOK(c, gin.H{"status": status})
}

// SetCloudBagRepoCuration PUT /cloudbag/moderation/repos/:slug/curation（role≥10）。
func (s *Server) SetCloudBagRepoCuration(c *gin.Context) {
	if !requireCommunityAdmin(c) {
		return
	}
	var body cloudBagModerationRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		cloudBagFail(c, http.StatusOK, "", "请求体无效")
		return
	}
	if !validCloudBagModerationReason(body.Reason) {
		cloudBagFail(c, http.StatusOK, "", "审核原因不能为空且不能超过 500 字节")
		return
	}
	if body.Featured == nil && body.Pinned == nil {
		cloudBagFail(c, http.StatusOK, "", "没有需要更新的字段")
		return
	}
	var repo store.CloudBagRepository
	if err := s.deps.DB.Where("slug = ? AND deleted_at IS NULL", c.Param("slug")).First(&repo).Error; err != nil {
		cloudBagNotFound(c)
		return
	}
	updates := map[string]any{}
	if body.Featured != nil {
		updates["featured"] = *body.Featured
	}
	if body.Pinned != nil {
		updates["pinned"] = *body.Pinned
	}
	err := s.deps.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&store.CloudBagRepository{}).Where("id = ?", repo.Id).Updates(updates).Error; err != nil {
			return err
		}
		event := store.CommunityModerationEvent{
			TargetType: store.CloudBagModerationTarget, TargetId: repo.Id,
			Action: "curation", Reason: strings.TrimSpace(body.Reason), ModeratorUserId: c.GetInt("id"),
		}
		return tx.Create(&event).Error
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "精选操作失败"})
		return
	}
	// 回读更新后的仓库：repo 是更新前加载的，直接用它会让客户端看到上一状态。
	var updated store.CloudBagRepository
	if err := s.deps.DB.First(&updated, repo.Id).Error; err != nil {
		cloudBagNotFound(c)
		return
	}
	cloudBagOK(c, gin.H{"featured": updated.Featured, "pinned": updated.Pinned})
}
