package store

// RenovationCommunityModels 返回重构新增的社区自有模型。
// 既有模型仍由 OwnedModels 登记，避免重复迁移。
func RenovationCommunityModels() []any {
	return []any{
		&CommunityPostFavorite{},
		&CommunityGrowthPreference{},
		&CommunityProfile{},
		&CommunityResourceDownload{},
	}
}
