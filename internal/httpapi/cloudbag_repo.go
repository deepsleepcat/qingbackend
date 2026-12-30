package httpapi

import (
	"encoding/json"
	"errors"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"net/http"
	"ohmytx/community/internal/store"
	"strings"
	"unicode/utf8"
)

// 云书包仓库域：列表/详情/CRUD/成员/审核精选。
// IDOR 纪律：一切归属校验从服务端认证 user_id 出发（DATA-MODEL.md:170 红线）；
// 读不到/无权一律 404，不区分「不存在/无权」防枚举。

// cloudBagLoadHead 加载仓库 head 版本（可能为空仓）。
func (s *Server) cloudBagLoadHead(repoID, headVersionNo int) *store.CloudBagVersion {
	if headVersionNo < 1 {
		return nil
	}
	var version store.CloudBagVersion
	if err := s.deps.DB.Where("repo_id = ? AND version_no = ?", repoID, headVersionNo).First(&version).Error; err != nil {
		return nil
	}
	return &version
}

// cloudBagRepoUsedBytes 读仓库级配额实占（无账户行视为 0）。
func (s *Server) cloudBagRepoUsedBytes(repoID int) int64 {
	var account store.CloudBagQuotaAccount
	if err := s.deps.DB.Where("scope = ? AND user_id = ?", store.CloudBagQuotaScopeRepo, repoID).First(&account).Error; err != nil {
		return 0
	}
	return account.UsedBytes
}

// cloudBagDecodeTags 还原仓库 tags JSON。
func cloudBagDecodeTags(raw string) []string {
	tags := []string{}
	_ = json.Unmarshal([]byte(raw), &tags)
	if tags == nil {
		tags = []string{}
	}
	return tags
}

// ListCloudBagRepos GET /api/community/cloudbag/repos?mine=1&q=&tag=&sort=&page=。
// mine=1 是「我拥有的/我参与的」；否则是广场（public 可见）。
func (s *Server) ListCloudBagRepos(c *gin.Context) {
	page, pageSize := communityPage(c)
	userID := c.GetInt("id")
	mine := c.Query("mine") == "1"
	if mine && userID == 0 {
		c.JSON(http.StatusUnauthorized, gin.H{"success": false, "message": "请先登录"})
		return
	}
	query := s.deps.DB.Model(&store.CloudBagRepository{}).Where("cloudbag_repositories.deleted_at IS NULL")
	if mine {
		query = query.Joins("JOIN cloudbag_repo_members AS cbm ON cbm.repo_id = cloudbag_repositories.id AND cbm.user_id = ? AND cbm.deleted_at IS NULL", userID)
	} else {
		query = query.Where("cloudbag_repositories.visibility = ? AND cloudbag_repositories.status = ?", store.CloudBagVisibilityPublic, store.CloudBagRepoStatusVisible)
	}
	if keyword := strings.TrimSpace(c.Query("q")); keyword != "" {
		if len([]byte(keyword)) > 80 {
			cloudBagFail(c, http.StatusOK, "", "搜索关键词过长")
			return
		}
		like := likePattern(keyword)
		query = query.Where("(cloudbag_repositories.title LIKE ? ESCAPE '"+likeEscapeSQL+"' OR cloudbag_repositories.description LIKE ? ESCAPE '"+likeEscapeSQL+"')", like, like)
	}
	if tag := strings.ToLower(strings.TrimSpace(c.Query("tag"))); tag != "" {
		if utf8.RuneCountInString(tag) > 32 || strings.ContainsAny(tag, "\"%\\") {
			cloudBagFail(c, http.StatusOK, "", "标签无效")
			return
		}
		// _ 与 q 搜索同一转义语义：单字符通配同样转义（L5）。
		escapedTag := likeEscapeValue(tag)
		query = query.Where("cloudbag_repositories.tags LIKE ? ESCAPE '"+likeEscapeSQL+"'", "%\""+escapedTag+"\"%")
	}
	// 排序字段白名单（契约 §2 SQL 纪律：解码后的排序键必须过白名单再进 SQL）。
	order := "cloudbag_repositories.pinned DESC, cloudbag_repositories.updated_at DESC, cloudbag_repositories.id DESC"
	switch strings.ToLower(strings.TrimSpace(c.Query("sort"))) {
	case "size":
		order = "cloudbag_repositories.total_size DESC, cloudbag_repositories.id DESC"
	case "title":
		order = "cloudbag_repositories.title ASC, cloudbag_repositories.id ASC"
	case "newest":
	}
	var total int64
	if err := query.Session(&gorm.Session{}).Count(&total).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "仓库数据读取失败"})
		return
	}
	var repos []store.CloudBagRepository
	if err := query.Order(order).Limit(pageSize).Offset((page - 1) * pageSize).Find(&repos).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "仓库数据读取失败"})
		return
	}
	roles := s.cloudBagRolesFor(userID, repos)
	// 配额实占批量取（L4：消除每仓一条查询的 N+1）；无账户行视为 0。
	usedByRepo := make(map[int]int64, len(repos))
	if len(repos) > 0 {
		repoIDs := make([]int, 0, len(repos))
		for _, repo := range repos {
			repoIDs = append(repoIDs, repo.Id)
		}
		var accounts []store.CloudBagQuotaAccount
		if err := s.deps.DB.Where("scope = ? AND user_id IN ?", store.CloudBagQuotaScopeRepo, repoIDs).Find(&accounts).Error; err == nil {
			for _, account := range accounts {
				usedByRepo[account.UserId] = account.UsedBytes
			}
		}
	}
	_, repoLimit, _, _ := s.cloudBagLimits()
	items := make([]gin.H, 0, len(repos))
	for i := range repos {
		repo := &repos[i]
		items = append(items, cloudBagRepoResponse(repo, roles[repo.Id], usedByRepo[repo.Id], repoLimit, cloudBagDecodeTags(repo.TagsJSON), nil))
	}
	cloudBagOK(c, gin.H{"items": items, "total": total, "page": page, "pageSize": pageSize})
}

