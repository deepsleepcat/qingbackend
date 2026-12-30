package store

import "gorm.io/gorm"

// 本文件平移自网关 fork 的 model/community.go 与 community_quota.go。
// 字段、gorm 标签与表名必须与旧部署完全一致，搬迁数据后行为才不变。

// 社区内容的可见状态与帖子类型。
const (
	CommunityPostStatusVisible    = "visible"
	CommunityPostStatusHidden     = "hidden"
	CommunityCommentStatusVisible = "visible"
	CommunityCommentStatusHidden  = "hidden"

	CommunityResourceStatusVisible = "visible"
	CommunityResourceStatusHidden  = "hidden"

	CommunityPostContentTypeDiscussion = "discussion"
	CommunityPostContentTypeDynamic    = "dynamic"
	CommunityPostContentTypeQuestion   = "question"
	CommunityPostContentTypeArticle    = "article"
)

var communityBoards = map[string]struct{}{
	"discussion": {},
	"help":       {},
	"showcase":   {},
	"tutorial":   {},
	"resource":   {},
}

var communityPostContentTypes = map[string]struct{}{
	CommunityPostContentTypeDiscussion: {},
	CommunityPostContentTypeDynamic:    {},
	CommunityPostContentTypeQuestion:   {},
	CommunityPostContentTypeArticle:    {},
}

// IsCommunityBoard 判断板块名是否合法。
func IsCommunityBoard(board string) bool {
	_, ok := communityBoards[board]
	return ok
}

// IsCommunityPostContentType 判断帖子类型是否合法。
func IsCommunityPostContentType(contentType string) bool {
	_, ok := communityPostContentTypes[contentType]
	return ok
}

// CommunityPost 是用户创作的公开内容。作者字段只来自已认证账号，
// 绝不从请求体接收。
type CommunityPost struct {
	Id            int            `json:"id"`
	Board         string         `json:"board" gorm:"size:32;not null;index:idx_community_post_board_status_time,priority:1"`
	Title         string         `json:"title" gorm:"size:160;not null"`
	Body          string         `json:"body" gorm:"type:text;not null"`
	AuthorUserId  int            `json:"author_user_id" gorm:"not null;index:idx_community_post_author_time,priority:1"`
	AuthorName    string         `json:"author_name" gorm:"size:64;not null"`
	Status        string         `json:"status" gorm:"size:16;not null;default:visible;index:idx_community_post_board_status_time,priority:2"`
	ResourceCount int            `json:"resource_count" gorm:"not null;default:0"`
	CommentCount  int            `json:"comment_count" gorm:"not null;default:0"`
	CreatedAt     int64          `json:"created_at" gorm:"autoCreateTime;index:idx_community_post_board_status_time,priority:3;index:idx_community_post_author_time,priority:2"`
	UpdatedAt     int64          `json:"updated_at" gorm:"autoUpdateTime"`
	DeletedAt     gorm.DeletedAt `json:"-" gorm:"index"`
}

// TableName 固定表名。
func (CommunityPost) TableName() string { return "community_posts" }

// CommunityComment 是帖子的平铺回复。在审核与通知规则需要之前，
// 刻意不引入嵌套楼中楼。
type CommunityComment struct {
	Id           int            `json:"id"`
	PostId       int            `json:"post_id" gorm:"not null;index:idx_community_comment_post_status_time,priority:1"`
	AuthorUserId int            `json:"author_user_id" gorm:"not null;index"`
	AuthorName   string         `json:"author_name" gorm:"size:64;not null"`
	Body         string         `json:"body" gorm:"type:text;not null"`
	Status       string         `json:"status" gorm:"size:16;not null;default:visible;index:idx_community_comment_post_status_time,priority:2"`
	CreatedAt    int64          `json:"created_at" gorm:"autoCreateTime;index:idx_community_comment_post_status_time,priority:3"`
	UpdatedAt    int64          `json:"updated_at" gorm:"autoUpdateTime"`
	DeletedAt    gorm.DeletedAt `json:"-" gorm:"index"`
}

// TableName 固定表名。
func (CommunityComment) TableName() string { return "community_comments" }

// CommunityResource 的元数据与本地对象分开存放。对象键由服务端生成，
// 绝不从客户端路径推导。
type CommunityResource struct {
	Id            int            `json:"id"`
	PostId        int            `json:"post_id" gorm:"not null;index:idx_community_resource_post_status,priority:1"`
	AuthorUserId  int            `json:"author_user_id" gorm:"not null;index"`
	ObjectKey     string         `json:"-" gorm:"size:96;not null;uniqueIndex"`
	DisplayName   string         `json:"display_name" gorm:"size:160;not null"`
	ContentType   string         `json:"content_type" gorm:"size:128;not null"`
	Size          int64          `json:"size" gorm:"not null"`
	SHA256        string         `json:"sha256" gorm:"size:64;not null"`
	Status        string         `json:"status" gorm:"size:16;not null;default:visible;index:idx_community_resource_post_status,priority:2"`
	DownloadCount int            `json:"download_count" gorm:"not null;default:0"`
	CreatedAt     int64          `json:"created_at" gorm:"autoCreateTime;index"`
	UpdatedAt     int64          `json:"updated_at" gorm:"autoUpdateTime"`
	DeletedAt     gorm.DeletedAt `json:"-" gorm:"index"`
}

