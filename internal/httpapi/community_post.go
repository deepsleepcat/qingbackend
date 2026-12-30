package httpapi

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
)

// ListCommunityPosts GET /api/community/posts。
func (s *Server) ListCommunityPosts(c *gin.Context) {
	s.listCommunityPosts(c, 0)
}

// ListCommunityFollowing GET /api/community/posts/following。
func (s *Server) ListCommunityFollowing(c *gin.Context) {
	userID := c.GetInt("id")
	if userID < 1 {
		c.JSON(http.StatusUnauthorized, gin.H{"success": false, "message": "请先登录"})
		return
	}
	s.listCommunityPosts(c, userID)
}

// ListCommunityMinePosts GET /api/community/posts/mine。
func (s *Server) ListCommunityMinePosts(c *gin.Context) {
	if _, provided := c.GetQuery("user_id"); provided {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "不支持 user_id 参数"})
		return
	}
	userID := c.GetInt("id")
	if userID < 1 {
		c.JSON(http.StatusUnauthorized, gin.H{"success": false, "message": "请先登录"})
		return
	}
	s.listCommunityPostsWithOptions(c, 0, userID, true)
}

// canViewHiddenCommunityPost 隐藏帖只对「已验证邮箱的作者本人或管理员」可见。
// fork 里校验 viewer.Status/EmailVerified/Email；新协议邮箱身份在社区邮箱表，
// IsVerified 已同时覆盖「已验证且邮箱非空」。
func (s *Server) canViewHiddenCommunityPost(c *gin.Context, post *store.CommunityPost) bool {
	if post.Status != store.CommunityPostStatusHidden {
		return true
	}
	viewer, err := s.communityAuthor(c)
	if err != nil || !viewer.IsEnabled() {
		return false
	}
	verified, err := s.deps.Emails.IsVerified(viewer.Id)
	if err != nil || !verified {
		return false
	}
	return viewer.Id == post.AuthorUserId || viewer.Role >= platform.RoleAdminUser
}

// GetCommunityPost GET /api/community/posts/:id。
func (s *Server) GetCommunityPost(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id < 1 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "帖子不存在"})
		return
	}
	var post store.CommunityPost
	if err := s.deps.DB.Where("id = ? AND deleted_at IS NULL", id).First(&post).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "帖子不存在"})
		} else {
			log.Printf("community post lookup failed: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "社区数据读取失败"})
		}
		return
	}
	if !s.canViewHiddenCommunityPost(c, &post) {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "帖子不存在"})
		return
	}
	if err := s.deps.DB.Transaction(func(tx *gorm.DB) error {
		if err := ensureCommunityPostMetaV2(tx, post.Id, nil); err != nil {
			return err
		}
		return tx.Model(&store.CommunityPostMeta{}).Where("post_id = ?", post.Id).
			UpdateColumn("view_count", gorm.Expr("view_count + ?", 1)).Error
	}); err != nil {
		log.Printf("community post view counter update failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "社区数据读取失败"})
		return
	}
	var resources []store.CommunityResource
	if err := s.deps.DB.Where("post_id = ? AND status = ? AND deleted_at IS NULL", post.Id, store.CommunityResourceStatusVisible).
		Order("created_at ASC, id ASC").Find(&resources).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "资源读取失败"})
		return
	}
	extras, err := loadCommunityPostExtras(s.deps.DB, []store.CommunityPost{post}, c.GetInt("id"))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "社区数据读取失败"})
		return
	}
	resourceItems := make([]gin.H, 0, len(resources))
	for i := range resources {
		resourceItems = append(resourceItems, communityResourceResponse(&resources[i]))
	}
	result := communityPostResponse(&post, extras[post.Id])
	result["resources"] = resourceItems
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": result})
}

func valueOrDefaultCommunityContentType(value *string) string {
	if value == nil {
		return store.CommunityPostContentTypeDiscussion
	}
	return *value
}

func valueOrEmptyCommunityTags(value *[]string) []string {
	if value == nil {
		return []string{}
	}
	return *value
}

