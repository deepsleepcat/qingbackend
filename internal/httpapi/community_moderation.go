package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
)

// moderateCommunityTarget 隐藏/恢复帖子、评论或资源。
// 事务内先锁父帖再锁目标；计数只在状态真正变化时重算。
func (s *Server) moderateCommunityTarget(c *gin.Context, targetType string, targetId int, status, reason string) error {
	if status != store.CommunityPostStatusVisible && status != store.CommunityPostStatusHidden {
		return errors.New("审核状态无效")
	}
	return s.deps.DB.Transaction(func(tx *gorm.DB) error {
		var previousStatus string
		var postId int
		switch targetType {
		case "post":
			var post store.CommunityPost
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&post, targetId).Error; err != nil {
				return errors.New("审核对象不存在")
			}
			previousStatus = post.Status
		case "comment":
			var comment store.CommunityComment
			if err := tx.Where("id = ?", targetId).First(&comment).Error; err != nil {
				return errors.New("审核对象不存在")
			}
			postId = comment.PostId
			var post store.CommunityPost
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&post, postId).Error; err != nil {
				return errors.New("审核对象不存在")
			}
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&comment, targetId).Error; err != nil {
				return errors.New("审核对象不存在")
			}
			previousStatus = comment.Status
		case "resource":
			var resource store.CommunityResource
			if err := tx.Where("id = ?", targetId).First(&resource).Error; err != nil {
				return errors.New("审核对象不存在")
			}
			postId = resource.PostId
			var post store.CommunityPost
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&post, postId).Error; err != nil {
				return errors.New("审核对象不存在")
			}
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&resource, targetId).Error; err != nil {
				return errors.New("审核对象不存在")
			}
			previousStatus = resource.Status
		default:
			return errors.New("审核对象无效")
		}
		if previousStatus != status {
			var result *gorm.DB
			switch targetType {
			case "post":
				result = tx.Model(&store.CommunityPost{}).Where("id = ?", targetId).Update("status", status)
			case "comment":
				result = tx.Model(&store.CommunityComment{}).Where("id = ?", targetId).Update("status", status)
			case "resource":
				result = tx.Model(&store.CommunityResource{}).Where("id = ?", targetId).Update("status", status)
			}
			if result == nil || result.Error != nil || result.RowsAffected != 1 {
				return errors.New("审核对象不存在")
			}
			if targetType == "comment" && status == store.CommunityCommentStatusHidden {
				if err := tx.Model(&store.CommunityPostMeta{}).
					Where("accepted_comment_id = ?", targetId).
					Update("accepted_comment_id", nil).Error; err != nil {
					return err
				}
			}
			if targetType == "comment" || targetType == "resource" {
				field := "comment_count"
				child := &store.CommunityComment{}
				if targetType == "resource" {
					field = "resource_count"
					child = nil
				}
				var count int64
				var err error
				if child != nil {
					err = tx.Model(child).Where("post_id = ? AND status = ? AND deleted_at IS NULL", postId, store.CommunityCommentStatusVisible).Count(&count).Error
				} else {
					err = tx.Model(&store.CommunityResource{}).Where("post_id = ? AND status = ? AND deleted_at IS NULL", postId, store.CommunityResourceStatusVisible).Count(&count).Error
				}
				if err != nil {
					return err
				}
				if err := tx.Model(&store.CommunityPost{}).Where("id = ?", postId).Update(field, count).Error; err != nil {
					return err
				}
			}
		}
		event := store.CommunityModerationEvent{TargetType: targetType, TargetId: targetId, Action: status, Reason: strings.TrimSpace(reason), ModeratorUserId: c.GetInt("id")}
		return tx.Create(&event).Error
	})
}

// requireCommunityAdmin 审核接口的最低角色门槛（社区管理员及以上）。
func requireCommunityAdmin(c *gin.Context) bool {
	if c.GetInt("role") >= platform.RoleAdminUser {
		return true
	}
	c.JSON(http.StatusForbidden, gin.H{"success": false, "message": "无权执行社区管理操作"})
	return false
}