// cloudBagRolesFor 批量取当前用户在这些仓库中的角色。
func (s *Server) cloudBagRolesFor(userID int, repos []store.CloudBagRepository) map[int]string {
	roles := make(map[int]string, len(repos))
	if userID == 0 || len(repos) == 0 {
		return roles
	}
	ids := make([]int, 0, len(repos))
	for _, repo := range repos {
		ids = append(ids, repo.Id)
	}
	var members []store.CloudBagRepoMember
	if err := s.deps.DB.Where("user_id = ? AND repo_id IN ? AND deleted_at IS NULL", userID, ids).Find(&members).Error; err != nil {
		return roles
	}
	for _, member := range members {
		roles[member.RepoId] = member.Role
	}
	return roles
}

// 请求键名与契约 §3.2 逐字一致（cover_path/post_id 为 snake_case；slug 是
// 建仓时的标识建议，两端客户端同名发送）。
type cloudBagRepoRequest struct {
	Title       string    `json:"title"`
	Description string    `json:"description"`
	Visibility  string    `json:"visibility"`
	RepoType    string    `json:"repo_type"`
	Tags        *[]string `json:"tags"`
	Slug        string    `json:"slug"`
	CoverPath   *string   `json:"cover_path"`
	PostId      *int      `json:"post_id"`
}

// CreateCloudBagRepo POST /repos：建仓并写入 owner 成员行。
func (s *Server) CreateCloudBagRepo(c *gin.Context) {
	user := communityUserFromContext(c)
	if user == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"success": false, "message": "请先登录"})
		return
	}
	var body cloudBagRepoRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		cloudBagFail(c, http.StatusOK, "", "请求体无效")
		return
	}
	title := strings.TrimSpace(body.Title)
	if title == "" || utf8.RuneCountInString(title) > cloudBagTitleMaxRunes {
		cloudBagFail(c, http.StatusOK, "", "仓库名称无效")
		return
	}
	if utf8.RuneCountInString(strings.TrimSpace(body.Description)) > cloudBagDescMaxRunes {
		cloudBagFail(c, http.StatusOK, "", "简介过长")
		return
	}
	// 仓库标题/简介会出现在公开广场（ListCloudBagRepos 的 title/description），
	// 与帖子、标签同属公开文本通道：必须过同一张敏感词表，否则云书包是一条
	// 绕开社区内容过滤的旁路。
	if s.checkCloudBagText(title, strings.TrimSpace(body.Description)) {
		cloudBagFail(c, http.StatusOK, "", "内容包含不允许发布的词语")
		return
	}
	visibility := strings.ToLower(strings.TrimSpace(body.Visibility))
	if visibility == "" {
		visibility = store.CloudBagVisibilityPrivate
	}
	if visibility != store.CloudBagVisibilityPrivate && visibility != store.CloudBagVisibilityPublic && visibility != store.CloudBagVisibilityLink {
		cloudBagFail(c, http.StatusOK, "", "可见性无效")
		return
	}
	repoType, validRepoType := normalizeCloudBagRepoType(body.RepoType)
	if !validRepoType {
		cloudBagFail(c, http.StatusOK, "", "仓库类型无效")
		return
	}
	tags := []string{}
	if body.Tags != nil {
		normalized, err := s.normalizeCommunityTags(*body.Tags)
		if err != nil {
			cloudBagFail(c, http.StatusOK, "", err.Error())
			return
		}
		tags = normalized
	}
	_, repoLimit, _, _ := s.cloudBagLimits()
	tagsJSON, _ := json.Marshal(tags)
	// slug 生成与落库之间存在 TOCTOU（L3）：自动生成的 slug 撞唯一键时换随机
	// 后缀重试；调用方显式给的建议 slug 撞名仍按业务错误回应答。
	var repo store.CloudBagRepository
	created := false
	for attempt := 0; attempt < 3; attempt++ {
		slug, err := s.cloudBagGenerateSlug(body.Slug)
		if err != nil {
			cloudBagFail(c, http.StatusOK, "", err.Error())
			return
		}
			repo = store.CloudBagRepository{
				Slug: slug, OwnerUserId: user.Id, Title: title,
				Description: strings.TrimSpace(body.Description), Visibility: visibility,
				RepoType: repoType, TagsJSON: string(tagsJSON), Status: store.CloudBagRepoStatusVisible,
			}

		err = s.deps.DB.Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(&repo).Error; err != nil {
				return err
			}
			return tx.Create(&store.CloudBagRepoMember{RepoId: repo.Id, UserId: user.Id, Role: store.CloudBagRoleOwner}).Error
		})
		if err == nil {
			created = true
			break
		}
		if strings.TrimSpace(body.Slug) != "" || !cloudBagDuplicateKeyError(err) {
			break
		}
	}
	if !created {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "仓库创建失败"})
		return
	}
	cloudBagOK(c, gin.H{"repo": cloudBagRepoResponse(&repo, store.CloudBagRoleOwner, 0, repoLimit, tags, nil)})
}

