package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
)

// 社区内容域共享基础（逐字平移自 fork 的 controller/community.go）：
// - community_base.go        常量/分页/校验/响应构造/extras 加载/列表查询（本文件）
// - community_post.go        帖子与评论 CRUD
// - community_interaction.go 板块/标签/排行/点赞/关注/采纳/精选
// - community_moderation.go  审核队列/隐藏恢复/审核事件
// - community_resource.go    资源上传/下载/删除与配额
// 适配点：model.DB → s.deps.DB；model.CommunityXxx → store.CommunityXxx；
// 包级限流器/锁 → Server 上的 s.limiter/s.postLocks/s.resourceLocks。

const (
	communityPageSizeDefault   = 12
	communityPageSizeMax       = 50
	communityPageMax           = 10_000
	communityTitleMaxRunes     = 160
	communityBodyMaxBytes      = 256 << 10
	communityCommentMaxBytes   = 32 << 10
	communityResourceMaxSize   = 50 << 20
	communityResourceBodyMax   = communityResourceMaxSize + 256<<10
	communityUserResourceMax   = 500 << 20
	communityGlobalResourceMax = 5 << 30

	communityPostTable     = "community_posts"
	communityPostMetaTable = "community_post_metas"
	communityTagTable      = "community_tags"
	communityPostTagTable  = "community_post_tags"
	communityFollowTable   = "community_user_follows"

	communityFeedAll      = "all"
	communityFeedHot      = "hot"
	communityFeedFeatured = "featured"
	communityFeedDynamic  = store.CommunityPostContentTypeDynamic
	communityFeedQuestion = store.CommunityPostContentTypeQuestion
	communityFeedArticle  = store.CommunityPostContentTypeArticle

	communityPostMetaJoin  = "LEFT JOIN " + communityPostMetaTable + " AS cpm ON cpm.post_id = community_posts.id AND cpm.deleted_at IS NULL"
	communityFollowingJoin = "JOIN " + communityFollowTable + " AS cuf ON cuf.followed_user_id = community_posts.author_user_id AND cuf.deleted_at IS NULL AND cuf.follower_user_id = ?"
	communityPostOrderAll  = "COALESCE(cpm.pinned, 0) DESC, COALESCE(cpm.featured, 0) DESC, community_posts.created_at DESC, community_posts.id DESC"
	communityPostOrderHot  = "(COALESCE(cpm.like_count, 0) * 4 + community_posts.comment_count * 3 + community_posts.resource_count * 2 + COALESCE(cpm.view_count, 0)) DESC, community_posts.created_at DESC, community_posts.id DESC"
)

// communityPostRequest 帖子创建/更新的请求体。ContentType/Tags 用指针区分
// 「未提供」与「清空」，更新时只同步提供了的字段。
type communityPostRequest struct {
	Board       string    `json:"board"`
	Title       string    `json:"title"`
	Body        string    `json:"body"`
	ContentType *string   `json:"content_type"`
	Tags        *[]string `json:"tags"`
}

type communityCommentRequest struct {
	Body string `json:"body"`
}

type communityModerationRequest struct {
	Status string `json:"status"`
	Reason string `json:"reason"`
}

func communityPage(c *gin.Context) (int, int) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", strconv.Itoa(communityPageSizeDefault)))
	if page < 1 || page > communityPageMax {
		page = 1
	}
	if pageSize < 1 {
		pageSize = communityPageSizeDefault
	}
	if pageSize > communityPageSizeMax {
		pageSize = communityPageSizeMax
	}
	return page, pageSize
}

func normalizeCommunityContentType(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		value = store.CommunityPostContentTypeDiscussion
	}
	// 校验委托给 store 的白名单，保持与当前 schema 支持的内容类型兼容。
	if !store.IsCommunityPostContentType(value) && value != store.CommunityPostContentTypeDynamic && value != store.CommunityPostContentTypeQuestion && value != store.CommunityPostContentTypeArticle {
		return "", errors.New("内容类型无效")
	}
	return value, nil
}

func (s *Server) normalizeCommunityTags(values []string) ([]string, error) {
	if len(values) > 8 {
		return nil, errors.New("标签最多 8 个")
	}
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "" {
			return nil, errors.New("标签不能为空")
		}
		if utf8.RuneCountInString(value) > 32 {
			return nil, errors.New("标签过长")
		}
		if strings.IndexByte(value, 0) >= 0 {
			return nil, errors.New("标签包含非法字符")
		}
		if s.checkSensitiveText(value) {
			return nil, errors.New("标签包含不允许发布的词语")
		}
		key := strings.ToLower(value)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, value)
	}
	return result, nil
}

