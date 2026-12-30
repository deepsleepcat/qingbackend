package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
)

// 云书包发布与分享域。
// 发布状态机 draft → published → revoked（撤回不删行，契约 §6）；
// 分享 token 只存 HMAC 摘要，明文仅在创建响应出现一次；
// 匿名分享端点的失效（撤销/过期/超次/非 link 可见性）一律 404 不区分原因。

// 请求键名与契约/两端客户端逐字一致（snake_case）。
type cloudBagReleaseRequest struct {
	VersionNo int    `json:"version_no"`
	Name      string `json:"name"`
	Notes     string `json:"notes"`
	Status    string `json:"status"`
}

// CreateCloudBagRelease POST /repos/:slug/releases（editor+）。
func (s *Server) CreateCloudBagRelease(c *gin.Context) {
	access, ok := s.cloudBagResolveRepo(c, c.Param("slug"), store.CloudBagRoleRank(store.CloudBagRoleEditor), false)
	if !ok {
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 128<<10)
	var body cloudBagReleaseRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		cloudBagFail(c, http.StatusOK, "", "请求体无效")
		return
	}
	if utf8Len(body.Notes) > 10000 {
		cloudBagFail(c, http.StatusOK, "", "发布说明不超过 10000 字")
		return
	}
	version, err := s.cloudBagVersionByNo(access.repo.Id, body.VersionNo)
	if err != nil {
		cloudBagNotFound(c)
		return
	}
	status := store.CloudBagReleasePublish
	if strings.TrimSpace(body.Status) != "" {
		status = strings.ToLower(strings.TrimSpace(body.Status))
		if status != store.CloudBagReleaseDraft && status != store.CloudBagReleasePublish {
			cloudBagFail(c, http.StatusOK, "", "发布状态无效")
			return
		}
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = "v" + strconv.Itoa(version.VersionNo)
	}
	if utf8Len(name) > 128 {
		cloudBagFail(c, http.StatusOK, "", "发布名称过长")
		return
	}
	// 发布名称/说明与版本说明同样会出现在公开的版本/发布列表：与帖子共用同一张
	// 敏感词表（云书包不得成为绕开社区内容过滤的公开文本通道）。
	if s.checkCloudBagText(name, body.Notes) {
		cloudBagFail(c, http.StatusOK, "", "内容包含不允许发布的词语")
		return
	}
	release := store.CloudBagRelease{
		RepoId: access.repo.Id, VersionId: version.Id, Name: name,
		Notes: strings.TrimSpace(body.Notes), Status: status,
		PublishedByUserId: c.GetInt("id"),
	}
	if status == store.CloudBagReleasePublish {
		release.PublishedAt = time.Now().Unix()
	}
	// 一版本一发布：重复发布同一版本走更新语义（刷新 notes 与状态），
	// 唯一索引 (repo_id, version_id) 兜底。
	// saved 必须是「实际落库行」：更新分支若直接返回上面新建构体，Id 恒为 0、
	// CreatedAt 恒为 0，按 id 渲染的「撤回发布」按钮永不出现
	//（DELETE /releases/0 也会被 404 拦住），发布撤回无法正常使用。
	saved := release
	err = s.deps.DB.Transaction(func(tx *gorm.DB) error {
		var existing store.CloudBagRelease
		result := tx.Unscoped().Where("repo_id = ? AND version_id = ?", access.repo.Id, version.Id).First(&existing)
		if result.Error == nil {
			if err := tx.Model(&store.CloudBagRelease{}).Where("id = ?", existing.Id).Updates(map[string]any{
				"name": name, "notes": release.Notes, "status": status,
				"published_at": release.PublishedAt, "deleted_at": nil,
				"published_by_user_id": release.PublishedByUserId,
			}).Error; err != nil {
				return err
			}
			existing.Name = name
			existing.Notes = release.Notes
			existing.Status = status
			existing.PublishedAt = release.PublishedAt
			existing.PublishedByUserId = release.PublishedByUserId
			existing.DeletedAt = gorm.DeletedAt{}
			saved = existing
			return nil
		}
		if !errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return result.Error
		}
		if err := tx.Create(&release).Error; err != nil {
			return err
		}
		saved = release
		return nil
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "发布失败"})
		return
	}
	cloudBagOK(c, gin.H{"release": cloudBagReleaseResponse(&saved, version)})
}

// utf8Len rune 计数（供发布名长度校验）。
func utf8Len(raw string) int { return len([]rune(raw)) }

