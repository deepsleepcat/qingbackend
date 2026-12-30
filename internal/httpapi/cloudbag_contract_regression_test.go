package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"gorm.io/gorm"
	"net/http"
	"net/http/httptest"
	"net/url"
	"ohmytx/community/internal/store"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// regressionRepo uses real upload/session/commit routes, not synthetic archive responses.
func regressionRepo(t *testing.T) (*testEnv, cloudBagUser, string) {
	t.Helper()
	env := newTestEnv(t)
	owner := cloudBagVerifiedUser(t, env)
	slug := cloudBagCreateRepo(t, env.router, owner.Token, "regression")
	w := cloudBagPushFiles(t, env.router, owner.Token, slug, 0, "first", "regression-first", map[string][]byte{"mod-info.txt": []byte(cloudBagTestModInfo)})
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatal(w.Body.String())
	}
	return env, owner, slug
}

func regressionShare(t *testing.T, env *testEnv, owner cloudBagUser, slug string, max int) string {
	t.Helper()
	w := cloudBagDo(t, env.router, "POST", "/api/community/cloudbag/repos/"+slug+"/shares", fmt.Sprintf(`{"version_no":1,"max_downloads":%d}`, max), owner.Token)
	var response struct {
		Data struct{ Share struct{ Token string } }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.Data.Share.Token == "" {
		t.Fatal(w.Body.String())
	}
	return response.Data.Share.Token
}

func TestCloudBagRegressionShareExportQuota(t *testing.T) {
	env, owner, slug := regressionRepo(t)
	token := regressionShare(t, env, owner, slug, 1)
	path := "/api/community/cloudbag/repos/" + slug + "/versions/1/export.rwmod?share=" + token
	w := cloudBagDo(t, env.router, "GET", path, "", "")
	if w.Header().Get("Content-Type") != "application/zip" {
		t.Fatal(w.Body.String())
	}
	var share store.CloudBagShareLink
	env.db.First(&share)
	if share.DownloadCount != 1 {
		t.Fatalf("generic export bypassed counter: %d", share.DownloadCount)
	}
	w = cloudBagDo(t, env.router, "GET", "/api/community/cloudbag/shares/"+token+"/download", "", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("exhausted share: %d %s", w.Code, w.Body.String())
	}
}

func TestCloudBagRegressionConcurrentShareDownloads(t *testing.T) {
	env, owner, slug := regressionRepo(t)
	token := regressionShare(t, env, owner, slug, 1)
	var successes atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := httptest.NewRecorder()
			env.router.ServeHTTP(w, httptest.NewRequest("GET", "/api/community/cloudbag/shares/"+token+"/download", nil))
			if w.Header().Get("Content-Type") == "application/zip" {
				successes.Add(1)
			}
		}()
	}
	wg.Wait()
	if successes.Load() != 1 {
		t.Fatalf("one slot delivered %d archives", successes.Load())
	}
}

func TestCloudBagRegressionPinnedMetadata(t *testing.T) {
	env, owner, slug := regressionRepo(t)
	token := regressionShare(t, env, owner, slug, 0)
	path := "/api/community/cloudbag/repos/" + slug + "?share=" + token
	before := cloudBagDo(t, env.router, "GET", path, "", "")
	post := 98765
	env.db.Model(&store.CloudBagRepository{}).Where("slug = ?", slug).Updates(map[string]any{"cover_path": "secret.png", "post_id": post, "updated_at": 2000000000})
	after := cloudBagDo(t, env.router, "GET", path, "", "")
	if strings.Contains(after.Body.String(), "secret.png") || strings.Contains(after.Body.String(), "98765") || strings.Contains(after.Body.String(), "2000000000") {
		t.Fatalf("pinned metadata leak: %s", after.Body.String())
	}
	if before.Header().Get("ETag") != after.Header().Get("ETag") {
		t.Fatal("pinned ETag reveals current mutation")
	}
}

