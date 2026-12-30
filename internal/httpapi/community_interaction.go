package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
)

const (
	communityRankingPosts   = "posts"
	communityRankingAuthors = "authors"
	communityRankingMods    = "mods"
)

// communityInteractionPage 与社区列表端点保持同一分页口径，不改公开路由。
func communityInteractionPage(c *gin.Context) (int, int) {
	page, pageSize := communityPage(c)
	return page, pageSize
}

func communityInteractionResponse(c *gin.Context, status int, message string, data interface{}) {
	c.JSON(status, gin.H{"success": status < http.StatusBadRequest && message == "", "message": message, "data": data})
}

func communityInteractionID(c *gin.Context, name string) (int, bool) {
	id, err := strconv.Atoi(strings.TrimSpace(c.Param(name)))
	if err != nil || id < 1 {
		return 0, false
	}
	return id, true
}

func communityInteractionUserID(c *gin.Context) (int, bool) {
	id := c.GetInt("id")
	if id < 1 {
		return 0, false
	}
	return id, true
}

func communityInteractionAdmin(c *gin.Context) bool {
	return c.GetInt("role") >= platform.RoleAdminUser
}

// communityInteractionRoot 只有官方（root）可以设置精选与置顶，
// 且要求本人已验证社区邮箱（与 fork 的角色+邮箱双重门槛一致）。
func (s *Server) communityInteractionRoot(c *gin.Context) bool {
	if c.GetInt("role") != platform.RoleRootUser {
		return false
	}
	var user *platform.User
	if value, ok := c.Get(contextKeyCommunityUser); ok {
		user, _ = value.(*platform.User)
	}
	if user != nil {
		if !user.IsEnabled() {
			return false
		}
	} else {
		resolved, err := s.deps.Users.GetByID(c.GetInt("id"))
		if err != nil || resolved == nil || resolved.Role != platform.RoleRootUser || !resolved.IsEnabled() {
			return false
		}
		user = resolved
	}
	verified, err := s.deps.Emails.IsVerified(user.Id)
	return err == nil && verified
}

func lockVisibleCommunityPost(tx *gorm.DB, id int) (*store.CommunityPost, error) {
	var post store.CommunityPost
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where(
		"id = ? AND status = ? AND deleted_at IS NULL", id, store.CommunityPostStatusVisible,
	).First(&post).Error; err != nil {
		return nil, err
	}
	return &post, nil
}

// ensureCommunityPostMeta 只依赖稳定的 post_id 键创建元数据行，
// 元数据模型增加计数与精选字段时无需改动这里的调用方。
func ensureCommunityPostMeta(tx *gorm.DB, postID int) error {
	var meta store.CommunityPostMeta
	result := tx.Unscoped().Where("post_id = ?", postID).First(&meta)
	if result.Error == nil {
		if meta.DeletedAt.Valid {
			return tx.Unscoped().Model(&store.CommunityPostMeta{}).
				Where("id = ?", meta.Id).Update("deleted_at", nil).Error
		}
		return nil
	}
	if !errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return result.Error
	}
	return tx.Create(&store.CommunityPostMeta{PostId: postID}).Error
}

func adjustCommunityPostMetaCounter(tx *gorm.DB, postID int, column string, delta int) error {
	if delta == 0 {
		return nil
	}
	if err := ensureCommunityPostMeta(tx, postID); err != nil {
		return err
	}
	// column 只来自本文件的字面常量；取值始终参数绑定，绝不来自请求。
	return tx.Model(&store.CommunityPostMeta{}).
		Where("post_id = ?", postID).
		UpdateColumn(column, gorm.Expr(column+" + ?", delta)).Error
}

// ListCommunityBoards GET /api/community/boards。
func (s *Server) ListCommunityBoards(c *gin.Context) {
	boards := []string{"discussion", "help", "showcase", "tutorial", "resource"}
	communityInteractionResponse(c, http.StatusOK, "", gin.H{"items": boards})
}