// DeleteCloudBagRelease DELETE /repos/:slug/releases/:rid（editor+）：撤回。
func (s *Server) DeleteCloudBagRelease(c *gin.Context) {
	access, ok := s.cloudBagResolveRepo(c, c.Param("slug"), store.CloudBagRoleRank(store.CloudBagRoleEditor), false)
	if !ok {
		return
	}
	rid, err := strconv.Atoi(c.Param("rid"))
	if err != nil || rid < 1 {
		cloudBagNotFound(c)
		return
	}
	// 先判存在性再更新，不用 RowsAffected 判存在性：SET 只有 status，重复撤回同一发布
	// （已是 revoked）在 MariaDB 上 affected-rows=0 → 误判 404；SQLite 计匹配行数返回 1。
	// 撤回本身幂等：命中行即成功，与 SQLite 行为一致。
	var release store.CloudBagRelease
	if err := s.deps.DB.Where("id = ? AND repo_id = ? AND deleted_at IS NULL", rid, access.repo.Id).First(&release).Error; err != nil {
		cloudBagNotFound(c)
		return
	}
	if err := s.deps.DB.Model(&store.CloudBagRelease{}).Where("id = ?", release.Id).
		Update("status", store.CloudBagReleaseRevoke).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "撤回失败"})
		return
	}
	cloudBagOK(c, gin.H{"revoked": true})
}

// ListCloudBagReleases GET /repos/:slug/releases（viewer+）。
// 契约 §3 读表未显式列出；发布页签需要，按现有读权限模型补充。
func (s *Server) ListCloudBagReleases(c *gin.Context) {
	access, ok := s.cloudBagResolveRepo(c, c.Param("slug"), 0, true)
	if !ok {
		return
	}
	releases := s.deps.DB.Where("repo_id = ? AND deleted_at IS NULL", access.repo.Id)
	// 钉住版本的分享 token 不放大为整仓发布史：发布清单同样钉到分享版本
	if access.shareVersionId != 0 {
		releases = releases.Where("version_id = ?", access.shareVersionId)
	}
	var rows []store.CloudBagRelease
	if err := releases.Order("created_at DESC, id DESC").Limit(100).Find(&rows).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "发布列表读取失败"})
		return
	}
	// 一次 IN 批量取版本（与仓库列表一致）：单请求上限 100 条，逐条 First 会变成 N+1。
	versionIDs := make([]int, 0, len(rows))
	for i := range rows {
		versionIDs = append(versionIDs, rows[i].VersionId)
	}
	versionsByID := make(map[int]*store.CloudBagVersion, len(versionIDs))
	if len(versionIDs) > 0 {
		var versions []store.CloudBagVersion
		if err := s.deps.DB.Where("id IN ?", versionIDs).Find(&versions).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "发布列表读取失败"})
			return
		}
		for i := range versions {
			versionsByID[versions[i].Id] = &versions[i]
		}
	}
	items := make([]gin.H, 0, len(rows))
	for i := range rows {
		items = append(items, cloudBagReleaseResponse(&rows[i], versionsByID[rows[i].VersionId]))
	}
	cloudBagOK(c, gin.H{"items": items})
}

// cloudBagReleaseResponse 发布形状。
func cloudBagReleaseResponse(release *store.CloudBagRelease, version *store.CloudBagVersion) gin.H {
	versionNo := 0
	manifest := &cloudBagManifest{BrokenRefs: []string{}}
	totalSize := int64(0)
	fileCount := 0
	if version != nil {
		versionNo = version.VersionNo
		manifest = parseCloudBagManifestOrEmpty(version.ManifestJSON)
		totalSize = version.TotalSize
		fileCount = version.FileCount
	}
	return gin.H{
		"id": release.Id, "repoId": release.RepoId, "versionId": release.VersionId,
		"versionNo": versionNo, "name": release.Name, "notes": release.Notes,
		"status": release.Status, "publishedByUserId": release.PublishedByUserId,
		"createdAt": release.CreatedAt, "publishedAt": release.PublishedAt,
		"totalSize": totalSize, "fileCount": fileCount, "manifest": manifest,
	}
}

// 请求键名与两端客户端逐字一致：version_no/expires_in_days/max_downloads。
// 有效期以「天」为客户端单位（契约 §3.2），服务端换算为秒存储。
type cloudBagShareRequest struct {
	VersionNo     int `json:"version_no"`
	ExpiresInDays int `json:"expires_in_days"`
	MaxDownloads  int `json:"max_downloads"`
	// expiresInSeconds 为服务端内部换算结果，不从请求体读取。
	ExpiresInSeconds int64 `json:"-"`
}

