package store

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	mysqlDriver "github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Opt-in 真实 MariaDB 11.8 上的加注/补偿/GC/对账协议验证（复用 cloudbag_path_test.go 的
// CLOUD_BAG_MARIADB_TEST_DSN 约定）：每个用例只新建并删除独立 cloudbag_claim_test_<nano>
// schema，不触碰既有库。SQLite 上的确定性交错回归见 cloudbag_gc_race_test.go、
// cloudbag_reconcile_safety_test.go 与 httpapi/cloudbag_gc_publish_test.go。

// openCloudBagMariaDBSchema 建立一次性 MariaDB schema 并迁移，测试结束整库删除。
func openCloudBagMariaDBSchema(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("CLOUD_BAG_MARIADB_TEST_DSN")
	if dsn == "" {
		t.Skip("CLOUD_BAG_MARIADB_TEST_DSN unset; MariaDB untested")
	}
	cfg, err := mysqlDriver.ParseDSN(dsn)
	if err != nil {
		t.Fatal("invalid MariaDB test DSN")
	}
	cfg.ParseTime = true
	admin, err := openMySQL(cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	adminSQL, _ := admin.DB()
	schema := fmt.Sprintf("cloudbag_claim_test_%d", time.Now().UnixNano())
	if err := admin.Exec("CREATE DATABASE `" + schema + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci").Error; err != nil {
		adminSQL.Close()
		t.Fatal(err)
	}
	cfg.DBName = schema
	db, err := openMySQL(cfg.FormatDSN())
	if err != nil {
		admin.Exec("DROP DATABASE `" + schema + "`")
		adminSQL.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
		admin.Exec("DROP DATABASE `" + schema + "`")
		adminSQL.Close()
	})
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	return db
}

