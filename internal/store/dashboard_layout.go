package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var dashboardDefaultSlots = []string{"balance", "tokens"}

// DashboardDefaultSlots 返回新的默认数组，避免调用方修改共享切片。
func DashboardDefaultSlots() []string {
	return append([]string(nil), dashboardDefaultSlots...)
}

// GetDashboardLayout 读取账号布局。没有记录时返回默认布局且不写入数据库。
func GetDashboardLayout(db *gorm.DB, userID int) (version int, slots []string, found bool, err error) {
	if db == nil || userID <= 0 {
		return 0, nil, false, errors.New("仪表盘布局数据库或账号无效")
	}
	var row CommunityDashboardLayout
	err = db.Where("user_id = ?", userID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 1, DashboardDefaultSlots(), false, nil
	}
	if err != nil {
		return 0, nil, false, fmt.Errorf("读取仪表盘布局失败: %w", err)
	}
	if row.Version != 1 {
		return 0, nil, false, errors.New("仪表盘布局版本无效")
	}
	if err := json.Unmarshal([]byte(row.SlotsJSON), &slots); err != nil {
		return 0, nil, false, fmt.Errorf("仪表盘布局数据损坏: %w", err)
	}
	if len(slots) != 2 || slots[0] == slots[1] ||
		(slots[0] != "balance" && slots[0] != "tokens") ||
		(slots[1] != "balance" && slots[1] != "tokens") {
		return 0, nil, false, errors.New("仪表盘布局数据损坏")
	}
	return row.Version, slots, true, nil
}

// PutDashboardLayout 以账号主键幂等保存布局。
func PutDashboardLayout(db *gorm.DB, userID, version int, slots []string) error {
	if db == nil || userID <= 0 {
		return errors.New("仪表盘布局数据库或账号无效")
	}
	if version != 1 || len(slots) != 2 || slots[0] == slots[1] ||
		(slots[0] != "balance" && slots[0] != "tokens") ||
		(slots[1] != "balance" && slots[1] != "tokens") {
		return errors.New("仪表盘布局无效")
	}
	slotsJSON, err := json.Marshal(slots)
	if err != nil {
		return fmt.Errorf("编码仪表盘布局失败: %w", err)
	}
	now := time.Now().UTC()
	row := CommunityDashboardLayout{
		UserID:    userID,
		Version:   version,
		SlotsJSON: string(slotsJSON),
		CreatedAt: now,
		UpdatedAt: now,
	}
	return db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "user_id"}},
		DoUpdates: clause.Assignments(map[string]any{
			"version":    version,
			"slots_json": string(slotsJSON),
			"updated_at": now,
		}),
	}).Create(&row).Error
}