// CreateCloudBagShare POST /repos/:slug/shares（editor+）：响应一次性返回明文 token。
func (s *Server) CreateCloudBagShare(c *gin.Context) {
	access, ok := s.cloudBagResolveRepo(c, c.Param("slug"), store.CloudBagRoleRank(store.CloudBagRoleEditor), false)
	if !ok {
		return
	}
	var body cloudBagShareRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		cloudBagFail(c, http.StatusOK, "", "请求体无效")
		return
	}
	if body.VersionNo < 0 {
		cloudBagFail(c, http.StatusOK, "", "版本号无效")
		return
	}
	var versionID *int
	var versionNo *int
	if body.VersionNo > 0 {
		versionNo = &body.VersionNo
		version, err := s.cloudBagVersionByNo(access.repo.Id, body.VersionNo)
		if err != nil {
			cloudBagNotFound(c)
			return
		}
		versionID = &version.Id
	}
	// 有效期：客户端按天（1..30）；未填回落 7 天默认。
	if body.ExpiresInDays <= 0 {
		body.ExpiresInDays = 7
	}
	if body.ExpiresInDays > 30 {
		cloudBagFail(c, http.StatusOK, "", "分享有效期最长 30 天")
		return
	}
	body.ExpiresInSeconds = int64(body.ExpiresInDays) * 24 * 3600
	if body.MaxDownloads < 0 || body.MaxDownloads > 100000 {
		cloudBagFail(c, http.StatusOK, "", "下载次数上限无效")
		return
	}
	token, err := platform.GenerateRandomString(48, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "分享令牌生成失败"})
		return
	}
	share := store.CloudBagShareLink{
		RepoId: access.repo.Id, VersionId: versionID,
		TokenHash:       cloudBagShareTokenHash(s.deps.Config.SessionKeySecret, token),
		CreatedByUserId: c.GetInt("id"),
		ExpiresAt:       time.Now().Add(time.Duration(body.ExpiresInSeconds) * time.Second).Unix(),
		MaxDownloads:    body.MaxDownloads,
	}
	if err := s.deps.DB.Create(&share).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "分享创建失败"})
		return
	}
	cloudBagOK(c, gin.H{"share": gin.H{
		"id": share.Id, "token": token, "expiresAt": share.ExpiresAt,
		"maxDownloads": share.MaxDownloads, "versionNo": versionNo,
	}})
}

// DeleteCloudBagShare DELETE /shares/:ref（ref=分享行 id，editor+）：撤销。
func (s *Server) DeleteCloudBagShare(c *gin.Context) {
	shareID, err := strconv.Atoi(c.Param("ref"))
	if err != nil || shareID < 1 {
		cloudBagNotFound(c)
		return
	}
	var share store.CloudBagShareLink
	if err := s.deps.DB.Where("id = ? AND deleted_at IS NULL", shareID).First(&share).Error; err != nil {
		cloudBagNotFound(c)
		return
	}
	// 撤销权限跟随仓库角色（editor+），而非仅创建者。
	// 「角色不足」与「仓库不存在」一律 404：否则 403/404 的差异会成为分享行/仓库
	// 存在性的探测口，违反本模块「IDOR/不存在不区分原因」的纪律。
	var repo store.CloudBagRepository
	if err := s.deps.DB.First(&repo, share.RepoId).Error; err != nil {
		cloudBagNotFound(c)
		return
	}
	if s.cloudBagAccessOf(c, &repo).rank() < store.CloudBagRoleRank(store.CloudBagRoleEditor) {
		cloudBagNotFound(c)
		return
	}
	result := s.deps.DB.Model(&store.CloudBagShareLink{}).
		Where("id = ? AND revoked_at = 0", share.Id).
		Update("revoked_at", time.Now().Unix())
	if result.Error != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "分享撤销失败"})
		return
	}
	cloudBagOK(c, gin.H{"revoked": true})
}

// cloudBagAccessOf 只解析当前用户对已加载仓库的身份，不写任何响应——
// 调用方自行决定回 404 还是 403（存在性探测敏感的场景需要统一 404）。
func (s *Server) cloudBagAccessOf(c *gin.Context, repo *store.CloudBagRepository) *cloudBagAccess {
	user := communityUserFromContext(c)
	access := &cloudBagAccess{repo: repo, isRoot: user != nil && user.IsRoot()}
	if userID := c.GetInt("id"); userID > 0 {
		var member store.CloudBagRepoMember
		if err := s.deps.DB.Where("repo_id = ? AND user_id = ? AND deleted_at IS NULL", repo.Id, userID).First(&member).Error; err == nil {
			access.role = member.Role
		}
	}
	return access
}

