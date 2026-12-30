package store

import (
	"errors"
	"fmt"

	"gorm.io/gorm"
)

// GetDashboardBalance 只读取网关 users.quota；社区服务不写入 users。
func (s *userStore) GetDashboardBalance(userID int) (int64, error) {
	if s == nil || s.db == nil || userID <= 0 {
		return 0, errors.New("仪表盘余额数据库或账号无效")
	}
	var row struct {
		Quota int64 `gorm:"column:quota"`
	}
	if err := s.db.Table("users").Select("quota").Where("id = ? AND deleted_at IS NULL", userID).Take(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, fmt.Errorf("账号余额不存在")
		}
		return 0, fmt.Errorf("读取账号余额失败: %w", err)
	}
	return row.Quota, nil
}
