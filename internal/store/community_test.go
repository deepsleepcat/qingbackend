package store

import (
	"errors"
	"testing"

	"gorm.io/gorm"
)

// TestOwnedModelTableNames 把「表归属」写成精确清单：
// 这份清单必须与 docs/DATA-OWNERSHIP.md 的归属表一致；
// 增删模型时同步更新这里，防止无意间把不属于自己的表登记进来。
func TestOwnedModelTableNames(t *testing.T) {
	expected := map[string]struct{}{
		// 身份域
		"community_sessions":       {},
		"community_account_emails": {},
		"email_verifications":      {},
		"ohmytx_operations_audit":  {},
		// 内容域
		"community_posts":                   {},
		"community_comments":                {},
		"community_resources":               {},
		"community_post_metas":              {},
		"community_tags":                    {},
		"community_post_tags":               {},
		"community_post_likes":              {},
		"community_user_follows":            {},
		"community_moderation_events":       {},
		"community_resource_quota_accounts": {},
		"community_post_favorites":          {},
		"community_resource_downloads":      {},
		"community_growth_preferences":      {},
		"community_profiles":                {},
		"community_dashboard_layouts":       {},
		// 云书包域（docs/CLOUD-BAG-API-DATA-CONTRACT.md §1）
		"cloudbag_repositories":   {},
		"cloudbag_repo_members":   {},
		"cloudbag_objects":        {},
		"cloudbag_versions":       {},
		"cloudbag_version_files":  {},
		"cloudbag_releases":       {},
		"cloudbag_share_links":    {},
		"cloudbag_sync_ops":       {},
		"cloudbag_quota_ledger":   {},
		"cloudbag_quota_accounts": {},
		// 设备与上报域
		"user_avatars":      {},
		"biz_usage_records": {},
	}
	got := make(map[string]struct{}, len(expected))
	for _, model := range OwnedModels() {
		namer, ok := model.(interface{ TableName() string })
		if !ok {
			t.Fatalf("OwnedModels 里的模型必须显式声明 TableName: %T", model)
		}
		if _, dup := got[namer.TableName()]; dup {
			t.Fatalf("表 %q 被登记了两次", namer.TableName())
		}
		got[namer.TableName()] = struct{}{}
	}
	for name := range expected {
		if _, ok := got[name]; !ok {
			t.Errorf("归属清单缺少表 %q", name)
		}
	}
	for name := range got {
		if _, ok := expected[name]; !ok {
			t.Errorf("归属清单出现未预期的表 %q", name)
		}
	}
}

// TestMigrateCreatesCommunityTables 验证迁移真的建出内容域的全部表。
func TestMigrateCreatesCommunityTables(t *testing.T) {
	db := openTestSQLite(t)
	for _, name := range []string{
		"community_posts", "community_comments", "community_resources",
		"community_post_metas", "community_tags", "community_post_tags",
		"community_post_likes", "community_user_follows",
		"community_moderation_events", "community_resource_quota_accounts",
		"community_post_favorites", "community_resource_downloads",
		"community_growth_preferences", "community_profiles", "community_dashboard_layouts",
		"user_avatars", "biz_usage_records",
	} {
		if !db.Migrator().HasTable(name) {
			t.Errorf("迁移后缺少表 %q", name)
		}
	}
}

func TestMigratePreservesLegacyIdentityData(t *testing.T) {
	db := openTestSQLite(t)
	for _, sql := range []string{
		"CREATE TABLE device_pairings (id integer primary key)",
		"INSERT INTO device_pairings (id) VALUES (42)",
		"ALTER TABLE community_sessions ADD COLUMN key_enc varchar(160) NOT NULL DEFAULT ''",
		"INSERT INTO community_sessions (id, user_id, key_hash, key_enc) VALUES (7, 11, 'fixture-old', 'legacy-fixture')",
	} {
		if err := db.Exec(sql).Error; err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := Migrate(db); err != nil {
			t.Fatalf("重复迁移失败: %v", err)
		}
	}
	var preserved int64
	if err := db.Table("device_pairings").Where("id = ?", 42).Count(&preserved).Error; err != nil || preserved != 1 {
		t.Fatalf("旧配对记录未保留: %d, %v", preserved, err)
	}
	if err := db.Table("community_sessions").Where("id = ? AND key_enc = ?", 7, "legacy-fixture").Count(&preserved).Error; err != nil || preserved != 1 {
		t.Fatalf("旧会话字段未保留: %d, %v", preserved, err)
	}
	if err := db.Create(&CommunitySession{UserId: 11, KeyHash: "fixture-new"}).Error; err != nil {
		t.Fatalf("保留旧列后不能创建新会话: %v", err)
	}
}