// TableName 固定表名。
func (CommunityResource) TableName() string { return "community_resources" }

// CommunityPostMeta 把 V2 帖子状态单独存放，既有帖子字段与响应保持稳定，
// 更丰富的互动能力在此基础上叠加。
type CommunityPostMeta struct {
	Id                int            `json:"id"`
	PostId            int            `json:"post_id" gorm:"not null;uniqueIndex:idx_community_post_meta_post,priority:1"`
	ContentType       string         `json:"content_type" gorm:"size:16;not null;default:discussion;index:idx_community_post_meta_content_type_featured_pinned,priority:1"`
	ViewCount         int            `json:"view_count" gorm:"not null;default:0"`
	LikeCount         int            `json:"like_count" gorm:"not null;default:0"`
	FavoriteCount     int            `json:"favorite_count" gorm:"not null;default:0"`
	AcceptedCommentId *int           `json:"accepted_comment_id" gorm:"index"`
	Featured          bool           `json:"featured" gorm:"not null;default:false;index:idx_community_post_meta_content_type_featured_pinned,priority:2"`
	Pinned            bool           `json:"pinned" gorm:"not null;default:false;index:idx_community_post_meta_content_type_featured_pinned,priority:3"`
	CreatedAt         int64          `json:"created_at" gorm:"autoCreateTime;index"`
	UpdatedAt         int64          `json:"updated_at" gorm:"autoUpdateTime"`
	DeletedAt         gorm.DeletedAt `json:"-" gorm:"index"`
}

// TableName 固定表名。
func (CommunityPostMeta) TableName() string { return "community_post_metas" }

// CommunityTag 是可复用的标签。Name 在活跃与已删除记录上都唯一，
// 因此软删除后的标签身份不会被新标签悄悄顶替。
type CommunityTag struct {
	Id         int            `json:"id"`
	Name       string         `json:"name" gorm:"size:64;not null;uniqueIndex:idx_community_tag_name,priority:1"`
	UsageCount int            `json:"usage_count" gorm:"not null;default:0;index"`
	CreatedAt  int64          `json:"created_at" gorm:"autoCreateTime;index"`
	UpdatedAt  int64          `json:"updated_at" gorm:"autoUpdateTime"`
	DeletedAt  gorm.DeletedAt `json:"-" gorm:"index"`
}

// TableName 固定表名。
func (CommunityTag) TableName() string { return "community_tags" }

// CommunityPostTag 关联帖子与标签。每对关系（含历史关系）只有一行，
// 软删除后关联身份保持稳定。
type CommunityPostTag struct {
	Id        int            `json:"id"`
	PostId    int            `json:"post_id" gorm:"not null;uniqueIndex:idx_community_post_tag_post_tag,priority:1;index:idx_community_post_tag_post,priority:1"`
	TagId     int            `json:"tag_id" gorm:"not null;uniqueIndex:idx_community_post_tag_post_tag,priority:2;index:idx_community_post_tag_tag,priority:1"`
	CreatedAt int64          `json:"created_at" gorm:"autoCreateTime;index"`
	UpdatedAt int64          `json:"updated_at" gorm:"autoUpdateTime"`
	DeletedAt gorm.DeletedAt `json:"-" gorm:"index"`
}

// TableName 固定表名。
func (CommunityPostTag) TableName() string { return "community_post_tags" }

// CommunityPostLike 记录某个用户对某个帖子的点赞。
type CommunityPostLike struct {
	Id        int            `json:"id"`
	PostId    int            `json:"post_id" gorm:"not null;uniqueIndex:idx_community_post_like_post_user,priority:1;index:idx_community_post_like_post,priority:1"`
	UserId    int            `json:"user_id" gorm:"not null;uniqueIndex:idx_community_post_like_post_user,priority:2;index:idx_community_post_like_user,priority:1"`
	CreatedAt int64          `json:"created_at" gorm:"autoCreateTime;index"`
	UpdatedAt int64          `json:"updated_at" gorm:"autoUpdateTime"`
	DeletedAt gorm.DeletedAt `json:"-" gorm:"index"`
}

// TableName 固定表名。
func (CommunityPostLike) TableName() string { return "community_post_likes" }