func TestCloudBagRegressionAstralTreeCursor(t *testing.T) {
	env, owner, slug := regressionRepo(t)
	long := strings.Repeat("😀", 196) + ".ini"
	w := cloudBagPushFiles(t, env.router, owner.Token, slug, 1, "astral", "regression-astral", map[string][]byte{"mod-info.txt": []byte(cloudBagTestModInfo), long: []byte("[core]\nname: example\n"), strings.Repeat("😁", 196) + ".ini": []byte("[core]\nname: second\n")})
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatal(w.Body.String())
	}
	w = cloudBagDo(t, env.router, "GET", "/api/community/cloudbag/repos/"+slug+"/versions/2/tree?limit=1&cursor="+url.QueryEscape(base64RawURLEncodeString(long)), "", owner.Token)
	if !strings.Contains(w.Body.String(), `"success":true`) || !strings.Contains(w.Body.String(), "😁") {
		t.Fatal(w.Body.String())
	}
}

func TestCloudBagRegressionReleaseBounds(t *testing.T) {
	env, owner, slug := regressionRepo(t)
	w := cloudBagDo(t, env.router, "POST", "/api/community/cloudbag/repos/"+slug+"/releases", fmt.Sprintf(`{"version_no":1,"notes":%q}`, strings.Repeat("x", 10001)), owner.Token)
	if strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatal("unbounded release notes accepted")
	}
}

func TestCloudBagRegressionManifestBounds(t *testing.T) {
	if _, ok := parseCloudBagManifest("[mod]\ntitle: x\ndescription: " + strings.Repeat("x", 70000)); ok {
		t.Fatal("unbounded manifest field accepted")
	}
}

func TestCloudBagRegressionFullRepoExport(t *testing.T) {
	env, owner, slug := regressionRepo(t)
	var repo store.CloudBagRepository
	env.db.Where("slug = ?", slug).First(&repo)
	_, limit, _, _ := env.server.cloudBagLimits()
	env.db.Model(&store.CloudBagQuotaAccount{}).Where("scope = ? AND user_id = ?", store.CloudBagQuotaScopeRepo, repo.Id).Update("used_bytes", limit)
	w := cloudBagDo(t, env.router, "GET", "/api/community/cloudbag/repos/"+slug+"/versions/1/export.rwmod", "", owner.Token)
	if w.Header().Get("Content-Type") != "application/zip" {
		t.Fatal(w.Body.String())
	}
}

func TestCloudBagRegressionHardDeleteSoftDeleted(t *testing.T) {
	env, owner, slug := regressionRepo(t)
	root := cloudBagRootUser(t, env)
	w := cloudBagDo(t, env.router, "DELETE", "/api/community/cloudbag/repos/"+slug, "", owner.Token)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatal(w.Body.String())
	}
	w = cloudBagDo(t, env.router, "DELETE", "/api/community/cloudbag/repos/"+slug+"?hard=1", "", root.Token)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatal(w.Body.String())
	}
	var count int64
	env.db.Unscoped().Model(&store.CloudBagRepository{}).Where("slug = ?", slug).Count(&count)
	if count != 0 {
		t.Fatal("repository retained")
	}
}

type regressionArchiveWriter struct {
	*httptest.ResponseRecorder
	onSend  func()
	checked bool
}

func (w *regressionArchiveWriter) WriteHeader(status int) {
	if !w.checked && status == 200 {
		w.checked = true
		w.onSend()
	}
	w.ResponseRecorder.WriteHeader(status)
}

func TestCloudBagRegressionShareCountBeforeSend(t *testing.T) {
	env, owner, slug := regressionRepo(t)
	token := regressionShare(t, env, owner, slug, 1)
	w := &regressionArchiveWriter{ResponseRecorder: httptest.NewRecorder(), onSend: func() {
		var share store.CloudBagShareLink
		if err := env.db.First(&share).Error; err != nil || share.DownloadCount != 1 {
			t.Errorf("slot not occupied before response: %d %v", share.DownloadCount, err)
		}
	}}
	env.router.ServeHTTP(w, httptest.NewRequest("GET", "/api/community/cloudbag/shares/"+token+"/download", nil))
	if !w.checked || w.Header().Get("Content-Type") != "application/zip" {
		t.Fatal("archive not delivered")
	}
}