func TestCommunityEnumValidation(t *testing.T) {
	for _, board := range []string{"discussion", "help", "showcase", "tutorial", "resource"} {
		if !IsCommunityBoard(board) {
			t.Errorf("板块 %q 应当合法", board)
		}
	}
	if IsCommunityBoard("announcements") {
		t.Errorf("板块 announcements 不应合法")
	}
	for _, contentType := range []string{"discussion", "dynamic", "question", "article"} {
		if !IsCommunityPostContentType(contentType) {
			t.Errorf("帖子类型 %q 应当合法", contentType)
		}
	}
	if IsCommunityPostContentType("poll") {
		t.Errorf("帖子类型 poll 不应合法")
	}
}

func quotaAccount(t *testing.T, db *gorm.DB, scope string, userID int) CommunityResourceQuotaAccount {
	t.Helper()
	var account CommunityResourceQuotaAccount
	if err := db.Where("scope = ? AND user_id = ?", scope, userID).First(&account).Error; err != nil {
		t.Fatalf("读取配额账户 scope=%s user=%d 失败: %v", scope, userID, err)
	}
	return account
}

func seedResource(t *testing.T, db *gorm.DB, userID, postID int, objectKey string, size int64, softDelete bool) {
	t.Helper()
	resource := CommunityResource{
		PostId:       postID,
		AuthorUserId: userID,
		ObjectKey:    objectKey,
		DisplayName:  "seed.rwmod",
		ContentType:  "application/zip",
		Size:         size,
		SHA256:       "00",
		Status:       CommunityResourceStatusVisible,
	}
	if err := db.Create(&resource).Error; err != nil {
		t.Fatalf("写入资源夹具失败: %v", err)
	}
	if softDelete {
		if err := db.Delete(&resource).Error; err != nil {
			t.Fatalf("软删除资源夹具失败: %v", err)
		}
	}
}

func TestReserveResourceQuotaWithinLimits(t *testing.T) {
	db := openTestSQLite(t)

	if err := ReserveResourceQuota(db, 7, 100, 500, 1000); err != nil {
		t.Fatalf("预留配额失败: %v", err)
	}
	global := quotaAccount(t, db, CommunityQuotaScopeGlobal, 0)
	if global.UsedBytes != 0 || global.ReservedBytes != 100 {
		t.Fatalf("全站账户预扣错误: %+v", global)
	}
	user := quotaAccount(t, db, CommunityQuotaScopeUser, 7)
	if user.UsedBytes != 0 || user.ReservedBytes != 100 {
		t.Fatalf("用户账户预扣错误: %+v", user)
	}
}

func TestReserveResourceQuotaRollsBackOnUserLimit(t *testing.T) {
	db := openTestSQLite(t)

	// 先成功预留 100，建立基线。
	if err := ReserveResourceQuota(db, 7, 100, 200, 1000); err != nil {
		t.Fatalf("预留配额失败: %v", err)
	}

	// 第二次预留 150 会突破用户限额：整笔事务必须回滚，
	// 全局账户不能留下这次失败调用预扣的幽灵预留。
	if err := ReserveResourceQuota(db, 7, 150, 200, 1000); !errors.Is(err, ErrCommunityQuotaExceeded) {
		t.Fatalf("超过用户限额应返回 ErrCommunityQuotaExceeded，实际: %v", err)
	}
	global := quotaAccount(t, db, CommunityQuotaScopeGlobal, 0)
	if global.ReservedBytes != 100 {
		t.Fatalf("失败事务的全局预留应回滚到基线 100: %+v", global)
	}
	user := quotaAccount(t, db, CommunityQuotaScopeUser, 7)
	if user.ReservedBytes != 100 {
		t.Fatalf("失败事务的用户预留应回滚到基线 100: %+v", user)
	}
}

func TestReserveResourceQuotaInvalidArgs(t *testing.T) {
	db := openTestSQLite(t)

	if err := ReserveResourceQuota(db, 0, 10, 100, 100); !errors.Is(err, ErrCommunityQuotaExceeded) {
		t.Fatalf("非法用户 id 应返回 ErrCommunityQuotaExceeded，实际: %v", err)
	}
	if err := ReserveResourceQuota(db, 1, 0, 100, 100); !errors.Is(err, ErrCommunityQuotaExceeded) {
		t.Fatalf("非法大小应返回 ErrCommunityQuotaExceeded，实际: %v", err)
	}
}