func (s *Server) validateCommunityText(title, body string, bodyMax int) error {
	if strings.TrimSpace(title) == "" {
		return errors.New("标题不能为空")
	}
	if utf8.RuneCountInString(title) > communityTitleMaxRunes {
		return errors.New("标题过长")
	}
	if strings.TrimSpace(body) == "" {
		return errors.New("正文不能为空")
	}
	if len([]byte(body)) > bodyMax {
		return errors.New("正文超过大小限制")
	}
	if strings.IndexByte(title, 0) >= 0 || strings.IndexByte(body, 0) >= 0 {
		return errors.New("内容包含非法字符")
	}
	if s.checkSensitiveText(title + "\n" + body) {
		return errors.New("内容包含不允许发布的词语")
	}
	return nil
}

// checkSensitiveText 判断文本是否命中敏感词（语义对齐 fork 的
// service.CheckSensitiveText + SensitiveWordContains：词表为空即放行，
// 大小写不敏感的子串包含）。词表读网关 options 的 SensitiveWords 键。
func (s *Server) checkSensitiveText(text string) bool {
	words := s.sensitiveWords()
	if len(words) == 0 || len(text) == 0 {
		return false
	}
	checkText := strings.ToLower(text)
	for _, word := range words {
		if strings.Contains(checkText, word) {
			return true
		}
	}
	return false
}

// sensitiveWords 从网关 options 读取敏感词表。
// fork 的选项处理按换行切分（SensitiveWordsFromString），任务约定按逗号，
// 两种分隔符都支持，保证两种存量数据格式都得到同样的过滤行为。
func (s *Server) sensitiveWords() []string {
	raw := s.deps.Options.String(platform.OptionSensitiveWords, "")
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	words := make([]string, 0, 16)
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' }) {
		// 与 fork 的 readRunes 一致：词本身去空白并小写后参与匹配。
		word := strings.ToLower(strings.TrimSpace(part))
		if word != "" {
			words = append(words, word)
		}
	}
	return words
}

// communityAuthor 取当前登录账号：优先用鉴权中间件放入 context 的投影，
// 取不到时按 id 回读（与 fork 的 community_user → GetUserById 顺序一致）。
func (s *Server) communityAuthor(c *gin.Context) (*platform.User, error) {
	if value, ok := c.Get(contextKeyCommunityUser); ok {
		if typed, ok := value.(*platform.User); ok && typed != nil {
			copy := *typed
			return s.communityAuthorWithProfile(&copy)
		}
	}
	user, err := s.deps.Users.GetByID(c.GetInt("id"))
	if err != nil {
		return nil, err
	}
	return s.communityAuthorWithProfile(user)
}

func (s *Server) communityAuthorWithProfile(user *platform.User) (*platform.User, error) {
	var profile store.CommunityProfile
	err := s.deps.DB.Where("user_id = ?", user.Id).First(&profile).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if err == nil {
		user.DisplayName = profile.Nickname
	}
	return user, nil
}

type communityPostExtras struct {
	AuthorNickname    string
	ContentType       string
	Tags              []string
	ViewCount         int
	LikeCount         int
	FavoriteCount     int
	Featured          bool
	Pinned            bool
	AcceptedCommentId *int
	Liked             bool
	Favorited         bool
	Following         bool
}

type communityPostTagRow struct {
	PostId int    `gorm:"column:post_id"`
	Name   string `gorm:"column:name"`
}

func communityPostResponse(post *store.CommunityPost, extras ...communityPostExtras) gin.H {
	value := communityPostExtras{ContentType: store.CommunityPostContentTypeDiscussion, Tags: []string{}}
	if len(extras) > 0 {
		value = extras[0]
		if value.ContentType == "" {
			value.ContentType = store.CommunityPostContentTypeDiscussion
		}
		if value.Tags == nil {
			value.Tags = []string{}
		}
	}
	authorName := post.AuthorName
	if value.AuthorNickname != "" {
		authorName = value.AuthorNickname
	}
	return gin.H{
		"id":                  post.Id,
		"board":               post.Board,
		"title":               post.Title,
		"body":                post.Body,
		"author_user_id":      post.AuthorUserId,
		"author_name":         authorName,
		"status":              post.Status,
		"resource_count":      post.ResourceCount,
		"comment_count":       post.CommentCount,
		"content_type":        value.ContentType,
		"tags":                value.Tags,
		"view_count":          value.ViewCount,
		"like_count":          value.LikeCount,
		"favorite_count":      value.FavoriteCount,
		"featured":            value.Featured,
		"pinned":              value.Pinned,
		"accepted_comment_id": value.AcceptedCommentId,
		"liked":               value.Liked,
		"favorited":           value.Favorited,
		"following":           value.Following,
		"created_at":          post.CreatedAt,
		"updated_at":          post.UpdatedAt,
	}
}