// TestCloudBagMariaDBClaimCompensationProtocol 真推行锁/affected-rows 语义下验证：
// 加注语义、已加注行补偿拒绝、GC 尊重宽限内加注、未加注行可回收、清单引用拒绝，
// 以及 40 轮真并发「加注 vs 补偿」不变量。所有错误显式检查并要求有界重试后收敛，
// 绝不吞错（review D1）。
func TestCloudBagMariaDBClaimCompensationProtocol(t *testing.T) {
	db := openCloudBagMariaDBSchema(t)
	dir := t.TempDir()
	// 1) 加注语义：touch_seq 单调递增、touched_at 刷新；无行 false。
	shaClaimed := cloudbagSHA("a1")
	claimedObj := cloudbagSeedObject(t, db, shaClaimed, 13, 7, 0, time.Now().Add(-48*time.Hour).Unix())
	before := time.Now().Unix()
	if claimed, err := ClaimCloudBagObject(db, claimedObj.Id, shaClaimed); err != nil || !claimed {
		t.Fatalf("MariaDB 加注应成功: claimed=%v err=%v", claimed, err)
	}
	if claimed, err := ClaimCloudBagObject(db, claimedObj.Id, shaClaimed); err != nil || !claimed {
		t.Fatalf("MariaDB 重复加注应成功: claimed=%v err=%v", claimed, err)
	}
	var stored CloudBagObject
	if err := db.First(&stored, claimedObj.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.TouchSeq != 2 || stored.TouchedAt < before {
		t.Fatalf("MariaDB 加注标记错误: seq=%d touched=%d before=%d", stored.TouchSeq, stored.TouchedAt, before)
	}
	if claimed, err := ClaimCloudBagObject(db, 999999, cloudbagSHA("a2")); err != nil || claimed {
		t.Fatalf("MariaDB 无行加注必须 false/nil: claimed=%v err=%v", claimed, err)
	}
	// 2) 已加注行：补偿拒绝（不得删行/退额）。
	if cloudbagCompensateForTest(t, db, claimedObj.Id) {
		t.Fatalf("MariaDB 已加注行不得被补偿删除")
	}
	// 3) GC 尊重在宽限期内的加注：不回收行与文件、不退额。
	for _, account := range []CloudBagQuotaAccount{
		{Scope: CloudBagQuotaScopeGlobal, UserId: 0, UsedBytes: 13},
		{Scope: CloudBagQuotaScopeUser, UserId: 7, UsedBytes: 13},
	} {
		if err := db.Create(&account).Error; err != nil {
			t.Fatal(err)
		}
	}
	claimedPath, _ := CloudBagObjectPath(dir, shaClaimed)
	if err := os.MkdirAll(filepath.Dir(claimedPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claimedPath, []byte("claimed"), 0o600); err != nil {
		t.Fatal(err)
	}
	removed, err := CollectCloudBagGarbage(db, dir, 24*time.Hour)
	if err != nil {
		t.Fatalf("MariaDB GC 失败: %v", err)
	}
	if removed != 0 {
		t.Fatalf("MariaDB 已加注对象本轮不得回收，实际 %d", removed)
	}
	if err := db.First(&stored, claimedObj.Id).Error; err != nil {
		t.Fatalf("MariaDB 已加注对象行必须保留: %v", err)
	}
	if _, err := os.Stat(claimedPath); err != nil {
		t.Fatalf("MariaDB 已加注对象文件必须保留: %v", err)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeUser, 7); account.UsedBytes != 13 {
		t.Fatalf("MariaDB 保留对象不得退额，实际 %d", account.UsedBytes)
	}
	// 4) 未加注的过期对象：补偿可正常回收。
	shaOrphan := cloudbagSHA("b1")
	orphanObj := cloudbagSeedObject(t, db, shaOrphan, 5, 7, 0, time.Now().Add(-48*time.Hour).Unix())
	if !cloudbagCompensateForTest(t, db, orphanObj.Id) {
		t.Fatalf("MariaDB 未加注新行应可补偿删除")
	}
	// 5) ref_count=0 但清单引用：补偿拒绝。
	shaRef := cloudbagSHA("b2")
	refObj := cloudbagSeedObject(t, db, shaRef, 7, 7, 0, time.Now().Add(-48*time.Hour).Unix())
	version := CloudBagVersion{RepoId: 1, VersionNo: 1, ManifestHash: "x", ManifestJSON: "{}", Message: "m", FileCount: 1, TotalSize: 7, CreatedByUserId: 7}
	if err := db.Create(&version).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&CloudBagVersionFile{VersionId: version.Id, Path: "a.ini", ObjectId: refObj.Id, Size: 7, SHA256: shaRef}).Error; err != nil {
		t.Fatal(err)
	}
	if cloudbagCompensateForTest(t, db, refObj.Id) {
		t.Fatalf("MariaDB 被清单引用的行不得补偿删除")
	}
	// 6) GC 受害者初选之后、行锁复查之前并发加注（review 覆盖项）：初选读到的
	// touch_seq=0，复查前加注为 1，事务内复查必须因不一致放弃该受害者（行/文件保留）。
	shaLate := cloudbagSHA("b3")
	lateObj := cloudbagSeedObject(t, db, shaLate, 17, 8, 0, time.Now().Add(-48*time.Hour).Unix())
	latePath, _ := CloudBagObjectPath(dir, shaLate)
	if err := os.MkdirAll(filepath.Dir(latePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(latePath, []byte("late-claim"), 0o600); err != nil {
		t.Fatal(err)
	}
	lateClaimed := false
	removed, err = collectCloudBagGarbage(db, dir, 24*time.Hour, nil, func() {
		if lateClaimed {
			return
		}
		lateClaimed = true
		if ok, claimErr := ClaimCloudBagObject(db, lateObj.Id, shaLate); claimErr != nil || !ok {
			t.Fatalf("MariaDB 初选后并发加注失败: claimed=%v err=%v", ok, claimErr)
		}
	})
	if err != nil {
		t.Fatalf("MariaDB 初选后加注的 GC 失败: %v", err)
	}
	if !lateClaimed {
		t.Fatalf("MariaDB 初选后加注钩子未执行")
	}
	if removed != 0 {
		t.Fatalf("MariaDB 初选后被加注的受害者不得回收，实际 %d", removed)
	}
	var storedLate CloudBagObject
	if err := db.First(&storedLate, lateObj.Id).Error; err != nil {
		t.Fatalf("MariaDB 初选后加注的对象行必须保留: %v", err)
	}
	if _, err := os.Stat(latePath); err != nil {
		t.Fatalf("MariaDB 初选后加注的对象文件必须保留: %v", err)
	}

	// 7) 真并发交错不变量：同一行上并发「加注」与「补偿」，两侧都经生产有界重试；
	//    重试耗尽即失败（不吞错）。最终必然恰好一方成功：
	//    行存在 ⇔ 加注成功；行被删 ⇔ 补偿成功，随后由上传方重登记（本测试只验不变量）。
	for i := 0; i < 40; i++ {
		sha := cloudbagSHA(fmt.Sprintf("c%02d", i))
		object := cloudbagSeedObject(t, db, sha, 3, 7, 0, time.Now().Add(-48*time.Hour).Unix())
		var claimed, compensated bool
		var claimErr, compensateErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			claimErr = RetryCloudBagLockConflict(4, func() error {
				var err error
				claimed, err = ClaimCloudBagObject(db, object.Id, sha)
				return err
			})
		}()
		go func() {
			defer wg.Done()
			compensateErr = RetryCloudBagLockConflict(4, func() error {
				return db.Transaction(func(tx *gorm.DB) error {
					var txErr error
					compensated, txErr = CompensateCloudBagObjectTx(tx, object.Id)
					return txErr
				})
			})
		}()
		wg.Wait()
		if claimErr != nil {
			t.Fatalf("第 %d 轮加注在有界重试后仍失败: %v", i, claimErr)
		}
		if compensateErr != nil {
			t.Fatalf("第 %d 轮补偿在有界重试后仍失败: %v", i, compensateErr)
		}
		var count int64
		if err := db.Model(&CloudBagObject{}).Where("id = ?", object.Id).Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		if (count == 1) != claimed {
			t.Fatalf("第 %d 轮不变量破坏：count=%d claimed=%v compensated=%v", i, count, claimed, compensated)
		}
		if compensated == claimed {
			t.Fatalf("第 %d 轮加注与补偿必须恰好一方成功：claimed=%v compensated=%v", i, claimed, compensated)
		}
	}
}

// TestCloudBagMariaDBReconcileOnlineSafety 启动对账与在线配额的并发交错（review D2）：
//   - 在途预扣（reserved_at 新鲜）绝不被对账清零；
//   - 对账「账户已加锁、写回之前」发起的并发 Reserve+Commit 不会被覆盖少计，
//     解锁后追加生效，最终实占精确等于对象总和。
func TestCloudBagMariaDBReconcileOnlineSafety(t *testing.T) {
	db := openCloudBagMariaDBSchema(t)
	cloudbagSeedObject(t, db, cloudbagSHA("d1"), 60, 7, 0, time.Now().Unix())
	cloudbagSeedObject(t, db, cloudbagSHA("d2"), 40, 8, 0, time.Now().Unix())
	for _, account := range []CloudBagQuotaAccount{
		{Scope: CloudBagQuotaScopeGlobal, UserId: 0, UsedBytes: 999, ReservedBytes: 0},
		{Scope: CloudBagQuotaScopeUser, UserId: 7, UsedBytes: 999, ReservedBytes: 0},
		{Scope: CloudBagQuotaScopeUser, UserId: 8, UsedBytes: 999, ReservedBytes: 0},
	} {
		if err := db.Create(&account).Error; err != nil {
			t.Fatal(err)
		}
	}
	// 在途预扣（模拟刚提交预留、登记事务尚未提交）。
	if err := db.Transaction(func(tx *gorm.DB) error {
		return ReserveCloudBagQuotaTx(tx, 7, 5, 10000, 10000)
	}); err != nil {
		t.Fatal(err)
	}
	if err := ReconcileCloudBag(db); err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeUser, 7); account.ReservedBytes != 5 {
		t.Fatalf("在途预扣被对账清零：reserved=%d", account.ReservedBytes)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		return ReleaseCloudBagReservationTx(tx, 7, 5)
	}); err != nil {
		t.Fatal(err)
	}

	// 对账持锁期间发起并发 Reserve+Commit：应被账户锁挡住（probe 内用 committed 探针
	// 证明「未在锁窗口内提交」），解锁后追加，绝不少计。把账户锁去掉该探针会在窗口内
	// 观察到提交、随后写回覆盖增量，最终 used 断言失败（红）。
	var hookFired bool
	var hookOnce sync.Once
	done := make(chan error, 1)
	committed := make(chan struct{})
	cloudBagReconcileProbe = func() {
		hookOnce.Do(func() {
			hookFired = true
			started := make(chan struct{})
			go func() {
				defer close(committed)
				close(started)
				// 与生产上传路径一致：预留/提交小事务都经有界锁冲突重试。
				// 解锁后首次 UPDATE 可能因 REPEATABLE READ 快照过期报 1020，
				// 重试新事务即成功。
				if err := RetryCloudBagLockConflict(4, func() error {
					return db.Transaction(func(tx *gorm.DB) error {
						return ReserveCloudBagQuotaTx(tx, 9, 9, 10000, 10000)
					})
				}); err != nil {
					done <- err
					return
				}
				object := CloudBagObject{SHA256: cloudbagSHA("d3"), Size: 9, ContentType: "text/plain", OwnerUserId: 9}
				if err := db.Create(&object).Error; err != nil {
					done <- err
					return
				}
				done <- RetryCloudBagLockConflict(4, func() error {
					return db.Transaction(func(tx *gorm.DB) error {
						return CommitCloudBagQuotaTx(tx, 9, 9)
					})
				})
			}()
			<-started
			select {
			case <-committed:
				// 无账户锁实现：并发事务在对账写回前已提交（随后的写回会覆盖它）。
			case <-time.After(300 * time.Millisecond):
				// 有账户锁实现：并发被挡在账户锁上，对账提交后才可能继续。
			}
		})
	}
	defer func() { cloudBagReconcileProbe = nil }()
	if err := ReconcileCloudBag(db); err != nil {
		t.Fatalf("并发对账失败: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("对账期间并发上传失败: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("对账期间并发上传被无限阻塞")
	}
	if !hookFired {
		t.Fatalf("并发注入钩子未执行")
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeGlobal, 0); account.UsedBytes != 109 {
		t.Fatalf("并发 Commit 被对账覆盖少计：global used=%d 期望 109", account.UsedBytes)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeUser, 7); account.UsedBytes != 60 {
		t.Fatalf("user7 实占错误：%d 期望 60", account.UsedBytes)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeUser, 9); account.UsedBytes != 9 {
		t.Fatalf("user9 并发实占丢失：%d 期望 9", account.UsedBytes)
	}
}

// TestCloudBagMariaDBLegacyColumnsFixture 存量加列迁移 fixture（review 覆盖项）：
// 在「没有 touch_seq/touched_at/reserved_at」的存量表上写好旧行，Migrate 幂等加列后
// 旧行保留、新列取默认 0，且旧行上的加注协议立即可用（reserved_at=0 视为遗留预扣）。
func TestCloudBagMariaDBLegacyColumnsFixture(t *testing.T) {
	db := openCloudBagMariaDBSchema(t)
	for _, column := range []string{"touch_seq", "touched_at"} {
		if err := db.Migrator().DropColumn(&CloudBagObject{}, column); err != nil {
			t.Fatalf("模拟存量库删除 %s 失败: %v", column, err)
		}
	}
	if err := db.Migrator().DropColumn(&CloudBagQuotaAccount{}, "reserved_at"); err != nil {
		t.Fatalf("模拟存量库删除 reserved_at 失败: %v", err)
	}
	sha := cloudbagSHA("e1")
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

// TestCloudBagMariaDBStaleReservationRecovery 真实 MariaDB 上的最小遗留预扣回收时序：
// 新鲜在途预扣保留、超阈值预扣清零并补账本、used 不动、重跑幂等。
func TestCloudBagMariaDBStaleReservationRecovery(t *testing.T) {
	db := openCloudBagMariaDBSchema(t)
	now := time.Now().Unix()
	staleAt := now - int64(2*cloudBagReservationStaleAfter/time.Second)
	for _, account := range []CloudBagQuotaAccount{
		{Scope: CloudBagQuotaScopeGlobal, UserId: 0, ReservedBytes: 5, ReservedAt: now},
		{Scope: CloudBagQuotaScopeUser, UserId: 7, UsedBytes: 3, ReservedBytes: 7, ReservedAt: staleAt},
	} {
		if err := db.Create(&account).Error; err != nil {
			t.Fatal(err)
		}
	}
	cleared, err := RecoverStaleCloudBagReservations(db)
	if err != nil {
		t.Fatalf("MariaDB 遗留预扣回收失败: %v", err)
	}
	if cleared != 1 {
		t.Fatalf("MariaDB 应回收 1 个遗留预扣账户，实际 %d", cleared)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeGlobal, 0); account.ReservedBytes != 5 {
		t.Fatalf("MariaDB 在途预扣不得清零: %+v", account)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeUser, 7); account.ReservedBytes != 0 || account.UsedBytes != 3 {
		t.Fatalf("MariaDB 过期预扣应清零且 used 保留: %+v", account)
	}
	cleared, err = RecoverStaleCloudBagReservations(db)
	if err != nil || cleared != 0 {
		t.Fatalf("MariaDB 重复扫描应幂等清零 0，实际 cleared=%d err=%v", cleared, err)
	}
}

// TestCloudBagMariaDBInsertIfAbsentOwnership D-A 根因回归（真实 MariaDB）：
//   - 显式 insert-or-noop 仅在真实 INSERT 时返回 (id,true)，重复返回 (0,false)；
//   - 重复不得覆盖既有 owner、不得把既有行主键回填（禁止 RETURNING 回填的错对象补偿风险）；
//   - 并发同 sha 恰好一个 inserted=true，其返回 id 与行主键一致且 owner 属该请求。
func TestCloudBagMariaDBInsertIfAbsentOwnership(t *testing.T) {
	db := openCloudBagMariaDBSchema(t)
	sha := cloudbagSHA("f8")
	inserted, err := InsertCloudBagObjectIfAbsentTx(db, CloudBagObject{
		SHA256: sha, Size: 9, ContentType: "text/plain", OwnerUserId: 7,
	})
	if err != nil || !inserted {
		t.Fatalf("MariaDB 首次插入应成功: inserted=%v err=%v", inserted, err)
	}
	firstID, err := CloudBagObjectIDBySHA(db, sha)
	if err != nil || firstID <= 0 {
		t.Fatalf("MariaDB 首次插入必须能回读主键: id=%d err=%v", firstID, err)
	}
	dupInserted, err := InsertCloudBagObjectIfAbsentTx(db, CloudBagObject{
		SHA256: sha, Size: 9, ContentType: "text/plain", OwnerUserId: 8,
	})
	if err != nil || dupInserted {
		t.Fatalf("MariaDB 重复插入必须 (false,nil)，实际 inserted=%v err=%v", dupInserted, err)
	}
	var stored CloudBagObject
	if err := db.Where("sha256 = ?", sha).First(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Id != firstID || stored.OwnerUserId != 7 {
		t.Fatalf("重复插入不得改行/owner：id=%d owner=%d 期望 id=%d owner=7", stored.Id, stored.OwnerUserId, firstID)
	}
	// 同一语义经 GORM OnConflict（禁用 RETURNING 后）：重复 RowsAffected=0 且不回填既有主键。
	gormFirst := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&CloudBagObject{
		SHA256: cloudbagSHA("f9"), Size: 9, ContentType: "text/plain", OwnerUserId: 7,
	})
	if gormFirst.Error != nil || gormFirst.RowsAffected != 1 {
		t.Fatalf("GORM 首次插入应 rows=1: rows=%d err=%v", gormFirst.RowsAffected, gormFirst.Error)
	}
	gormDup := CloudBagObject{SHA256: cloudbagSHA("f9"), Size: 9, ContentType: "text/plain", OwnerUserId: 8}
	dupResult := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&gormDup)
	if dupResult.Error != nil || dupResult.RowsAffected != 0 {
		t.Fatalf("MariaDB 重复 OnConflict 应 rows=0（禁用 RETURNING），实际 rows=%d err=%v", dupResult.RowsAffected, dupResult.Error)
	}
	if gormDup.Id != 0 {
		t.Fatalf("重复 Create 不得回填既有行主键（错对象补偿风险），实际 Id=%d", gormDup.Id)
	}

	// 并发同 sha：恰好 1 个 inserted=true，且其 id 与最终行一致、owner 属该并发者。
	const workers = 6
	raceSHA := cloudbagSHA("fa")
	ok := make([]bool, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ok[i], errs[i] = InsertCloudBagObjectIfAbsentTx(db, CloudBagObject{
				SHA256: raceSHA, Size: 3, ContentType: "text/plain", OwnerUserId: 100 + i,
			})
		}(i)
	}
	wg.Wait()
	winners := 0
	winner := -1
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("并发插入 %d 错误: %v", i, errs[i])
		}
		if ok[i] {
			winners++
			winner = i
		}
	}
	if winners != 1 {
		t.Fatalf("并发同 sha 必须恰好 1 个真实插入，实际 %d", winners)
	}
	var raced CloudBagObject
	if err := db.Where("sha256 = ?", raceSHA).First(&raced).Error; err != nil {
		t.Fatal(err)
	}
	if raced.OwnerUserId != 100+winner {
		t.Fatalf("获胜者 owner 绑定错误：row owner=%d, winner owner=%d", raced.OwnerUserId, 100+winner)
	}
	winnerID, err := CloudBagObjectIDBySHA(db, raceSHA)
	if err != nil || winnerID != raced.Id {
		t.Fatalf("获胜者回读主键必须与行一致: id=%d row=%d err=%v", winnerID, raced.Id, err)
	}
}

// TestCloudBagMariaDBConcurrentReserveAtomicEnsure D-B 根因回归：空账户上 6 路并发
// 首建+预留，全部经生产有界重试成功（不再出现 COUNT 预读引发的 1020 耗尽/500），
// 预留金额精确累计。
func TestCloudBagMariaDBConcurrentReserveAtomicEnsure(t *testing.T) {
	db := openCloudBagMariaDBSchema(t)
	const workers = 6
	size := int64(9)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = RetryCloudBagLockConflict(4, func() error {
				return db.Transaction(func(tx *gorm.DB) error {
					return ReserveCloudBagQuotaTx(tx, 7, size, 10000, 10000)
				})
			})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("并发预留 %d 经有界重试后仍失败: %v", i, err)
		}
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeUser, 7); account.ReservedBytes != workers*size {
		t.Fatalf("用户预留应为 %d，实际 %d", workers*size, account.ReservedBytes)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeGlobal, 0); account.ReservedBytes != workers*size {
		t.Fatalf("全局预留应为 %d，实际 %d", workers*size, account.ReservedBytes)
	}
}
