package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"ohmytx/community/internal/store"
)

// 上传「登记先于发布」与发布失败补偿的确定性回归（配合 store 侧隔离删除协议）。

// cloudBagSessionWithData 为指定路径与内容建会话。
func cloudBagSessionWithData(t *testing.T, env *testEnv, token, slug, path string, data []byte) string {
	t.Helper()
	body := fmt.Sprintf(`{"files":[{"path":%q,"sha256":%q}]}`, path, cloudBagSHAOf(data))
	w := cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/sessions", body, token)
	var envResp cloudBagEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &envResp); err != nil || !envResp.Success {
		t.Fatalf("建会话失败: %s", w.Body.String())
	}
	var session struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(envResp.Data, &session)
	return session.SessionID
}

// cloudBagBlobDedup 解析上传响应的 data.blob.deduplicated。
func cloudBagBlobDedup(t *testing.T, body []byte) bool {
	t.Helper()
	var env cloudBagEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("上传响应解析失败: %s", string(body))
	}
	var data struct {
		Blob struct {
			Deduplicated bool `json:"deduplicated"`
		} `json:"blob"`
	}
	_ = json.Unmarshal(env.Data, &data)
	return data.Blob.Deduplicated
}

// TestUploadCloudBagBlobRegistersBeforePublishingFile 锁定顺序：对象行已提交、文件尚未
// rename 的注入点，行必须已可见、canonical 必须尚未出现。若退化为旧的「先 rename 后登记」，
// 注入点会看到文件已发布 → 失败。
func TestUploadCloudBagBlobRegistersBeforePublishingFile(t *testing.T) {
	env := newTestEnv(t)
	user := cloudBagVerifiedUser(t, env)
	slug := cloudBagCreateRepo(t, env.router, user.Token, "GC 发布顺序")
	data := []byte("payload")
	sessionID := cloudBagSessionWithData(t, env, user.Token, slug, "a.ini", data)
	canonical, err := store.CloudBagObjectPath(env.deps.Config.CloudbagDir, cloudBagSHAOf(data))
	if err != nil {
		t.Fatal(err)
	}

	var rowVisible, filePublished bool
	cloudBagUploadPublishHook = func(sha string) {
		var count int64
		if err := env.db.Model(&store.CloudBagObject{}).Where("sha256 = ?", sha).Count(&count).Error; err == nil && count == 1 {
			rowVisible = true
		}
		if _, statErr := os.Stat(canonical); statErr == nil {
			filePublished = true
		}
	}
	defer func() { cloudBagUploadPublishHook = nil }()

	w := cloudBagUploadBlob(t, env.router, slug, user.Token, sessionID, "a.ini", data)
	if w.Code != http.StatusOK {
		t.Fatalf("上传失败: %s", w.Body.String())
	}
	if cloudBagBlobDedup(t, w.Body.Bytes()) {
		t.Fatalf("首次上传不应为 deduplicated")
	}
	if !rowVisible {
		t.Fatalf("发布前对象行必须已提交可见（登记先于发布）")
	}
	if filePublished {
		t.Fatalf("对象行提交时 canonical 尚未发布（顺序已退化为先 rename 后登记）")
	}
	if _, err := os.Stat(canonical); err != nil {
		t.Fatalf("上传成功后 canonical 文件必须存在: %v", err)
	}
}