func loadCommunityPostExtras(db *gorm.DB, posts []store.CommunityPost, viewerID ...int) (map[int]communityPostExtras, error) {
	result := make(map[int]communityPostExtras, len(posts))
	if len(posts) == 0 {
		return result, nil
	}
	ids := make([]int, 0, len(posts))
	for _, post := range posts {
		ids = append(ids, post.Id)
		result[post.Id] = communityPostExtras{ContentType: store.CommunityPostContentTypeDiscussion, Tags: []string{}}
	}
	authorIDsForProfiles := make([]int, 0, len(posts))
	for _, post := range posts {
		authorIDsForProfiles = append(authorIDsForProfiles, post.AuthorUserId)
	}
	var profiles []store.CommunityProfile
	if err := db.Where("user_id IN ?", authorIDsForProfiles).Find(&profiles).Error; err != nil {
		return nil, err
	}
	nicknames := make(map[int]string, len(profiles))
	for _, profile := range profiles {
		nicknames[profile.UserId] = profile.Nickname
	}
	for _, post := range posts {
		value := result[post.Id]
		value.AuthorNickname = nicknames[post.AuthorUserId]
		result[post.Id] = value
	}
	var metas []store.CommunityPostMeta
	if err := db.Where("post_id IN ?", ids).Find(&metas).Error; err != nil {
		return nil, err
	}
	for _, meta := range metas {
		value := result[meta.PostId]
		value.ContentType = meta.ContentType
		value.ViewCount = meta.ViewCount
		value.LikeCount = meta.LikeCount
		value.FavoriteCount = meta.FavoriteCount
		value.Featured = meta.Featured

		value.Pinned = meta.Pinned
		value.AcceptedCommentId = meta.AcceptedCommentId
		result[meta.PostId] = value
	}
	var tags []communityPostTagRow
	if err := db.Table(communityPostTagTable+" AS cpt").
		Select("cpt.post_id, ct.name").
		Joins("JOIN "+communityTagTable+" AS ct ON ct.id = cpt.tag_id AND ct.deleted_at IS NULL").
		Where("cpt.post_id IN ? AND cpt.deleted_at IS NULL", ids).
		Order("cpt.created_at ASC, cpt.id ASC").Scan(&tags).Error; err != nil {
		return nil, err
	}
	for _, tag := range tags {
		value := result[tag.PostId]
		value.Tags = append(value.Tags, tag.Name)
		result[tag.PostId] = value
	}
	viewer := 0
	if len(viewerID) > 0 {
		viewer = viewerID[0]
	}
	if viewer > 0 {
		var likes []store.CommunityPostLike
		if err := db.Where("user_id = ? AND post_id IN ? AND deleted_at IS NULL", viewer, ids).Find(&likes).Error; err != nil {
			return nil, err
		}
		for _, like := range likes {
			value := result[like.PostId]
			value.Liked = true
			result[like.PostId] = value
		}
		var favorites []store.CommunityPostFavorite
		if err := db.Where("user_id = ? AND post_id IN ? AND deleted_at IS NULL", viewer, ids).Find(&favorites).Error; err != nil {
			return nil, err
		}
		for _, favorite := range favorites {
			value := result[favorite.PostId]
			value.Favorited = true
			result[favorite.PostId] = value
		}
		authorIDs := make([]int, 0, len(posts))
		seenAuthors := make(map[int]struct{}, len(posts))
		for _, post := range posts {
			if post.AuthorUserId == viewer {
				continue
			}
			if _, ok := seenAuthors[post.AuthorUserId]; ok {
				continue
			}
			seenAuthors[post.AuthorUserId] = struct{}{}
			authorIDs = append(authorIDs, post.AuthorUserId)
		}
		if len(authorIDs) > 0 {
			var follows []store.CommunityUserFollow
			if err := db.Where("follower_user_id = ? AND followed_user_id IN ? AND deleted_at IS NULL", viewer, authorIDs).Find(&follows).Error; err != nil {
				return nil, err
			}
			followed := make(map[int]struct{}, len(follows))
			for _, follow := range follows {
				followed[follow.FollowedUserId] = struct{}{}
			}
			for _, post := range posts {
				if _, ok := followed[post.AuthorUserId]; !ok {
					continue
				}
				value := result[post.Id]
				value.Following = true
				result[post.Id] = value
			}
		}
	}
	return result, nil
}

