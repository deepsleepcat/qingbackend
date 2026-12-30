package store

// CommunitySession 是社区登录 API 签发的会话令牌。
// 库里不保存明文：KeyHash 是认证用的 HMAC 摘要；KeyPreview 仅用于日志排障，
// 不足以用于认证。
type CommunitySession struct {
	UserAuthVersion *int64
	Id              int    `gorm:"primaryKey"`
	UserId          int    `gorm:"index;not null"`
	KeyHash         string `gorm:"size:64;uniqueIndex;not null"`
	KeyPreview      string `gorm:"size:16;not null;default:''"`
	Name            string `gorm:"size:128;not null;default:''"`
	Source          string `gorm:"size:32;not null;default:''"`
	DeviceName      string `gorm:"size:64;not null;default:''"`
	Status          int    `gorm:"not null;default:1;index"`
	CreatedTime     int64  `gorm:"index"`
	AccessedTime    int64
	ExpiredTime     int64 `gorm:"index"`
}

// TableName 固定表名，避免依赖 GORM 复数推断。
func (CommunitySession) TableName() string { return "community_sessions" }

// CommunityAccountEmail 是社区邮箱身份。
//
// 与网关的 users.email 相互独立：社区的发帖门禁只看这张表，
// 社区服务因此完全不写网关的账号表。
type CommunityAccountEmail struct {
	Id          int    `gorm:"primaryKey"`
	UserId      int    `gorm:"uniqueIndex;not null"`
	Email       string `gorm:"size:254;not null"`
	EmailHash   string `gorm:"size:64;uniqueIndex;not null"`
	VerifiedAt  int64  `gorm:"not null;default:0"`
	CreatedTime int64  `gorm:"not null;default:0"`
	UpdatedTime int64  `gorm:"not null;default:0"`
}

// TableName 固定表名。
func (CommunityAccountEmail) TableName() string { return "community_account_emails" }

// EmailVerification 是邮箱验证码：只存盐化摘要、单次消费、失败次数上限，
// 重启不丢（旧实现同样如此，只是现在落在社区服务自己的库里）。
type EmailVerification struct {
	Id         int    `gorm:"primaryKey"`
	Email      string `gorm:"size:254;not null;uniqueIndex:idx_email_verification_current,priority:1"`
	Purpose    string `gorm:"size:16;not null;uniqueIndex:idx_email_verification_current,priority:2"`
	CodeHash   string `gorm:"size:64;not null"`
	CodeSalt   string `gorm:"size:64;not null"`
	Attempts   int    `gorm:"not null;default:0"`
	ExpiresAt  int64  `gorm:"index"`
	ConsumedAt int64  `gorm:"index;default:0"`
	CreatedAt  int64  `gorm:"autoCreateTime;index"`
	UpdatedAt  int64  `gorm:"autoUpdateTime"`
}

// TableName 固定表名，与旧部署的表名一致，便于一次性数据搬迁。
func (EmailVerification) TableName() string { return "email_verifications" }