// TestUploadCloudBagBlobDeduplicatesWithoutDoubleCharge 重复上传同内容应去重且不重复计费。
func TestUploadCloudBagBlobDeduplicatesWithoutDoubleCharge(t *testing.T) {
	env := newTestEnv(t)
	user := cloudBagVerifiedUser(t, env)
	slug := cloudBagCreateRepo(t, env.router, user.Token, "GC 去重")
	data := []byte("payload")
	sessionID := cloudBagSessionWithData(t, env, user.Token, slug, "a.ini", data)

	w1 := cloudBagUploadBlob(t, env.router, slug, user.Token, sessionID, "a.ini", data)
	if w1.Code != http.StatusOK || cloudBagBlobDedup(t, w1.Body.Bytes()) {
		t.Fatalf("首次上传应成功且非去重: %s", w1.Body.String())
	}
	w2 := cloudBagUploadBlob(t, env.router, slug, user.Token, sessionID, "a.ini", data)
	if w2.Code != http.StatusOK || !cloudBagBlobDedup(t, w2.Body.Bytes()) {
		t.Fatalf("重复上传应去重: %s", w2.Body.String())
	}
	var account store.CloudBagQuotaAccount
	if err := env.db.Where("scope = ? AND user_id = ?", store.CloudBagQuotaScopeUser, user.ID).First(&account).Error; err != nil {
		t.Fatalf("读取用户配额账户失败: %v", err)
	}
	if account.UsedBytes != int64(len(data)) {
		t.Fatalf("重复上传不得重复计费：used=%d 期望 %d", account.UsedBytes, len(data))
	}
	canonical, _ := store.CloudBagObjectPath(env.deps.Config.CloudbagDir, cloudBagSHAOf(data))
	if _, err := os.Stat(canonical); err != nil {
		t.Fatalf("去重后 canonical 文件必须存在: %v", err)
	}
}

// TestCloudBagCompensateRegisteredBlobGatesRefund 发布失败补偿的红线：
//   - 未被版本清单引用 → 删本请求新建的行 + 退实占；
//   - 已被清单引用（ref_count 即使为 0）→ 保留行、绝不退额（退额与删行同 RowsAffected 门控）；
//   - 行不存在 → 不动账目、不 panic。
func TestCloudBagCompensateRegisteredBlobGatesRefund(t *testing.T) {
	env := newTestEnv(t)
	shaA := strings.Repeat("a", 64)
	shaB := strings.Repeat("b", 64)
	objA := store.CloudBagObject{SHA256: shaA, Size: 30, ContentType: "text/plain", OwnerUserId: 7}
	objB := store.CloudBagObject{SHA256: shaB, Size: 30, ContentType: "text/plain", OwnerUserId: 7}
	if err := env.db.Create(&objA).Error; err != nil {
		t.Fatal(err)
	}
	if err := env.db.Create(&objB).Error; err != nil {
		t.Fatal(err)
	}
	version := store.CloudBagVersion{RepoId: 1, VersionNo: 1, ManifestHash: "x", ManifestJSON: "{}", Message: "m", FileCount: 1, TotalSize: 30, CreatedByUserId: 7}
	if err := env.db.Create(&version).Error; err != nil {
		t.Fatal(err)
	}
	if err := env.db.Create(&store.CloudBagVersionFile{VersionId: version.Id, Path: "b.ini", ObjectId: objB.Id, Size: 30, SHA256: shaB}).Error; err != nil {
		t.Fatal(err)
	}
	for _, account := range []store.CloudBagQuotaAccount{
		{Scope: store.CloudBagQuotaScopeGlobal, UserId: 0, UsedBytes: 100},
		{Scope: store.CloudBagQuotaScopeUser, UserId: 7, UsedBytes: 100},
	} {
		if err := env.db.Create(&account).Error; err != nil {
			t.Fatal(err)
		}
	}
	used := func(scope string, id int) int64 {
		var account store.CloudBagQuotaAccount
		if err := env.db.Where("scope = ? AND user_id = ?", scope, id).First(&account).Error; err != nil {
			t.Fatalf("读账户失败: %v", err)
		}
		return account.UsedBytes
	}

	// A 未被引用：删行 + 退实占 30。
	env.server.cloudBagCompensateRegisteredBlob(objA.Id, 7, 30)
	var countA int64
	if err := env.db.Model(&store.CloudBagObject{}).Where("id = ?", objA.Id).Count(&countA).Error; err != nil {
		t.Fatal(err)
	}
	if countA != 0 {
		t.Fatalf("未引用对象行应删除，实际 %d", countA)
	}
	if got := used(store.CloudBagQuotaScopeGlobal, 0); got != 70 {
		t.Fatalf("未引用对象应退全局实占到 70，实际 %d", got)
	}
	if got := used(store.CloudBagQuotaScopeUser, 7); got != 70 {
		t.Fatalf("未引用对象应退用户实占到 70，实际 %d", got)
	}

	// B 被清单引用：保留行、绝不退额。
	env.server.cloudBagCompensateRegisteredBlob(objB.Id, 7, 30)
	var countB int64
	if err := env.db.Model(&store.CloudBagObject{}).Where("id = ?", objB.Id).Count(&countB).Error; err != nil {
		t.Fatal(err)
	}
	if countB != 1 {
		t.Fatalf("被引用对象行必须保留，实际 %d", countB)
	}
	if got := used(store.CloudBagQuotaScopeGlobal, 0); got != 70 {
		t.Fatalf("被引用对象不得退额，全局实占应保持 70，实际 %d", got)
	}
	if got := used(store.CloudBagQuotaScopeUser, 7); got != 70 {
		t.Fatalf("被引用对象不得退额，用户实占应保持 70，实际 %d", got)
	}

	// 行不存在：不动账目。
	env.server.cloudBagCompensateRegisteredBlob(999999, 7, 30)
	if got := used(store.CloudBagQuotaScopeGlobal, 0); got != 70 {
		t.Fatalf("行不存在时不得退额，实际 %d", got)
	}
}

