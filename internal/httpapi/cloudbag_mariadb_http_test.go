package httpapi

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	mysqlDriver "github.com/go-sql-driver/mysql"
	"gorm.io/gorm"

	"ohmytx/community/internal/config"
	"ohmytx/community/internal/store"
)

// 真实 MariaDB HTTP 回归（E2E D-A/D-B）：
//   - 同 sha 并发上传必须恰好一次真实登记/计费，其余全部去重且不计费；
//   - 同内容不同用户去重不得重复计费，owner 保持首个上传者（既有 global object/payer 口径）；
//   - 空账户并发不同 sha 上传不得因首建+预留竞态返回配额 500。
// 每个用例只建/删自己的独立 schema，DSN 只从 CLOUD_BAG_MARIADB_TEST_DSN 读入。

func openCloudBagMariaDBHTTPEnv(t *testing.T) *testEnv {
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
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("cloudbag_http_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE `" + schema + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci"); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	cfg.DBName = schema
	db, err := store.Open(config.Config{SQLDSN: cfg.FormatDSN()})
	if err != nil {
		admin.Exec("DROP DATABASE `" + schema + "`")
		admin.Close()
		t.Fatal(err)
	}
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
		admin.Exec("DROP DATABASE `" + schema + "`")
		admin.Close()
	})
	return newTestEnvWithDB(t, db, t.TempDir())
}

func cloudBagHTTPPayload(size int, fill byte) []byte {
	return bytes.Repeat([]byte{fill}, size)
}

func cloudBagHTTPUserUsed(t *testing.T, env *testEnv, userID int) (used, reserved int64) {
	t.Helper()
	var account store.CloudBagQuotaAccount
	err := env.db.Where("scope = ? AND user_id = ?", store.CloudBagQuotaScopeUser, userID).First(&account).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, 0
	}
	if err != nil {
		t.Fatalf("读取用户配额账户失败: %v", err)
	}
	return account.UsedBytes, account.ReservedBytes
}

// TestCloudBagMariaDBConcurrentSameShaChargesOnce 6 路并发同 sha 上传（E2E D-A）：
// 恰好 1 个 deduplicated:false，5 个 true；objects 1 行；只用一次计费；canonical 存在。
func TestCloudBagMariaDBConcurrentSameShaChargesOnce(t *testing.T) {
	env := openCloudBagMariaDBHTTPEnv(t)
	user := cloudBagVerifiedUser(t, env)
	slug := cloudBagCreateRepo(t, env.router, user.Token, "E2E D-A")
	data := cloudBagHTTPPayload(4111, 'a')
	sha := cloudBagSHAOf(data)
	sessionID := cloudBagSessionWithData(t, env, user.Token, slug, "a.ini", data)

	const workers = 6
	responses := make([]int, workers)
	bodies := make([][]byte, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			w := cloudBagUploadBlob(t, env.router, slug, user.Token, sessionID, "a.ini", data)
			responses[i] = w.Code
			bodies[i] = w.Body.Bytes()
		}(i)
	}
	close(start)
	wg.Wait()

	fresh, dedup := 0, 0
	for i := 0; i < workers; i++ {
		if responses[i] != http.StatusOK {
			t.Fatalf("并发上传 %d 失败 code=%d body=%s", i, responses[i], string(bodies[i]))
		}
		if cloudBagBlobDedup(t, bodies[i]) {
			dedup++
		} else {
			fresh++
		}
	}
	if fresh != 1 || dedup != workers-1 {
		t.Fatalf("同 sha 并发必须恰好 1 新登记 + %d 去重，实际 fresh=%d dedup=%d", workers-1, fresh, dedup)
	}
	var rows int64
	if err := env.db.Model(&store.CloudBagObject{}).Where("sha256 = ?", sha).Count(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("对象行必须唯一，实际 %d", rows)
	}
	var object store.CloudBagObject
	if err := env.db.Where("sha256 = ?", sha).First(&object).Error; err != nil {
		t.Fatal(err)
	}
	if object.OwnerUserId != user.ID {
		t.Fatalf("对象 owner 必须为真实上传者，实际 %d 期望 %d", object.OwnerUserId, user.ID)
	}
	used, reserved := cloudBagHTTPUserUsed(t, env, user.ID)
	if used != int64(len(data)) || reserved != 0 {
		t.Fatalf("同 sha 并发只能计费一次：used=%d reserved=%d 期望 used=%d reserved=0", used, reserved, len(data))
	}
	canonical, err := store.CloudBagObjectPath(env.deps.Config.CloudbagDir, sha)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(canonical); err != nil {
		t.Fatalf("canonical 必须存在: %v", err)
	}
}