func TestCloudBagRegressionShareConditionalsAndFailures(t *testing.T) {
	env, owner, slug := regressionRepo(t)
	token := regressionShare(t, env, owner, slug, 10)
	path := "/api/community/cloudbag/shares/" + token + "/download"
	first := cloudBagDo(t, env.router, "GET", path, "", "")
	for _, fixture := range []struct {
		header, value string
		code          int
	}{
		{"If-None-Match", first.Header().Get("ETag"), 304},
		{"Range", "bytes=0-9", 416}, {"If-Match", `"missing"`, 412},
	} {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set(fixture.header, fixture.value)
		w := httptest.NewRecorder()
		env.router.ServeHTTP(w, req)
		if w.Code != fixture.code {
			t.Fatalf("%s: %d", fixture.header, w.Code)
		}
		var share store.CloudBagShareLink
		env.db.First(&share)
		if share.DownloadCount != 1 {
			t.Fatalf("%s consumed a slot: %d", fixture.header, share.DownloadCount)
		}
	}
	// Date conditionals cannot produce a late 304 after atomic occupation.
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("If-Modified-Since", time.Now().Add(time.Hour).UTC().Format(http.TimeFormat))
	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, req)
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("date validator: %d", w.Code)
	}
	objectPath, _ := store.CloudBagObjectPath(env.deps.Config.CloudbagDir, cloudBagSHAOf([]byte(cloudBagTestModInfo)))
	if err := os.Remove(objectPath); err != nil {
		t.Fatal(err)
	}
	w = cloudBagDo(t, env.router, "GET", path, "", "")
	if w.Code != 500 {
		t.Fatalf("missing object: %d", w.Code)
	}
	var share store.CloudBagShareLink
	env.db.First(&share)
	if share.DownloadCount != 2 {
		t.Fatalf("failed packing consumed a slot: %d", share.DownloadCount)
	}
}

func TestCloudBagRegressionReleaseBodyAndFieldBounds(t *testing.T) {
	env, owner, slug := regressionRepo(t)
	path := "/api/community/cloudbag/repos/" + slug + "/releases"
	w := cloudBagDo(t, env.router, "POST", path, fmt.Sprintf(`{"version_no":1,"notes":%q}`, strings.Repeat("😀", 10000)), owner.Token)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatal("legal notes rejected:", w.Body.String())
	}
	// Unknown length with a huge ignored JSON field still must be bounded.
	req := httptest.NewRequest("POST", path, strings.NewReader(fmt.Sprintf(`{"version_no":1,"ignored":%q}`, strings.Repeat("x", 128<<10))))
	req.ContentLength = -1
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+owner.Token)
	w = httptest.NewRecorder()
	env.router.ServeHTTP(w, req)
	if strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatal("unbounded JSON body accepted")
	}
}

func TestCloudBagRegressionBoundedManifestCommit(t *testing.T) {
	env, owner, slug := regressionRepo(t)
	info := []byte("[mod]\ntitle: valid\ndescription: " + strings.Repeat("😀", 10000) + "\n")
	var unit strings.Builder
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&unit, "image: %03d%s.png\n", i, strings.Repeat("😀", 190))
	}
	w := cloudBagPushFiles(t, env.router, owner.Token, slug, 1, "bounded", "regression-manifest-bounded", map[string][]byte{"mod-info.txt": info, "unit.ini": []byte(unit.String())})
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatal(w.Body.String())
	}
	var version store.CloudBagVersion
	if err := env.db.Where("version_no = 2").First(&version).Error; err != nil {
		t.Fatal(err)
	}
	manifest := parseCloudBagManifestOrEmpty(version.ManifestJSON)
	if len(version.ManifestJSON) <= 65535 || len(version.ManifestJSON) > 256<<10 || len(manifest.BrokenRefs) != 128 || !manifest.BrokenRefsTruncated {
		t.Fatalf("manifest bounds: bytes=%d refs=%d truncated=%v", len(version.ManifestJSON), len(manifest.BrokenRefs), manifest.BrokenRefsTruncated)
	}
	w = cloudBagPushFiles(t, env.router, owner.Token, slug, 2, "oversized", "regression-manifest-over", map[string][]byte{"mod-info.txt": []byte("[mod]\ntitle: " + strings.Repeat("x", 129) + "\n")})
	if !strings.Contains(w.Body.String(), `"code":"manifest_parse_failed"`) {
		t.Fatal(w.Body.String())
	}
}

