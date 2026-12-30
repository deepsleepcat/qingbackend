package store

import "time"

// CommunityProfile 仅拥有社区昵称；不修改网关账户资料和身份。
type CommunityProfile struct {
	UserId    int    `gorm:"primaryKey;autoIncrement:false"`
	Nickname  string `gorm:"size:128;not null"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (CommunityProfile) TableName() string { return "community_profiles" }
