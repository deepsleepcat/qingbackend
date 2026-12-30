package store

import "gorm.io/gorm"

// 云书包（真实云 V1）数据模型。契约见 docs/CLOUD-BAG-API-DATA-CONTRACT.md §1：
// 九张 cloudbag_ 前缀表，全部为社区自有表（挂 user_id 逻辑外键，不建 DDL
// CONSTRAINT，不触碰网关 users 表）；int64 Unix 秒时间戳；索引列 ≤191 字符。
// 版本与对象不可变：没有 UPDATE 端点，也没有对应的服务层方法。

// 云书包可见性、仓库类型与角色取值。
const (
	CloudBagVisibilityPrivate = "private"
	CloudBagVisibilityPublic  = "public"
	CloudBagVisibilityLink    = "link"

	CloudBagRepoTypeMod        = "mod"
	CloudBagRepoTypeCollection = "collection"
	CloudBagRepoTypeAsset      = "asset"

	CloudBagRoleOwner  = "owner"
	CloudBagRoleEditor = "editor"
	CloudBagRoleViewer = "viewer"

	CloudBagReleaseDraft      = "draft"
	CloudBagReleasePublish    = "published"
	CloudBagReleaseRevoke     = "revoked"
	CloudBagRepoStatusVisible = "visible"
	CloudBagRepoStatusHidden  = "hidden"

	CloudBagSyncOpPush     = "push"
	CloudBagSyncOpRestore  = "restore"
	CloudBagSyncOpApplied  = "applied"
	CloudBagSyncOpConflict = "conflict"
	CloudBagSyncOpAborted  = "aborted"

	// 云书包审核事件复用 CommunityModerationEvent 的 target_type 取值。
	CloudBagModerationTarget = "cloudbag_repo"
)

// cloudBagRoleRank 把角色映射为可比等级：owner > editor > viewer。
func CloudBagRoleRank(role string) int {
	switch role {
	case CloudBagRoleOwner:
		return 3
	case CloudBagRoleEditor:
		return 2
	case CloudBagRoleViewer:
		return 1
	}
	return 0
}

// CloudBagRepository 是一个模组仓库。slug 全局唯一且不可变（深链标识），
// 数字 id 只做内部主键。
type CloudBagRepository struct {
	Id            int            `json:"id" gorm:"primaryKey"`
	Slug          string         `json:"slug" gorm:"size:64;not null;uniqueIndex"`
	OwnerUserId   int            `json:"owner_user_id" gorm:"not null;index:idx_cloudbag_repo_owner_time,priority:1"`
	Title         string         `json:"title" gorm:"size:128;not null"`
	Description   string         `json:"description" gorm:"size:500;not null;default:''"`
	Visibility    string         `json:"visibility" gorm:"size:16;not null;default:private"`
	RepoType      string         `json:"repo_type" gorm:"column:repo_type;size:16;not null;default:mod;index"`
	TagsJSON      string         `json:"tags_json" gorm:"column:tags;type:text;not null;default:'[]'"`
	HeadVersionNo int            `json:"head_version_no" gorm:"not null;default:0"`
	FileCount     int            `json:"file_count" gorm:"not null;default:0"`
	VersionCount  int            `json:"version_count" gorm:"not null;default:0"`
	TotalSize     int64          `json:"total_size" gorm:"not null;default:0"`
	CoverPath     string         `json:"cover_path" gorm:"size:512;not null;default:''"`
	PostId        *int           `json:"post_id" gorm:"index"`
	Status        string         `json:"status" gorm:"size:16;not null;default:visible;index:idx_cloudbag_repo_status"`
	Featured      bool           `json:"featured" gorm:"not null;default:false;index:idx_cloudbag_repo_curation,priority:1"`
	Pinned        bool           `json:"pinned" gorm:"not null;default:false;index:idx_cloudbag_repo_curation,priority:2"`
	CreatedAt     int64          `json:"created_at" gorm:"autoCreateTime;index:idx_cloudbag_repo_owner_time,priority:3"`
	UpdatedAt     int64          `json:"updated_at" gorm:"autoUpdateTime;index:idx_cloudbag_repo_owner_time,priority:2"`
	DeletedAt     gorm.DeletedAt `json:"-" gorm:"index"`
}