// CommunityPostFavorite 记录独立于点赞和关注的收藏关系。软删除保留唯一
// 身份，重复收藏/取消收藏均为幂等操作。
type CommunityPostFavorite struct {
	Id        int            `json:"id"`
	PostId    int            `json:"post_id" gorm:"not null;uniqueIndex:idx_community_post_favorite_post_user,priority:1;index:idx_community_post_favorite_post,priority:1"`
	UserId    int            `json:"user_id" gorm:"not null;uniqueIndex:idx_community_post_favorite_post_user,priority:2;index:idx_community_post_favorite_user,priority:1"`
	CreatedAt int64          `json:"created_at" gorm:"autoCreateTime;index"`
	UpdatedAt int64          `json:"updated_at" gorm:"autoUpdateTime"`
	DeletedAt gorm.DeletedAt `json:"-" gorm:"index"`
}

// TableName 固定表名。
func (CommunityPostFavorite) TableName() string { return "community_post_favorites" }

// CommunityUserFollow 记录单向的用户关注关系。
type CommunityUserFollow struct {
	Id             int            `json:"id"`
	FollowerUserId int            `json:"follower_user_id" gorm:"not null;uniqueIndex:idx_community_user_follow_follower_followed,priority:1;index:idx_community_user_follow_follower,priority:1"`
	FollowedUserId int            `json:"followed_user_id" gorm:"not null;uniqueIndex:idx_community_user_follow_follower_followed,priority:2;index:idx_community_user_follow_followed,priority:1"`
	CreatedAt      int64          `json:"created_at" gorm:"autoCreateTime;index"`
	UpdatedAt      int64          `json:"updated_at" gorm:"autoUpdateTime"`
	DeletedAt      gorm.DeletedAt `json:"-" gorm:"index"`
}

// TableName 固定表名。
func (CommunityUserFollow) TableName() string { return "community_user_follows" }

// CommunityModerationEvent 是有权限内容变更的只追加证据。
// 刻意不包含资源文件路径与帖子正文。
type CommunityModerationEvent struct {
	Id              int    `json:"id"`
	TargetType      string `json:"target_type" gorm:"size:16;not null;index:idx_community_moderation_target,priority:1"`
	TargetId        int    `json:"target_id" gorm:"not null;index:idx_community_moderation_target,priority:2"`
	Action          string `json:"action" gorm:"size:16;not null"`
	Reason          string `json:"reason" gorm:"size:500"`
	ModeratorUserId int    `json:"moderator_user_id" gorm:"not null;index"`
	CreatedAt       int64  `json:"created_at" gorm:"autoCreateTime;index"`
}

// TableName 固定表名。
func (CommunityModerationEvent) TableName() string { return "community_moderation_events" }

// CommunityResourceQuotaAccount 是资源配额的持久化事实来源。
// Scope 为 global 或 user；UserId 为 0 表示全站账户。
type CommunityResourceQuotaAccount struct {
	Id            int    `json:"id"`
	Scope         string `json:"scope" gorm:"size:16;not null;uniqueIndex:idx_community_quota_scope_user,priority:1"`
	UserId        int    `json:"user_id" gorm:"not null;uniqueIndex:idx_community_quota_scope_user,priority:2"`
	UsedBytes     int64  `json:"used_bytes" gorm:"not null;default:0"`
	ReservedBytes int64  `json:"reserved_bytes" gorm:"not null;default:0"`
	UpdatedAt     int64  `json:"updated_at" gorm:"autoUpdateTime"`
}

// TableName 固定表名。
func (CommunityResourceQuotaAccount) TableName() string {
	return "community_resource_quota_accounts"
}

// CommunityGrowthPreference 只存展示偏好，不包含可编辑积分。
type CommunityGrowthPreference struct {
	Id           int   `json:"id"`
	UserId       int   `json:"user_id" gorm:"not null;uniqueIndex"`
	GrowthPublic bool  `json:"growth_public" gorm:"not null;default:false"`
	CreatedAt    int64 `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt    int64 `json:"updated_at" gorm:"autoUpdateTime"`
}

func (CommunityGrowthPreference) TableName() string { return "community_growth_preferences" }

// CommunityResourceDownload 记录新下载实际开始交付时刻；历史累计值仍
// 保留在 resource.download_count，不回填虚构的历史事件。
type CommunityResourceDownload struct {
	Id         int   `json:"id"`
	ResourceId int   `json:"resource_id" gorm:"not null;index"`
	PostId     int   `json:"post_id" gorm:"not null;index"`
	CreatedAt  int64 `json:"created_at" gorm:"autoCreateTime;index"`
}

func (CommunityResourceDownload) TableName() string { return "community_resource_downloads" }