func moderationStatus(c *gin.Context) (string, bool) {
	status := strings.ToLower(strings.TrimSpace(c.DefaultQuery("status", "hidden")))
	if status != "all" && status != store.CommunityPostStatusVisible && status != store.CommunityPostStatusHidden {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "审核状态无效"})
		return "", false
	}
	return status, true
}

// ListCommunityModerationPosts GET /api/community/moderation/posts。
func (s *Server) ListCommunityModerationPosts(c *gin.Context) {
	if !requireCommunityAdmin(c) {
		return
	}
	page, pageSize := communityPage(c)
	status, ok := moderationStatus(c)
	if !ok {
		return
	}
	query := s.deps.DB.Model(&store.CommunityPost{}).Where("community_posts.deleted_at IS NULL")
	if status == store.CommunityPostStatusVisible || status == store.CommunityPostStatusHidden {
		query = query.Where("community_posts.status = ?", status)
	} else {
		query = query.Where("community_posts.status IN (?, ?)", store.CommunityPostStatusVisible, store.CommunityPostStatusHidden)
	}
	if board := strings.TrimSpace(c.Query("board")); board != "" {
		if !store.IsCommunityBoard(board) {
			c.JSON(http.StatusOK, gin.H{"success": false, "message": "未知社区板块"})
			return
		}
		query = query.Where("community_posts.board = ?", board)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "审核内容读取失败"})
		return
	}
	var posts []store.CommunityPost
	if err := query.Order("community_posts.created_at ASC, community_posts.id ASC").Limit(pageSize).Offset((page - 1) * pageSize).Find(&posts).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "审核内容读取失败"})
		return
	}
	extras, err := loadCommunityPostExtras(s.deps.DB, posts, c.GetInt("id"))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "审核内容读取失败"})
		return
	}
	items := make([]gin.H, 0, len(posts))
	for i := range posts {
		items = append(items, communityPostResponse(&posts[i], extras[posts[i].Id]))
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": gin.H{"items": items, "total": total, "page": page, "page_size": pageSize, "status": status}})
}

func (s *Server) listCommunityModerationChildren(c *gin.Context, resources bool) {
	if !requireCommunityAdmin(c) {
		return
	}
	page, pageSize := communityPage(c)
	status, ok := moderationStatus(c)
	if !ok {
		return
	}
	table := "community_comments"
	if resources {
		table = "community_resources"
	}
	query := s.deps.DB.Table(table + " AS child").
		Select("child.*").
		Joins("JOIN community_posts AS parent_post ON parent_post.id = child.post_id AND parent_post.deleted_at IS NULL").
		Where("child.deleted_at IS NULL")
	if status == store.CommunityPostStatusVisible || status == store.CommunityPostStatusHidden {
		query = query.Where("child.status = ?", status)
	} else {
		query = query.Where("child.status IN (?, ?)", store.CommunityCommentStatusVisible, store.CommunityCommentStatusHidden)
	}
	if board := strings.TrimSpace(c.Query("board")); board != "" {
		if !store.IsCommunityBoard(board) {
			c.JSON(http.StatusOK, gin.H{"success": false, "message": "未知社区板块"})
			return
		}
		query = query.Where("parent_post.board = ?", board)
	}
	var total int64
	if err := query.Session(&gorm.Session{}).Select("child.id").Count(&total).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "审核内容读取失败"})
		return
	}
	query = query.Select("child.*")
	if resources {
		var values []store.CommunityResource
		if err := query.Order("child.created_at ASC, child.id ASC").Limit(pageSize).Offset((page - 1) * pageSize).Find(&values).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "审核内容读取失败"})
			return
		}
		s.writeCommunityModerationResources(c, values, total, page, pageSize, status)
		return
	}
	var values []store.CommunityComment
	if err := query.Order("child.created_at ASC, child.id ASC").Limit(pageSize).Offset((page - 1) * pageSize).Find(&values).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "审核内容读取失败"})
		return
	}
	s.writeCommunityModerationComments(c, values, total, page, pageSize, status)
}