// ListCommunityTags GET /api/community/tags。
func (s *Server) ListCommunityTags(c *gin.Context) {
	page, pageSize := communityInteractionPage(c)
	query := s.deps.DB.Model(&store.CommunityTag{}).
		Select("community_tags.id, community_tags.name, COUNT(DISTINCT community_post_tags.post_id) AS post_count").
		Joins("JOIN community_post_tags ON community_post_tags.tag_id = community_tags.id AND community_post_tags.deleted_at IS NULL").
		Joins("JOIN community_posts ON community_posts.id = community_post_tags.post_id AND community_posts.status = ? AND community_posts.deleted_at IS NULL", store.CommunityPostStatusVisible).
		Where("community_tags.deleted_at IS NULL").
		Group("community_tags.id, community_tags.name")

	if keyword := strings.TrimSpace(c.Query("keyword")); keyword != "" {
		if len([]byte(keyword)) > 80 {
			communityInteractionResponse(c, http.StatusOK, "搜索关键词过长", nil)
			return
		}
		like := likePattern(keyword)
		query = query.Where("(community_tags.name LIKE ? ESCAPE '"+likeEscapeSQL+"')", like)
	}

	var total int64
	countQuery := s.deps.DB.Model(&store.CommunityTag{}).
		Joins("JOIN community_post_tags ON community_post_tags.tag_id = community_tags.id AND community_post_tags.deleted_at IS NULL").
		Joins("JOIN community_posts ON community_posts.id = community_post_tags.post_id AND community_posts.status = ? AND community_posts.deleted_at IS NULL", store.CommunityPostStatusVisible).
		Where("community_tags.deleted_at IS NULL")
	if keyword := strings.TrimSpace(c.Query("keyword")); keyword != "" {
		like := likePattern(keyword)
		countQuery = countQuery.Where("(community_tags.name LIKE ? ESCAPE '"+likeEscapeSQL+"')", like)
	}
	if err := countQuery.Select("COUNT(DISTINCT community_tags.id)").Scan(&total).Error; err != nil {
		communityInteractionResponse(c, http.StatusInternalServerError, "标签读取失败", nil)
		return
	}

	type tagItem struct {
		ID        int    `json:"id"`
		Name      string `json:"name"`
		PostCount int64  `json:"post_count"`
	}
	var tags []tagItem
	if err := query.Order("post_count DESC, community_tags.name ASC, community_tags.id ASC").
		Limit(pageSize).Offset((page - 1) * pageSize).Find(&tags).Error; err != nil {
		communityInteractionResponse(c, http.StatusInternalServerError, "标签读取失败", nil)
		return
	}
	communityInteractionResponse(c, http.StatusOK, "", gin.H{"items": tags, "total": total, "page": page, "page_size": pageSize})
}

func communityPostLike(tx *gorm.DB, postID, userID int) (bool, error) {
	var like store.CommunityPostLike
	err := tx.Unscoped().Clauses(clause.Locking{Strength: "UPDATE"}).Where(
		"post_id = ? AND user_id = ?", postID, userID,
	).First(&like).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		like = store.CommunityPostLike{PostId: postID, UserId: userID}
		if err := tx.Create(&like).Error; err != nil {
			// 并发下唯一键可能被另一方抢先：已有有效关系视为幂等成功，不重复加计数。
			var active int64
			if countErr := tx.Model(&store.CommunityPostLike{}).Where(
				"post_id = ? AND user_id = ? AND deleted_at IS NULL", postID, userID,
			).Count(&active).Error; countErr != nil || active == 0 {
				return false, err
			}
			return false, nil
		}
		return true, adjustCommunityPostMetaCounter(tx, postID, "like_count", 1)
	}
	if err != nil {
		return false, err
	}
	restored := tx.Unscoped().Model(&store.CommunityPostLike{}).
		Where("id = ? AND deleted_at IS NOT NULL", like.Id).
		Update("deleted_at", nil)
	if restored.Error != nil {
		return false, restored.Error
	}
	if restored.RowsAffected == 1 {
		return true, adjustCommunityPostMetaCounter(tx, postID, "like_count", 1)
	}
	return false, nil
}

func communityPostUnlike(tx *gorm.DB, postID, userID int) (bool, error) {
	deleted := tx.Where("post_id = ? AND user_id = ? AND deleted_at IS NULL", postID, userID).
		Delete(&store.CommunityPostLike{})
	if deleted.Error != nil {
		return false, deleted.Error
	}
	if deleted.RowsAffected != 1 {
		return false, nil
	}
	return true, adjustCommunityPostMetaCounter(tx, postID, "like_count", -1)
}