// TestCloudBagCompensateRegisteredBlobKeepsClaimedBlob 加注协议红线：dedup 复用方已用
// store.ClaimCloudBagObject 加注（touch_seq≥1）后，原登记者的发布失败补偿必须保留行与
// 计费——复用方已依赖该行发布文件并应答成功，删行会造成「应答成功但行已亡」。
// 本判定与 canonical 是否存在无关（不再用 Lstat 守卫缩窗）。
// 红：去掉补偿 DELETE 的 touch_seq=0 门控 → 行被删、计费被退 → FAIL。
func TestCloudBagCompensateRegisteredBlobKeepsClaimedBlob(t *testing.T) {
	env := newTestEnv(t)
	sha := strings.Repeat("c", 64)
	obj := store.CloudBagObject{SHA256: sha, Size: 30, ContentType: "text/plain", OwnerUserId: 7}
	if err := env.db.Create(&obj).Error; err != nil {
		t.Fatal(err)
	}
	for _, account := range []store.CloudBagQuotaAccount{
		{Scope: store.CloudBagQuotaScopeGlobal, UserId: 0, UsedBytes: 100},
		{Scope: store.CloudBagQuotaScopeUser, UserId: 7, UsedBytes: 100},
	} {
		if err := env.db.Create(&account).Error; err != nil {
			t.Fatal(err)
		}
	}
	claimed, err := store.ClaimCloudBagObject(env.db, obj.Id, sha)
	if err != nil || !claimed {
		t.Fatalf("加注应成功：claimed=%v err=%v", claimed, err)
	}

	env.server.cloudBagCompensateRegisteredBlob(obj.Id, 7, 30)

	var stored store.CloudBagObject
	if err := env.db.Where("id = ?", obj.Id).First(&stored).Error; err != nil {
		t.Fatalf("已加注对象行必须保留: %v", err)
	}
	if stored.TouchSeq != 1 || stored.TouchedAt <= 0 {
		t.Fatalf("加注标记应持久化：seq=%d touched=%d", stored.TouchSeq, stored.TouchedAt)
	}
	for _, scope := range []string{store.CloudBagQuotaScopeGlobal, store.CloudBagQuotaScopeUser} {
		subject := 0
		if scope == store.CloudBagQuotaScopeUser {
			subject = 7
		}
		var account store.CloudBagQuotaAccount
		if err := env.db.Where("scope = ? AND user_id = ?", scope, subject).First(&account).Error; err != nil {
			t.Fatalf("读账户失败: %v", err)
		}
		if account.UsedBytes != 100 {
			t.Fatalf("保留已加注行时不得退额：scope=%s used=%d", scope, account.UsedBytes)
		}
	}
}