func ensureCommunityPostMetaV2(tx *gorm.DB, postID int, contentType *string) error {
	var meta store.CommunityPostMeta
	result := tx.Unscoped().Where("post_id = ?", postID).First(&meta)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		value := store.CommunityPostContentTypeDiscussion
		if contentType != nil {
			value = *contentType
		}
		return tx.Create(&store.CommunityPostMeta{PostId: postID, ContentType: value}).Error
	}
	if result.Error != nil {
		return result.Error
	}
	if meta.DeletedAt.Valid {
		if err := tx.Unscoped().Model(&store.CommunityPostMeta{}).Where("id = ?", meta.Id).Update("deleted_at", nil).Error; err != nil {
			return err
		}
	}
	if contentType != nil {
		if err := tx.Model(&store.CommunityPostMeta{}).Where("post_id = ?", postID).Update("content_type", *contentType).Error; err != nil {
			return err
		}
	}
	return nil
}

func syncCommunityPostTags(tx *gorm.DB, postID int, names []string) error {
	var existing []store.CommunityPostTag
	if err := tx.Unscoped().Where("post_id = ?", postID).Find(&existing).Error; err != nil {
		return err
	}
	existingByTag := make(map[int]store.CommunityPostTag, len(existing))
	for _, relation := range existing {
		existingByTag[relation.TagId] = relation
	}
	desired := make(map[string]struct{}, len(names))
	for _, name := range names {
		desired[name] = struct{}{}
	}
	for _, relation := range existing {
		var tag store.CommunityTag
		if err := tx.Unscoped().First(&tag, relation.TagId).Error; err != nil {
			return err
		}
		if relation.DeletedAt.Valid {
			continue
		}
		if _, ok := desired[tag.Name]; ok {
			continue
		}
		if err := tx.Where("id = ? AND deleted_at IS NULL", relation.Id).Delete(&store.CommunityPostTag{}).Error; err != nil {
			return err
		}
		if err := tx.Model(&store.CommunityTag{}).Where("id = ? AND usage_count > 0", tag.Id).
			UpdateColumn("usage_count", gorm.Expr("usage_count - ?", 1)).Error; err != nil {
			return err
		}
	}
	for _, name := range names {
		var tag store.CommunityTag
		result := tx.Unscoped().Where("name = ?", name).First(&tag)
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			tag = store.CommunityTag{Name: name}
			if err := tx.Create(&tag).Error; err != nil {
				return err
			}
		} else if result.Error != nil {
			return result.Error
		} else if tag.DeletedAt.Valid {
			if err := tx.Unscoped().Model(&store.CommunityTag{}).Where("id = ?", tag.Id).Updates(map[string]interface{}{"deleted_at": nil}).Error; err != nil {
				return err
			}
		}
		relation, exists := existingByTag[tag.Id]
		if exists && !relation.DeletedAt.Valid {
			continue
		}
		if exists {
			if err := tx.Unscoped().Model(&store.CommunityPostTag{}).Where("id = ?", relation.Id).Update("deleted_at", nil).Error; err != nil {
				return err
			}
		} else if err := tx.Create(&store.CommunityPostTag{PostId: postID, TagId: tag.Id}).Error; err != nil {
			return err
		}
		if err := tx.Model(&store.CommunityTag{}).Where("id = ?", tag.Id).
			UpdateColumn("usage_count", gorm.Expr("usage_count + ?", 1)).Error; err != nil {
			return err
		}
	}
	return nil
}

func saveCommunityPostV2(tx *gorm.DB, postID int, contentType *string, tags *[]string) error {
	if err := ensureCommunityPostMetaV2(tx, postID, contentType); err != nil {
		return err
	}
	if tags != nil {
		return syncCommunityPostTags(tx, postID, *tags)
	}
	return nil
}

func communityCommentResponse(comment *store.CommunityComment) gin.H {
	return gin.H{
		"id":             comment.Id,
		"post_id":        comment.PostId,
		"author_user_id": comment.AuthorUserId,
		"author_name":    comment.AuthorName,
		"body":           comment.Body,
		"status":         comment.Status,

		"created_at": comment.CreatedAt,
		"updated_at": comment.UpdatedAt,
	}
}