func TestCloudBagRegressionShareVersionNullAndNegative(t *testing.T) {
	env, owner, slug := regressionRepo(t)
	for _, no := range []int{0, -1} {
		w := cloudBagDo(t, env.router, "POST", "/api/community/cloudbag/repos/"+slug+"/shares", fmt.Sprintf(`{"version_no":%d}`, no), owner.Token)
		if no == 0 && (!strings.Contains(w.Body.String(), `"versionNo":null`) || !strings.Contains(w.Body.String(), `"success":true`)) {
			t.Fatal(w.Body.String())
		}
		if no < 0 && strings.Contains(w.Body.String(), `"success":true`) {
			t.Fatal("negative version accepted")
		}
	}
}

func TestCloudBagRegressionHardDeleteSharedObjectReferences(t *testing.T) {
	env, owner, slug := regressionRepo(t)
	other := cloudBagCreateRepo(t, env.router, owner.Token, "retained")
	w := cloudBagPushFiles(t, env.router, owner.Token, other, 0, "shared", "shared-other", map[string][]byte{"mod-info.txt": []byte(cloudBagTestModInfo)})
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatal(w.Body.String())
	}
	root := cloudBagRootUser(t, env)
	cloudBagDo(t, env.router, "DELETE", "/api/community/cloudbag/repos/"+slug, "", owner.Token)
	w = cloudBagDo(t, env.router, "DELETE", "/api/community/cloudbag/repos/"+slug+"?hard=1", "", owner.Token)
	if w.Code != 403 {
		t.Fatalf("owner gained hard delete: %d", w.Code)
	}
	w = cloudBagDo(t, env.router, "DELETE", "/api/community/cloudbag/repos/"+slug+"?hard=1", "", root.Token)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatal(w.Body.String())
	}
	var object store.CloudBagObject
	if err := env.db.First(&object).Error; err != nil || object.RefCount != 1 {
		t.Fatalf("shared object references: %d %v", object.RefCount, err)
	}
	w = cloudBagDo(t, env.router, "GET", "/api/community/cloudbag/repos/"+other+"/versions/1/export.rwmod", "", owner.Token)
	if w.Header().Get("Content-Type") != "application/zip" {
		t.Fatal("retained tree broken:", w.Body.String())
	}
}

func TestCloudBagRegressionHardDeleteQuotaReadFailureRollsBack(t *testing.T) {
	for _, mode := range []string{"query_error", "missing_account"} {
		t.Run(mode, func(t *testing.T) {
			env, _, slug := regressionRepo(t)
			root := cloudBagRootUser(t, env)
			var repo store.CloudBagRepository
			env.db.Where("slug = ?", slug).First(&repo)
			if mode == "query_error" {
				if err := env.db.Callback().Query().Before("gorm:query").Register("regression_quota_error", func(tx *gorm.DB) {
					if tx.Statement.Table == "cloudbag_quota_accounts" {
						tx.AddError(errors.New("injected quota read failure"))
					}
				}); err != nil {
					t.Fatal(err)
				}
				defer env.db.Callback().Query().Remove("regression_quota_error")
			} else {
				if err := env.db.Where("scope = ? AND user_id = ?", store.CloudBagQuotaScopeRepo, repo.Id).Delete(&store.CloudBagQuotaAccount{}).Error; err != nil {
					t.Fatal(err)
				}
			}
			w := cloudBagDo(t, env.router, "DELETE", "/api/community/cloudbag/repos/"+slug+"?hard=1", "", root.Token)
			if w.Code != 500 {
				t.Fatalf("quota read failure: %d %s", w.Code, w.Body.String())
			}
			var versions, files, events int64
			env.db.Model(&store.CloudBagVersion{}).Where("repo_id = ?", repo.Id).Count(&versions)
			env.db.Model(&store.CloudBagVersionFile{}).Count(&files)
			env.db.Model(&store.CommunityModerationEvent{}).Where("target_type = ? AND target_id = ?", store.CloudBagModerationTarget, repo.Id).Count(&events)
			var object store.CloudBagObject
			env.db.First(&object)
			if versions != 1 || files != 1 || events != 0 || object.RefCount != 1 {
				t.Fatalf("failed hard delete mutated retained rows: versions=%d files=%d events=%d refs=%d", versions, files, events, object.RefCount)
			}
			if err := env.db.First(&repo, repo.Id).Error; err != nil {
				t.Fatal("repository deleted:", err)
			}
		})
	}
}

