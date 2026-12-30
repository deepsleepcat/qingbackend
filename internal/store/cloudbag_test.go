package store

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

// 云书包域的 store 层测试：迁移幂等、三级配额账本、启动对账与孤儿回收。
// 契约：docs/CLOUD-BAG-API-DATA-CONTRACT.md §1.9、§2.1、§5.4。

// cloudbagSHA 生成以 tag 开头的 64 位十六进制测试摘要。
func cloudbagSHA(tag string) string {
	return tag + strings.Repeat("0", 64-len(tag))
}

func cloudbagQuotaAccount(t *testing.T, db *gorm.DB, scope string, subjectID int) CloudBagQuotaAccount {
	t.Helper()
	var account CloudBagQuotaAccount
	if err := db.Where("scope = ? AND user_id = ?", scope, subjectID).First(&account).Error; err != nil {
		t.Fatalf("读取云书包配额账户 scope=%s subject=%d 失败: %v", scope, subjectID, err)
	}
	return account
}

func cloudbagSeedObject(t *testing.T, db *gorm.DB, sha string, size int64, owner int, refs int, createdAt int64) CloudBagObject {
	t.Helper()
	object := CloudBagObject{SHA256: sha, Size: size, ContentType: "text/plain", RefCount: refs, OwnerUserId: owner, CreatedAt: createdAt}
	if err := db.Create(&object).Error; err != nil {
		t.Fatalf("写入对象夹具失败: %v", err)
	}
	return object
}

func cloudbagSeedVersionTree(t *testing.T, db *gorm.DB, repoID, objectID, versionNo int, size int64) {
	t.Helper()
	version := CloudBagVersion{RepoId: repoID, VersionNo: versionNo, ManifestHash: "x", ManifestJSON: "{}", Message: "seed", FileCount: 1, TotalSize: size, CreatedByUserId: 1}
	if err := db.Create(&version).Error; err != nil {
		t.Fatalf("写入版本夹具失败: %v", err)
	}
	if err := db.Create(&CloudBagVersionFile{VersionId: version.Id, Path: "mod-info.txt", ObjectId: objectID, Size: size, SHA256: "ff"}).Error; err != nil {
		t.Fatalf("写入清单夹具失败: %v", err)
	}
}

// TestCloudBagMigrateTwice 连跑两遍 Migrate 必须幂等（契约 §10.1）。
func TestCloudBagMigrateTwice(t *testing.T) {
	db := openTestSQLite(t)
	tables := []string{
		"cloudbag_repositories", "cloudbag_repo_members", "cloudbag_objects",
		"cloudbag_versions", "cloudbag_version_files", "cloudbag_releases",
		"cloudbag_share_links", "cloudbag_sync_ops", "cloudbag_quota_ledger",
		"cloudbag_quota_accounts",
	}
	for _, name := range tables {
		if !db.Migrator().HasTable(name) {
			t.Errorf("首轮迁移缺少表 %q", name)
		}
	}
	if err := Migrate(db); err != nil {
		t.Fatalf("第二轮迁移失败: %v", err)
	}
	// 第二轮后写入应不受影响。
	if err := db.Create(&CloudBagRepository{Slug: "twice", OwnerUserId: 1, Title: "t"}).Error; err != nil {
		t.Fatalf("重复迁移后写入失败: %v", err)
	}
}

func TestCloudBagQuotaReserveCommitRelease(t *testing.T) {
	db := openTestSQLite(t)
	if err := db.Transaction(func(tx *gorm.DB) error {
		return ReserveCloudBagQuotaTx(tx, 7, 100, 500, 1000)
	}); err != nil {
		t.Fatalf("预留失败: %v", err)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeUser, 7); account.ReservedBytes != 100 {
		t.Fatalf("用户预留错误: %+v", account)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		return CommitCloudBagQuotaTx(tx, 7, 100)
	}); err != nil {
		t.Fatalf("提交失败: %v", err)
	}
	user := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeUser, 7)
	global := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeGlobal, 0)
	if user.UsedBytes != 100 || global.UsedBytes != 100 {
		t.Fatalf("提交后实占错误: user=%+v global=%+v", user, global)
	}
	// 账本：user/global 各应有一笔 reserve + 一笔 commit。
	var ledgerCount int64
	if err := db.Model(&CloudBagQuotaLedger{}).Where("scope = ? AND user_id = ?", CloudBagQuotaScopeUser, 7).Count(&ledgerCount).Error; err != nil {
		t.Fatalf("账本读取失败: %v", err)
	}
	if ledgerCount != 2 {
		t.Fatalf("用户账本应有 reserve+commit 两笔，实际 %d", ledgerCount)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		return ReleaseCloudBagQuotaTx(tx, 7, 100)
	}); err != nil {
		t.Fatalf("归还失败: %v", err)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeUser, 7); account.UsedBytes != 0 {
		t.Fatalf("归还后实占应为 0: %+v", account)
	}
}