// GetCloudBagRepo GET /repos/:slug：元数据 + head + 配额 + myRole（ETag/304）。
func (s *Server) GetCloudBagRepo(c *gin.Context) {
	access, ok := s.cloudBagResolveRepo(c, c.Param("slug"), 0, true)
	if !ok {
		return
	}
	repo := access.repo
	_, repoLimit, _, _ := s.cloudBagLimits()
	// 钉版本分享 token 只授予那一棵版本树的读能力（cloudbag_access.go:16-18）：仓库详情的
	// head 也必须按钉住版本装载，否则可经 head 读到**当前 head** 的 message/manifest/
	// fileCount/totalSize（IDOR；其余读取端 cloudbagVersionOr404 / ListCloudBagVersions /
	// ListCloudBagReleases 均已钉死）。仓库级计数同步替换为该版本的聚合，避免同源泄露。
	view := repo
	var head *store.CloudBagVersion
	repoUsed := s.cloudBagRepoUsedBytes(repo.Id)
	if access.shareVersionId != 0 {
		var pinned store.CloudBagVersion
		if err := s.deps.DB.Where("repo_id = ? AND id = ?", repo.Id, access.shareVersionId).First(&pinned).Error; err != nil {
			cloudBagNotFound(c)
			return
		}
		copied := *repo
		copied.HeadVersionNo = pinned.VersionNo
		copied.FileCount = pinned.FileCount
		copied.TotalSize = pinned.TotalSize
		// versionCount / quota.usedBytes 同样收窄：钉版本 token 的版本清单只返回该版本
		// （ListCloudBagVersions 已 Filter id=shareVersionId），故 {1} 与它可见范围一致；
		// 整仓实占字节不属于这棵树，改用该版本 totalSize，避免泄露仓库总版本数/总占用。
		copied.VersionCount = 1
		copied.CoverPath = ""
		copied.PostId = nil
		copied.UpdatedAt = pinned.CreatedAt
		repoUsed = pinned.TotalSize
		view = &copied
		head = &pinned
	} else {
		head = s.cloudBagLoadHead(repo.Id, repo.HeadVersionNo)
	}
	response := cloudBagRepoResponse(view, access.role, repoUsed, repoLimit, cloudBagDecodeTags(repo.TagsJSON), head)
	raw, _ := json.Marshal(response)
	if cloudBagETag(c, `"cb-`+hashManifestJSON(raw)+`"`) {
		return
	}
	cloudBagOK(c, gin.H{"repo": response})
}

