package store

import (
	"path/filepath"
	"testing"

	"gorm.io/gorm"

	"ohmytx/community/internal/config"
	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/testutil"
)

// gatewayUserRow 是测试用的网关 users 表夹具。
// 生产代码绝不能用「可迁移结构体」映射网关表；这里只在测试库中造出与网关一致的列，
// 用来验证只读投影的读取行为。
type gatewayUserRow struct {
	Id          int            `gorm:"column:id;primaryKey"`
	Username    string         `gorm:"column:username"`
	DisplayName string         `gorm:"column:display_name"`
	Role        int            `gorm:"column:role"`
	Status      int            `gorm:"column:status"`
	Group       string         `gorm:"column:group"`
	DeletedAt   gorm.DeletedAt `gorm:"index"`
}

func (gatewayUserRow) TableName() string { return "users" }

// TestOwnedModelsNeverContainsGatewayTables 守护「表归属」边界：
// 社区服务绝不能迁移网关的表，否则会给 users 补列、破坏网关升级能力。
func TestOwnedModelsNeverContainsGatewayTables(t *testing.T) {
	gatewayTables := map[string]struct{}{
		"users": {}, "tokens": {}, "channels": {}, "options": {},
		"logs": {}, "redemptions": {}, "abilities": {}, "user_sessions": {},
	}
	for _, model := range OwnedModels() {
		namer, ok := model.(interface{ TableName() string })
		if !ok {
			continue
		}
		if _, forbidden := gatewayTables[namer.TableName()]; forbidden {
			t.Fatalf("网关表 %q 不允许出现在社区服务的迁移清单里", namer.TableName())
		}
	}
}

// TestPlatformUserIsNotMigratable 明确 platform.User 只是只读投影。
func TestPlatformUserIsNotMigratable(t *testing.T) {
	for _, model := range OwnedModels() {
		if _, isUser := model.(platform.User); isUser {
			t.Fatalf("platform.User 不能被 AutoMigrate")
		}
		if _, isUserPtr := model.(*platform.User); isUserPtr {
			t.Fatalf("platform.User 不能被 AutoMigrate")
		}
	}
}

// TestUserStoreReadsGatewayUsersTable 验证只读投影能在与网关同构的账号表上工作。
func TestUserStoreReadsGatewayUsersTable(t *testing.T) {
	db := openTestSQLite(t)
	seedGatewayUsers(t, db)

	users := NewUserStore(db)

	got, err := users.GetByID(1)
	if err != nil {
		t.Fatalf("读取账号失败: %v", err)
	}
	if got.Username != "rootuser" || !got.IsRoot() || !got.CanModerate() || !got.IsEnabled() {
		t.Fatalf("账号字段解析错误: %+v", got)
	}

	banned, err := users.GetByID(2)
	if err != nil {
		t.Fatalf("读取被封禁账号失败: %v", err)
	}
	if banned.IsEnabled() || banned.CanModerate() || banned.IsRoot() {
		t.Fatalf("被封禁账号不应具备任何权限: %+v", banned)
	}

	if _, err := users.GetByID(999); err != platform.ErrUserNotFound {
		t.Fatalf("不存在的账号应返回 ErrUserNotFound，实际: %v", err)
	}

	// 已注销（软删除）账号对所有鉴权路径都视为不存在。
	if _, err := users.GetByID(3); err != platform.ErrUserNotFound {
		t.Fatalf("已注销账号应返回 ErrUserNotFound，实际: %v", err)
	}

	bulk, err := users.GetByIDs([]int{1, 2, 3, 2, 0, -3})
	if err != nil {
		t.Fatalf("批量读取失败: %v", err)
	}
	if len(bulk) != 2 {
		t.Fatalf("批量读取结果数量错误: %d", len(bulk))
	}
}

func openTestSQLite(t *testing.T) *gorm.DB {
	t.Helper()
	dir := testutil.TempDir(t)
	db, err := Open(config.Config{SQLitePath: filepath.Join(dir, "test.db")})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	if err := Migrate(db); err != nil {
		t.Fatalf("迁移测试库失败: %v", err)
	}
	// LIFO cleanup closes SQLite before testutil removes its directory.
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func seedGatewayUsers(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.AutoMigrate(&gatewayUserRow{}); err != nil {
		t.Fatalf("建 users 夹具失败: %v", err)
	}
	rows := []gatewayUserRow{
		{Id: 1, Username: "rootuser", DisplayName: "官方", Role: platform.RoleRootUser, Status: platform.UserStatusEnabled, Group: "default"},
		{Id: 2, Username: "banned", DisplayName: "banned", Role: platform.RoleCommonUser, Status: platform.UserStatusDisabled, Group: "default"},
		{Id: 3, Username: "deleted", DisplayName: "deleted", Role: platform.RoleCommonUser, Status: platform.UserStatusEnabled, Group: "default"},
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatalf("写入测试账号失败: %v", err)
	}
	// 模拟网关控制台注销：只设 deleted_at，不改 status（fork 的 User.Delete()）。
	if err := db.Delete(&rows[2]).Error; err != nil {
		t.Fatalf("软删除测试账号失败: %v", err)
	}
}
