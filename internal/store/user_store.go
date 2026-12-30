package store

import (
	"errors"
	"fmt"

	"gorm.io/gorm"

	"ohmytx/community/internal/platform"
)

// userStore 是 platform.UserStore 的只读实现。
//
// 只允许 SELECT：GORM 的写入 API（Create/Save/Updates/Delete）在此包内一律不用。
type userStore struct {
	db *gorm.DB
}

// NewUserStore 构造只读账号投影的读取入口。
func NewUserStore(db *gorm.DB) platform.UserStore {
	return &userStore{db: db}
}

func (s *userStore) GetByID(id int) (*platform.User, error) {
	return getUserByID(s.db, id)
}

func GetUserAtAuthVersion(db *gorm.DB, id int, version int64) (*platform.User, error) {
	query := db
	if version == 0 {
		// The older gateway has no version column; inspect the schema without reading any account rows.
		rows, err := db.Model(&platform.User{}).Select("*").Where("1 = 0").Rows()
		if err != nil {
			return nil, err
		}
		columns, err := rows.Columns()
		closeErr := rows.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
		for _, column := range columns {
			if column == "auth_version" {
				query = query.Where("COALESCE(auth_version, 0) = 0")
				break
			}
		}
	} else {
		query = query.Where("auth_version = ?", version)
	}
	return getUserByID(query, id)
}

func getUserByID(query *gorm.DB, id int) (*platform.User, error) {
	if id <= 0 {
		return nil, platform.ErrUserNotFound
	}
	var user platform.User
	// deleted_at IS NULL 与 fork 的 GetUserById（model.User.DeletedAt 软删除
	// 过滤）对齐：已注销账号在全部鉴权路径（CommunityAuth/BizAuth/网关 JWT）
	// 都必须视为不存在，而不是仅靠 status 拦截。
	err := query.Select("id", "username", "display_name", "role", "status", "group").
		Where("id = ? AND deleted_at IS NULL", id).Take(&user).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, platform.ErrUserNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("读取账号失败: %w", err)
	}
	return &user, nil
}

func (s *userStore) GetByIDs(ids []int) (map[int]*platform.User, error) {
	out := make(map[int]*platform.User, len(ids))
	valid := make([]int, 0, len(ids))
	seen := make(map[int]struct{}, len(ids))
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		valid = append(valid, id)
	}
	if len(valid) == 0 {
		return out, nil
	}

	var users []platform.User
	err := s.db.Select("id", "username", "display_name", "role", "status", "group").
		Where("id IN ? AND deleted_at IS NULL", valid).Find(&users).Error
	if err != nil {
		return nil, fmt.Errorf("批量读取账号失败: %w", err)
	}
	for i := range users {
		out[users[i].Id] = &users[i]
	}
	return out, nil
}