func communityResourceResponse(resource *store.CommunityResource) gin.H {
	return gin.H{
		"id":             resource.Id,
		"post_id":        resource.PostId,
		"author_user_id": resource.AuthorUserId,
		"display_name":   resource.DisplayName,
		"content_type":   resource.ContentType,
		"size":           resource.Size,
		"sha256":         resource.SHA256,
		"status":         resource.Status,
		"download_count": resource.DownloadCount,
		"created_at":     resource.CreatedAt,
		"download_url":   fmt.Sprintf("/api/community/resources/%d/download", resource.Id),
	}
}

// likeEscapeSQL 是 LIKE 的转义字符（单字符，直接拼进常量 SQL 片段）。
//
// 不能用反斜杠：同一段 SQL 在两种方言下无法同时合法——MariaDB 的字符串字面量把
// '\\' 解析成单个反斜杠，SQL 里下发 '\' 就是未终止字符串（1064 语法错误）；SQLite
// 不做字面量转义，把 '\\' 当两个字符，直接报「ESCAPE expression must be a single
// character」。'!' 在两种方言里都是普通单字符，且不受 NO_BACKSLASH_ESCAPES 影响。
const likeEscapeSQL = "!"

// likeEscapeValue 转义 LIKE 值里的转义符自身与两个通配符（不含两侧的 %）。
// 反斜杠不再是转义字符，作为普通字符原样保留（关键词经绑定参数下发，不经过字面量解析）。
func likeEscapeValue(value string) string {
	return strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(value)
}

// likePattern 把用户关键词转成 LIKE 模式（两侧补 %）。
func likePattern(keyword string) string {
	return "%" + likeEscapeValue(keyword) + "%"
}

func communityTimeRangeStart(raw string, now time.Time) (int64, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "all":
		return 0, true
	case "7d":
		return now.Add(-7 * 24 * time.Hour).Unix(), true
	case "30d":
		return now.Add(-30 * 24 * time.Hour).Unix(), true
	case "90d":
		return now.Add(-90 * 24 * time.Hour).Unix(), true
	case "365d":
		return now.Add(-365 * 24 * time.Hour).Unix(), true
	default:
		return 0, false
	}
}

func communityPostSortOrder(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "latest", "newest":
		return communityPostTable + ".created_at DESC, " + communityPostTable + ".id DESC", true
	case "likes":
		return "COALESCE(cpm.like_count, 0) DESC, " + communityPostTable + ".created_at DESC, " + communityPostTable + ".id DESC", true
	case "favorites":
		return "COALESCE(cpm.favorite_count, 0) DESC, " + communityPostTable + ".created_at DESC, " + communityPostTable + ".id DESC", true
	default:
		return "", false
	}
}