func TestCloudBagQuotaExceededRollsBackBothScopes(t *testing.T) {
	db := openTestSQLite(t)
	if err := db.Transaction(func(tx *gorm.DB) error {
		return ReserveCloudBagQuotaTx(tx, 7, 300, 400, 1000)
	}); err != nil {
		t.Fatalf("首次预留失败: %v", err)
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		return ReserveCloudBagQuotaTx(tx, 7, 200, 400, 1000)
	})
	if !errors.Is(err, ErrCloudBagQuotaExceeded) {
		t.Fatalf("应返回 ErrCloudBagQuotaExceeded: %v", err)
	}
	global := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeGlobal, 0)
	if global.ReservedBytes != 300 {
		t.Fatalf("失败预留的全局账应回滚到 300: %+v", global)
	}
}

func TestCloudBagRepoQuotaLedger(t *testing.T) {
	db := openTestSQLite(t)
	if err := db.Transaction(func(tx *gorm.DB) error {
		return ReserveCloudBagRepoQuotaTx(tx, 42, 100, 500)
	}); err != nil {
		t.Fatalf("仓库预留失败: %v", err)
	}
	account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeRepo, 42)
	if account.UsedBytes != 100 {
		t.Fatalf("仓库账户实占错误: %+v", account)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		return ReserveCloudBagRepoQuotaTx(tx, 42, 500, 500)
	}); !errors.Is(err, ErrCloudBagQuotaExceeded) {
		t.Fatalf("仓库超限应拒绝: %v", err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		return ReleaseCloudBagRepoQuotaTx(tx, 42, 100)
	}); err != nil {
		t.Fatalf("仓库归还失败: %v", err)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeRepo, 42); account.UsedBytes != 0 {
		t.Fatalf("仓库归还后实占应为 0: %+v", account)
	}
}

