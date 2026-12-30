package store

// 头像与用量上报的持久化模型。

type UserAvatar struct {
	Id          int    `json:"id"`
	UserId      int    `json:"user_id" gorm:"not null;uniqueIndex"`
	ObjectKey   string `json:"-" gorm:"size:96;not null;uniqueIndex"`
	ContentType string `json:"content_type" gorm:"size:128;not null"`
	Size        int64  `json:"size" gorm:"not null"`
	SHA256      string `json:"sha256" gorm:"size:64;not null"`
	CreatedAt   int64  `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt   int64  `json:"updated_at" gorm:"autoUpdateTime"`
}

func (UserAvatar) TableName() string { return "user_avatars" }

type BizUsageRecord struct {
	Id           int    `json:"id" gorm:"primaryKey"`
	UserId       int    `json:"user_id" gorm:"index"`
	Provider     string `json:"provider" gorm:"size:64"`
	Model        string `json:"model" gorm:"size:128"`
	InputTokens  int    `json:"inputTokens"`
	OutputTokens int    `json:"outputTokens"`
	At           int64  `json:"at" gorm:"index"`
	CreatedTime  int64  `json:"created_time"`
}

func (BizUsageRecord) TableName() string { return "biz_usage_records" }
