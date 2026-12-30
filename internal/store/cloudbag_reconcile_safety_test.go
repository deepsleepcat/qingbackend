package store

import (
	"testing"
	"time"

	"gorm.io/gorm"
)

// TestReconcileCloudBagReservationTTL 启动对账对预扣的处理（review D2）：
//   - reserved_at 新鲜（在途预扣）→ 绝不清零；
//   - reserved_at 超过恢复阈值，或加列前的 0 值存量行 → 清零并补一笔 release 账本；
//   - 实占仍按对象聚合修复。
func TestReconcileCloudBagReservationTTL(t *testing.T) {
	db := openTestSQLite(t)
	now := time.Now().Unix()
	staleAt := now - int64(2*cloudBagReservationStaleAfter/time.Second)
	for _, account := range []CloudBagQuotaAccount{
		{Scope: CloudBagQuotaScopeGlobal, UserId: 0, UsedBytes: 999, ReservedBytes: 5, ReservedAt: now},
		{Scope: CloudBagQuotaScopeUser, UserId: 7, UsedBytes: 999, ReservedBytes: 7, ReservedAt: now},
		{Scope: CloudBagQuotaScopeUser, UserId: 8, UsedBytes: 999, ReservedBytes: 9, ReservedAt: staleAt},
		{Scope: CloudBagQuotaScopeUser, UserId: 9, UsedBytes: 999, ReservedBytes: 3, ReservedAt: 0},
	} {
		if err := db.Create(&account).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := ReconcileCloudBag(db); err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	// 新鲜预扣保留（在途上传的 Commit 仍可成功）。
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeGlobal, 0); account.ReservedBytes != 5 || account.UsedBytes != 0 {
		t.Fatalf("全局在途预扣必须保留且实占归零: %+v", account)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeUser, 7); account.ReservedBytes != 7 || account.UsedBytes != 0 {
		t.Fatalf("user7 在途预扣必须保留且实占归零: %+v", account)
	}
	// 过期/存量预扣清理。
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeUser, 8); account.ReservedBytes != 0 || account.UsedBytes != 0 {
		t.Fatalf("过期预扣必须清理: %+v", account)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeUser, 9); account.ReservedBytes != 0 || account.UsedBytes != 0 {
		t.Fatalf("0 值存量预扣必须清理: %+v", account)
	}
	// 清理必须留下 release 账本（只追加审计），新鲜预扣不留清理流水。
	var clearCount int64
	if err := db.Model(&CloudBagQuotaLedger{}).
		Where("reason = ? AND ref_type = ?", CloudBagLedgerRelease, "cloudbag_reconcile").
		Count(&clearCount).Error; err != nil {
		t.Fatal(err)
	}
	if clearCount != 2 {
		t.Fatalf("过期/存量预扣清理应各留一笔 release 流水，实际 %d", clearCount)
	}
}

func TestReconcileCloudBagPreservesUnchangedQuotaTimestamp(t *testing.T) {
	db := openTestSQLite(t)
	const originalTime = 12345
	for _, account := range []CloudBagQuotaAccount{
		{Scope: CloudBagQuotaScopeGlobal, UpdatedAt: originalTime},
		{Scope: CloudBagQuotaScopeUser, UserId: 7, ReservedBytes: 4, ReservedAt: time.Now().Unix(), UpdatedAt: originalTime},
		{Scope: CloudBagQuotaScopeUser, UserId: 8, ReservedBytes: 4, UpdatedAt: originalTime},
	} {
		if err := db.Create(&account).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := ReconcileCloudBag(db); err != nil {
		t.Fatal(err)
	}
	for _, subject := range []struct {
		scope string
		id    int
	}{{CloudBagQuotaScopeGlobal, 0}, {CloudBagQuotaScopeUser, 7}} {
		if a := cloudbagQuotaAccount(t, db, subject.scope, subject.id); a.UpdatedAt != originalTime {
			t.Fatalf("unchanged %s quota timestamp was rewritten", subject.scope)
		}
	}
	if a := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeUser, 8); a.ReservedBytes != 0 || a.UpdatedAt <= originalTime {
		t.Fatal("clearing a stale reservation must still update the account")
	}
}