// CreateCommunityPost POST /api/community/posts。
func (s *Server) CreateCommunityPost(c *gin.Context) {
	user, err := s.communityAuthor(c)
	if err != nil {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "message": "用户不存在"})
		return
	}
	if !s.rateLimitAllow("community-post:"+strconv.Itoa(user.Id), 8, 60) {
		c.JSON(http.StatusTooManyRequests, gin.H{"success": false, "message": "发帖过于频繁，请稍后再试"})
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, communityBodyMaxBytes+16<<10)
	var req communityPostRequest
	if err := json.NewDecoder(c.Request.Body).Decode(&req); err != nil || !store.IsCommunityBoard(req.Board) {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "无效的帖子参数"})
		return
	}
	if err := s.validateCommunityText(req.Title, req.Body, communityBodyMaxBytes); err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": err.Error()})
		return
	}
	contentType, err := normalizeCommunityContentType(valueOrDefaultCommunityContentType(req.ContentType))
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": err.Error()})
		return
	}
	tags, err := s.normalizeCommunityTags(valueOrEmptyCommunityTags(req.Tags))
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": err.Error()})
		return
	}
	post := store.CommunityPost{Board: req.Board, Title: strings.TrimSpace(req.Title), Body: req.Body, AuthorUserId: user.Id, AuthorName: user.DisplayName, Status: store.CommunityPostStatusVisible}
	if post.AuthorName == "" {
		post.AuthorName = user.Username
	}
	if err := s.deps.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&post).Error; err != nil {
			return err
		}
		return saveCommunityPostV2(tx, post.Id, &contentType, &tags)
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "帖子保存失败"})
		return
	}
	extras, err := loadCommunityPostExtras(s.deps.DB, []store.CommunityPost{post})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "帖子读取失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": communityPostResponse(&post, extras[post.Id])})
}

func canEditCommunityPost(c *gin.Context, post *store.CommunityPost) bool {
	return post.AuthorUserId == c.GetInt("id")
}

// UpdateCommunityPost PUT /api/community/posts/:id。
func (s *Server) UpdateCommunityPost(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id < 1 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "帖子不存在"})
		return
	}
	var post store.CommunityPost
	if err := s.deps.DB.First(&post, id).Error; err != nil || !canEditCommunityPost(c, &post) {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "帖子不存在或无权修改"})
		return
	}
	var req communityPostRequest
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, communityBodyMaxBytes+16<<10)
	if err := json.NewDecoder(c.Request.Body).Decode(&req); err != nil || !store.IsCommunityBoard(req.Board) {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "无效的帖子参数"})
		return
	}
	if err := s.validateCommunityText(req.Title, req.Body, communityBodyMaxBytes); err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": err.Error()})
		return
	}
	var contentType *string
	if req.ContentType != nil {
		value, typeErr := normalizeCommunityContentType(*req.ContentType)
		if typeErr != nil {
			c.JSON(http.StatusOK, gin.H{"success": false, "message": typeErr.Error()})
			return
		}
		contentType = &value
	}
	var tags *[]string
	if req.Tags != nil {
		value, tagErr := s.normalizeCommunityTags(*req.Tags)
		if tagErr != nil {
			c.JSON(http.StatusOK, gin.H{"success": false, "message": tagErr.Error()})
			return
		}
		tags = &value
	}
	unlockPost := s.lockPost(id)
	defer unlockPost()
	if err := s.deps.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&post, id).Error; err != nil {
			return err
		}
		post.Board = req.Board
		post.Title = strings.TrimSpace(req.Title)
		post.Body = req.Body
		if err := tx.Save(&post).Error; err != nil {
			return err
		}
		return saveCommunityPostV2(tx, post.Id, contentType, tags)
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "帖子保存失败"})
		return
	}
	extras, err := loadCommunityPostExtras(s.deps.DB, []store.CommunityPost{post})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "帖子读取失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": communityPostResponse(&post, extras[post.Id])})
}

