package httpapi

import (
	"encoding/json"
	"github.com/gin-gonic/gin"
	"net/http"
	"ohmytx/community/internal/store"
	"strconv"
	"strings"
)

// ListCloudBagVersions GET /repos/:slug/versions?cursor=&limit=：
// keyset 游标（created_at,id) DESC，limit ≤100。
func (s *Server) ListCloudBagVersions(c *gin.Context) {
	access, ok := s.cloudBagResolveRepo(c, c.Param("slug"), 0, true)
	if !ok {
		return
	}
	limit := cloudBagParseLimit(c.Query("limit"), 20, cloudBagVersionListMax)
	query := s.deps.DB.Where("repo_id = ?", access.repo.Id)
	// 钉住版本的分享 token 只读被钉住的那一个版本：整仓版本清单不随 token 泄露
	if access.shareVersionId != 0 {
		query = query.Where("id = ?", access.shareVersionId)
	}
	if raw := strings.TrimSpace(c.Query("cursor")); raw != "" {
		cursor, err := cloudBagDecodeCursor(raw, 2)
		if err != nil {
			cloudBagFail(c, http.StatusOK, "", "游标无效")
			return
		}
		query = query.Where("(created_at < ?) OR (created_at = ? AND id < ?)", cursor[0], cursor[0], cursor[1])
	}
	var versions []store.CloudBagVersion
	if err := query.Order("created_at DESC, id DESC").Limit(limit + 1).Find(&versions).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "版本列表读取失败"})
		return
	}
	nextCursor := ""
	if len(versions) > limit {
		last := versions[limit-1]
		nextCursor = cloudBagEncodeCursor(last.CreatedAt, int64(last.Id))
		versions = versions[:limit]
	}
	items := make([]gin.H, 0, len(versions))
	for i := range versions {
		items = append(items, cloudBagVersionResponse(&versions[i]))
	}
	cloudBagOK(c, gin.H{"items": items, "nextCursor": nextCursor})
}

// cloudBagParseLimit 解析分页 limit（默认/上限）。
func cloudBagParseLimit(raw string, def, max int) int {
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || value < 1 {
		return def
	}
	if value > max {
		return max
	}
	return value
}

// GetCloudBagVersion GET /repos/:slug/versions/:no：版本详情 + manifest。
func (s *Server) GetCloudBagVersion(c *gin.Context) {
	access, ok := s.cloudBagResolveRepo(c, c.Param("slug"), 0, true)
	if !ok {
		return
	}
	version, ok := s.cloudBagVersionOr404(c, access, c.Param("no"))
	if !ok {
		return
	}
	etag := `"cbv-` + strconv.Itoa(access.repo.Id) + `-` + strconv.Itoa(version.VersionNo) + `-` + strconv.Itoa(version.Id) + `"`
	if cloudBagETag(c, etag) {
		return
	}
	cloudBagOK(c, gin.H{"version": cloudBagVersionResponse(version)})
}

// ListCloudBagVersionTree GET /repos/:slug/versions/:no/tree?cursor=&limit=。
func (s *Server) ListCloudBagVersionTree(c *gin.Context) {
	access, ok := s.cloudBagResolveRepo(c, c.Param("slug"), 0, true)
	if !ok {
		return
	}
	version, ok := s.cloudBagVersionOr404(c, access, c.Param("no"))
	if !ok {
		return
	}
	limit := cloudBagParseLimit(c.Query("limit"), 200, cloudBagTreePageMax)
	query := s.deps.DB.Where("version_id = ?", version.Id)
	if raw := strings.TrimSpace(c.Query("cursor")); raw != "" {
		decoded, err := base64RawURLDecodeString(raw)
		if err != nil || len(decoded) == 0 || len(decoded) > 4*cloudBagPathMaxRunes {
			cloudBagFail(c, http.StatusOK, "", "游标无效")
			return
		}
		if _, err := validateCloudBagPath(decoded); err != nil {
			cloudBagFail(c, http.StatusOK, "", "游标无效")
			return
		}
		query = query.Where("path > ?", decoded)
	}
	var files []store.CloudBagVersionFile
	if err := query.Order("path ASC").Limit(limit + 1).Find(&files).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "文件树读取失败"})
		return
	}
	nextCursor := ""
	if len(files) > limit {
		last := files[limit-1]
		nextCursor = base64RawURLEncodeString(last.Path)
		files = files[:limit]
	}
	items := make([]gin.H, 0, len(files))
	for _, file := range files {
		items = append(items, gin.H{"path": file.Path, "size": file.Size, "sha256": file.SHA256})
	}
	cloudBagOK(c, gin.H{"items": items, "nextCursor": nextCursor})
}