func communityPostFavorite(tx *gorm.DB, postID, userID int) (bool, error) {
	var favorite store.CommunityPostFavorite
	err := tx.Unscoped().Clauses(clause.Locking{Strength: "UPDATE"}).Where(
		"post_id = ? AND user_id = ?", postID, userID,
	).First(&favorite).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		favorite = store.CommunityPostFavorite{PostId: postID, UserId: userID}
		if err := tx.Create(&favorite).Error; err != nil {
			var active int64
			if countErr := tx.Model(&store.CommunityPostFavorite{}).Where(
				"post_id = ? AND user_id = ? AND deleted_at IS NULL", postID, userID,
			).Count(&active).Error; countErr != nil || active == 0 {
				return false, err
			}
			return false, nil
		}
		return true, adjustCommunityPostMetaCounter(tx, postID, "favorite_count", 1)
	}
	if err != nil {
		return false, err
	}
	restored := tx.Unscoped().Model(&store.CommunityPostFavorite{}).
		Where("id = ? AND deleted_at IS NOT NULL", favorite.Id).
		Update("deleted_at", nil)
	if restored.Error != nil {
		return false, restored.Error
	}
	if restored.RowsAffected == 1 {
		return true, adjustCommunityPostMetaCounter(tx, postID, "favorite_count", 1)
	}
	return false, nil
}

func communityPostUnfavorite(tx *gorm.DB, postID, userID int) (bool, error) {
	deleted := tx.Where("post_id = ? AND user_id = ? AND deleted_at IS NULL", postID, userID).
		Delete(&store.CommunityPostFavorite{})
	if deleted.Error != nil {
		return false, deleted.Error
	}
	if deleted.RowsAffected != 1 {
		return false, nil
	}
	return true, adjustCommunityPostMetaCounter(tx, postID, "favorite_count", -1)
}

