package httpapi

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"ohmytx/community/internal/store"
)

// ListCloudBagShares lists management metadata for editors. Tokens and their
// hashes are deliberately omitted: plaintext is available only on creation.
func (s *Server) ListCloudBagShares(c *gin.Context) {
	access, ok := s.cloudBagResolveRepo(c, c.Param("slug"), store.CloudBagRoleRank(store.CloudBagRoleEditor), false)
	if !ok {
		return
	}
	var shares []store.CloudBagShareLink
	if err := s.deps.DB.Where("repo_id = ? AND deleted_at IS NULL", access.repo.Id).
		Order("created_at DESC, id DESC").Limit(100).Find(&shares).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "分享列表读取失败"})
		return
	}
	versionIDs := make([]int, 0, len(shares))
	for _, share := range shares {
		if share.VersionId != nil {
			versionIDs = append(versionIDs, *share.VersionId)
		}
	}
	versionNos := make(map[int]int, len(versionIDs))
	if len(versionIDs) > 0 {
		var versions []store.CloudBagVersion
		if err := s.deps.DB.Where("repo_id = ? AND id IN ?", access.repo.Id, versionIDs).Find(&versions).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "分享列表读取失败"})
			return
		}
		for _, version := range versions {
			versionNos[version.Id] = version.VersionNo
		}
	}
	items := make([]gin.H, 0, len(shares))
	for _, share := range shares {
		var versionNo any
		if share.VersionId != nil {
			versionNo = versionNos[*share.VersionId]
		}
		items = append(items, gin.H{
			"id": share.Id, "versionNo": versionNo,
			"expiresAt": share.ExpiresAt, "maxDownloads": share.MaxDownloads,
			"downloadCount": share.DownloadCount, "revokedAt": share.RevokedAt,
			"createdAt": share.CreatedAt,
		})
	}
	cloudBagOK(c, gin.H{"items": items})
}