// TableName 固定表名。
func (CloudBagRepository) TableName() string { return "cloudbag_repositories" }

// CloudBagRepoMember 是仓库成员关系。owner 行在建仓时写入且不可通过 API
// 变更（转让属后续能力）；role ∈ owner|editor|viewer。
type CloudBagRepoMember struct {
	Id        int            `json:"id" gorm:"primaryKey"`
	RepoId    int            `json:"repo_id" gorm:"not null;uniqueIndex:idx_cloudbag_member_repo_user,priority:1"`
	UserId    int            `json:"user_id" gorm:"not null;uniqueIndex:idx_cloudbag_member_repo_user,priority:2;index"`
	Role      string         `json:"role" gorm:"size:16;not null"`
	CreatedAt int64          `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt int64          `json:"updated_at" gorm:"autoUpdateTime"`
	DeletedAt gorm.DeletedAt `json:"-" gorm:"index"`
}

// TableName 固定表名。
func (CloudBagRepoMember) TableName() string { return "cloudbag_repo_members" }

// CloudBagObject 是内容寻址的去重层：磁盘路径仅由 sha256 推导，行不可变
// （ref_count 与复用加注标记除外）。owner_user_id 记录首个上传者，用于用户级配额对账。
//
// TouchSeq / TouchedAt 是「去重复用加注」标记（ClaimCloudBagObject）：
//   - 新登记行 TouchSeq=0、TouchedAt=0（迁移前既有行同为 0）；
//   - dedup 复用命中时同一行 TouchSeq+1、TouchedAt=now，作为跨进程原子提交点：
//     发布失败补偿只删 TouchSeq 仍为 0 的行（ClaimCloudBagObject 先于发布），
//     GC 受害者复查要求 TouchSeq 与初选一致且 TouchedAt 已过宽限期。
//
// 不变式：凡对外应答过 dedup 成功的 sha，其行在 TouchedAt+宽限期内必不被补偿删除；
// 凡声明「登记先于发布」的新行，其补偿只在 TouchSeq=0（无并发复用者）时删行退额。
type CloudBagObject struct {
	Id          int    `json:"id" gorm:"primaryKey"`
	SHA256      string `json:"sha256" gorm:"column:sha256;size:64;not null;uniqueIndex"`
	Size        int64  `json:"size" gorm:"not null"`
	ContentType string `json:"content_type" gorm:"size:128;not null"`
	RefCount    int    `json:"ref_count" gorm:"not null;default:0;index"`
	OwnerUserId int    `json:"owner_user_id" gorm:"not null;index"`
	TouchSeq    int64  `json:"touch_seq" gorm:"not null;default:0"`
	TouchedAt   int64  `json:"touched_at" gorm:"not null;default:0"`
	CreatedAt   int64  `json:"created_at" gorm:"autoCreateTime;index"`
}

// TableName 固定表名。
func (CloudBagObject) TableName() string { return "cloudbag_objects" }

// CloudBagVersion 是不可变版本。没有修改路径：编辑只能追加新版本，
// 回滚 = 以旧版本树复制新建版本。
type CloudBagVersion struct {
	Id              int    `json:"id" gorm:"primaryKey"`
	RepoId          int    `json:"repo_id" gorm:"not null;uniqueIndex:idx_cloudbag_version_repo_no,priority:1"`
	VersionNo       int    `json:"version_no" gorm:"not null;uniqueIndex:idx_cloudbag_version_repo_no,priority:2"`
	ParentVersionNo *int   `json:"parent_version_no"`
	ManifestHash    string `json:"manifest_hash" gorm:"size:64;not null"`
	ManifestJSON    string `json:"manifest_json" gorm:"column:manifest_json;type:mediumtext;not null"`
	Message         string `json:"message" gorm:"size:600;not null"`
	FileCount       int    `json:"file_count" gorm:"not null;default:0"`
	TotalSize       int64  `json:"total_size" gorm:"not null;default:0"`
	CreatedByUserId int    `json:"created_by_user_id" gorm:"not null;index"`
	CreatedAt       int64  `json:"created_at" gorm:"autoCreateTime;index"`
}

// TableName 固定表名。
func (CloudBagVersion) TableName() string { return "cloudbag_versions" }

// CloudBagVersionFile 是版本文件清单的一行。path 为规范化后的 posix 相对
// 路径；sha/size 是对象的热路径冗余列。
type CloudBagVersionFile struct {
	Id        int    `json:"id" gorm:"primaryKey"`
	VersionId int    `json:"version_id" gorm:"not null;uniqueIndex:idx_cloudbag_vfile_version_key,priority:1;index"`
	Path      string `json:"path" gorm:"size:512;not null"`
	PathKey   []byte `json:"-" gorm:"type:varbinary(800);not null;uniqueIndex:idx_cloudbag_vfile_version_key,priority:2"`
	ObjectId  int    `json:"object_id" gorm:"not null;index"`
	Size      int64  `json:"size" gorm:"not null"`
	SHA256    string `json:"sha256" gorm:"column:sha256;size:64;not null"`
}

// TableName 固定表名。
func (CloudBagVersionFile) TableName() string { return "cloudbag_version_files" }

// CloudBagRelease 是发布记录。撤回用 status=revoked，不删行；发布状态机
// draft → published → revoked。
type CloudBagRelease struct {
	Id                int            `json:"id" gorm:"primaryKey"`
	RepoId            int            `json:"repo_id" gorm:"not null;uniqueIndex:idx_cloudbag_release_repo_version,priority:1;index"`
	VersionId         int            `json:"version_id" gorm:"not null;uniqueIndex:idx_cloudbag_release_repo_version,priority:2"`
	Name              string         `json:"name" gorm:"size:128;not null"`
	Notes             string         `json:"notes" gorm:"type:text;not null;default:''"`
	Status            string         `json:"status" gorm:"size:16;not null;default:draft;index"`
	PublishedByUserId int            `json:"published_by_user_id" gorm:"not null;index"`
	CreatedAt         int64          `json:"created_at" gorm:"autoCreateTime"`
	PublishedAt       int64          `json:"published_at" gorm:"not null;default:0"`
	DeletedAt         gorm.DeletedAt `json:"-" gorm:"index"`
}

// TableName 固定表名。
func (CloudBagRelease) TableName() string { return "cloudbag_releases" }

// CloudBagShareLink 是只读分享链接。库里只存 HMAC 摘要，不存明文 token；
// version_id 为空表示「整仓 head 的可变引用」。
type CloudBagShareLink struct {
	Id              int            `json:"id" gorm:"primaryKey"`
	RepoId          int            `json:"repo_id" gorm:"not null;index"`
	VersionId       *int           `json:"version_id"`
	TokenHash       string         `json:"token_hash" gorm:"size:64;not null;uniqueIndex"`
	CreatedByUserId int            `json:"created_by_user_id" gorm:"not null;index"`
	ExpiresAt       int64          `json:"expires_at" gorm:"not null;index"`
	MaxDownloads    int            `json:"max_downloads" gorm:"not null;default:0"`
	DownloadCount   int            `json:"download_count" gorm:"not null;default:0"`
	RevokedAt       int64          `json:"revoked_at" gorm:"not null;default:0"`
	CreatedAt       int64          `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt       int64          `json:"updated_at" gorm:"autoUpdateTime"`
	DeletedAt       gorm.DeletedAt `json:"-" gorm:"index"`
}