// FavoriteCommunityPost POST /api/community/posts/:id/favorite。
func (s *Server) FavoriteCommunityPost(c *gin.Context) {
	postID, ok := communityInteractionID(c, "id")
	if !ok {
		communityInteractionResponse(c, http.StatusNotFound, "帖子不存在", nil)
		return
	}
	userID, ok := communityInteractionUserID(c)
	if !ok {
		communityInteractionResponse(c, http.StatusUnauthorized, "请先登录", nil)
		return
	}
	var changed bool
	err := s.deps.DB.Transaction(func(tx *gorm.DB) error {
		if _, err := lockVisibleCommunityPost(tx, postID); err != nil {
			return gorm.ErrRecordNotFound
		}
		var err error
		changed, err = communityPostFavorite(tx, postID, userID)
		return err
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		communityInteractionResponse(c, http.StatusNotFound, "帖子不存在", nil)
		return
	}
	if err != nil {
		communityInteractionResponse(c, http.StatusInternalServerError, "收藏失败", nil)
		return
	}
	communityInteractionResponse(c, http.StatusOK, "", gin.H{"favorited": true, "changed": changed})
}

// UnfavoriteCommunityPost DELETE /api/community/posts/:id/favorite。
func (s *Server) UnfavoriteCommunityPost(c *gin.Context) {
	postID, ok := communityInteractionID(c, "id")
	if !ok {
		communityInteractionResponse(c, http.StatusNotFound, "帖子不存在", nil)
		return
	}
	userID, ok := communityInteractionUserID(c)
	if !ok {
		communityInteractionResponse(c, http.StatusUnauthorized, "请先登录", nil)
		return
	}
	var changed bool
	err := s.deps.DB.Transaction(func(tx *gorm.DB) error {
		if _, err := lockVisibleCommunityPost(tx, postID); err != nil {
			return gorm.ErrRecordNotFound
		}
		var err error
		changed, err = communityPostUnfavorite(tx, postID, userID)
		return err
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		communityInteractionResponse(c, http.StatusNotFound, "帖子不存在", nil)
		return
	}
	if err != nil {
		communityInteractionResponse(c, http.StatusInternalServerError, "取消收藏失败", nil)
		return
	}
	communityInteractionResponse(c, http.StatusOK, "", gin.H{"favorited": false, "changed": changed})
}

// LikeCommunityPost POST /api/community/posts/:id/like。
func (s *Server) LikeCommunityPost(c *gin.Context) {
	postID, ok := communityInteractionID(c, "id")
	if !ok {
		communityInteractionResponse(c, http.StatusNotFound, "帖子不存在", nil)
		return
	}
	userID, ok := communityInteractionUserID(c)
	if !ok {
		communityInteractionResponse(c, http.StatusUnauthorized, "请先登录", nil)
		return
	}
	var changed bool
	err := s.deps.DB.Transaction(func(tx *gorm.DB) error {
		if _, err := lockVisibleCommunityPost(tx, postID); err != nil {
			return gorm.ErrRecordNotFound
		}
		var err error
		changed, err = communityPostLike(tx, postID, userID)
		return err
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		communityInteractionResponse(c, http.StatusNotFound, "帖子不存在", nil)
		return
	}
	if err != nil {
		communityInteractionResponse(c, http.StatusInternalServerError, "点赞失败", nil)
		return
	}
	communityInteractionResponse(c, http.StatusOK, "", gin.H{"liked": true, "changed": changed})
}

// UnlikeCommunityPost DELETE /api/community/posts/:id/like。
func (s *Server) UnlikeCommunityPost(c *gin.Context) {
	postID, ok := communityInteractionID(c, "id")
	if !ok {
		communityInteractionResponse(c, http.StatusNotFound, "帖子不存在", nil)
		return
	}
	userID, ok := communityInteractionUserID(c)
	if !ok {
		communityInteractionResponse(c, http.StatusUnauthorized, "请先登录", nil)
		return
	}
	var changed bool
	err := s.deps.DB.Transaction(func(tx *gorm.DB) error {
		if _, err := lockVisibleCommunityPost(tx, postID); err != nil {
			return gorm.ErrRecordNotFound
		}
		var err error
		changed, err = communityPostUnlike(tx, postID, userID)
		return err
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		communityInteractionResponse(c, http.StatusNotFound, "帖子不存在", nil)
		return
	}
	if err != nil {
		communityInteractionResponse(c, http.StatusInternalServerError, "取消点赞失败", nil)
		return
	}
	communityInteractionResponse(c, http.StatusOK, "", gin.H{"liked": false, "changed": changed})
}

func communityUserFollow(tx *gorm.DB, followerID, followingID int) (bool, error) {
	var follow store.CommunityUserFollow
	err := tx.Unscoped().Clauses(clause.Locking{Strength: "UPDATE"}).Where(
		"follower_user_id = ? AND followed_user_id = ?", followerID, followingID,
	).First(&follow).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		follow = store.CommunityUserFollow{FollowerUserId: followerID, FollowedUserId: followingID}
		if err := tx.Create(&follow).Error; err != nil {
			var active int64
			if countErr := tx.Model(&store.CommunityUserFollow{}).Where(
				"follower_user_id = ? AND followed_user_id = ? AND deleted_at IS NULL", followerID, followingID,
			).Count(&active).Error; countErr != nil || active == 0 {
				return false, err
			}
			return false, nil
		}
		return true, nil
	}
	if err != nil {
		return false, err
	}
	restored := tx.Unscoped().Model(&store.CommunityUserFollow{}).
		Where("id = ? AND deleted_at IS NOT NULL", follow.Id).
		Update("deleted_at", nil)
	if restored.Error != nil {
		return false, restored.Error
	}
	return restored.RowsAffected == 1, nil
}

func communityUserUnfollow(tx *gorm.DB, followerID, followingID int) (bool, error) {
	deleted := tx.Where("follower_user_id = ? AND followed_user_id = ? AND deleted_at IS NULL", followerID, followingID).
		Delete(&store.CommunityUserFollow{})
	if deleted.Error != nil {
		return false, deleted.Error
	}
	return deleted.RowsAffected == 1, nil
}

// FollowCommunityAuthor POST /api/community/authors/:id/follow。
func (s *Server) FollowCommunityAuthor(c *gin.Context) {
	authorID, ok := communityInteractionID(c, "id")
	if !ok {
		communityInteractionResponse(c, http.StatusNotFound, "作者不存在", nil)
		return
	}
	followerID, ok := communityInteractionUserID(c)
	if !ok {
		communityInteractionResponse(c, http.StatusUnauthorized, "请先登录", nil)
		return
	}
	if authorID == followerID {
		communityInteractionResponse(c, http.StatusOK, "不能关注自己", nil)
		return
	}
	// fork 直接查 users 表（id + status=enabled + deleted_at IS NULL）；
	// 新协议账号一律走只读投影，投影不带 deleted_at 列（见迁移报告的已知差异）。
	author, err := s.deps.Users.GetByID(authorID)
	if err != nil || !author.IsEnabled() {
		communityInteractionResponse(c, http.StatusNotFound, "作者不存在", nil)
		return
	}
	var changed bool
	if err := s.deps.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		changed, err = communityUserFollow(tx, followerID, authorID)
		return err
	}); err != nil {
		communityInteractionResponse(c, http.StatusInternalServerError, "关注失败", nil)
		return
	}
	communityInteractionResponse(c, http.StatusOK, "", gin.H{"following": true, "changed": changed})
}

// UnfollowCommunityAuthor DELETE /api/community/authors/:id/follow。
func (s *Server) UnfollowCommunityAuthor(c *gin.Context) {
	authorID, ok := communityInteractionID(c, "id")
	if !ok {
		communityInteractionResponse(c, http.StatusNotFound, "作者不存在", nil)
		return
	}
	followerID, ok := communityInteractionUserID(c)
	if !ok {
		communityInteractionResponse(c, http.StatusUnauthorized, "请先登录", nil)
		return
	}
	var changed bool
	if err := s.deps.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		changed, err = communityUserUnfollow(tx, followerID, authorID)
		return err
	}); err != nil {
		communityInteractionResponse(c, http.StatusInternalServerError, "取消关注失败", nil)
		return
	}
	communityInteractionResponse(c, http.StatusOK, "", gin.H{"following": false, "changed": changed})
}