// TestUploadCloudBagBlobReRegistersWhenCompensationDeletesDedupRow 确定性重放
// GC-CLOSURE §6 P-4 的原始残余时序：
//  1. A 已登记同 sha 的行（touch_seq=0）、已计费，rename 发布失败待补偿；
//  2. B 的去重预检已读到 A 的行（probe 注入点），但尚未原子加注；
//  3. A 的补偿在此时完成删行 + 退额；
//  4. B 继续。
//
// 协议要求 B 的加注失败后回到登记路径重建行并发布，绝不能应答「deduplicated:true」
// 而对象行已亡（旧实现红：响应去重成功、行数 0、计费 0）。
func TestUploadCloudBagBlobReRegistersWhenCompensationDeletesDedupRow(t *testing.T) {
	env := newTestEnv(t)
	user := cloudBagVerifiedUser(t, env)
	slug := cloudBagCreateRepo(t, env.router, user.Token, "GC P4 时序")
	data := []byte("payload-p4-race")
	sha := cloudBagSHAOf(data)
	size := int64(len(data))
	obj := store.CloudBagObject{SHA256: sha, Size: size, ContentType: "text/plain", OwnerUserId: user.ID}
	if err := env.db.Create(&obj).Error; err != nil {
		t.Fatal(err)
	}
	for _, account := range []store.CloudBagQuotaAccount{
		{Scope: store.CloudBagQuotaScopeGlobal, UserId: 0, UsedBytes: size},
		{Scope: store.CloudBagQuotaScopeUser, UserId: user.ID, UsedBytes: size},
	} {
		if err := env.db.Create(&account).Error; err != nil {
			t.Fatal(err)
		}
	}
	sessionID := cloudBagSessionWithData(t, env, user.Token, slug, "a.ini", data)
	probes := 0
	cloudBagUploadProbeHook = func(probeSHA string, rowSeen bool) {
		if probeSHA != sha || !rowSeen || probes > 0 {
			return
		}
		probes++
		// A 的补偿在 B「已读到行、尚未加注」之间完成：删行 + 退实占。
		env.server.cloudBagCompensateRegisteredBlob(obj.Id, user.ID, size)
	}
	defer func() { cloudBagUploadProbeHook = nil }()

	w := cloudBagUploadBlob(t, env.router, slug, user.Token, sessionID, "a.ini", data)
	if w.Code != http.StatusOK {
		t.Fatalf("上传失败: %s", w.Body.String())
	}
	if cloudBagBlobDedup(t, w.Body.Bytes()) {
		t.Fatalf("行已被补偿删除后必须重新登记，不得应答去重成功")
	}
	var rows int64
	if err := env.db.Model(&store.CloudBagObject{}).Where("sha256 = ?", sha).Count(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("必须由本次请求重建对象行，实际 %d", rows)
	}
	canonical, err := store.CloudBagObjectPath(env.deps.Config.CloudbagDir, sha)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(canonical); err != nil {
		t.Fatalf("重建登记后 canonical 必须存在: %v", err)
	}
	var account store.CloudBagQuotaAccount
	if err := env.db.Where("scope = ? AND user_id = ?", store.CloudBagQuotaScopeUser, user.ID).First(&account).Error; err != nil {
		t.Fatalf("读账户失败: %v", err)
	}
	if account.UsedBytes != size || account.ReservedBytes != 0 {
		t.Fatalf("计费必须恰好一次：used=%d reserved=%d 期望 used=%d reserved=0（A 已退、B 重登）", account.UsedBytes, account.ReservedBytes, size)
	}
}