// TableName 固定表名。
func (CloudBagShareLink) TableName() string { return "cloudbag_share_links" }

// CloudBagSyncOp 是同步幂等/冲突日志。uniqueIndex(repo_id,user_id,client_op_id)
// 保证「同步至少一次、生效至多一次」：重放直接返回首次结果。
type CloudBagSyncOp struct {
	Id              int    `json:"id" gorm:"primaryKey"`
	RepoId          int    `json:"repo_id" gorm:"not null;uniqueIndex:idx_cloudbag_sync_repo_user_op,priority:1;index"`
	UserId          int    `json:"user_id" gorm:"not null;uniqueIndex:idx_cloudbag_sync_repo_user_op,priority:2"`
	ClientOpId      string `json:"client_op_id" gorm:"size:64;not null;uniqueIndex:idx_cloudbag_sync_repo_user_op,priority:3"`
	OpType          string `json:"op_type" gorm:"size:16;not null"`
	BaseVersionNo   int    `json:"base_version_no" gorm:"not null;default:0"`
	ResultVersionNo *int   `json:"result_version_no"`
	Status          string `json:"status" gorm:"size:16;not null;default:applied;index"`
	ConflictDetail  string `json:"conflict_detail" gorm:"type:text;not null;default:''"`
	CreatedAt       int64  `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt       int64  `json:"updated_at" gorm:"autoUpdateTime"`
}

// TableName 固定表名。
func (CloudBagSyncOp) TableName() string { return "cloudbag_sync_ops" }

// CloudBagQuotaLedger 是云书包配额的只追加流水：每一笔预留/实占/释放/删除
// 都留痕，永不 UPDATE/DELETE。
type CloudBagQuotaLedger struct {
	Id         int    `json:"id" gorm:"primaryKey"`
	Scope      string `json:"scope" gorm:"size:16;not null;index"`
	UserId     int    `json:"user_id" gorm:"not null;index"`
	RepoId     *int   `json:"repo_id"`
	DeltaBytes int64  `json:"delta_bytes" gorm:"not null"`
	Reason     string `json:"reason" gorm:"size:16;not null"`
	RefType    string `json:"ref_type" gorm:"size:24;not null;default:''"`
	RefId      int    `json:"ref_id" gorm:"not null;default:0"`
	CreatedAt  int64  `json:"created_at" gorm:"autoCreateTime;index"`
}

// TableName 固定表名。
func (CloudBagQuotaLedger) TableName() string { return "cloudbag_quota_ledger" }

// CloudBagQuotaAccount 是云书包配额快照（used + reserved）。
// Scope=global 时 user_id=0；scope=repo 时 user_id 列存仓库 id。
//
// ReservedAt 是最近一次预扣（Reserve）的时间（Unix 秒，迁移幂等加列默认 0）：
// 正常预扣只存活到紧邻的登记提交/清退（毫秒级），启动对账只清理超过恢复阈值
// （cloudBagReservationStaleAfter）的预扣，在途预扣绝不清零；0 值存量行视为遗留。
type CloudBagQuotaAccount struct {
	Id            int    `json:"id" gorm:"primaryKey"`
	Scope         string `json:"scope" gorm:"size:16;not null;uniqueIndex:idx_cloudbag_quota_scope_subject,priority:1"`
	UserId        int    `json:"user_id" gorm:"not null;uniqueIndex:idx_cloudbag_quota_scope_subject,priority:2"`
	UsedBytes     int64  `json:"used_bytes" gorm:"not null;default:0"`
	ReservedBytes int64  `json:"reserved_bytes" gorm:"not null;default:0"`
	ReservedAt    int64  `json:"reserved_at" gorm:"not null;default:0"`
	UpdatedAt     int64  `json:"updated_at" gorm:"autoUpdateTime"`
}

// TableName 固定表名。
func (CloudBagQuotaAccount) TableName() string { return "cloudbag_quota_accounts" }