// TestCloudBagMariaDBDedupDifferentUsersKeepsOriginalPayer 同内容不同用户：
// 第二个用户去重成功、不计费、不产生新对象行；owner 与计费保持首个上传者。
func TestCloudBagMariaDBDedupDifferentUsersKeepsOriginalPayer(t *testing.T) {
	env := openCloudBagMariaDBHTTPEnv(t)
	owner := cloudBagVerifiedUser(t, env)
	other := cloudBagVerifiedUser(t, env)
	slug := cloudBagCreateRepo(t, env.router, owner.Token, "E2E payer")
	data := cloudBagHTTPPayload(2063, 'b')
	sha := cloudBagSHAOf(data)
	sessionOwner := cloudBagSessionWithData(t, env, owner.Token, slug, "a.ini", data)

	w1 := cloudBagUploadBlob(t, env.router, slug, owner.Token, sessionOwner, "a.ini", data)
	if w1.Code != http.StatusOK || cloudBagBlobDedup(t, w1.Body.Bytes()) {
		t.Fatalf("首个上传应成功且非去重: %s", w1.Body.String())
	}
	var repo store.CloudBagRepository
	if err := env.db.Where("slug = ?", slug).First(&repo).Error; err != nil {
		t.Fatal(err)
	}
	if err := env.db.Create(&store.CloudBagRepoMember{RepoId: repo.Id, UserId: other.ID, Role: store.CloudBagRoleEditor}).Error; err != nil {
		t.Fatal(err)
	}
	sessionOther := cloudBagSessionWithData(t, env, other.Token, slug, "a.ini", data)
	w2 := cloudBagUploadBlob(t, env.router, slug, other.Token, sessionOther, "a.ini", data)
	if w2.Code != http.StatusOK {
		t.Fatalf("第二用户去重上传应成功: %s", w2.Body.String())
	}
	if !cloudBagBlobDedup(t, w2.Body.Bytes()) {
		t.Fatalf("同内容必须去重应答")
	}
	var object store.CloudBagObject
	if err := env.db.Where("sha256 = ?", sha).First(&object).Error; err != nil {
		t.Fatal(err)
	}
	if object.OwnerUserId != owner.ID {
		t.Fatalf("owner 必须保持首个上传者 %d，实际 %d", owner.ID, object.OwnerUserId)
	}
	usedOwner, reservedOwner := cloudBagHTTPUserUsed(t, env, owner.ID)
	if usedOwner != int64(len(data)) || reservedOwner != 0 {
		t.Fatalf("首个上传者应计费一次: used=%d reserved=%d", usedOwner, reservedOwner)
	}
	usedOther, reservedOther := cloudBagHTTPUserUsed(t, env, other.ID)
	if usedOther != 0 || reservedOther != 0 {
		t.Fatalf("去重方不得计费: used=%d reserved=%d", usedOther, reservedOther)
	}
	var global store.CloudBagQuotaAccount
	if err := env.db.Where("scope = ? AND user_id = ?", store.CloudBagQuotaScopeGlobal, 0).First(&global).Error; err != nil {
		t.Fatal(err)
	}
	if global.UsedBytes != int64(len(data)) {
		t.Fatalf("global 不得重复计费: used=%d 期望 %d", global.UsedBytes, len(data))
	}
}

// TestCloudBagMariaDBConcurrentDistinctUploadsNoQuota500 空账户 6 路并发不同 sha 上传
// （E2E D-B）：首建+预留不得因 1020 耗尽重试返回配额 500；实占精确等于各文件大小之和。
func TestCloudBagMariaDBConcurrentDistinctUploadsNoQuota500(t *testing.T) {
	env := openCloudBagMariaDBHTTPEnv(t)
	user := cloudBagVerifiedUser(t, env)
	slug := cloudBagCreateRepo(t, env.router, user.Token, "E2E D-B")
	const workers = 6
	datas := make([][]byte, workers)
	total := int64(0)
	for i := 0; i < workers; i++ {
		datas[i] = cloudBagHTTPPayload(900+i*13, byte('a'+i))
		total += int64(len(datas[i]))
	}
	sessionID := cloudBagSessionWithData(t, env, user.Token, slug, "a.ini", datas[0])

	responses := make([]int, workers)
	bodies := make([][]byte, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			w := cloudBagUploadBlob(t, env.router, slug, user.Token, sessionID, "a.ini", datas[i])
			responses[i] = w.Code
			bodies[i] = w.Body.Bytes()
		}(i)
	}
	close(start)
	wg.Wait()

	for i := 0; i < workers; i++ {
		if responses[i] != http.StatusOK {
			t.Fatalf("并发上传 %d 失败 code=%d body=%s", i, responses[i], string(bodies[i]))
		}
		if bytes.Contains(bodies[i], []byte("配额检查失败")) || bytes.Contains(bodies[i], []byte("云书包空间不足")) {
			t.Fatalf("并发首建+预留不得报配额错误: %s", string(bodies[i]))
		}
		if cloudBagBlobDedup(t, bodies[i]) {
			t.Fatalf("不同内容上传 %d 不应去重", i)
		}
	}
	var rows int64
	if err := env.db.Model(&store.CloudBagObject{}).Count(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if rows != workers {
		t.Fatalf("应有 %d 个对象行，实际 %d", workers, rows)
	}
	used, reserved := cloudBagHTTPUserUsed(t, env, user.ID)
	if used != total || reserved != 0 {
		t.Fatalf("并发上传实占应精确为 %d，实际 used=%d reserved=%d", total, used, reserved)
	}
}