// TestUploadCloudBagBlobRetriesDedupClaimAfterInsertConflict find 未见行之后、INSERT 之前
// 另一实例提交同 sha 行（登记冲突）时，必须回到 find+加注路径后方可应答去重成功；
// 本次预留全额清退，不得重复计费。
func TestUploadCloudBagBlobRetriesDedupClaimAfterInsertConflict(t *testing.T) {
	env := newTestEnv(t)
	user := cloudBagVerifiedUser(t, env)
	slug := cloudBagCreateRepo(t, env.router, user.Token, "GC 冲突重试")
	data := []byte("payload-insert-race")
	sha := cloudBagSHAOf(data)
	sessionID := cloudBagSessionWithData(t, env, user.Token, slug, "a.ini", data)
	raced := false
	cloudBagUploadProbeHook = func(probeSHA string, rowSeen bool) {
		if probeSHA != sha || rowSeen || raced {
			return
		}
		raced = true
		// 另一上传实例在本次 find 之后、INSERT 之前提交同 sha 行（归属于他人）。
		if err := env.db.Create(&store.CloudBagObject{SHA256: sha, Size: int64(len(data)), ContentType: "text/plain", OwnerUserId: 999}).Error; err != nil {
			t.Fatalf("注入竞争登记失败: %v", err)
		}
	}
	defer func() { cloudBagUploadProbeHook = nil }()

	w := cloudBagUploadBlob(t, env.router, slug, user.Token, sessionID, "a.ini", data)
	if w.Code != http.StatusOK {
		t.Fatalf("上传失败: %s", w.Body.String())
	}
	if !cloudBagBlobDedup(t, w.Body.Bytes()) {
		t.Fatalf("登记冲突后应回到加注路径并按去重应答")
	}
	var rows int64
	if err := env.db.Model(&store.CloudBagObject{}).Where("sha256 = ?", sha).Count(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("竞争行应保留且唯一，实际 %d", rows)
	}
	canonical, err := store.CloudBagObjectPath(env.deps.Config.CloudbagDir, sha)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(canonical); err != nil {
		t.Fatalf("去重自愈后 canonical 必须存在: %v", err)
	}
	var account store.CloudBagQuotaAccount
	if err := env.db.Where("scope = ? AND user_id = ?", store.CloudBagQuotaScopeUser, user.ID).First(&account).Error; err != nil {
		t.Fatalf("读账户失败: %v", err)
	}
	if account.UsedBytes != 0 || account.ReservedBytes != 0 {
		t.Fatalf("登记冲突不得计费：used=%d reserved=%d", account.UsedBytes, account.ReservedBytes)
	}
}

// TestCloudBagCommitVersionRollsBackWhenObjectVanishes review 覆盖项：对象 attach 之后、
// 提交事务内 ref_count 自增之前对象行被并发补偿/GC 删除（UPDATE 影响 0 行）——
// 整笔版本事务必须回滚：无版本、无清单、无 sync op、head 与计数保持不变。
func TestCloudBagCommitVersionRollsBackWhenObjectVanishes(t *testing.T) {
	env := newTestEnv(t)
	user := cloudBagVerifiedUser(t, env)
	repo := store.CloudBagRepository{Slug: "vanish-repo", OwnerUserId: user.ID, Title: "vanish"}
	if err := env.db.Create(&repo).Error; err != nil {
		t.Fatal(err)
	}
	data := []byte("payload-vanish")
	sha := cloudBagSHAOf(data)
	object := store.CloudBagObject{SHA256: sha, Size: int64(len(data)), ContentType: "text/plain", OwnerUserId: user.ID}
	if err := env.db.Create(&object).Error; err != nil {
		t.Fatal(err)
	}
	files := []cloudBagFileRef{{
		Path: "a.ini", SHA256: sha, Size: int64(len(data)), ObjectId: object.Id, Extension: ".ini",
	}}
	// 模拟 attach 已读到对象、提交事务之前对象行被删除。
	if err := env.db.Delete(&store.CloudBagObject{}, object.Id).Error; err != nil {
		t.Fatal(err)
	}
	conflict, replayed, _, err := env.server.cloudBagCommitVersion(
		&repo, user.ID, 0, files, "vanish", &cloudBagManifest{Title: "t", BrokenRefs: []string{}}, "manifest-hash", int64(len(data)), store.CloudBagSyncOpPush, "op-vanish", 0)
	if err == nil {
		t.Fatalf("对象行消失时提交必须失败")
	}
	if conflict || replayed {
		t.Fatalf("对象缺失不得按冲突/幂等重放处理: conflict=%v replayed=%v", conflict, replayed)
	}
	var versionCount, fileCount, opCount int64
	if err := env.db.Model(&store.CloudBagVersion{}).Where("repo_id = ?", repo.Id).Count(&versionCount).Error; err != nil {
		t.Fatal(err)
	}
	if err := env.db.Model(&store.CloudBagVersionFile{}).Count(&fileCount).Error; err != nil {
		t.Fatal(err)
	}
	if err := env.db.Model(&store.CloudBagSyncOp{}).Where("repo_id = ?", repo.Id).Count(&opCount).Error; err != nil {
		t.Fatal(err)
	}
	if versionCount != 0 || fileCount != 0 || opCount != 0 {
		t.Fatalf("提交失败必须整笔回滚：version=%d file=%d syncOp=%d", versionCount, fileCount, opCount)
	}
	var reloaded store.CloudBagRepository
	if err := env.db.First(&reloaded, repo.Id).Error; err != nil {
		t.Fatal(err)
	}
	if reloaded.HeadVersionNo != 0 || reloaded.VersionCount != 0 || reloaded.FileCount != 0 {
		t.Fatalf("失败提交不得推进 head/计数: %+v", reloaded)
	}
}