// DeleteCommunityPost DELETE /api/community/posts/:id。
// 作者与管理员可删；随帖资源一并软删并归还实占配额、删除文件。
func (s *Server) DeleteCommunityPost(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id < 1 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "帖子不存在"})
		return
	}
	unlockPost := s.lockPost(id)
	defer unlockPost()
	var post store.CommunityPost
	if err := s.deps.DB.First(&post, id).Error; err != nil || !canEditCommunityPost(c, &post) {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "帖子不存在或无权删除"})
		return
	}
	var resources []store.CommunityResource
	s.deps.DB.Where("post_id = ?", post.Id).Find(&resources)
	if err := s.deps.DB.Transaction(func(tx *gorm.DB) error {
		var relations []store.CommunityPostTag
		if err := tx.Where("post_id = ? AND deleted_at IS NULL", post.Id).Find(&relations).Error; err != nil {
			return err
		}
		if err := tx.Delete(&post).Error; err != nil {
			return err
		}
		if err := tx.Where("post_id = ?", post.Id).Delete(&store.CommunityComment{}).Error; err != nil {
			return err
		}
		for _, resource := range resources {
			if resource.DeletedAt.Valid {
				continue
			}
			if err := store.ReleaseResourceQuota(tx, resource.AuthorUserId, resource.Size); err != nil {
				return err
			}
		}
		if err := tx.Where("post_id = ?", post.Id).Delete(&store.CommunityResource{}).Error; err != nil {
			return err
		}
		if err := tx.Where("post_id = ?", post.Id).Delete(&store.CommunityPostTag{}).Error; err != nil {
			return err
		}
		for _, relation := range relations {
			if err := tx.Model(&store.CommunityTag{}).Where("id = ? AND usage_count > 0", relation.TagId).
				UpdateColumn("usage_count", gorm.Expr("usage_count - ?", 1)).Error; err != nil {
				return err
			}
		}
		if err := tx.Where("post_id = ?", post.Id).Delete(&store.CommunityPostLike{}).Error; err != nil {
			return err
		}
		if err := tx.Where("post_id = ?", post.Id).Delete(&store.CommunityPostFavorite{}).Error; err != nil {
			return err
		}
		return tx.Where("post_id = ?", post.Id).Delete(&store.CommunityPostMeta{}).Error

	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "帖子删除失败"})
		return
	}
	for _, resource := range resources {
		if path, pathErr := s.resourceObjectPath(resource.ObjectKey); pathErr == nil {
			_ = os.Remove(path)
		}
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": ""})
}

// ListCommunityComments GET /api/community/posts/:id/comments。
func (s *Server) ListCommunityComments(c *gin.Context) {
	postId, err := strconv.Atoi(c.Param("id"))
	if err != nil || postId < 1 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "帖子不存在"})
		return
	}
	var post store.CommunityPost
	if err := s.deps.DB.Where("id = ? AND status = ?", postId, store.CommunityPostStatusVisible).First(&post).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "帖子不存在"})
		return
	}
	page, pageSize := communityPage(c)
	var total int64
	query := s.deps.DB.Model(&store.CommunityComment{}).Where("post_id = ? AND status = ? AND deleted_at IS NULL", postId, store.CommunityCommentStatusVisible)
	if err := query.Count(&total).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "评论读取失败"})
		return
	}
	var comments []store.CommunityComment
	if err := query.Order("created_at ASC, id ASC").Limit(pageSize).Offset((page - 1) * pageSize).Find(&comments).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "评论读取失败"})
		return
	}
	authorIDs := make([]int, 0, len(comments))
	for _, comment := range comments {
		authorIDs = append(authorIDs, comment.AuthorUserId)
	}
	var profiles []store.CommunityProfile
	if len(authorIDs) > 0 {
		if err := s.deps.DB.Where("user_id IN ?", authorIDs).Find(&profiles).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "评论作者资料读取失败"})
			return
		}
	}
	nicknames := make(map[int]string, len(profiles))
	for _, profile := range profiles {
		nicknames[profile.UserId] = profile.Nickname
	}
	items := make([]gin.H, 0, len(comments))
	for i := range comments {
		item := communityCommentResponse(&comments[i])
		if nickname := nicknames[comments[i].AuthorUserId]; nickname != "" {
			item["author_name"] = nickname
		}
		items = append(items, item)
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": gin.H{"items": items, "total": total, "page": page, "page_size": pageSize}})
}