// UpdateCloudBagRepo PUT /repos/:slug：元数据/cover/post_id（owner）。
func (s *Server) UpdateCloudBagRepo(c *gin.Context) {
	access, ok := s.cloudBagResolveRepo(c, c.Param("slug"), store.CloudBagRoleRank(store.CloudBagRoleOwner), false)
	if !ok {
		return
	}
	var body cloudBagRepoRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		cloudBagFail(c, http.StatusOK, "", "请求体无效")
		return
	}
	repo := access.repo
	updates := map[string]any{}
	if body.Title != "" {
		title := strings.TrimSpace(body.Title)
		if title == "" || utf8.RuneCountInString(title) > cloudBagTitleMaxRunes {
			cloudBagFail(c, http.StatusOK, "", "仓库名称无效")
			return
		}
		if s.checkCloudBagText(title) {
			cloudBagFail(c, http.StatusOK, "", "内容包含不允许发布的词语")
			return
		}
		updates["title"] = title
	}
	if body.Description != "" {
		if utf8.RuneCountInString(strings.TrimSpace(body.Description)) > cloudBagDescMaxRunes {
			cloudBagFail(c, http.StatusOK, "", "简介过长")
			return
		}
		if s.checkCloudBagText(strings.TrimSpace(body.Description)) {
			cloudBagFail(c, http.StatusOK, "", "内容包含不允许发布的词语")
			return
		}
		updates["description"] = strings.TrimSpace(body.Description)
	}
	if body.Visibility != "" {
		visibility := strings.ToLower(strings.TrimSpace(body.Visibility))
		if visibility != store.CloudBagVisibilityPrivate && visibility != store.CloudBagVisibilityPublic && visibility != store.CloudBagVisibilityLink {
			cloudBagFail(c, http.StatusOK, "", "可见性无效")
			return
		}
		updates["visibility"] = visibility
	}
	if body.Tags != nil {
		normalized, err := s.normalizeCommunityTags(*body.Tags)
		if err != nil {
			cloudBagFail(c, http.StatusOK, "", err.Error())
			return
		}
		tagsJSON, _ := json.Marshal(normalized)
		updates["tags"] = string(tagsJSON)
	}
	if body.CoverPath != nil {
		cover := strings.TrimSpace(*body.CoverPath)
		if cover == "" {
			updates["cover_path"] = ""
		} else {
			normalized, err := validateCloudBagPath(cover)
			if err != nil {
				cloudBagFail(c, http.StatusOK, cloudBagCodeForPathError(err), "封面路径无效")
				return
			}
			// 契约 §1.1：封面必须指向树内**图片**路径（.ini/.txt 之类不得当封面）
			if !cloudBagIsImagePath(normalized) {
				cloudBagFail(c, http.StatusOK, cloudBagCodeInvalidPath, "封面必须是图片文件（png/jpg/jpeg/gif/webp/bmp）")
				return
			}
			// 封面必须指向 head 树内的既有图片文件。
			if repo.HeadVersionNo > 0 {
				var file store.CloudBagVersionFile
				if err := s.deps.DB.Model(&store.CloudBagVersionFile{}).
					Select("cloudbag_version_files.*").
					Joins("JOIN cloudbag_versions v ON v.id = cloudbag_version_files.version_id").
					Where("v.repo_id = ? AND v.version_no = ? AND cloudbag_version_files.path_key = ?", repo.Id, repo.HeadVersionNo, store.CloudBagPathKey(normalized)).
					First(&file).Error; err != nil {
					cloudBagFail(c, http.StatusOK, cloudBagCodeInvalidPath, "封面文件不在当前版本内")
					return
				}
				normalized = file.Path
			} else {
				cloudBagFail(c, http.StatusOK, cloudBagCodeInvalidPath, "仓库还没有版本，无法设置封面")
				return
			}
			updates["cover_path"] = normalized
		}
	}
	if body.PostId != nil {
		// repo→帖子单向弱关联：帖子必须存在且可见。
		if *body.PostId < 0 {
			cloudBagFail(c, http.StatusOK, "", "帖子编号无效")
			return
		}
		if *body.PostId == 0 {
			updates["post_id"] = nil
		} else {
			var count int64
			if err := s.deps.DB.Model(&store.CommunityPost{}).Where("id = ? AND status = ? AND deleted_at IS NULL", *body.PostId, store.CommunityPostStatusVisible).Count(&count).Error; err != nil || count == 0 {
				cloudBagFail(c, http.StatusOK, "", "关联的社区帖子不存在")
				return
			}
			updates["post_id"] = *body.PostId
		}
	}
	if len(updates) == 0 {
		cloudBagFail(c, http.StatusOK, "", "没有需要更新的字段")
		return
	}
	if err := s.deps.DB.Model(&store.CloudBagRepository{}).Where("id = ?", repo.Id).Updates(updates).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "仓库更新失败"})
		return
	}
	var updated store.CloudBagRepository
	if err := s.deps.DB.First(&updated, repo.Id).Error; err != nil {
		cloudBagNotFound(c)
		return
	}
	_, repoLimit, _, _ := s.cloudBagLimits()
	head := s.cloudBagLoadHead(updated.Id, updated.HeadVersionNo)
	cloudBagOK(c, gin.H{"repo": cloudBagRepoResponse(&updated, access.role, s.cloudBagRepoUsedBytes(updated.Id), repoLimit, cloudBagDecodeTags(updated.TagsJSON), head)})
}

// cloudBagCodeForPathError 把路径校验错误映射到稳定错误码。
func cloudBagCodeForPathError(err error) string {
	if errors.Is(err, errCloudBagExtension) {
		return cloudBagCodeUnsupportedExtension
	}
	return cloudBagCodeInvalidPath
}