// cloudBagResolveAccess 对已加载仓库做角色判定（不做可见性放宽：写操作）。
func (s *Server) cloudBagResolveAccess(c *gin.Context, repo *store.CloudBagRepository, minRank int) (*cloudBagAccess, bool) {
	access := s.cloudBagAccessOf(c, repo)
	if access.rank() >= minRank {
		return access, true
	}
	cloudBagForbidden(c)
	return nil, false
}

// cloudBagShareTarget 校验 token 并解析「分享指向的仓库与版本」。
// 任何失效（撤销/过期/超次/仓库已删或被审核隐藏/head 为空）→ nil（调用方 404）。
//
// 可见性不再是门槛：token 本身即能力（CreateCloudBagShare 对任意可见性都会签发），
// 旧实现只在 visibility=link 时解析 token，导致私有/公开仓库生成的分享链接
// （客户端与深链都会产出）调用 /shares/:token/meta 与 /download 恒 404——创建成功的
// 链接是不可用链接。这里改为「token 有效即可读」，与 cloudBagResolveRepo 的
// allowShare 语义一致；撤销/过期/超次仍然 404。
func (s *Server) cloudBagShareTarget(token string) (*store.CloudBagShareLink, *store.CloudBagRepository, *store.CloudBagVersion) {
	share := s.cloudBagValidShareToken(token)
	if share == nil {
		return nil, nil, nil
	}
	var repo store.CloudBagRepository
	if err := s.deps.DB.Where("id = ? AND deleted_at IS NULL", share.RepoId).First(&repo).Error; err != nil {
		return nil, nil, nil
	}
	if repo.Status != store.CloudBagRepoStatusVisible {
		return nil, nil, nil
	}
	var version *store.CloudBagVersion
	if share.VersionId != nil {
		// 必须带 repo_id 谓词：与本模块其余版本读取（cloudBagVersionByNo /
		// cloudBagVersionOr404）同形，「一切读取按仓库收口」——分享行与本仓版本的
		// 一致性当前由创建路径保证，但读取侧不能依赖上游不出错。
		var pinned store.CloudBagVersion
		if err := s.deps.DB.Where("id = ? AND repo_id = ?", *share.VersionId, repo.Id).First(&pinned).Error; err != nil {
			return nil, nil, nil
		}
		version = &pinned
	} else {
		if repo.HeadVersionNo < 1 {
			return nil, nil, nil
		}
		var head store.CloudBagVersion
		if err := s.deps.DB.Where("repo_id = ? AND version_no = ?", repo.Id, repo.HeadVersionNo).First(&head).Error; err != nil {
			return nil, nil, nil
		}
		version = &head
	}
	return share, &repo, version
}

// GetCloudBagShareMeta GET /shares/:ref/meta（ref=明文 token，匿名可读）。
func (s *Server) GetCloudBagShareMeta(c *gin.Context) {
	_, repo, version := s.cloudBagShareTarget(c.Param("ref"))
	if repo == nil {
		cloudBagNotFound(c)
		return
	}
	cloudBagOK(c, gin.H{"share": gin.H{
		"repo": gin.H{
			"slug": repo.Slug, "title": repo.Title, "description": repo.Description,
			"tags": cloudBagDecodeTags(repo.TagsJSON),
		},
		"version": cloudBagVersionResponse(version),
	}})
}

// DownloadCloudBagShare GET /shares/:ref/download（ref=明文 token，匿名可读）。
// 打包成功且 ETag 未命中后，在发送数据前原子占用下载次数；断线不退还。
// 分享下载不支持 Range；成员通过仓库权限导出仍支持 Range。
func (s *Server) DownloadCloudBagShare(c *gin.Context) {
	share, repo, version := s.cloudBagShareTarget(c.Param("ref"))
	if repo == nil {
		cloudBagNotFound(c)
		return
	}
	s.cloudBagServeVersionArchive(c, repo, version, "share-"+repo.Slug+"-v"+strconv.Itoa(version.VersionNo)+".rwmod", share, "")
}

func (s *Server) cloudBagClaimShareDownload(c *gin.Context, shareID int) bool {
	result := s.deps.DB.Model(&store.CloudBagShareLink{}).
		Where("id = ? AND revoked_at = 0 AND expires_at > ? AND (max_downloads = 0 OR download_count < max_downloads)", shareID, timeNowSeconds()).
		UpdateColumn("download_count", gorm.Expr("download_count + 1"))
	if result.Error != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "下载次数登记失败"})
		return false
	}
	if result.RowsAffected != 1 {
		cloudBagNotFound(c)
		return false
	}
	return true
}