func TestCloudBagRegressionHardDeleteEmptyRepo(t *testing.T) {
	env := newTestEnv(t)
	root := cloudBagRootUser(t, env)
	slug := cloudBagCreateRepo(t, env.router, root.Token, "empty")
	w := cloudBagDo(t, env.router, "DELETE", "/api/community/cloudbag/repos/"+slug+"?hard=1", "", root.Token)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatal(w.Body.String())
	}
}

func TestCloudBagRegressionPathKeyReadsAndRefs(t *testing.T) {
	env, owner, slug := regressionRepo(t)
	files := map[string][]byte{"MOD-INFO.TXT": []byte("[mod]\ntitle: alias\nthumbnail: i.png\n"), "İ.PNG": {0x89, 'P', 'N', 'G', 13, 10, 26, 10}, "Unit.ini": []byte("[core]\nimage: i.png\n"), "é.ini": []byte("accent\n")}
	w := cloudBagPushFiles(t, env.router, owner.Token, slug, 1, "alias", "alias-reads", files)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatal(w.Body.String())
	}
	var version store.CloudBagVersion
	env.db.Where("version_no = 2").First(&version)
	if refs := parseCloudBagManifestOrEmpty(version.ManifestJSON).BrokenRefs; len(refs) != 0 {
		t.Fatalf("alias reference incorrectly missing: %v", refs)
	}
	w = cloudBagDo(t, env.router, "GET", "/api/community/cloudbag/repos/"+slug+"/versions/2/file?path="+url.QueryEscape("i.png"), "", owner.Token)
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" {
		t.Fatal(w.Body.String())
	}
	w = cloudBagDo(t, env.router, "GET", "/api/community/cloudbag/repos/"+slug+"/versions/2/file?path=e.ini", "", owner.Token)
	if w.Code != 404 {
		t.Fatal("accent-insensitive alias accepted")
	}
	w = cloudBagDo(t, env.router, "PUT", "/api/community/cloudbag/repos/"+slug, `{"cover_path":"i.png"}`, owner.Token)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatal(w.Body.String())
	}
	var repo store.CloudBagRepository
	env.db.Where("slug = ?", slug).First(&repo)
	if repo.CoverPath != "İ.PNG" {
		t.Fatalf("cover display path lost: %q", repo.CoverPath)
	}
	w = cloudBagDo(t, env.router, "PUT", "/api/community/cloudbag/repos/"+slug, `{"post_id":-1}`, owner.Token)
	if strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatal("negative post id accepted")
	}
}

func TestCloudBagDotPrefixPathContract(t *testing.T) {
	for _, path := range []string{"..name.ini", "..assets/unit.ini"} {
		if _, err := validateCloudBagPath(path); err != nil {
			t.Fatalf("legal dot prefix %q: %v", path, err)
		}
	}
	for _, path := range []string{"../unit.ini", "units/../unit.ini", "/unit.ini", "C:/unit.ini"} {
		if _, err := validateCloudBagPath(path); err == nil {
			t.Fatalf("invalid path accepted: %q", path)
		}
	}
}

func TestCloudBagInviteRequiresVerifiedTarget(t *testing.T) {
	env := newTestEnv(t)
	owner := cloudBagVerifiedUser(t, env)
	slug := cloudBagCreateRepo(t, env.router, owner.Token, "verified members")
	targetID := env.seedUser(newTestUser(), newTestPwd(), 1, 1)
	w := cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/members", fmt.Sprintf(`{"uid":%d,"role":"viewer"}`, targetID), owner.Token)
	if !strings.Contains(w.Body.String(), `"success":false`) || !strings.Contains(w.Body.String(), "尚未完成邮箱验证") {
		t.Fatalf("unverified invitation must fail: %s", w.Body.String())
	}
}
