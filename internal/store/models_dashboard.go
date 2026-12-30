package store

import "time"

// CommunityDashboardLayout 是社区服务拥有的账号级布局记录。
// slots_json 保存有序的两个部件名；对象字段顺序没有语义，数组顺序有语义。
type CommunityDashboardLayout struct {
	UserID    int       `gorm:"column:user_id;primaryKey" json:"userId"`
	Version   int       `gorm:"column:version;not null" json:"version"`
	SlotsJSON string    `gorm:"column:slots_json;type:text;not null" json:"-"`
	CreatedAt time.Time `gorm:"column:created_at;not null" json:"-"`
	UpdatedAt time.Time `gorm:"column:updated_at;not null" json:"-"`
}

func (CommunityDashboardLayout) TableName() string { return "community_dashboard_layouts" }

// DashboardUsageEvent 是网关自有账本在社区服务中的只读投影。
// 该模型只用于 SELECT，绝不能放入 OwnedModels 或社区迁移清单。
type DashboardUsageEvent struct {
	ID                string  `gorm:"column:id;primaryKey"`
	RequestID         string  `gorm:"column:request_id;uniqueIndex;not null"`
	UserID            int     `gorm:"column:user_id;index;not null"`
	CreatedAt         int64   `gorm:"column:created_at;index;not null"`
	ModelName         string  `gorm:"column:model_name;not null"`
	InputTokens       *int64  `gorm:"column:input_tokens"`
	OutputTokens      *int64  `gorm:"column:output_tokens"`
	CacheReadTokens   *int64  `gorm:"column:cache_read_tokens"`
	CacheWriteTokens  *int64  `gorm:"column:cache_write_tokens"`
	InputSource       string  `gorm:"column:input_source;not null"`
	OutputSource      string  `gorm:"column:output_source;not null"`
	CacheReadSource   string  `gorm:"column:cache_read_source;not null"`
	CacheWriteSource  string  `gorm:"column:cache_write_source;not null"`
	UsageSource       string  `gorm:"column:usage_source;not null"`
	ReasoningEffort   *string `gorm:"column:reasoning_effort"`
	ReasoningSource   string  `gorm:"column:reasoning_source;not null"`
	Adapter           string  `gorm:"column:adapter;not null"`
	IsStream          bool    `gorm:"column:is_stream;not null"`
	ProvenanceVersion int     `gorm:"column:provenance_version;not null"`
}

func (DashboardUsageEvent) TableName() string { return "dashboard_usage_events" }

// DashboardModels 返回社区服务自己的仪表盘模型。
// 网关账本模型由 new-api/model.DashboardModels 单独迁移，不能在这里合并。
func DashboardModels() []any {
	return []any{&CommunityDashboardLayout{}}
}