func TestCommitResourceQuotaMovesReservedToUsed(t *testing.T) {
	db := openTestSQLite(t)
	if err := ReserveResourceQuota(db, 7, 100, 500, 1000); err != nil {
		t.Fatalf("预留配额失败: %v", err)
	}

	if err := db.Transaction(func(tx *gorm.DB) error {
		return CommitResourceQuota(tx, 7, 100)
	}); err != nil {
		t.Fatalf("提交配额失败: %v", err)
	}
	user := quotaAccount(t, db, CommunityQuotaScopeUser, 7)
	if user.UsedBytes != 100 || user.ReservedBytes != 0 {
		t.Fatalf("提交后用户账户错误: %+v", user)
	}
	global := quotaAccount(t, db, CommunityQuotaScopeGlobal, 0)
	if global.UsedBytes != 100 || global.ReservedBytes != 0 {
		t.Fatalf("提交后全站账户错误: %+v", global)
	}

	if err := db.Transaction(func(tx *gorm.DB) error {
		return ReleaseResourceQuota(tx, 7, 100)
	}); err != nil {
		t.Fatalf("归还配额失败: %v", err)
	}
	user = quotaAccount(t, db, CommunityQuotaScopeUser, 7)
	if user.UsedBytes != 0 || user.ReservedBytes != 0 {
		t.Fatalf("归还后用户账户错误: %+v", user)
	}
}

func TestReleaseResourceReservationNeverNegative(t *testing.T) {
	db := openTestSQLite(t)
	if err := ReserveResourceQuota(db, 7, 100, 500, 1000); err != nil {
		t.Fatalf("预留配额失败: %v", err)
	}

	if err := db.Transaction(func(tx *gorm.DB) error {
		// 预留只有 100，清退 400 也必须钳制为 0，不允许出现负数。
		return ReleaseResourceReservation(tx, 7, 400)
	}); err != nil {
		t.Fatalf("清退预留失败: %v", err)
	}
	user := quotaAccount(t, db, CommunityQuotaScopeUser, 7)
	if user.ReservedBytes != 0 {
		t.Fatalf("清退后预留应为 0: %+v", user)
	}
}

func TestEnsureQuotaAccountBackfillsFromExistingResources(t *testing.T) {
	db := openTestSQLite(t)
	seedResource(t, db, 7, 1, "seed/one-60", 60, false)
	seedResource(t, db, 7, 1, "seed/one-40", 40, true) // 软删除的资源不计入

	if err := ReserveResourceQuota(db, 7, 50, 200, 1000); err != nil {
		t.Fatalf("预留配额失败: %v", err)
	}
	user := quotaAccount(t, db, CommunityQuotaScopeUser, 7)
	if user.UsedBytes != 60 || user.ReservedBytes != 50 {
		t.Fatalf("回填应只统计未删除资源: %+v", user)
	}
}

func TestEnsureQuotaAccountClampsLegacyOveruse(t *testing.T) {
	db := openTestSQLite(t)
	seedResource(t, db, 8, 1, "seed/two-300", 300, false)

	// ensureQuotaAccount 只在预留事务内被调用；超限基线 + 预留失败会整体回滚，
	// 观察不到中间态。这里在独立事务中提交，直接验证回填钳制本身。
	if err := db.Transaction(func(tx *gorm.DB) error {
		return ensureQuotaAccount(tx, CommunityQuotaScopeUser, 8, 200)
	}); err != nil {
		t.Fatalf("创建配额账户失败: %v", err)
	}
	user := quotaAccount(t, db, CommunityQuotaScopeUser, 8)
	if user.UsedBytes != 200 {
		t.Fatalf("回填实占应钳制到限额 200: %+v", user)
	}
}

func TestReconcileResourceQuotasRebuildsFromResources(t *testing.T) {
	db := openTestSQLite(t)
	seedResource(t, db, 7, 1, "seed/recon-60", 60, false)
	seedResource(t, db, 7, 1, "seed/recon-40", 40, true)
	seedResource(t, db, 8, 2, "seed/recon-10", 10, false)

	// 预置被污染的账户：used 与 reserved 都是垃圾值。
	stale := []CommunityResourceQuotaAccount{
		{Scope: CommunityQuotaScopeGlobal, UserId: 0, UsedBytes: 999, ReservedBytes: 77},
		{Scope: CommunityQuotaScopeUser, UserId: 7, UsedBytes: 999, ReservedBytes: 77},
		{Scope: CommunityQuotaScopeUser, UserId: 8, UsedBytes: 999, ReservedBytes: 77},
	}
	if err := db.Create(&stale).Error; err != nil {
		t.Fatalf("写入账户夹具失败: %v", err)
	}

	if err := ReconcileResourceQuotas(db); err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	checks := []struct {
		scope  string
		userID int
		used   int64
	}{
		{CommunityQuotaScopeGlobal, 0, 70}, // 60 + 10，软删除的 40 不计
		{CommunityQuotaScopeUser, 7, 60},
		{CommunityQuotaScopeUser, 8, 10},
	}
	for _, check := range checks {
		account := quotaAccount(t, db, check.scope, check.userID)
		if account.UsedBytes != check.used || account.ReservedBytes != 0 {
			t.Errorf("对账后 scope=%s user=%d 应为 used=%d reserved=0，实际 used=%d reserved=%d",
				check.scope, check.userID, check.used, account.UsedBytes, account.ReservedBytes)
		}
	}
}
