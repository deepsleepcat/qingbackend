package store

import (
	"errors"

	"gorm.io/gorm"
)

// 头像元数据的只读/删除查询。写入在 httpapi 的上传事务里内联完成。

// GetUserAvatarByUserId 取某用户当前生效的头像元数据。
func GetUserAvatarByUserId(db *gorm.DB, userId int) (*UserAvatar, error) {
	avatar := &UserAvatar{}
	if err := db.Where("user_id = ?", userId).First(avatar).Error; err != nil {
		return nil, err
	}
	return avatar, nil
}

// GetUserAvatarByObjectKey 按对象键取头像元数据（公开访问的守门查询）。
func GetUserAvatarByObjectKey(db *gorm.DB, objectKey string) (*UserAvatar, error) {
	avatar := &UserAvatar{}
	if err := db.Where("object_key = ?", objectKey).First(avatar).Error; err != nil {
		return nil, err
	}
	return avatar, nil
}

// DeleteUserAvatarByUserId 删除头像元数据；没有记录时返回 (nil, nil)。
func DeleteUserAvatarByUserId(db *gorm.DB, userId int) (*UserAvatar, error) {
	avatar, err := GetUserAvatarByUserId(db, userId)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if err := db.Delete(avatar).Error; err != nil {
		return nil, err
	}
	return avatar, nil
}