func TestReconcileCloudBagRebuildsAndGC(t *testing.T) {
	db := openTestSQLite(t)
	dir := t.TempDir()

	// 三个对象：A 被 repo1 引用；B 无引用但未过宽限期；C 无引用且已过期。
	seedObjectA := cloudbagSeedObject(t, db, cloudbagSHA("aa"), 60, 7, 0, time.Now().Unix())
	cloudbagSeedObject(t, db, cloudbagSHA("bb"), 40, 8, 0, time.Now().Unix())
	cloudbagSeedObject(t, db, cloudbagSHA("cc"), 10, 7, 0, time.Now().Add(-48*time.Hour).Unix())
	cloudbagSeedVersionTree(t, db, 1, seedObjectA.Id, 1, 60)

	// 污染账户（垃圾值 + 遗留预留）。
	stale := []CloudBagQuotaAccount{
		{Scope: CloudBagQuotaScopeGlobal, UserId: 0, UsedBytes: 999, ReservedBytes: 77},
		{Scope: CloudBagQuotaScopeUser, UserId: 7, UsedBytes: 999, ReservedBytes: 77},
		{Scope: CloudBagQuotaScopeUser, UserId: 8, UsedBytes: 999, ReservedBytes: 0},
		{Scope: CloudBagQuotaScopeRepo, UserId: 1, UsedBytes: 999, ReservedBytes: 0},
	}
	if err := db.Create(&stale).Error; err != nil {
		t.Fatalf("写入账户夹具失败: %v", err)
	}
	if err := ReconcileCloudBag(db); err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeGlobal, 0); account.UsedBytes != 110 || account.ReservedBytes != 0 {
		t.Fatalf("全局对账错误: %+v", account)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeUser, 7); account.UsedBytes != 70 || account.ReservedBytes != 0 {
		t.Fatalf("用户 7 对账错误: %+v", account)
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeRepo, 1); account.UsedBytes != 60 || account.ReservedBytes != 0 {
		t.Fatalf("仓库对账错误: %+v", account)
	}

	// GC：C 过期应被删除并归还（user7 实占 70 → 60），B 保留。
	// 磁盘上只为 C 建文件，验证文件也被删除。
	objectPath, err := CloudBagObjectPath(dir, cloudbagSHA("cc"))
	if err != nil {
		t.Fatalf("对象路径构造失败: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(objectPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(objectPath, []byte("cc"), 0o600); err != nil {
		t.Fatal(err)
	}
	removed, err := CollectCloudBagGarbage(db, dir, 24*time.Hour)
	if err != nil {
		t.Fatalf("GC 失败: %v", err)
	}
	if removed != 1 {
		t.Fatalf("应回收 1 个孤儿文件，实际 %d", removed)
	}
	if _, err := os.Stat(objectPath); !os.IsNotExist(err) {
		t.Fatalf("孤儿文件应已删除")
	}
	if account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeUser, 7); account.UsedBytes != 60 {
		t.Fatalf("GC 后用户实占应为 60: %+v", account)
	}
	var count int64
	db.Model(&CloudBagObject{}).Where("sha256 = ?", cloudbagSHA("bb")).Count(&count)
	if count != 1 {
		t.Fatalf("宽限期内对象不应被回收")
	}

	// 临时文件清理：过期 .upload-* 应被删，新的保留。
	staleTmp := filepath.Join(dir, ".upload-old")
	if err := os.WriteFile(staleTmp, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(staleTmp, future, future); err != nil {
		t.Fatal(err)
	}
	freshTmp := filepath.Join(dir, ".upload-new")
	if err := os.WriteFile(freshTmp, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n := CleanCloudBagTempFiles(dir, 24*time.Hour); n != 1 {
		t.Fatalf("应清理 1 个过期临时文件，实际 %d", n)
	}
	if _, err := os.Stat(freshTmp); err != nil {
		t.Fatalf("新鲜临时文件不应被删")
	}
}

// TestCloudBagQuotaConcurrentReserve 并发预留竞态：8 个并发各预留 100、
// 限额 500 → 恰好 5 个成功（契约 §8.2 的缩放版，40MB×6 过大不宜进单测）。
func TestCloudBagQuotaConcurrentReserve(t *testing.T) {
	db := openTestSQLite(t)
	const workers, size, limit = 8, 100, 500
	results := make(chan error, workers)
	for i := 0; i < workers; i++ {
		go func() {
			// SQLite 的 deferred 事务在「读锁升级写锁」时直接返回 SQLITE_BUSY
			//（不进 busy handler）；MariaDB 靠行锁无此问题。测试里对 busy 重试，
			// 配额判定本身仍是数据库条件更新，语义不受影响。
			var err error
			for attempt := 0; attempt < 20; attempt++ {
				err = db.Transaction(func(tx *gorm.DB) error {
					return ReserveCloudBagQuotaTx(tx, 7, size, limit, limit*100)
				})
				if err == nil || errors.Is(err, ErrCloudBagQuotaExceeded) || !strings.Contains(err.Error(), "database is locked") {
					break
				}
				time.Sleep(25 * time.Millisecond)
			}
			results <- err
		}()
	}
	successes := 0
	for i := 0; i < workers; i++ {
		if err := <-results; err == nil {
			successes++
		} else if !errors.Is(err, ErrCloudBagQuotaExceeded) {
			t.Fatalf("并发预留出现非配额错误: %v", err)
		}
	}
	if successes != 5 {
		t.Fatalf("限额 500、单笔 100 应恰有 5 个成功，实际 %d", successes)
	}
	account := cloudbagQuotaAccount(t, db, CloudBagQuotaScopeUser, 7)
	if account.ReservedBytes != 500 {
		t.Fatalf("预留总额应为 500: %+v", account)
	}
}

// TestPruneCloudBagSyncOpsWindow 日志淘汰只保留窗口内的最新 keep 行，
// 且不触碰其它 (repo,user) 的行。原实现用带 LIMIT 的子查询做 NOT IN：
// MariaDB/MySQL 8.0 直接拒绝（LIMIT 子查询 + 同表既作 DELETE 目标又作子查询来源），
// 会让推版本主事务整笔回滚；这里锁死改造后的两段式语义。
// 传入 db（而非显式事务）等价于 autocommit 路径：唯一入口 PruneCloudBagSyncOpsTx
// 接受任意 *gorm.DB 句柄，生产调用点都在事务内。
func TestPruneCloudBagSyncOpsWindow(t *testing.T) {
	db := openTestSQLite(t)
	if err := Migrate(db); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	const keep = 5
	for i := 1; i <= 12; i++ {
		op := CloudBagSyncOp{
			RepoId: 1, UserId: 7, ClientOpId: "op-" + strconv.Itoa(i),
			OpType: CloudBagSyncOpPush, Status: CloudBagSyncOpApplied,
		}
		if err := db.Create(&op).Error; err != nil {
			t.Fatalf("写入 sync op 失败: %v", err)
		}
	}
	// 另一主体：不得被本次淘汰影响。
	other := CloudBagSyncOp{RepoId: 1, UserId: 8, ClientOpId: "other-1", OpType: CloudBagSyncOpPush, Status: CloudBagSyncOpApplied}
	if err := db.Create(&other).Error; err != nil {
		t.Fatalf("写入其它主体 sync op 失败: %v", err)
	}

	if err := PruneCloudBagSyncOpsTx(db, 1, 7, keep); err != nil {
		t.Fatalf("淘汰失败: %v", err)
	}

	var rows []CloudBagSyncOp
	if err := db.Where("repo_id = ? AND user_id = ?", 1, 7).Order("id ASC").Find(&rows).Error; err != nil {
		t.Fatalf("读取剩余 sync op 失败: %v", err)
	}
	if len(rows) != keep {
		t.Fatalf("应保留 %d 行，实际 %d", keep, len(rows))
	}
	for i, row := range rows {
		want := "op-" + strconv.Itoa(12-keep+1+i)
		if row.ClientOpId != want {
			t.Fatalf("保留窗口应为最新 %d 行，第 %d 行为 %s（期望 %s）", keep, i, row.ClientOpId, want)
		}
	}
	var otherCount int64
	if err := db.Model(&CloudBagSyncOp{}).Where("user_id = ?", 8).Count(&otherCount).Error; err != nil {
		t.Fatalf("统计其它主体失败: %v", err)
	}
	if otherCount != 1 {
		t.Fatalf("其它主体的日志不得被淘汰，实际 %d", otherCount)
	}

	// 并发安全谓词：淘汰只能删除 id 小于窗口内最小 id 的行。
	// 旧实现用 `id NOT IN (keepIDs)`，两步之间提交的新行（id 更大）会落进 NOT IN 之外
	// 被删掉——那可能是并发 push 已提交的 applied 行，删掉即破坏同 client_op_id 的
	// 幂等重放。这里断言「窗口内最新行 + 之后插入的行」永远不在淘汰范围内。
	latest := CloudBagSyncOp{
		RepoId: 1, UserId: 7, ClientOpId: "op-after-pluck",
		OpType: CloudBagSyncOpPush, Status: CloudBagSyncOpApplied,
	}
	if err := db.Create(&latest).Error; err != nil {
		t.Fatalf("写入并发新行失败: %v", err)
	}
	if err := PruneCloudBagSyncOpsTx(db, 1, 7, keep); err != nil {
		t.Fatalf("二次淘汰失败: %v", err)
	}
	var survived int64
	if err := db.Model(&CloudBagSyncOp{}).
		Where("repo_id = ? AND user_id = ? AND id = ?", 1, 7, latest.Id).Count(&survived).Error; err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if survived != 1 {
		t.Fatalf("晚于窗口提交的行（id=%d）必须保留：淘汰谓词必须基于 id 阈值而非 NOT IN 快照", latest.Id)
	}
}