// DiffCloudBagVersion GET /repos/:slug/versions/:no/diff?against=<no>：
// 文件级 sha 集合对比 → [{path, change}]。
func (s *Server) DiffCloudBagVersion(c *gin.Context) {
	access, ok := s.cloudBagResolveRepo(c, c.Param("slug"), 0, true)
	if !ok {
		return
	}
	version, ok := s.cloudBagVersionOr404(c, access, c.Param("no"))
	if !ok {
		return
	}
	against, ok := s.cloudBagVersionOr404(c, access, c.Query("against"))
	if !ok {
		return
	}
	currentFiles, err := s.cloudBagVersionFiles(version.Id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "版本清单读取失败"})
		return
	}
	baseFiles, err := s.cloudBagVersionFiles(against.Id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "版本清单读取失败"})
		return
	}
	baseByPath := make(map[string]string, len(baseFiles))
	for _, file := range baseFiles {
		baseByPath[file.Path] = file.SHA256
	}
	currentByPath := make(map[string]string, len(currentFiles))
	for _, file := range currentFiles {
		currentByPath[file.Path] = file.SHA256
	}
	items := make([]gin.H, 0, 16)
	for _, file := range currentFiles {
		base, existed := baseByPath[file.Path]
		if !existed {
			items = append(items, gin.H{"path": file.Path, "change": "added"})
		} else if base != file.SHA256 {
			items = append(items, gin.H{"path": file.Path, "change": "modified"})
		}
	}
	for _, file := range baseFiles {
		if _, exists := currentByPath[file.Path]; !exists {
			items = append(items, gin.H{"path": file.Path, "change": "removed"})
		}
	}
	cloudBagOK(c, gin.H{"items": items, "from": against.VersionNo, "to": version.VersionNo})
}

// PollCloudBagSync GET /repos/:slug/sync/poll?cursor=：本人 sync_ops 结果。
func (s *Server) PollCloudBagSync(c *gin.Context) {
	access, ok := s.cloudBagResolveRepo(c, c.Param("slug"), 0, true)
	if !ok {
		return
	}
	userID := c.GetInt("id")
	if userID == 0 {
		cloudBagForbidden(c)
		return
	}
	limit := cloudBagParseLimit(c.Query("limit"), 20, cloudBagVersionListMax)
	query := s.deps.DB.Where("repo_id = ? AND user_id = ?", access.repo.Id, userID)
	if raw := strings.TrimSpace(c.Query("cursor")); raw != "" {
		cursor, err := cloudBagDecodeCursor(raw, 1)
		if err != nil {
			cloudBagFail(c, http.StatusOK, "", "游标无效")
			return
		}
		query = query.Where("id < ?", cursor[0])
	}
	var ops []store.CloudBagSyncOp
	if err := query.Order("id DESC").Limit(limit + 1).Find(&ops).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "同步记录读取失败"})
		return
	}
	nextCursor := ""
	if len(ops) > limit {
		nextCursor = cloudBagEncodeCursor(int64(ops[limit-1].Id))
		ops = ops[:limit]
	}
	items := make([]gin.H, 0, len(ops))
	for _, op := range ops {
		resultVersion := interface{}(nil)
		if op.ResultVersionNo != nil {
			resultVersion = *op.ResultVersionNo
		}
		detail := json.RawMessage(op.ConflictDetail)
		if strings.TrimSpace(op.ConflictDetail) == "" {
			detail = nil
		}
		items = append(items, gin.H{
			"id": op.Id, "clientOpId": op.ClientOpId, "opType": op.OpType,
			"baseVersionNo": op.BaseVersionNo, "resultVersionNo": resultVersion,
			"status": op.Status, "conflictDetail": detail, "createdAt": op.CreatedAt,
		})
	}
	cloudBagOK(c, gin.H{"items": items, "nextCursor": nextCursor})
}
