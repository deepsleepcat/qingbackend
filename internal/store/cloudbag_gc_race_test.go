package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"gorm.io/gorm"
	"ohmytx/community/internal/testutil"
)

// 隔离删除协议（cloudbag_reconcile.go）的确定性回归。对象按内容寻址、路径固定，
// 用 SQLite 真实事务 + 临时目录真实文件 + 受控注入复现并发交错，不依赖真实并发。

// TestCollectCloudBagGarbageSkipsBlobReRegisteredConcurrently 回归 finding
// CBM-GC-REMOVE-AFTER-COMMIT-TOCTOU 的残余交错：GC 把 canonical 原子移入 .gc 隔离区后、
// 行复查之前，并发上传同内容（rename 到 canonical + 登记新行）。协议必须以隔离区为文件
// 删除提交点：复查到行仍在册即还原隔离副本，绝不留下「行在、文件亡、配额已扣」。
func TestCollectCloudBagGarbageSkipsBlobReRegisteredConcurrently(t *testing.T) {
	db := openTestSQLite(t)
	dir := testutil.TempDir(t)
	sha := cloudbagSHA("ac")

	// 过期孤儿对象 + 对应账户实占 + canonical 文件。
	cloudbagSeedObject(t, db, sha, 10, 7, 0, time.Now().Add(-48*time.Hour).Unix())
	if err := db.Create(&CloudBagQuotaAccount{Scope: CloudBagQuotaScopeUser, UserId: 7, UsedBytes: 10}).Error; err != nil {
		t.Fatalf("写入账户夹具失败: %v", err)
	}
	objectPath, err := CloudBagObjectPath(dir, sha)
	if err != nil {
		t.Fatalf("对象路径构造失败: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(objectPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(objectPath, []byte("race"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 受控注入：canonical 已移入隔离区、行复查之前，模拟并发上传同 sha——
	// 登记新行并把同内容 rename 回 canonical。
	removed, err := collectCloudBagGarbage(db, dir, 24*time.Hour, func(injected string) {
		if injected != sha {
			t.Fatalf("注入 sha 不符: %s", injected)
		}
		// 注入点必须在隔离 move 之后：canonical 缺失、隔离副本存在。
		if _, statErr := os.Stat(objectPath); !os.IsNotExist(statErr) {
			t.Fatalf("注入点应在隔离 move 之后：canonical 应缺失，实际 err=%v", statErr)
		}
		if _, statErr := os.Stat(cloudBagQuarantinePath(dir, sha)); statErr != nil {
			t.Fatalf("注入点应在隔离 move 之后：隔离副本应存在，实际 err=%v", statErr)
		}
		if err := db.Create(&CloudBagObject{SHA256: sha, Size: 10, ContentType: "text/plain", OwnerUserId: 8}).Error; err != nil {
			t.Fatalf("注入并发重新登记失败: %v", err)
		}
		if err := os.WriteFile(objectPath, []byte("race"), 0o600); err != nil {
			t.Fatalf("注入并发发布文件失败: %v", err)
		}
	}, nil)
	if err != nil {
		t.Fatalf("GC 失败: %v", err)
	}
	if removed != 0 {
		t.Fatalf("并发重新登记后不得删除盘上文件，实际 removed=%d", removed)
	}
	if _, err := os.Stat(objectPath); err != nil {
		t.Fatalf("并发重新登记引用的文件必须保留: %v", err)
	}
	if _, err := os.Stat(cloudBagQuarantinePath(dir, sha)); !os.IsNotExist(err) {
		t.Fatalf("隔离副本应已还原/清理，实际仍存在")
	}
	var count int64
	if err := db.Model(&CloudBagObject{}).Where("sha256 = ?", sha).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("重新登记的对象行应存在，实际 %d", count)
	}
}

// TestCloudBagObjectRegisteredReportsPresence 复查器语义：有行 true、无行 false。
func TestCloudBagObjectRegisteredReportsPresence(t *testing.T) {
	db := openTestSQLite(t)
	sha := cloudbagSHA("bd")
	if ok, err := cloudBagObjectRegistered(db, sha); err != nil || ok {
		t.Fatalf("无行应为 false/nil，实际 ok=%v err=%v", ok, err)
	}
	cloudbagSeedObject(t, db, sha, 5, 7, 0, time.Now().Unix())
	if ok, err := cloudBagObjectRegistered(db, sha); err != nil || !ok {
		t.Fatalf("有行应为 true/nil，实际 ok=%v err=%v", ok, err)
	}
}

// TestCollectCloudBagGarbagePreservesManifestReferencedObject 引用清单优先于 ref_count：
// 即便 ref_count 被写成 0，只要 cloudbag_version_files 仍引用该对象，GC 必须保留行与文件。
func TestCollectCloudBagGarbagePreservesManifestReferencedObject(t *testing.T) {
	db := openTestSQLite(t)
	dir := testutil.TempDir(t)
	sha := cloudbagSHA("ce")
	object := cloudbagSeedObject(t, db, sha, 12, 7, 0, time.Now().Add(-48*time.Hour).Unix())
	version := CloudBagVersion{RepoId: 1, VersionNo: 1, ManifestHash: "x", ManifestJSON: "{}", Message: "m", FileCount: 1, TotalSize: 12, CreatedByUserId: 1}
	if err := db.Create(&version).Error; err != nil {
		t.Fatalf("写入版本夹具失败: %v", err)
	}
	if err := db.Create(&CloudBagVersionFile{VersionId: version.Id, Path: "a.ini", ObjectId: object.Id, Size: 12, SHA256: sha}).Error; err != nil {
		t.Fatalf("写入清单夹具失败: %v", err)
	}
	objectPath, _ := CloudBagObjectPath(dir, sha)
	if err := os.MkdirAll(filepath.Dir(objectPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(objectPath, []byte("live"), 0o600); err != nil {
		t.Fatal(err)
	}

	removed, err := CollectCloudBagGarbage(db, dir, 24*time.Hour)
	if err != nil {
		t.Fatalf("GC 失败: %v", err)
	}
	if removed != 0 {
		t.Fatalf("仍被清单引用的对象不得回收，实际 removed=%d", removed)
	}
	if _, err := os.Stat(objectPath); err != nil {
		t.Fatalf("被引用对象的 canonical 文件必须保留: %v", err)
	}
	var count int64
	if err := db.Model(&CloudBagObject{}).Where("id = ?", object.Id).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("被引用对象行必须保留，实际 %d", count)
	}
}

// TestCollectCloudBagGarbageRollsBackOnFailure 退额失败须整批回滚：行与文件都保留，
// 不产生「行已删、文件在、配额未退」或半删状态。
func TestCollectCloudBagGarbageRollsBackOnFailure(t *testing.T) {
	db := openTestSQLite(t)
	dir := testutil.TempDir(t)
	sha := cloudbagSHA("cf")
	cloudbagSeedObject(t, db, sha, 9, 7, 0, time.Now().Add(-48*time.Hour).Unix())
	objectPath, _ := CloudBagObjectPath(dir, sha)
	if err := os.MkdirAll(filepath.Dir(objectPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(objectPath, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 让事务内退额失败：移除配额账户表（ReleaseCloudBagQuotaTx 的 UPDATE 报错）。
	if err := db.Migrator().DropTable(&CloudBagQuotaAccount{}); err != nil {
		t.Fatalf("移除配额账户表失败: %v", err)
	}
	if _, err := CollectCloudBagGarbage(db, dir, 24*time.Hour); err == nil {
		t.Fatalf("退额失败时 GC 必须返回错误")
	}
	var count int64
	if err := db.Model(&CloudBagObject{}).Where("sha256 = ?", sha).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("事务回滚后对象行必须保留，实际 %d", count)
	}
	if _, err := os.Stat(objectPath); err != nil {
		t.Fatalf("事务回滚后 canonical 文件必须保留: %v", err)
	}
	if entries, err := os.ReadDir(filepath.Join(dir, cloudBagQuarantineDir)); err == nil && len(entries) > 0 {
		t.Fatalf("事务回滚时不得产生隔离副本")
	}
}

// TestCollectCloudBagOrphanBlobsKeepsRegisteredBlob 在册对象走廉价前置过滤，直接保留、
// 不移动文件（预览/导出/P-3/manifest 直读 canonical，移动会制造瞬时缺失）。
func TestCollectCloudBagOrphanBlobsKeepsRegisteredBlob(t *testing.T) {
	db := openTestSQLite(t)
	dir := testutil.TempDir(t)
	sha := cloudbagSHA("da")
	cloudbagSeedObject(t, db, sha, 7, 7, 0, time.Now().Unix())
	objectPath, _ := CloudBagObjectPath(dir, sha)
	if err := os.MkdirAll(filepath.Dir(objectPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(objectPath, []byte("registered"), 0o600); err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(objectPath, stale, stale); err != nil {
		t.Fatal(err)
	}

	if removed := CollectCloudBagOrphanBlobs(db, dir, 24*time.Hour); removed != 0 {
		t.Fatalf("在册对象不得回收，实际 removed=%d", removed)
	}
	if _, err := os.Stat(objectPath); err != nil {
		t.Fatalf("在册对象文件必须原位保留: %v", err)
	}
	if _, err := os.Stat(cloudBagQuarantinePath(dir, sha)); !os.IsNotExist(err) {
		t.Fatalf("在册对象不得被移入隔离区")
	}
}

// TestCollectCloudBagOrphanBlobsRemovesUnregisteredBlob 无行且过宽限期的孤儿应被回收。
func TestCollectCloudBagOrphanBlobsRemovesUnregisteredBlob(t *testing.T) {
	db := openTestSQLite(t)
	dir := testutil.TempDir(t)
	sha := cloudbagSHA("db")
	objectPath, _ := CloudBagObjectPath(dir, sha)
	if err := os.MkdirAll(filepath.Dir(objectPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(objectPath, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(objectPath, stale, stale); err != nil {
		t.Fatal(err)
	}

	if removed := CollectCloudBagOrphanBlobs(db, dir, 24*time.Hour); removed != 1 {
		t.Fatalf("过期孤儿应被回收，实际 removed=%d", removed)
	}
	if _, err := os.Stat(objectPath); !os.IsNotExist(err) {
		t.Fatalf("孤儿文件应已删除")
	}
	if _, err := os.Stat(cloudBagQuarantinePath(dir, sha)); !os.IsNotExist(err) {
		t.Fatalf("隔离副本应已清理")
	}
}

// TestCollectCloudBagOrphanBlobsRestoresBlobRegisteredDuringQuarantine 孤儿回收的
// Pluck→删除 TOCTOU：候选文件移入隔离区后、行复查之前，并发上传登记同 sha 并重建
// canonical。后置复查必须还原，不得删掉在册引用。
func TestCollectCloudBagOrphanBlobsRestoresBlobRegisteredDuringQuarantine(t *testing.T) {
	db := openTestSQLite(t)
	dir := testutil.TempDir(t)
	sha := cloudbagSHA("dc")
	objectPath, _ := CloudBagObjectPath(dir, sha)
	if err := os.MkdirAll(filepath.Dir(objectPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(objectPath, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(objectPath, stale, stale); err != nil {
		t.Fatal(err)
	}

	removed := collectCloudBagOrphanBlobs(db, dir, 24*time.Hour, func(injected string) {
		if injected != sha {
			t.Fatalf("注入 sha 不符: %s", injected)
		}
		// 注入点必须在隔离 move 之后：canonical 缺失、隔离副本存在。
		if _, statErr := os.Stat(objectPath); !os.IsNotExist(statErr) {
			t.Fatalf("注入点应在隔离 move 之后：canonical 应缺失，实际 err=%v", statErr)
		}
		if _, statErr := os.Stat(cloudBagQuarantinePath(dir, sha)); statErr != nil {
			t.Fatalf("注入点应在隔离 move 之后：隔离副本应存在，实际 err=%v", statErr)
		}
		if err := db.Create(&CloudBagObject{SHA256: sha, Size: 7, ContentType: "text/plain", OwnerUserId: 8}).Error; err != nil {
			t.Fatalf("注入并发登记失败: %v", err)
		}
		if err := os.WriteFile(objectPath, []byte("orphan"), 0o600); err != nil {
			t.Fatalf("注入并发发布失败: %v", err)
		}
	})
	if removed != 0 {
		t.Fatalf("并发登记后不得删除文件，实际 removed=%d", removed)
	}
	if _, err := os.Stat(objectPath); err != nil {
		t.Fatalf("并发登记引用的文件必须保留: %v", err)
	}
	if _, err := os.Stat(cloudBagQuarantinePath(dir, sha)); !os.IsNotExist(err) {
		t.Fatalf("隔离副本应已还原/清理")
	}
}

// TestRecoverCloudBagQuarantinesHandlesInvalidNames 恢复扫描必须先做 64 位小写十六进制
// 名校验：非法短名不得让 cloudBagObjectPath 的切片越界 panic（跑在清理协程，panic 会
// 终止整个进程）；有行还原、无行清理。
func TestRecoverCloudBagQuarantinesHandlesInvalidNames(t *testing.T) {
	db := openTestSQLite(t)
	dir := testutil.TempDir(t)
	gcDir := filepath.Join(dir, cloudBagQuarantineDir)
	if err := os.MkdirAll(gcDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gcDir, "short"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	orphanSHA := cloudbagSHA("dd")
	if err := os.WriteFile(filepath.Join(gcDir, orphanSHA), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	liveSHA := cloudbagSHA("ee")
	cloudbagSeedObject(t, db, liveSHA, 5, 7, 0, time.Now().Unix())
	if err := os.WriteFile(filepath.Join(gcDir, liveSHA), []byte("live"), 0o600); err != nil {
		t.Fatal(err)
	}

	handled := RecoverCloudBagQuarantines(db, dir)
	if handled != 2 {
		t.Fatalf("应处理 2 条合法条目，实际 %d", handled)
	}
	if _, err := os.Stat(filepath.Join(gcDir, "short")); err != nil {
		t.Fatalf("非法条目应跳过并保留: %v", err)
	}
	if _, err := os.Stat(filepath.Join(gcDir, orphanSHA)); !os.IsNotExist(err) {
		t.Fatalf("无行隔离副本应删除")
	}
	if _, err := os.Stat(filepath.Join(gcDir, liveSHA)); !os.IsNotExist(err) {
		t.Fatalf("有行隔离副本应移出")
	}
	canonical, _ := CloudBagObjectPath(dir, liveSHA)
	if data, err := os.ReadFile(canonical); err != nil || string(data) != "live" {
		t.Fatalf("有行隔离副本应还原到 canonical，实际 err=%v data=%q", err, string(data))
	}
}

// cloudbagCompensateForTest 在独立事务内执行补偿判定，返回是否删除本行。
func cloudbagCompensateForTest(t *testing.T, db *gorm.DB, objectID int) bool {
	t.Helper()
	removed := false
	if err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		removed, err = CompensateCloudBagObjectTx(tx, objectID)
		return err
	}); err != nil {
		t.Fatalf("补偿事务失败: %v", err)
	}
	return removed
}

// TestClaimCloudBagObjectAtomicSemantics 加注是单条条件 UPDATE：无行 false，
// 有行 true 且 touch_seq 单调递增、touched_at 刷新为当前时间。
func TestClaimCloudBagObjectAtomicSemantics(t *testing.T) {
	db := openTestSQLite(t)
	sha := cloudbagSHA("f0")
	if claimed, err := ClaimCloudBagObject(db, 999999, sha); err != nil || claimed {
		t.Fatalf("无行时加注必须 false/nil，实际 claimed=%v err=%v", claimed, err)
	}
	object := cloudbagSeedObject(t, db, sha, 11, 7, 0, time.Now().Unix())
	before := time.Now().Unix()
	if claimed, err := ClaimCloudBagObject(db, object.Id, sha); err != nil || !claimed {
		t.Fatalf("有行时加注必须 true/nil，实际 claimed=%v err=%v", claimed, err)
	}
	var stored CloudBagObject
	if err := db.First(&stored, object.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.TouchSeq != 1 || stored.TouchedAt < before {
		t.Fatalf("加注应写 touch_seq=1 且 touched_at 刷新，实际 seq=%d touched=%d before=%d", stored.TouchSeq, stored.TouchedAt, before)
	}
	if claimed, err := ClaimCloudBagObject(db, object.Id, sha); err != nil || !claimed {
		t.Fatalf("重复加注必须继续成功，实际 claimed=%v err=%v", claimed, err)
	}
	if err := db.First(&stored, object.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.TouchSeq != 2 {
		t.Fatalf("touch_seq 应单调递增到 2，实际 %d", stored.TouchSeq)
	}
}

// TestCompensateCloudBagObjectTxGates 补偿的单条条件 DELETE 门控：
// 仅「本行未加注(touch_seq=0)、ref_count=0、无 version_files 引用」才删行；
// 加注过、被引用、ref_count>0、行不存在一律 false（调用方据此绝不退额）。
func TestCompensateCloudBagObjectTxGates(t *testing.T) {
	db := openTestSQLite(t)
	// 未加注未引用：可删。
	shaA := cloudbagSHA("f1")
	objA := cloudbagSeedObject(t, db, shaA, 10, 7, 0, time.Now().Unix())
	if !cloudbagCompensateForTest(t, db, objA.Id) {
		t.Fatalf("未加注未引用的新行应可补偿删除")
	}
	var countA int64
	if err := db.Model(&CloudBagObject{}).Where("id = ?", objA.Id).Count(&countA).Error; err != nil {
		t.Fatal(err)
	}
	if countA != 0 {
		t.Fatalf("补偿后行应删除，实际 %d", countA)
	}
	// 已加注：不可删。
	shaB := cloudbagSHA("f2")
	objB := cloudbagSeedObject(t, db, shaB, 10, 7, 0, time.Now().Unix())
	if claimed, err := ClaimCloudBagObject(db, objB.Id, shaB); err != nil || !claimed {
		t.Fatalf("加注失败: %v", err)
	}
	if cloudbagCompensateForTest(t, db, objB.Id) {
		t.Fatalf("已加注行不得补偿删除（复用方依赖）")
	}
	// 被 version_files 引用（ref_count 故意保持 0，清单判据优先）：不可删。
	shaC := cloudbagSHA("f3")
	objC := cloudbagSeedObject(t, db, shaC, 10, 7, 0, time.Now().Unix())
	version := CloudBagVersion{RepoId: 1, VersionNo: 1, ManifestHash: "x", ManifestJSON: "{}", Message: "m", FileCount: 1, TotalSize: 10, CreatedByUserId: 7}
	if err := db.Create(&version).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&CloudBagVersionFile{VersionId: version.Id, Path: "a.ini", ObjectId: objC.Id, Size: 10, SHA256: shaC}).Error; err != nil {
		t.Fatal(err)
	}
	if cloudbagCompensateForTest(t, db, objC.Id) {
		t.Fatalf("被清单引用的行不得补偿删除")
	}
	// ref_count>0：不可删。
	shaD := cloudbagSHA("f4")
	objD := cloudbagSeedObject(t, db, shaD, 10, 7, 1, time.Now().Unix())
	if cloudbagCompensateForTest(t, db, objD.Id) {
		t.Fatalf("ref_count>0 的行不得补偿删除")
	}
	// 行不存在：false 且不 panic。
	if cloudbagCompensateForTest(t, db, 999999) {
		t.Fatalf("行不存在时必须返回 false")
	}
	for _, id := range []int{objB.Id, objC.Id, objD.Id} {
		var count int64
		if err := db.Model(&CloudBagObject{}).Where("id = ?", id).Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("受保护行必须保留 id=%d，实际 %d", id, count)
		}
	}
}

// TestCollectCloudBagGarbageKeepsClaimedBlob 复用加注必须被 GC 尊重（P-2 一致性）：
// 过期 ref_count=0 对象一旦被 dedup 复用加注（touch_seq+1、touched_at=now），
// 本轮 GC 不得回收（初选 touched_at 未过宽限期；即使初选发生在加注前，事务内复查
// 的 touch_seq 不一致也会放弃）。加注过期（touched_at 回到宽限期外）后，
// 未引用对象恢复可回收并正常退额。
func TestCollectCloudBagGarbageKeepsClaimedBlob(t *testing.T) {
	db := openTestSQLite(t)
	dir := testutil.TempDir(t)
	sha := cloudbagSHA("f5")
	object := cloudbagSeedObject(t, db, sha, 13, 7, 0, time.Now().Add(-48*time.Hour).Unix())
	for _, account := range []CloudBagQuotaAccount{
		{Scope: CloudBagQuotaScopeGlobal, UserId: 0, UsedBytes: 13},
		{Scope: CloudBagQuotaScopeUser, UserId: 7, UsedBytes: 13},
	} {
		if err := db.Create(&account).Error; err != nil {
			t.Fatal(err)
		}
	}
	objectPath, _ := CloudBagObjectPath(dir, sha)
	if err := os.MkdirAll(filepath.Dir(objectPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(objectPath, []byte("claimed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if claimed, err := ClaimCloudBagObject(db, object.Id, sha); err != nil || !claimed {
		t.Fatalf("加注失败: %v", err)
	}

	removed, err := CollectCloudBagGarbage(db, dir, 24*time.Hour)
	if err != nil {
		t.Fatalf("GC 失败: %v", err)
	}
	if removed != 0 {
		t.Fatalf("已加注对象本轮不得回收，实际 removed=%d", removed)
	}
	var count int64
	if err := db.Model(&CloudBagObject{}).Where("id = ?", object.Id).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("已加注对象行必须保留，实际 %d", count)
	}
	if _, err := os.Stat(objectPath); err != nil {
		t.Fatalf("已加注对象文件必须保留: %v", err)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeUser, 7); account.UsedBytes != 13 {
		t.Fatalf("保留对象时不得退额，实际 used=%d", account.UsedBytes)
	}

	// 加注时间退出宽限期后（复用方已超过保护期未再引用），恢复可回收并退额。
	if err := db.Model(&CloudBagObject{}).Where("id = ?", object.Id).UpdateColumn("touched_at", 0).Error; err != nil {
		t.Fatal(err)
	}
	removed, err = CollectCloudBagGarbage(db, dir, 24*time.Hour)
	if err != nil {
		t.Fatalf("第二轮 GC 失败: %v", err)
	}
	if removed != 1 {
		t.Fatalf("加注过期的未引用对象应被回收，实际 removed=%d", removed)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeUser, 7); account.UsedBytes != 0 {
		t.Fatalf("回收后应退用户实占到 0，实际 %d", account.UsedBytes)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeGlobal, 0); account.UsedBytes != 0 {
		t.Fatalf("回收后应退全局实占到 0，实际 %d", account.UsedBytes)
	}
}

// TestCollectCloudBagGarbageSkipsClaimAfterVictimSelection 覆盖「受害者初选之后、
// 行锁复查之前」的并发加注（review 指出此前无测试）：初选读到的 touch_seq 是 0，
// 复查前 dedup 复用方在同一行完成加注（touch_seq=1、touched_at=now）。事务内复查
// 必须因 touch_seq 与初选不一致而放弃该受害者——行与 canonical 文件都保留、不退额。
// SQLite 无行锁时该交错会让行删除事务快照冲突而整笔重放，重放时 touched_at 已刷新、
// 初选即不再命中，同样收敛到「不回收」。
func TestCollectCloudBagGarbageSkipsClaimAfterVictimSelection(t *testing.T) {
	db := openTestSQLite(t)
	dir := testutil.TempDir(t)
	sha := cloudbagSHA("f6")
	object := cloudbagSeedObject(t, db, sha, 21, 7, 0, time.Now().Add(-48*time.Hour).Unix())
	for _, account := range []CloudBagQuotaAccount{
		{Scope: CloudBagQuotaScopeGlobal, UserId: 0, UsedBytes: 21},
		{Scope: CloudBagQuotaScopeUser, UserId: 7, UsedBytes: 21},
	} {
		if err := db.Create(&account).Error; err != nil {
			t.Fatal(err)
		}
	}
	objectPath, _ := CloudBagObjectPath(dir, sha)
	if err := os.MkdirAll(filepath.Dir(objectPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(objectPath, []byte("selected-then-claimed"), 0o600); err != nil {
		t.Fatal(err)
	}

	claimed := false
	removed, err := collectCloudBagGarbage(db, dir, 24*time.Hour, nil, func() {
		if claimed {
			return
		}
		claimed = true
		// 初选已发生（受害者含该 sha），此刻并发 dedup 复用方完成加注。
		ok, claimErr := ClaimCloudBagObject(db, object.Id, sha)
		if claimErr != nil || !ok {
			t.Fatalf("注入并发加注失败: claimed=%v err=%v", ok, claimErr)
		}
	})
	if err != nil {
		t.Fatalf("GC 失败（加注后的锁冲突应由有界重试吸收）: %v", err)
	}
	if !claimed {
		t.Fatalf("注入点未执行：受害者初选后钩子必须被调用")
	}
	if removed != 0 {
		t.Fatalf("初选后被加注的受害者本轮不得回收，实际 removed=%d", removed)
	}
	var count int64
	if err := db.Model(&CloudBagObject{}).Where("id = ?", object.Id).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("加注对象行必须保留，实际 %d", count)
	}
	if _, err := os.Stat(objectPath); err != nil {
		t.Fatalf("加注对象 canonical 必须保留: %v", err)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeUser, 7); account.UsedBytes != 21 {
		t.Fatalf("保留对象不得退额，实际 %d", account.UsedBytes)
	}
	var stored CloudBagObject
	if err := db.First(&stored, object.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.TouchSeq != 1 {
		t.Fatalf("加注标记应保留 touch_seq=1，实际 %d", stored.TouchSeq)
	}
}