// TestCloudBagLegacyRowsGainNewColumns 存量加列迁移 fixture（review 覆盖项）：
// 拆掉本轮新列模拟旧库，写旧行后重跑 Migrate——列补齐、旧数据保留、新列默认 0，
// 且加注协议在存量行上立即可用；reserved_at=0 的存量预扣仍可被对账回收。
func TestCloudBagLegacyRowsGainNewColumns(t *testing.T) {
	db := openTestSQLite(t)
	for _, column := range []string{"touch_seq", "touched_at"} {
		if err := db.Migrator().DropColumn(&CloudBagObject{}, column); err != nil {
			t.Fatalf("模拟存量库删除 %s 失败: %v", column, err)
		}
	}
	if err := db.Migrator().DropColumn(&CloudBagQuotaAccount{}, "reserved_at"); err != nil {
		t.Fatalf("模拟存量库删除 reserved_at 失败: %v", err)
	}
	sha := cloudbagSHA("e0")
	if err := db.Exec("INSERT INTO cloudbag_objects (sha256,size,content_type,ref_count,owner_user_id,created_at) VALUES (?,?,?,?,?,?)",
		sha, 9, "text/plain", 0, 7, time.Now().Unix()).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO cloudbag_quota_accounts (scope,user_id,used_bytes,reserved_bytes,updated_at) VALUES (?,?,?,?,?)",
		CloudBagQuotaScopeUser, 7, 9, 4, time.Now().Unix()).Error; err != nil {
		t.Fatal(err)
	}
	if err := Migrate(db); err != nil {
		t.Fatalf("存量加列迁移失败: %v", err)
	}
	if err := Migrate(db); err != nil {
		t.Fatalf("存量加列迁移非幂等: %v", err)
	}
	var object CloudBagObject
	if err := db.Where("sha256 = ?", sha).First(&object).Error; err != nil {
		t.Fatalf("存量对象行必须保留: %v", err)
	}
	if object.TouchSeq != 0 || object.TouchedAt != 0 {
		t.Fatalf("存量对象新列应为默认 0：seq=%d touched=%d", object.TouchSeq, object.TouchedAt)
	}
	var account CloudBagQuotaAccount
	if err := db.Where("scope = ? AND user_id = ?", CloudBagQuotaScopeUser, 7).First(&account).Error; err != nil {
		t.Fatal(err)
	}
	if account.ReservedBytes != 4 || account.ReservedAt != 0 {
		t.Fatalf("存量预扣必须保留且 reserved_at 默认 0：reserved=%d at=%d", account.ReservedBytes, account.ReservedAt)
	}
	if claimed, err := ClaimCloudBagObject(db, object.Id, sha); err != nil || !claimed {
		t.Fatalf("存量行加注应立即可用: claimed=%v err=%v", claimed, err)
	}
}

// TestRecoverStaleCloudBagReservations 周期遗留预扣回收（D2 收尾验收）：
//   - 新鲜预扣（在途）绝不清零，used 不动；
//   - 超过恢复阈值与 0 值存量预扣清零并各留一笔 release 账本；
//   - 回收后额度立即可再预留（不永久占配额）；幂等重跑清零数为 0。
func TestRecoverStaleCloudBagReservations(t *testing.T) {
	db := openTestSQLite(t)
	now := time.Now().Unix()
	staleAt := now - int64(2*cloudBagReservationStaleAfter/time.Second)
	for _, account := range []CloudBagQuotaAccount{
		{Scope: CloudBagQuotaScopeGlobal, UserId: 0, ReservedBytes: 5, ReservedAt: now},
		{Scope: CloudBagQuotaScopeUser, UserId: 7, UsedBytes: 3, ReservedBytes: 7, ReservedAt: staleAt},
		{Scope: CloudBagQuotaScopeUser, UserId: 8, ReservedBytes: 3, ReservedAt: 0},
		{Scope: CloudBagQuotaScopeUser, UserId: 9, UsedBytes: 11},
	} {
		if err := db.Create(&account).Error; err != nil {
			t.Fatal(err)
		}
	}
	cleared, err := RecoverStaleCloudBagReservations(db)
	if err != nil {
		t.Fatalf("遗留预扣回收失败: %v", err)
	}
	if cleared != 2 {
		t.Fatalf("应回收 2 个遗留预扣账户，实际 %d", cleared)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeGlobal, 0); account.ReservedBytes != 5 || account.UsedBytes != 0 {
		t.Fatalf("在途预扣不得清零且 used 不动: %+v", account)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeUser, 7); account.ReservedBytes != 0 || account.UsedBytes != 3 {
		t.Fatalf("过期预扣应清零且 used 保留: %+v", account)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeUser, 8); account.ReservedBytes != 0 {
		t.Fatalf("0 值存量预扣应清零: %+v", account)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeUser, 9); account.UsedBytes != 11 || account.ReservedBytes != 0 {
		t.Fatalf("无预扣账户不得改动: %+v", account)
	}
	var releaseCount int64
	if err := db.Model(&CloudBagQuotaLedger{}).
		Where("reason = ? AND ref_type = ?", CloudBagLedgerRelease, "cloudbag_reconcile").
		Count(&releaseCount).Error; err != nil {
		t.Fatal(err)
	}
	if releaseCount != 2 {
		t.Fatalf("回收应各留一笔 release 账本，实际 %d", releaseCount)
	}
	// 回收后额度立即可用：user7 的 7 字节遗留预扣清零后，同尺寸预扣应成功。
	if err := db.Transaction(func(tx *gorm.DB) error {
		return ReserveCloudBagQuotaTx(tx, 7, 7, 100, 100)
	}); err != nil {
		t.Fatalf("回收后再次预留应成功: %v", err)
	}
	cleared, err = RecoverStaleCloudBagReservations(db)
	if err != nil {
		t.Fatal(err)
	}
	if cleared != 0 {
		t.Fatalf("第二次扫描不得清理新鲜预扣，实际 %d", cleared)
	}
}
