// Package platform 隔离社区服务与 new-api 网关之间的全部耦合点。
//
// 这里的东西刻意保持很小：网关升级时，只需要核对本包里的契约，
// 而不是翻遍整个社区服务。当前包含这些契约：
//  1. 账号投影（本文件）：只读网关 users 表的 6 个列；
//  2. 账号开通适配器（accounts.go）：注册写入与登录密码校验（唯一例外路径）；
//  3. 网关选项只读访问（options.go）：注册/登录开关、敏感词等。
package platform

import "errors"

// 角色与状态取值必须与网关 common/constants.go 保持一致。
// 网关的语义：100=官方/超级管理员，10=社区管理员，1=普通用户。
const (
	RoleGuestUser  = 0
	RoleCommonUser = 1
	RoleAdminUser  = 10
	RoleRootUser   = 100

	UserStatusEnabled  = 1
	UserStatusDisabled = 2
)

// ErrUserNotFound 表示网关 users 表里没有这个账号（已删除或从未存在）。
var ErrUserNotFound = errors.New("用户不存在")

// User 是网关 users 表的只读投影，只包含社区判断身份、权限与
// 产品层展示（/api/me）所需的列。
//
// 重要：该结构体**不参与 AutoMigrate**。账号的创建与密码校验是仅有的
// 两个例外，全部集中在 accounts.go 的「账号开通适配器」里并有测试守护。
// 网关升级可能给 users 增加新列，只要这 6 列存在，社区服务就继续工作。
type User struct {
	Id          int    `gorm:"column:id;primaryKey"`
	Username    string `gorm:"column:username"`
	DisplayName string `gorm:"column:display_name"`
	Role        int    `gorm:"column:role"`
	Status      int    `gorm:"column:status"`
	Group       string `gorm:"column:group"`
}

// TableName 固定指向网关的账号表。
func (User) TableName() string { return "users" }

// IsEnabled 表示账号未被封禁。
func (u *User) IsEnabled() bool { return u != nil && u.Status == UserStatusEnabled }

// CanModerate 表示账号可以进入审核队列（社区管理员及以上）。
func (u *User) CanModerate() bool { return u != nil && u.Role >= RoleAdminUser }

// IsRoot 表示账号是官方/超级管理员（只有它可以设置精选与置顶）。
func (u *User) IsRoot() bool { return u != nil && u.Role == RoleRootUser }

// UserStore 是账号投影的读取入口。
type UserStore interface {
	// GetByID 读取单个账号；不存在时返回 ErrUserNotFound。
	GetByID(id int) (*User, error)
	// GetByIDs 批量读取账号，返回 id -> 账号的映射；不存在的 id 不会出现在结果里。
	GetByIDs(ids []int) (map[int]*User, error)
}