func TestCloudBagConcurrentVersionCommitReplaysOnce(t *testing.T) {
	for _, backend := range []struct {
		name string
		open func(*testing.T) *testEnv
	}{
		{"SQLite", newTestEnv},
		{"MariaDB", openCloudBagMariaDBHTTPEnv},
	} {
		t.Run(backend.name, func(t *testing.T) {
			testCloudBagConcurrentVersionCommitReplaysOnce(t, backend.open(t))
		})
	}
}

func testCloudBagConcurrentVersionCommitReplaysOnce(t *testing.T, env *testEnv) {
	t.Helper()
	user := cloudBagVerifiedUser(t, env)
	slug := cloudBagCreateRepo(t, env.router, user.Token, "Concurrent version commit")
	modInfo := []byte(cloudBagTestModInfo)
	_, files := cloudBagPrepareVersion(t, env.router, user.Token, slug, map[string][]byte{"mod-info.txt": modInfo})
	const clientOpID = "concurrent-push"
	body := fmt.Sprintf(`{"base_version_no":0,"message":"initial push","client_op_id":%q,"files":%s}`, clientOpID, files)
	path := "/api/community/cloudbag/repos/" + slug + "/versions"

	// Hold both requests after their idempotency lookup misses, so neither can pass as a sequential replay.
	var responses [2]*httptest.ResponseRecorder
	misses := make(chan struct{}, len(responses))
	commit := make(chan struct{})
	queries := env.db.Callback().Query()
	const barrier = "test:version_sync_op_miss"
	if err := queries.After("gorm:after_query").Register(barrier, func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*store.CloudBagSyncOp); ok && errors.Is(tx.Error, gorm.ErrRecordNotFound) {
			select {
			case misses <- struct{}{}:
				<-commit
			case <-commit:
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := queries.Remove(barrier); err != nil {
			t.Error(err)
		}
	}()

	var wg sync.WaitGroup
	for i := range responses {
		wg.Go(func() {
			// Use the real limiter; two requests fit without resetting shared test state.
			responses[i] = doJSON(t, env.router, http.MethodPost, path, body, user.Token)
		})
	}
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for i := range responses {
		select {
		case <-misses:
		case <-timer.C:
			close(commit)
			wg.Wait()
			t.Fatalf("only %d of %d pushes reached the idempotency-miss barrier", i, len(responses))
		}
	}
	close(commit)
	wg.Wait()

	replays := 0
	for i, w := range responses {
		var resp struct {
			Success bool `json:"success"`
			Data    struct {
				Sync struct {
					ClientOpID      string `json:"clientOpId"`
					Status          string `json:"status"`
					ResultVersionNo int    `json:"resultVersionNo"`
					Replay          *bool  `json:"replay"`
				} `json:"sync"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || w.Code != http.StatusOK || !resp.Success {
			t.Fatalf("push %d: status=%d body=%s decode err=%v", i, w.Code, w.Body.String(), err)
		}
		result := resp.Data.Sync
		if result.ClientOpID != clientOpID || result.Status != store.CloudBagSyncOpApplied || result.ResultVersionNo != 1 || result.Replay == nil {
			t.Fatalf("push %d: expected the applied result for version 1 with a replay flag: %s", i, w.Body.String())
		}
		if *result.Replay {
			replays++
		}
	}
	if replays != 1 {
		t.Errorf("expected one fresh result and one replay, got %d replays", replays)
	}

	size := int64(len(modInfo))
	var repo store.CloudBagRepository
	if err := env.db.Where("slug = ?", slug).Take(&repo).Error; err != nil {
		t.Fatal(err)
	}
	if repo.HeadVersionNo != 1 || repo.VersionCount != 1 || repo.FileCount != 1 || repo.TotalSize != size {
		t.Errorf("duplicate push changed the repository head or counters: %+v", repo)
	}
	var versions []store.CloudBagVersion
	if err := env.db.Where("repo_id = ?", repo.Id).Find(&versions).Error; err != nil {
		t.Fatal(err)
	}
	if len(versions) != 1 || versions[0].VersionNo != 1 {
		t.Fatalf("expected one stored version numbered 1, got %+v", versions)
	}
	var entries []store.CloudBagVersionFile
	if err := env.db.Find(&entries).Error; err != nil {
		t.Fatal(err)
	}
	sha := cloudBagSHAOf(modInfo)
	var object store.CloudBagObject
	if err := env.db.Where("sha256 = ?", sha).Take(&object).Error; err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].VersionId != versions[0].Id || entries[0].Path != "mod-info.txt" || entries[0].ObjectId != object.Id {
		t.Errorf("expected a single manifest entry for version 1 and object %d, got %+v", object.Id, entries)
	}
	if object.RefCount != 1 {
		t.Errorf("object reference count = %d, want 1", object.RefCount)
	}
	var ops []store.CloudBagSyncOp
	if err := env.db.Where("repo_id = ?", repo.Id).Find(&ops).Error; err != nil {
		t.Fatal(err)
	}
	if len(ops) != 1 || ops[0].UserId != user.ID || ops[0].ClientOpId != clientOpID || ops[0].Status != store.CloudBagSyncOpApplied ||
		ops[0].ResultVersionNo == nil || *ops[0].ResultVersionNo != 1 {
		t.Errorf("expected one applied sync operation and no conflict record, got %+v", ops)
	}
	var quota store.CloudBagQuotaAccount
	if err := env.db.Where("scope = ? AND user_id = ?", store.CloudBagQuotaScopeRepo, repo.Id).Take(&quota).Error; err != nil {
		t.Fatal(err)
	}
	if quota.UsedBytes != size || quota.ReservedBytes != 0 {
		t.Errorf("repository quota used=%d reserved=%d, want used=%d reserved=0", quota.UsedBytes, quota.ReservedBytes, size)
	}
	var ledger []store.CloudBagQuotaLedger
	if err := env.db.Where("scope = ? AND repo_id = ?", store.CloudBagQuotaScopeRepo, repo.Id).Find(&ledger).Error; err != nil {
		t.Fatal(err)
	}
	if len(ledger) != 1 || ledger[0].Reason != store.CloudBagLedgerCommit || ledger[0].DeltaBytes != size {
		t.Errorf("expected one repository quota commit for %d bytes, got %+v", size, ledger)
	}
}