func (s *Server) moderationParentPosts(ids []int) (map[int]store.CommunityPost, error) {
	posts := make(map[int]store.CommunityPost, len(ids))
	if len(ids) == 0 {
		return posts, nil
	}
	var values []store.CommunityPost
	if err := s.deps.DB.Where("id IN ? AND deleted_at IS NULL", ids).Find(&values).Error; err != nil {
		return nil, err
	}
	for _, post := range values {
		posts[post.Id] = post
	}
	return posts, nil
}

func moderationItemParentPost(post store.CommunityPost) gin.H {
	return gin.H{
		"id": post.Id, "board": post.Board, "title": post.Title, "body": post.Body,
		"author_user_id": post.AuthorUserId, "author_name": post.AuthorName, "status": post.Status,
		"created_at": post.CreatedAt, "updated_at": post.UpdatedAt,
	}
}

func (s *Server) writeCommunityModerationComments(c *gin.Context, comments []store.CommunityComment, total int64, page, pageSize int, status string) {
	ids := make([]int, 0, len(comments))
	for _, comment := range comments {
		ids = append(ids, comment.PostId)
	}
	posts, err := s.moderationParentPosts(ids)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "审核内容读取失败"})
		return
	}
	items := make([]gin.H, 0, len(comments))
	for i := range comments {
		item := communityCommentResponse(&comments[i])
		item["parent_post"] = moderationItemParentPost(posts[comments[i].PostId])
		items = append(items, item)
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": gin.H{"items": items, "total": total, "page": page, "page_size": pageSize, "status": status}})
}

func (s *Server) writeCommunityModerationResources(c *gin.Context, resources []store.CommunityResource, total int64, page, pageSize int, status string) {
	ids := make([]int, 0, len(resources))
	for _, resource := range resources {
		ids = append(ids, resource.PostId)
	}
	posts, err := s.moderationParentPosts(ids)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "审核内容读取失败"})
		return
	}
	items := make([]gin.H, 0, len(resources))
	for i := range resources {
		item := communityResourceResponse(&resources[i])
		item["parent_post"] = moderationItemParentPost(posts[resources[i].PostId])
		items = append(items, item)
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": gin.H{"items": items, "total": total, "page": page, "page_size": pageSize, "status": status}})
}

// ListCommunityModerationComments GET /api/community/moderation/comments。
func (s *Server) ListCommunityModerationComments(c *gin.Context) {
	s.listCommunityModerationChildren(c, false)
}

// ListCommunityModerationResources GET /api/community/moderation/resources。
func (s *Server) ListCommunityModerationResources(c *gin.Context) {
	s.listCommunityModerationChildren(c, true)
}

func (s *Server) ModerateCommunityPost(c *gin.Context) {
	if c.GetInt("role") < platform.RoleAdminUser {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "message": "无权执行社区管理操作"})
		return
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id < 1 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "帖子不存在"})
		return
	}
	var req communityModerationRequest
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Reason) == "" || len([]byte(req.Reason)) > 500 {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "审核原因不能为空且不能超过 500 字节"})
		return
	}
	if err := s.moderateCommunityTarget(c, "post", id, req.Status, req.Reason); err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": ""})
}

// ModerateCommunityComment PUT /api/community/moderation/comments/:id。
func (s *Server) ModerateCommunityComment(c *gin.Context) {
	if c.GetInt("role") < platform.RoleAdminUser {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "message": "无权执行社区管理操作"})
		return
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id < 1 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "评论不存在"})
		return
	}
	var req communityModerationRequest
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Reason) == "" || len([]byte(req.Reason)) > 500 {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "审核原因不能为空且不能超过 500 字节"})
		return
	}
	if err := s.moderateCommunityTarget(c, "comment", id, req.Status, req.Reason); err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": ""})
}

// ModerateCommunityResource PUT /api/community/moderation/resources/:id。
func (s *Server) ModerateCommunityResource(c *gin.Context) {
	if c.GetInt("role") < platform.RoleAdminUser {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "message": "无权执行社区管理操作"})
		return
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id < 1 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "资源不存在"})
		return
	}
	var req communityModerationRequest
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Reason) == "" || len([]byte(req.Reason)) > 500 {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "审核原因不能为空且不能超过 500 字节"})
		return
	}
	if err := s.moderateCommunityTarget(c, "resource", id, req.Status, req.Reason); err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": ""})
}