// CreateCommunityComment POST /api/community/posts/:id/comments。
func (s *Server) CreateCommunityComment(c *gin.Context) {
	user, err := s.communityAuthor(c)
	if err != nil {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "message": "用户不存在"})
		return
	}
	if !s.rateLimitAllow("community-comment:"+strconv.Itoa(user.Id), 20, 60) {
		c.JSON(http.StatusTooManyRequests, gin.H{"success": false, "message": "评论过于频繁，请稍后再试"})
		return
	}
	postId, err := strconv.Atoi(c.Param("id"))
	if err != nil || postId < 1 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "帖子不存在"})
		return
	}
	var post store.CommunityPost
	if err := s.deps.DB.Where("id = ? AND status = ?", postId, store.CommunityPostStatusVisible).First(&post).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "帖子不存在"})
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, communityCommentMaxBytes+4096)
	var req communityCommentRequest
	if err := json.NewDecoder(c.Request.Body).Decode(&req); err != nil || strings.TrimSpace(req.Body) == "" || len([]byte(req.Body)) > communityCommentMaxBytes {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "评论内容无效或过长"})
		return
	}
	if s.checkSensitiveText(req.Body) {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "评论包含不允许发布的词语"})
		return
	}
	comment := store.CommunityComment{PostId: postId, AuthorUserId: user.Id, AuthorName: user.DisplayName, Body: req.Body}
	if comment.AuthorName == "" {
		comment.AuthorName = user.Username
	}
	if err := s.deps.DB.Transaction(func(tx *gorm.DB) error {
		var lockedPost store.CommunityPost
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where(
			"id = ? AND status = ? AND deleted_at IS NULL", postId, store.CommunityPostStatusVisible,
		).First(&lockedPost).Error; err != nil {
			return errors.New("帖子不存在")
		}
		if err := tx.Create(&comment).Error; err != nil {
			return err
		}
		return tx.Model(&store.CommunityPost{}).Where("id = ?", postId).UpdateColumn("comment_count", gorm.Expr("comment_count + 1")).Error
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "评论保存失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": communityCommentResponse(&comment)})
}

func canEditCommunityComment(c *gin.Context, comment *store.CommunityComment) bool {
	return comment.AuthorUserId == c.GetInt("id")
}

func (s *Server) UpdateCommunityComment(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id < 1 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "评论不存在"})
		return
	}
	var comment store.CommunityComment
	if err := s.deps.DB.First(&comment, id).Error; err != nil || !canEditCommunityComment(c, &comment) {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "评论不存在或无权修改"})
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, communityCommentMaxBytes+4096)
	var req communityCommentRequest
	if err := json.NewDecoder(c.Request.Body).Decode(&req); err != nil || strings.TrimSpace(req.Body) == "" || len([]byte(req.Body)) > communityCommentMaxBytes {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "评论内容无效或过长"})
		return
	}
	if s.checkSensitiveText(req.Body) {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "评论包含不允许发布的词语"})
		return
	}
	comment.Body = req.Body
	if err := s.deps.DB.Save(&comment).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "评论保存失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": communityCommentResponse(&comment)})
}

func (s *Server) DeleteCommunityComment(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id < 1 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "评论不存在"})
		return
	}
	var comment store.CommunityComment
	if err := s.deps.DB.First(&comment, id).Error; err != nil || !canEditCommunityComment(c, &comment) {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "评论不存在或无权删除"})
		return
	}
	if err := s.deps.DB.Transaction(func(tx *gorm.DB) error {
		var lockedPost store.CommunityPost
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&lockedPost, comment.PostId).Error; err != nil {
			return err
		}
		var lockedComment store.CommunityComment
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&lockedComment, comment.Id).Error; err != nil {
			return errors.New("评论已删除")
		}
		if err := tx.Model(&store.CommunityPostMeta{}).
			Where("accepted_comment_id = ?", lockedComment.Id).
			Update("accepted_comment_id", nil).Error; err != nil {
			return err
		}
		deleted := tx.Where("id = ?", lockedComment.Id).Delete(&store.CommunityComment{})
		if deleted.Error != nil {
			return deleted.Error
		}
		if deleted.RowsAffected != 1 {
			return errors.New("评论已删除")
		}
		var count int64
		if err := tx.Model(&store.CommunityComment{}).Where("post_id = ? AND status = ? AND deleted_at IS NULL", lockedComment.PostId, store.CommunityCommentStatusVisible).Count(&count).Error; err != nil {
			return err
		}
		return tx.Model(&store.CommunityPost{}).Where("id = ?", lockedComment.PostId).Update("comment_count", count).Error
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "评论删除失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": ""})
}