func (s *Server) communityPostListQueryFor(c *gin.Context, followingUserID, authorUserID int, includeHidden bool) (*gorm.DB, string, error) {
	feed := strings.ToLower(strings.TrimSpace(c.DefaultQuery("feed", communityFeedAll)))
	if feed != communityFeedAll && feed != communityFeedHot && feed != communityFeedFeatured && feed != communityFeedDynamic && feed != communityFeedQuestion && feed != communityFeedArticle {
		return nil, "", errors.New("无效的信息流类型")
	}
	statusFilter := communityPostTable + ".status = ? AND " + communityPostTable + ".deleted_at IS NULL"
	statusArgs := []interface{}{store.CommunityPostStatusVisible}
	if includeHidden {
		statusFilter = communityPostTable + ".status IN (?, ?) AND " + communityPostTable + ".deleted_at IS NULL"
		statusArgs = []interface{}{store.CommunityPostStatusVisible, store.CommunityPostStatusHidden}
	}
	query := s.deps.DB.Model(&store.CommunityPost{}).
		Where(statusFilter, statusArgs...).
		Joins(communityPostMetaJoin)
	if followingUserID > 0 {
		query = query.Joins(communityFollowingJoin, followingUserID)
	}
	if authorUserID > 0 {
		query = query.Where(communityPostTable+".author_user_id = ?", authorUserID)
	}
	if board := strings.TrimSpace(c.Query("board")); board != "" {
		if !store.IsCommunityBoard(board) {
			return nil, "", errors.New("未知社区板块")
		}
		query = query.Where(communityPostTable+".board = ?", board)
	}
	if keyword := strings.TrimSpace(c.Query("keyword")); keyword != "" {
		if len([]byte(keyword)) > 80 {
			return nil, "", errors.New("搜索关键词过长")
		}
		like := likePattern(keyword)
		query = query.Where("("+communityPostTable+".title LIKE ? ESCAPE '"+likeEscapeSQL+"' OR "+communityPostTable+".body LIKE ? ESCAPE '"+likeEscapeSQL+"')", like, like)
	}
	if tag := strings.ToLower(strings.TrimSpace(c.Query("tag"))); tag != "" {
		if utf8.RuneCountInString(tag) > 32 || strings.IndexByte(tag, 0) >= 0 {
			return nil, "", errors.New("标签无效")
		}
		query = query.Where("EXISTS (SELECT 1 FROM "+communityPostTagTable+" AS cpt_filter JOIN "+communityTagTable+" AS ct_filter ON ct_filter.id = cpt_filter.tag_id AND ct_filter.deleted_at IS NULL WHERE cpt_filter.post_id = "+communityPostTable+".id AND cpt_filter.deleted_at IS NULL AND ct_filter.name = ?)", tag)
	}
	if start, valid := communityTimeRangeStart(c.Query("range"), time.Now()); !valid {
		return nil, "", errors.New("时间范围无效")
	} else if start > 0 {
		query = query.Where(communityPostTable+".created_at >= ?", start)
	}
	modsOnly := c.Query("mods_only")
	if modsOnly != "" && modsOnly != "true" && modsOnly != "false" { return nil, "", errors.New("模组筛选无效") }
	if c.Query("only_mods") == "1" || modsOnly == "true" {
		// 普通 zip 可能是素材或其他资源，不能据扩展名推断可玩模组。
		query = query.Where("EXISTS (SELECT 1 FROM community_resources AS cmr_mod WHERE cmr_mod.post_id = "+communityPostTable+".id AND cmr_mod.status = ? AND cmr_mod.deleted_at IS NULL AND LOWER(cmr_mod.display_name) LIKE ?)", store.CommunityResourceStatusVisible, "%.rwmod")
	}
	switch feed {
	case communityFeedFeatured:
		query = query.Where("COALESCE(cpm.featured, 0) <> 0")
	case communityFeedDynamic, communityFeedQuestion, communityFeedArticle:
		query = query.Where("COALESCE(cpm.content_type, ?) = ?", store.CommunityPostContentTypeDiscussion, feed)
	}
	order := communityPostOrderAll
	if feed == communityFeedHot {
		order = communityPostOrderHot
	}
	if rawSort := strings.TrimSpace(c.Query("sort")); rawSort != "" {
		var valid bool
		order, valid = communityPostSortOrder(rawSort)
		if !valid {
			return nil, "", errors.New("排序方式无效")
		}
	}
	return query, order, nil
}

func (s *Server) listCommunityPosts(c *gin.Context, followingUserID int) {
	s.listCommunityPostsWithOptions(c, followingUserID, 0, false)
}

func (s *Server) listCommunityPostsWithOptions(c *gin.Context, followingUserID, authorUserID int, includeHidden bool) {
	page, pageSize := communityPage(c)
	query, order, err := s.communityPostListQueryFor(c, followingUserID, authorUserID, includeHidden)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": err.Error()})
		return
	}
	var total int64
	if err := query.Session(&gorm.Session{}).Count(&total).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "社区数据读取失败"})
		return
	}
	var posts []store.CommunityPost
	if err := query.Order(order).Limit(pageSize).Offset((page - 1) * pageSize).Find(&posts).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "社区数据读取失败"})
		return
	}
	extras, err := loadCommunityPostExtras(s.deps.DB, posts, c.GetInt("id"))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "社区数据读取失败"})
		return
	}
	items := make([]gin.H, 0, len(posts))
	for i := range posts {
		items = append(items, communityPostResponse(&posts[i], extras[posts[i].Id]))
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": gin.H{"items": items, "total": total, "page": page, "page_size": pageSize}})
}

// lockPost/lockResource 与 fork 的 lockCommunityPost/lockCommunityResource
// 同粒度：同一帖子/同一用户的资源写路径在本进程内串行，跨进程靠数据库行锁。
func (s *Server) lockPost(postId int) func() {
	index := postId % len(s.postLocks)
	if index < 0 {
		index = -index
	}
	s.postLocks[index].Lock()
	return s.postLocks[index].Unlock
}

func (s *Server) lockResource(userId int) func() {
	index := userId % len(s.resourceLocks)
	if index < 0 {
		index = -index
	}
	s.resourceLocks[index].Lock()
	return s.resourceLocks[index].Unlock
}