// AcceptCommunityComment PUT /api/community/posts/:post_id/comments/:comment_id/accept。
func (s *Server) AcceptCommunityComment(c *gin.Context) {
	postParam := "post_id"
	if strings.TrimSpace(c.Param(postParam)) == "" {
		postParam = "id"
	}
	postID, postOK := communityInteractionID(c, postParam)
	commentID, commentOK := communityInteractionID(c, "comment_id")
	if !postOK || !commentOK {
		communityInteractionResponse(c, http.StatusNotFound, "帖子或评论不存在", nil)
		return
	}
	userID, ok := communityInteractionUserID(c)
	if !ok {
		communityInteractionResponse(c, http.StatusUnauthorized, "请先登录", nil)
		return
	}
	var accepted bool
	err := s.deps.DB.Transaction(func(tx *gorm.DB) error {
		post, err := lockVisibleCommunityPost(tx, postID)
		if err != nil {
			return gorm.ErrRecordNotFound
		}
		if post.AuthorUserId != userID && !communityInteractionAdmin(c) {
			return gorm.ErrRecordNotFound
		}
		var comment store.CommunityComment
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where(
			"id = ? AND post_id = ? AND status = ? AND deleted_at IS NULL",
			commentID, postID, store.CommunityCommentStatusVisible,
		).First(&comment).Error; err != nil {
			return gorm.ErrRecordNotFound
		}
		var meta store.CommunityPostMeta
		if err := tx.Where("post_id = ? AND deleted_at IS NULL", postID).First(&meta).Error; err != nil || meta.ContentType != store.CommunityPostContentTypeQuestion {
			return gorm.ErrRecordNotFound
		}
		result := tx.Model(&store.CommunityPostMeta{}).Where("post_id = ? AND deleted_at IS NULL", postID).
			Update("accepted_comment_id", commentID)
		if result.Error != nil {
			return result.Error
		}
		accepted = result.RowsAffected > 0
		return nil
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		communityInteractionResponse(c, http.StatusNotFound, "帖子或评论不存在", nil)
		return
	}
	if err != nil {
		communityInteractionResponse(c, http.StatusInternalServerError, "采纳评论失败", nil)
		return
	}
	communityInteractionResponse(c, http.StatusOK, "", gin.H{"accepted": true, "changed": accepted, "comment_id": commentID})
}

type communityPostRankingItem struct {
	ID            int    `json:"id"`
	Title         string `json:"title"`
	Board         string `json:"board"`
	AuthorUserID  int    `json:"author_user_id"`
	AuthorName    string `json:"author_name"`
	LikeCount     int64  `json:"like_count"`
	FavoriteCount int64  `json:"favorite_count"`
	CommentCount  int64  `json:"comment_count"`
	ViewCount     int64  `json:"view_count"`
	CurationScore int64  `json:"curation_score"`
	Score         int64  `json:"score"`
}

type communityAuthorRankingItem struct {
	AuthorUserID  int    `json:"author_user_id"`
	AuthorName    string `json:"author_name"`
	PostCount     int64  `json:"post_count"`
	LikeCount     int64  `json:"like_count"`
	CommentCount  int64  `json:"comment_count"`
	FollowerCount int64  `json:"follower_count"`
	Score         int64  `json:"score"`
}

// ListCommunityRankings GET /api/community/rankings?type=posts|authors。
func (s *Server) ListCommunityRankings(c *gin.Context) {
	rankingType := strings.ToLower(strings.TrimSpace(c.DefaultQuery("type", communityRankingPosts)))
	if rankingType != communityRankingPosts && rankingType != communityRankingAuthors && rankingType != communityRankingMods {
		communityInteractionResponse(c, http.StatusOK, "排行榜类型无效", nil)
		return
	}
	if _, valid := communityTimeRangeStart(c.Query("range"), time.Now()); !valid {
		communityInteractionResponse(c, http.StatusOK, "时间范围无效", nil)
		return
	}
	page, pageSize := communityInteractionPage(c)
	if rankingType == communityRankingPosts {
		s.listCommunityPostRankings(c, page, pageSize)
		return
	}
	if rankingType == communityRankingMods {
		s.listCommunityModRankings(c, page, pageSize)
		return
	}
	s.listCommunityAuthorRankings(c, page, pageSize)
}

func (s *Server) listCommunityPostRankings(c *gin.Context, page, pageSize int) {
	rangeStart, _ := communityTimeRangeStart(c.Query("range"), time.Now())
	base := s.deps.DB.Model(&store.CommunityPost{}).
		Select("community_posts.id, community_posts.title, community_posts.board, community_posts.author_user_id, community_posts.author_name, COALESCE(community_post_metas.like_count, 0) AS like_count, COALESCE(community_post_metas.favorite_count, 0) AS favorite_count, community_posts.comment_count AS comment_count, COALESCE(community_post_metas.view_count, 0) AS view_count, CASE WHEN COALESCE(community_post_metas.featured, 0) <> 0 THEN 1 ELSE 0 END AS curation_score, COALESCE(community_post_metas.like_count, 0) AS score").
		Joins("LEFT JOIN community_post_metas ON community_post_metas.post_id = community_posts.id AND community_post_metas.deleted_at IS NULL").
		Where("community_posts.status = ? AND community_posts.deleted_at IS NULL", store.CommunityPostStatusVisible)
	countQuery := s.deps.DB.Model(&store.CommunityPost{}).Where(
		"status = ? AND deleted_at IS NULL", store.CommunityPostStatusVisible,
	)
	if rangeStart > 0 {
		end := time.Now().Unix()
		base = base.Select("community_posts.id, community_posts.title, community_posts.board, community_posts.author_user_id, community_posts.author_name, (SELECT COUNT(*) FROM community_post_likes cpl_window WHERE cpl_window.post_id = community_posts.id AND cpl_window.deleted_at IS NULL AND cpl_window.updated_at >= ? AND cpl_window.updated_at < ?) AS like_count, (SELECT COUNT(*) FROM community_post_likes cpl_score WHERE cpl_score.post_id = community_posts.id AND cpl_score.deleted_at IS NULL AND cpl_score.updated_at >= ? AND cpl_score.updated_at < ?) AS score", rangeStart, end, rangeStart, end).
			Where("EXISTS (SELECT 1 FROM community_post_likes cpl_visible WHERE cpl_visible.post_id = community_posts.id AND cpl_visible.deleted_at IS NULL AND cpl_visible.updated_at >= ? AND cpl_visible.updated_at < ?)", rangeStart, end)
		countQuery = countQuery.Where("EXISTS (SELECT 1 FROM community_post_likes cpl_count WHERE cpl_count.post_id = community_posts.id AND cpl_count.deleted_at IS NULL AND cpl_count.updated_at >= ? AND cpl_count.updated_at < ?)", rangeStart, end)
	}

	var total int64
	if err := countQuery.Count(&total).Error; err != nil {
		communityInteractionResponse(c, http.StatusInternalServerError, "排行榜读取失败", nil)
		return
	}
	var items []communityPostRankingItem
	if err := base.Order("score DESC, community_posts.created_at DESC, community_posts.id DESC").
		Limit(pageSize).Offset((page - 1) * pageSize).Find(&items).Error; err != nil {
		communityInteractionResponse(c, http.StatusInternalServerError, "排行榜读取失败", nil)
		return
	}
	for i := range items {
		name, err := s.communityRankingNickname(items[i].AuthorUserID, items[i].AuthorName)
		if err != nil { communityInteractionResponse(c, http.StatusInternalServerError, "排行作者资料读取失败", nil); return }
		items[i].AuthorName = name
	}
	communityInteractionResponse(c, http.StatusOK, "", communityRankingData(c, items, total, page, pageSize, communityRankingPosts))
}

type communityModRankingItem struct {
	PostID        int    `json:"post_id"`
	Title         string `json:"title"`
	AuthorUserID  int    `json:"author_user_id"`
	AuthorName    string `json:"author_name"`
	DownloadCount int64  `json:"download_count"`
	Score         int64  `json:"score"`
}

// listCommunityModRankings 按真实资源下载计数排行，只纳入 .rwmod/.zip
// 社区资源；时间范围按资源创建时间过滤，避免把历史下载总数伪装成窗口内新增。
func (s *Server) listCommunityModRankings(c *gin.Context, page, pageSize int) {
	rangeStart, _ := communityTimeRangeStart(c.Query("range"), time.Now())
	query := s.deps.DB.Table("community_posts AS cp").
		Select("cp.id AS post_id, cp.title, cp.author_user_id, cp.author_name, COALESCE(SUM(cmr.download_count), 0) AS download_count, COALESCE(SUM(cmr.download_count), 0) AS score").
		Joins("JOIN community_resources AS cmr ON cmr.post_id = cp.id AND cmr.status = ? AND cmr.deleted_at IS NULL", store.CommunityResourceStatusVisible).
		Where("cp.status = ? AND cp.deleted_at IS NULL AND LOWER(cmr.display_name) LIKE ?", store.CommunityPostStatusVisible, "%.rwmod")
	countQuery := s.deps.DB.Table("community_posts AS cp").
		Joins("JOIN community_resources AS cmr ON cmr.post_id = cp.id AND cmr.status = ? AND cmr.deleted_at IS NULL", store.CommunityResourceStatusVisible).
		Where("cp.status = ? AND cp.deleted_at IS NULL AND LOWER(cmr.display_name) LIKE ?", store.CommunityPostStatusVisible, "%.rwmod")
	if rangeStart > 0 {
		windowDownloads := s.deps.DB.Model(&store.CommunityResourceDownload{}).
			Select("resource_id, COUNT(*) AS download_count").Where("created_at >= ? AND created_at < ?", rangeStart, time.Now().Unix()).Group("resource_id")
		query = query.Joins("JOIN (?) AS downloads_window ON downloads_window.resource_id = cmr.id", windowDownloads).
			Select("cp.id AS post_id, cp.title, cp.author_user_id, cp.author_name, SUM(downloads_window.download_count) AS download_count, SUM(downloads_window.download_count) AS score")
		countQuery = countQuery.Joins("JOIN (?) AS downloads_window ON downloads_window.resource_id = cmr.id", windowDownloads)
	}
	query = query.Group("cp.id, cp.title, cp.author_user_id, cp.author_name")
	var total int64
	if err := countQuery.Distinct("cp.id").Count(&total).Error; err != nil {
		communityInteractionResponse(c, http.StatusInternalServerError, "排行榜读取失败", nil)
		return
	}
	var items []communityModRankingItem
	if err := query.Order("score DESC, cp.created_at DESC, cp.id DESC").Limit(pageSize).Offset((page - 1) * pageSize).Find(&items).Error; err != nil {
		communityInteractionResponse(c, http.StatusInternalServerError, "排行榜读取失败", nil)
		return
	}
	for i := range items {
		name, err := s.communityRankingNickname(items[i].AuthorUserID, items[i].AuthorName)
		if err != nil { communityInteractionResponse(c, http.StatusInternalServerError, "排行作者资料读取失败", nil); return }
		items[i].AuthorName = name
	}
	communityInteractionResponse(c, http.StatusOK, "", communityRankingData(c, items, total, page, pageSize, communityRankingMods))
}

func (s *Server) listCommunityAuthorRankings(c *gin.Context, page, pageSize int) {
	rangeStart, _ := communityTimeRangeStart(c.Query("range"), time.Now())
	query := s.deps.DB.Model(&store.CommunityPost{}).
		Select("community_posts.author_user_id, MAX(community_posts.author_name) AS author_name, COUNT(DISTINCT community_posts.id) AS post_count, COALESCE(SUM(community_post_metas.like_count), 0) AS like_count, COALESCE(SUM(community_posts.comment_count), 0) AS comment_count, (SELECT COUNT(*) FROM community_user_follows WHERE community_user_follows.followed_user_id = community_posts.author_user_id AND community_user_follows.deleted_at IS NULL) AS follower_count, (COALESCE(SUM(community_post_metas.like_count), 0) + COALESCE(SUM(community_posts.comment_count), 0) * 2 + (SELECT COUNT(*) FROM community_user_follows AS ranking_follows WHERE ranking_follows.followed_user_id = community_posts.author_user_id AND ranking_follows.deleted_at IS NULL) * 3) AS score").
		Joins("LEFT JOIN community_post_metas ON community_post_metas.post_id = community_posts.id AND community_post_metas.deleted_at IS NULL").
		Where("community_posts.status = ? AND community_posts.deleted_at IS NULL", store.CommunityPostStatusVisible).
		Group("community_posts.author_user_id")
	countQuery := s.deps.DB.Model(&store.CommunityPost{}).Where(
		"status = ? AND deleted_at IS NULL", store.CommunityPostStatusVisible,
	)
	if rangeStart > 0 {
		query = query.Where("community_posts.created_at >= ?", rangeStart)
		countQuery = countQuery.Where("created_at >= ?", rangeStart)
	}

	var total int64
	if err := countQuery.Distinct("author_user_id").Count(&total).Error; err != nil {
		communityInteractionResponse(c, http.StatusInternalServerError, "排行榜读取失败", nil)
		return
	}
	var items []communityAuthorRankingItem
	if err := query.Order("score DESC, post_count DESC, author_user_id ASC").
		Limit(pageSize).Offset((page - 1) * pageSize).Find(&items).Error; err != nil {
		communityInteractionResponse(c, http.StatusInternalServerError, "排行榜读取失败", nil)
		return
	}
	for i := range items {
		name, err := s.communityRankingNickname(items[i].AuthorUserID, items[i].AuthorName)
		if err != nil { communityInteractionResponse(c, http.StatusInternalServerError, "排行作者资料读取失败", nil); return }
		items[i].AuthorName = name
	}
	communityInteractionResponse(c, http.StatusOK, "", gin.H{"items": items, "total": total, "page": page, "page_size": pageSize, "type": communityRankingAuthors})
}

type communityCurationRequest struct {
	Featured *bool  `json:"featured"`
	Pinned   *bool  `json:"pinned"`
	Curated  *bool  `json:"curated"`
	Reason   string `json:"reason"`
}

// SetCommunityPostCuration PUT /api/community/moderation/posts/:id/curation。
func (s *Server) SetCommunityPostCuration(c *gin.Context) {
	if !s.communityInteractionRoot(c) {
		communityInteractionResponse(c, http.StatusForbidden, "无权执行社区管理操作", nil)
		return
	}
	postID, ok := communityInteractionID(c, "id")
	if !ok {
		communityInteractionResponse(c, http.StatusNotFound, "帖子不存在", nil)
		return
	}
	var req communityCurationRequest
	if err := c.ShouldBindJSON(&req); err != nil || (req.Featured == nil && req.Pinned == nil && req.Curated == nil) || strings.TrimSpace(req.Reason) == "" || len([]byte(req.Reason)) > 500 {
		communityInteractionResponse(c, http.StatusOK, "精选或置顶原因不能为空且不能超过 500 字节", nil)
		return
	}
	var featured, pinned bool
	if req.Featured != nil {
		featured = *req.Featured
	} else if req.Curated != nil {
		featured = *req.Curated
	}
	if req.Pinned != nil {
		pinned = *req.Pinned
	}

	var changed bool
	err := s.deps.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where(
			"id = ? AND deleted_at IS NULL", postID,
		).First(&store.CommunityPost{}).Error; err != nil {
			return gorm.ErrRecordNotFound
		}
		if err := ensureCommunityPostMeta(tx, postID); err != nil {
			return err
		}
		var current store.CommunityPostMeta
		if err := tx.Where("post_id = ?", postID).First(&current).Error; err != nil {
			return err
		}
		if req.Featured == nil && req.Curated == nil {
			featured = current.Featured
		}
		if req.Pinned == nil {
			pinned = current.Pinned
		}
		values := map[string]interface{}{"featured": featured, "pinned": pinned}
		result := tx.Model(&store.CommunityPostMeta{}).Where("post_id = ?", postID).Updates(values)
		if result.Error != nil {
			return result.Error
		}
		changed = current.Featured != featured || current.Pinned != pinned
		if err := tx.Create(&store.CommunityModerationEvent{TargetType: "post", TargetId: postID, Action: "curation", Reason: strings.TrimSpace(req.Reason), ModeratorUserId: c.GetInt("id")}).Error; err != nil {
			return err
		}
		return nil
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		communityInteractionResponse(c, http.StatusNotFound, "帖子不存在", nil)
		return
	}
	if err != nil {
		communityInteractionResponse(c, http.StatusInternalServerError, "帖子精选状态更新失败", nil)
		return
	}
	communityInteractionResponse(c, http.StatusOK, "", gin.H{"featured": featured, "pinned": pinned, "curated": featured, "changed": changed})
}
