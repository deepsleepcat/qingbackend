package httpapi

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
)

// 云书包 HTTP 契约测试（docs/CLOUD-BAG-API-DATA-CONTRACT.md §3/§8）：
// 全链路、IDOR/角色、路径与扩展名、MIME 欺骗、幂等/冲突、配额、导出打包、
// 分享生命周期、审核权限。每用例独享临时 SQLite 与路由实例。

const cloudBagTestModInfo = "[mod]\ntitle: 测试模组\ndescription: 云书包测试\nminVersion: 1.15p9\n"

// cloudBagEnvelope 通用信封（code 为 data 平级字段）。
type cloudBagEnvelope struct {
	Success bool            `json:"success"`
	Message string          `json:"message"`
	Code    string          `json:"code"`
	Data    json.RawMessage `json:"data"`
}

// cloudBagUser 是一次「注册+邮箱验证」的产物。
type cloudBagUser struct {
	ID       int
	Token    string
	Username string
}

// cloudBagVerifiedUser 用现成网关账号登录，并设置测试邮箱验证记录。
func cloudBagVerifiedUser(t *testing.T, env *testEnv) cloudBagUser {
	t.Helper()
	pwd := newTestPwd()
	username := newTestUser()
	resp := env.loginNewAccount(t, username, pwd)
	emailHash := fmt.Sprintf("%x", sha256.Sum256([]byte(username+"@test.local")))
	row := store.CommunityAccountEmail{UserId: resp.Data.User.Id, Email: username + "@test.local", EmailHash: emailHash, VerifiedAt: time.Now().Unix()}
	if err := env.db.Create(&row).Error; err != nil {
		t.Fatalf("写入邮箱验证夹具失败: %v", err)
	}
	return cloudBagUser{ID: resp.Data.User.Id, Token: resp.Data.Token, Username: username}
}

// testRateLimitReset 由 newTestEnv 安装（见 main_test.go）：cloudbag 用例不验证
// 限流本身（限流语义在各自专门用例里），每个请求前清桶，避免单个用例内几十次
// 写请求被 10 次/60s 的上传桶误伤。
var testRateLimitReset func()

func cloudBagDo(t *testing.T, r http.Handler, method, path, body, token string) *httptest.ResponseRecorder {
	t.Helper()
	if testRateLimitReset != nil {
		testRateLimitReset()
	}
	return doJSON(t, r, method, path, body, token)
}

// cloudBagUploadBlob 以 multipart 上传 blob（file + sha256 + session_id 表单）。
func cloudBagUploadBlob(t *testing.T, r http.Handler, slug, token, sessionID, filename string, data []byte) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatalf("write form file: %v", err)
	}
	if err := mw.WriteField("sha256", cloudBagSHAOf(data)); err != nil {
		t.Fatal(err)
	}
	if err := mw.WriteField("session_id", sessionID); err != nil {
		t.Fatal(err)
	}
	mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/blobs", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func cloudBagSHAOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// cloudBagCreateRepo 建仓并返回 slug。
func cloudBagCreateRepo(t *testing.T, r http.Handler, token, title string) string {
	t.Helper()
	w := cloudBagDo(t, r, http.MethodPost, "/api/community/cloudbag/repos", fmt.Sprintf(`{"title":%q,"description":"测试仓库"}`, title), token)
	var env cloudBagEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil || !env.Success {
		t.Fatalf("建仓失败: %s", w.Body.String())
	}
	var data struct {
		Repo struct {
			Slug string `json:"slug"`
		} `json:"repo"`
	}
	_ = json.Unmarshal(env.Data, &data)
	return data.Repo.Slug
}

// cloudBagPrepareVersion 建会话 + 传 blob，返回可直接提交的文件清单。
func cloudBagPrepareVersion(t *testing.T, r http.Handler, token, slug string, files map[string][]byte) (sessionID string, fileList string) {
	t.Helper()
	entries := make([]string, 0, len(files))
	list := make([]string, 0, len(files))
	for path, data := range files {
		entries = append(entries, fmt.Sprintf(`{"path":%q,"sha256":%q}`, path, cloudBagSHAOf(data)))
		list = append(list, path)
	}
	sessionBody := fmt.Sprintf(`{"files":[%s]}`, strings.Join(entries, ","))
	w := cloudBagDo(t, r, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/sessions", sessionBody, token)
	var env cloudBagEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil || !env.Success {
		t.Fatalf("建会话失败: %s", w.Body.String())
	}
	var session struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(env.Data, &session)
	for path, data := range files {
		w := cloudBagUploadBlob(t, r, slug, token, session.SessionID, path, data)
		var env cloudBagEnvelope
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil || !env.Success {
			t.Fatalf("上传 blob %s 失败: %s", path, w.Body.String())
		}
	}
	return session.SessionID, "[" + strings.Join(entries, ",") + "]"
}

// cloudBagPush 提交版本，返回响应记录器。
func cloudBagPush(t *testing.T, r http.Handler, token, slug, baseVersionNo, message, clientOpID, filesJSON string) *httptest.ResponseRecorder {
	t.Helper()
	// 请求体键名与契约 §3.2 逐字一致（snake_case）——这条测试同时充当前后端字段名对齐的契约测试。
	body := fmt.Sprintf(`{"base_version_no":%s,"message":%q,"client_op_id":%q,"files":%s}`, baseVersionNo, message, clientOpID, filesJSON)
	return cloudBagDo(t, r, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/versions", body, token)
}

// cloudBagPushFiles 建会话、传 blob、提交一步到位。
func cloudBagPushFiles(t *testing.T, r http.Handler, token, slug string, base int, message, clientOpID string, files map[string][]byte) *httptest.ResponseRecorder {
	_, list := cloudBagPrepareVersion(t, r, token, slug, files)
	return cloudBagPush(t, r, token, slug, strconv.Itoa(base), message, clientOpID, list)
}

// TestCloudBagRequestJSONFieldContract 契约红线测试：写端点请求体的 JSON 键名
// 必须与 docs/CLOUD-BAG-API-DATA-CONTRACT.md §3.2（snake_case）逐字一致，
// 桌面 cloudBagApi.ts 与网页 cloudBagApi.js 均按此发送。键名漂移即此测试失败。
func TestCloudBagRequestJSONFieldContract(t *testing.T) {
	var versionReq cloudBagVersionRequest
	if err := json.Unmarshal([]byte(`{"base_version_no":3,"message":"m","client_op_id":"op-1","files":[],"restore_from":2}`), &versionReq); err != nil {
		t.Fatalf("version 请求体绑定失败: %v", err)
	}
	if versionReq.BaseVersionNo != 3 || versionReq.ClientOpId != "op-1" || versionReq.RestoreFrom != 2 {
		t.Fatalf("version 请求键名与契约不一致: %+v", versionReq)
	}
	var releaseReq cloudBagReleaseRequest
	if err := json.Unmarshal([]byte(`{"version_no":2,"name":"n","notes":"r"}`), &releaseReq); err != nil {
		t.Fatalf("release 请求体绑定失败: %v", err)
	}
	if releaseReq.VersionNo != 2 {
		t.Fatalf("release 请求键名与契约不一致: %+v", releaseReq)
	}
	var shareReq cloudBagShareRequest
	if err := json.Unmarshal([]byte(`{"version_no":1,"expires_in_days":14,"max_downloads":5}`), &shareReq); err != nil {
		t.Fatalf("share 请求体绑定失败: %v", err)
	}
	if shareReq.VersionNo != 1 || shareReq.ExpiresInDays != 14 || shareReq.MaxDownloads != 5 {
		t.Fatalf("share 请求键名与契约不一致: %+v", shareReq)
	}
	var repoReq cloudBagRepoRequest
	if err := json.Unmarshal([]byte(`{"title":"t","slug":"s","cover_path":"a.png","post_id":7}`), &repoReq); err != nil {
		t.Fatalf("repo 请求体绑定失败: %v", err)
	}
	if repoReq.Slug != "s" || repoReq.CoverPath == nil || *repoReq.CoverPath != "a.png" || repoReq.PostId == nil || *repoReq.PostId != 7 {
		t.Fatalf("repo 请求键名与契约不一致: %+v", repoReq)
	}
}

// TestCloudBagHappyPath 全链路：建仓 → 会话 → blob → 推版本 → 树/diff/预览 →
// 导出 → 发布 → 分享 → 回滚 → 冲突 → 幂等重放。
func TestCloudBagHappyPath(t *testing.T) {
	env := newTestEnv(t)
	owner := cloudBagVerifiedUser(t, env)
	ownerToken := owner.Token
	slug := cloudBagCreateRepo(t, env.router, ownerToken, "我的模组")

	modInfo := []byte(cloudBagTestModInfo)
	notes := []byte("hello 云书包")
	sessionID, files := cloudBagPrepareVersion(t, env.router, ownerToken, slug, map[string][]byte{
		"mod-info.txt": modInfo,
		"notes.txt":    notes,
	})
	if sessionID == "" {
		t.Fatal("会话令牌为空")
	}

	// 推首个版本。
	w := cloudBagPush(t, env.router, ownerToken, slug, "0", "初始导入", "op-1", files)
	var env1 cloudBagEnvelope
	_ = json.Unmarshal(w.Body.Bytes(), &env1)
	if !env1.Success {
		t.Fatalf("推版本失败: %s", w.Body.String())
	}
	var sync1 struct {
		Sync struct {
			ResultVersionNo int  `json:"resultVersionNo"`
			Replay          bool `json:"replay"`
		} `json:"sync"`
	}
	_ = json.Unmarshal(env1.Data, &sync1)
	if sync1.Sync.ResultVersionNo != 1 {
		t.Fatalf("首个版本号应为 1: %s", w.Body.String())
	}
	// 首次推送是真落库，replay 必须为 false（契约 §7.1：replay=幂等重放，不是首次执行）。
	// 旧实现无条件硬编码 replay:true，把每次首推都谎报为重放。
	if sync1.Sync.Replay {
		t.Fatalf("首次推送不得谎报 replay=true: %s", w.Body.String())
	}

	// 详情：head/配额/myRole。
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos/"+slug, "", ownerToken)
	var detail struct {
		Data struct {
			Repo struct {
				HeadVersionNo int    `json:"headVersionNo"`
				MyRole        string `json:"myRole"`
				Quota         struct {
					UsedBytes int64 `json:"usedBytes"`
				} `json:"quota"`
				FileCount int `json:"fileCount"`
			} `json:"repo"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &detail)
	detailRepo := detail.Data.Repo
	if detailRepo.HeadVersionNo != 1 || detailRepo.MyRole != "owner" {
		t.Fatalf("详情错误: %s", w.Body.String())
	}
	if detailRepo.FileCount != 2 {
		t.Fatalf("head 文件数应为 2: %s", w.Body.String())
	}

	// 树。
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos/"+slug+"/versions/1/tree", "", ownerToken)
	if !strings.Contains(w.Body.String(), `"path":"notes.txt"`) || !strings.Contains(w.Body.String(), `"path":"mod-info.txt"`) {
		t.Fatalf("文件树缺失条目: %s", w.Body.String())
	}

	// 单文件预览 + ETag 304。
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos/"+slug+"/versions/1/file?path=notes.txt", "", ownerToken)
	if w.Body.String() != string(notes) {
		t.Fatalf("预览内容错误: %q", w.Body.String())
	}
	etag := w.Header().Get("ETag")
	if etag == "" {
		t.Fatal("预览响应缺 ETag")
	}
	req := httptest.NewRequest(http.MethodGet, "/api/community/cloudbag/repos/"+slug+"/versions/1/file?path=notes.txt", nil)
	req.Header.Set("Authorization", "Bearer "+ownerToken)
	req.Header.Set("If-None-Match", etag)
	w304 := httptest.NewRecorder()
	env.router.ServeHTTP(w304, req)
	if w304.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match 应返回 304: %d", w304.Code)
	}

	// 第二版本 + diff。
	notes2 := []byte("hello 云书包 v2")
	w = cloudBagPushFiles(t, env.router, ownerToken, slug, 1, "更新说明", "op-2", map[string][]byte{"mod-info.txt": modInfo, "notes.txt": notes2})
	if !strings.Contains(w.Body.String(), `"resultVersionNo":2`) {
		t.Fatalf("第二版本提交失败: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos/"+slug+"/versions/2/diff?against=1", "", ownerToken)
	if !strings.Contains(w.Body.String(), `"path":"notes.txt"`) || !strings.Contains(w.Body.String(), `"change":"modified"`) {
		t.Fatalf("diff 应含 modified notes.txt: %s", w.Body.String())
	}

	// 导出：zip 内容 + 响应纪律 + ETag。
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos/"+slug+"/versions/2/export.rwmod", "", ownerToken)
	if w.Code != http.StatusOK {
		t.Fatalf("导出失败: %d %s", w.Code, w.Body.String())
	}
	reader, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatalf("导出不是合法 zip: %v", err)
	}
	names := map[string]string{}
	for _, f := range reader.File {
		rc, _ := f.Open()
		data, _ := io.ReadAll(rc)
		rc.Close()
		names[f.Name] = string(data)
	}
	if names["notes.txt"] != string(notes2) || names["mod-info.txt"] != string(modInfo) {
		t.Fatalf("导出内容错误: %v", names)
	}
	if _, ok := names[".ohmytx/cloud.json"]; ok {
		t.Fatal("导出不得包含 .ohmytx/cloud.json")
	}
	if w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("导出缺 nosniff")
	}
	exportETag := w.Header().Get("ETag")
	if !strings.HasPrefix(exportETag, `"cbx-`) {
		t.Fatalf("导出 ETag 形状错误: %s", exportETag)
	}

	// 发布。
	w = cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/releases", `{"version_no":2,"name":"第一个发布","notes":"发布说明"}`, ownerToken)
	if !strings.Contains(w.Body.String(), `"status":"published"`) {
		t.Fatalf("发布失败: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodDelete, "/api/community/cloudbag/repos/"+slug+"/releases/1", "", ownerToken)
	if !strings.Contains(w.Body.String(), `"revoked":true`) {
		t.Fatalf("撤回失败: %s", w.Body.String())
	}

	// 分享：meta / download / 撤销后 404。
	w = cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/shares", `{}`, ownerToken)
	var share struct {
		Data struct {
			Share struct {
				ID    int    `json:"id"`
				Token string `json:"token"`
			} `json:"share"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &share)
	if share.Data.Share.Token == "" {
		t.Fatalf("分享创建失败: %s", w.Body.String())
	}
	// repo 当前是 private：share 生效需要 link 可见性。
	w = cloudBagDo(t, env.router, http.MethodPut, "/api/community/cloudbag/repos/"+slug, `{"visibility":"link"}`, ownerToken)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("改可见性失败: %s", w.Body.String())
	}
	// 封面必须指向树内**图片**（契约 §1.1）：树内的 notes.txt 存在但不是图片，应被拒。
	w = cloudBagDo(t, env.router, http.MethodPut, "/api/community/cloudbag/repos/"+slug, `{"cover_path":"notes.txt"}`, ownerToken)
	if !strings.Contains(w.Body.String(), `"code":"invalid_path"`) {
		t.Fatalf("非图片封面应 invalid_path: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/shares/"+share.Data.Share.Token+"/meta", "", "")
	if !strings.Contains(w.Body.String(), `"slug"`) {
		t.Fatalf("分享 meta 失败: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/shares/"+share.Data.Share.Token+"/download", "", "")
	if w.Code != http.StatusOK || w.Body.Len() == 0 {
		t.Fatalf("分享下载失败: %d", w.Code)
	}
	// 钉版本分享：仓库详情必须钉在分享版本（v1），不得回当前 head（v3）的
	// message/manifest/fileCount/totalSize——否则钉版本 token 被放大为整仓读（IDOR）。
	w = cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/shares", `{"version_no":1}`, ownerToken)
	var pinned struct {
		Data struct {
			Share struct {
				Token string `json:"token"`
			} `json:"share"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &pinned)
	if pinned.Data.Share.Token == "" {
		t.Fatalf("钉版本分享创建失败: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos/"+slug+"?share="+pinned.Data.Share.Token, "", "")
	if !strings.Contains(w.Body.String(), `"headVersionNo":1`) || strings.Contains(w.Body.String(), `"headVersionNo":3`) {
		t.Fatalf("钉版本分享的仓库详情应钉在 v1，不得回当前 head v3: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"versionNo":1`) {
		t.Fatalf("钉版本分享的 head 应为 v1: %s", w.Body.String())
	}
	// 同源元数据也须收窄：版本清单只返回该版本，versionCount 不得回整仓 3。
	if !strings.Contains(w.Body.String(), `"versionCount":1`) || strings.Contains(w.Body.String(), `"versionCount":3`) {
		t.Fatalf("钉版本分享的 versionCount 应钉为 1，不得泄露整仓版本数: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodDelete, "/api/community/cloudbag/shares/"+strconv.Itoa(share.Data.Share.ID), "", ownerToken)
	if !strings.Contains(w.Body.String(), `"revoked":true`) {
		t.Fatalf("分享撤销失败: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/shares/"+share.Data.Share.Token+"/meta", "", "")
	var miss cloudBagEnvelope
	_ = json.Unmarshal(w.Body.Bytes(), &miss)
	if miss.Success || miss.Code != "not_found" {
		t.Fatalf("撤销后分享应 404 not_found: %s", w.Body.String())
	}

	// 回滚 = 以 v1 树新建 v3。报文与客户端 rollback 逐字同形：显式携带 files:[]——
	// JSON 数组反序列化为非 nil 空切片，若以 != nil 判定「回滚不应带清单」会误拒合法回滚；
	// 空数组语义等于「无清单」，必须放行。
	w = cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/versions",
		`{"base_version_no":2,"message":"","client_op_id":"op-restore","restore_from":1,"files":[]}`, ownerToken)
	if !strings.Contains(w.Body.String(), `"resultVersionNo":3`) || !strings.Contains(w.Body.String(), "revert of #1") {
		t.Fatalf("回滚失败: %s", w.Body.String())
	}
	// 回滚携带**非空**文件清单仍应拒绝（契约：回滚 = 复制旧树，不接受清单）。
	w = cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/versions",
		`{"base_version_no":3,"message":"","client_op_id":"op-restore-files","restore_from":1,"files":[{"path":"x.txt","sha256":"`+cloudBagSHAOf([]byte("x"))+`"}]}`, ownerToken)
	if !strings.Contains(w.Body.String(), `"code":"invalid_path"`) {
		t.Fatalf("回滚带非空文件清单应 invalid_path: %s", w.Body.String())
	}

	// 冲突：用过期 base=1 再推（head 已是 3）。
	w = cloudBagPush(t, env.router, ownerToken, slug, "1", "过期提交", "op-stale", files)
	var conflict cloudBagEnvelope
	_ = json.Unmarshal(w.Body.Bytes(), &conflict)
	if conflict.Success || conflict.Code != "version_conflict" {
		t.Fatalf("应返回 version_conflict: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"headVersionNo":3`) || !strings.Contains(w.Body.String(), `"headSummary"`) {
		t.Fatalf("冲突响应缺 head 摘要: %s", w.Body.String())
	}

	// 幂等重放：同 clientOpId=op-1 直接返回首次结果，不产生新版本。
	w = cloudBagPush(t, env.router, ownerToken, slug, "0", "初始导入", "op-1", files)
	var replay struct {
		Success bool `json:"success"`
		Data    struct {
			Sync struct {
				Replay          bool `json:"replay"`
				ResultVersionNo int  `json:"resultVersionNo"`
			} `json:"sync"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &replay)
	if !replay.Success || !replay.Data.Sync.Replay || replay.Data.Sync.ResultVersionNo != 1 {
		t.Fatalf("幂等重放应返回首次结果: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos/"+slug, "", ownerToken)
	if !strings.Contains(w.Body.String(), `"headVersionNo":3`) {
		t.Fatalf("重放不得推进 head: %s", w.Body.String())
	}

	// sync/poll 应能看到冲突与 applied 记录。
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos/"+slug+"/sync/poll", "", ownerToken)
	if !strings.Contains(w.Body.String(), `"status":"conflict"`) || !strings.Contains(w.Body.String(), `"status":"applied"`) {
		t.Fatalf("同步日志缺失: %s", w.Body.String())
	}
}

// TestCloudBagPathAndExtensionHardening 路径穿越/设备名/扩展名硬ening。
func TestCloudBagPathAndExtensionHardening(t *testing.T) {
	env := newTestEnv(t)
	token := cloudBagVerifiedUser(t, env).Token
	slug := cloudBagCreateRepo(t, env.router, token, "路径测试")
	modInfo := []byte(cloudBagTestModInfo)
	cloudBagPrepareVersion(t, env.router, token, slug, map[string][]byte{"mod-info.txt": modInfo})

	cases := []struct {
		name     string
		path     string
		wantCode string
	}{
		{"目录穿越", "../evil.txt", "invalid_path"},
		{"内嵌穿越", "a/../../evil.txt", "invalid_path"},
		{"绝对路径", "/etc/evil.txt", "invalid_path"},
		{"反斜杠", `a\b.txt`, "invalid_path"},
		{"盘符", "C:/evil.txt", "invalid_path"},
		{"设备名", "con.txt", "invalid_path"},
		{"NUL", "a\x00b.txt", "invalid_path"},
		{"同步锚点", ".ohmytx/cloud.json", "invalid_path"},
		// 段级非法字符：`:` 在中段能入库（旧校验只拒盘符形态），但桌面端写盘时会落成
		// NTFS 备用数据流（ADS）——内容不可见、目录枚举看不到，备份/差集判定随之失真
		{"ADS 冒号段", "units/tank.ini:evil", "invalid_path"},
		{"段级冒号", "units/tank:1.ini", "invalid_path"},
		{"尾点段", "units/tank.ini.", "invalid_path"},
		// 整条路径末尾的空格由上游 strings.TrimSpace(input.Path) 规范化掉（无害），
		// 但中间段落的尾空格会原样落盘，必须拒绝
		{"中间段尾空格", "units /tank.ini", "invalid_path"},
		{"尖括号", "un<its/tank.ini", "invalid_path"},
		{"竖线", "units|a/tank.ini", "invalid_path"},
		{"问号", "units/tank?.ini", "invalid_path"},
		{"白名单外扩展", "evil.exe", "unsupported_extension"},
		{"无扩展名", "README", "unsupported_extension"},
	}
	for _, tc := range cases {
		// json.Marshal 保证路径值是合法 JSON（ 等）；%q 会输出 Go 转义。
		pathJSON, _ := json.Marshal(tc.path)
		body := fmt.Sprintf(`{"base_version_no":0,"message":"m","client_op_id":"op-%d","files":[{"path":%s,"sha256":%q}]}`,
			time.Now().UnixNano(), pathJSON, cloudBagSHAOf(modInfo))
		w := cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/versions", body, token)
		var envResp cloudBagEnvelope
		_ = json.Unmarshal(w.Body.Bytes(), &envResp)
		if envResp.Success || envResp.Code != tc.wantCode {
			t.Errorf("%s: 期望 code=%s，实际: %s", tc.name, tc.wantCode, w.Body.String())
		}
	}
	// 超长路径（>200 rune）。
	long := strings.Repeat("长", 201) + ".txt"
	body := fmt.Sprintf(`{"base_version_no":0,"message":"m","client_op_id":"op-long","files":[{"path":%q,"sha256":%q}]}`, long, cloudBagSHAOf(modInfo))
	w := cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/versions", body, token)
	if !strings.Contains(w.Body.String(), `"code":"invalid_path"`) {
		t.Fatalf("超长路径应 invalid_path: %s", w.Body.String())
	}
	// 缺 mod-info.txt → manifest_parse_failed。
	other := []byte("x")
	_, badFiles := cloudBagPrepareVersion(t, env.router, token, slug, map[string][]byte{"only.txt": other})
	w = cloudBagPush(t, env.router, token, slug, "0", "m", "op-noinfo", badFiles)
	if !strings.Contains(w.Body.String(), `"code":"manifest_parse_failed"`) {
		t.Fatalf("缺 mod-info 应 manifest_parse_failed: %s", w.Body.String())
	}
	// mod-info 解析失败（无 [mod]/title）。
	badInfo := []byte("just some text\n")
	_, badInfoFiles := cloudBagPrepareVersion(t, env.router, token, slug, map[string][]byte{"mod-info.txt": badInfo})
	w = cloudBagPush(t, env.router, token, slug, "0", "m", "op-badinfo", badInfoFiles)
	if !strings.Contains(w.Body.String(), `"code":"manifest_parse_failed"`) {
		t.Fatalf("坏 mod-info 应 manifest_parse_failed: %s", w.Body.String())
	}
}

// TestCloudBagBlobHardening blob 上传安全：会话校验、hash 一致性、MIME 欺骗。
func TestCloudBagBlobHardening(t *testing.T) {
	env := newTestEnv(t)
	token := cloudBagVerifiedUser(t, env).Token
	slug := cloudBagCreateRepo(t, env.router, token, "上传测试")
	w := cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/sessions", `{"files":[{"path":"notes.txt","sha256":"`+cloudBagSHAOf([]byte("hello"))+`"}]}`, token)
	var session struct {
		Data struct {
			SessionID string `json:"sessionId"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &session)
	sid := session.Data.SessionID

	// 无会话 → 403。
	w = cloudBagUploadBlob(t, env.router, slug, token, "cbs-bogus-token", "notes.txt", []byte("hello"))
	if w.Code != http.StatusForbidden {
		t.Fatalf("无会话上传应 403: %d", w.Code)
	}
	// 声明 sha 与实际不符 → object_hash_mismatch。
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "notes.txt")
	fw.Write([]byte("hello"))
	mw.WriteField("sha256", strings.Repeat("ab", 32))
	mw.WriteField("session_id", sid)
	mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/blobs", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	env.router.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), `"code":"object_hash_mismatch"`) {
		t.Fatalf("hash 不符应拒绝: %s", w.Body.String())
	}
	// MIME 欺骗：PNG 内容伪装 .txt → unsupported_extension。
	w = cloudBagUploadBlob(t, env.router, slug, token, sid, "evil.txt", tinyPNG(t))
	if !strings.Contains(w.Body.String(), `"code":"unsupported_extension"`) {
		t.Fatalf("内容与扩展名不符应拒绝: %s", w.Body.String())
	}
	// 同 sha 重复上传 → deduplicated。
	w = cloudBagUploadBlob(t, env.router, slug, token, sid, "notes.txt", []byte("hello"))
	if !strings.Contains(w.Body.String(), `"deduplicated":false`) {
		t.Fatalf("首次上传应非去重: %s", w.Body.String())
	}
	w = cloudBagUploadBlob(t, env.router, slug, token, sid, "notes.txt", []byte("hello"))
	if !strings.Contains(w.Body.String(), `"deduplicated":true`) {
		t.Fatalf("重复上传应去重: %s", w.Body.String())
	}
}

// TestCloudBagIDORAndRoles 越权与角色矩阵。
func TestCloudBagIDORAndRoles(t *testing.T) {
	env := newTestEnv(t)
	owner := cloudBagVerifiedUser(t, env)
	ownerToken := owner.Token
	other := cloudBagVerifiedUser(t, env)
	otherToken := other.Token
	slug := cloudBagCreateRepo(t, env.router, ownerToken, "私有仓库")

	// 私有仓：他人一律 404。
	for _, item := range []struct{ method, path string }{
		{http.MethodGet, "/api/community/cloudbag/repos/" + slug},
		{http.MethodPut, "/api/community/cloudbag/repos/" + slug},
		{http.MethodDelete, "/api/community/cloudbag/repos/" + slug},
		{http.MethodPost, "/api/community/cloudbag/repos/" + slug + "/sessions"},
		{http.MethodGet, "/api/community/cloudbag/repos/" + slug + "/versions"},
	} {
		w := cloudBagDo(t, env.router, item.method, item.path, `{}`, otherToken)
		var envResp cloudBagEnvelope
		_ = json.Unmarshal(w.Body.Bytes(), &envResp)
		if w.Code != http.StatusNotFound || envResp.Code != "not_found" {
			t.Errorf("他人访问 %s %s 应 404 not_found: %d %s", item.method, item.path, w.Code, w.Body.String())
		}
	}
	// mine=1 未登录 → 401。
	w := cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos?mine=1", "", "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("匿名 mine 列表应 401: %d", w.Code)
	}

	// 公开仓：匿名可读；非成员写 → 403。
	if _, files := cloudBagPrepareVersion(t, env.router, ownerToken, slug, map[string][]byte{"mod-info.txt": []byte(cloudBagTestModInfo)}); true {
		w := cloudBagPush(t, env.router, ownerToken, slug, "0", "m", "op-pub", files)
		if !strings.Contains(w.Body.String(), `"success":true`) {
			t.Fatalf("owner 首推失败: %s", w.Body.String())
		}
	}
	w = cloudBagDo(t, env.router, http.MethodPut, "/api/community/cloudbag/repos/"+slug, `{"visibility":"public"}`, ownerToken)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("改公开失败: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos/"+slug, "", "")
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("匿名读公开仓失败: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/sessions", `{"files":[]}`, otherToken)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"code":"forbidden"`) {
		t.Fatalf("非成员写公开仓应 403 forbidden: %d %s", w.Code, w.Body.String())
	}

	// 成员角色：viewer 只读，editor 可推，成员管理 owner 专属。
	w = cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/members", fmt.Sprintf(`{"uid":%d,"role":"viewer"}`, other.ID), ownerToken)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("邀请失败: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos/"+slug+"/members", "", otherToken)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"code":"forbidden"`) {
		t.Fatalf("viewer 读成员应 403 forbidden（成员管理 owner 专属）: %d %s", w.Code, w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos/"+slug+"/members", "", ownerToken)
	if !strings.Contains(w.Body.String(), `"role":"viewer"`) {
		t.Fatalf("owner 读成员失败: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/sessions", `{"files":[{"path":"x.txt","sha256":"`+cloudBagSHAOf([]byte("x"))+`"}]}`, otherToken)
	if w.Code != http.StatusForbidden {
		t.Fatalf("viewer 建会话应 403: %d", w.Code)
	}
	w = cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/members", `{"uid":1,"role":"editor"}`, otherToken)
	if w.Code != http.StatusForbidden {
		t.Fatalf("viewer 管理成员应 403: %d", w.Code)
	}
	// 升级 editor → 可推版本。
	w = cloudBagDo(t, env.router, http.MethodPut, "/api/community/cloudbag/repos/"+slug+"/members/"+strconv.Itoa(other.ID), `{"role":"editor"}`, ownerToken)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("升级 editor 失败: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/sessions", `{"files":[{"path":"x.txt","sha256":"`+cloudBagSHAOf([]byte("x"))+`"}]}`, otherToken)
	if w.Code != http.StatusOK {
		t.Fatalf("editor 建会话应 200: %d %s", w.Code, w.Body.String())
	}
	// editor 管理成员 → 403（成员管理 owner 专属；owner 行天然受保护）。
	ownerRow := fmt.Sprintf(`/api/community/cloudbag/repos/%s/members/%d`, slug, owner.ID)
	w = cloudBagDo(t, env.router, http.MethodPut, ownerRow, `{"role":"viewer"}`, otherToken)
	if w.Code != http.StatusForbidden {
		t.Fatalf("editor 不得管理成员: %d", w.Code)
	}
}

// TestCloudBagQuotaLimits 配额：用户级、仓库级、导出上限。
func TestCloudBagQuotaLimits(t *testing.T) {
	env := newTestEnv(t)
	token := cloudBagVerifiedUser(t, env).Token
	slug := cloudBagCreateRepo(t, env.router, token, "配额测试")
	modInfo := []byte(cloudBagTestModInfo)

	// 用户级：把用户配额压到 100 字节。
	env.deps.Config.CloudBagUserQuota = 100
	env.router = newTestRouterWithDeps(env.deps)
	big := bytes.Repeat([]byte("a"), 200)
	_, files := cloudBagPrepareVersion(t, env.router, token, slug, map[string][]byte{"mod-info.txt": modInfo})
	w := cloudBagUploadBlob(t, env.router, slug, token, cloudBagSessionFor(t, env, token, slug, "big.txt"), "big.txt", big)
	if !strings.Contains(w.Body.String(), `"code":"quota_exceeded"`) {
		t.Fatalf("超用户配额应 quota_exceeded: %s", w.Body.String())
	}

	// 仓库级：配额 100 字节，两个 80 字节文件推版本应拒绝。
	env.deps.Config.CloudBagUserQuota = 0
	env.deps.Config.CloudBagRepoQuota = 100
	env.router = newTestRouterWithDeps(env.deps)
	f1 := bytes.Repeat([]byte("b"), 80)
	f2 := bytes.Repeat([]byte("c"), 80)
	_, files = cloudBagPrepareVersion(t, env.router, token, slug, map[string][]byte{"mod-info.txt": modInfo, "a.txt": f1, "b.txt": f2})
	w = cloudBagPush(t, env.router, token, slug, "0", "m", "op-quota", files)
	if !strings.Contains(w.Body.String(), `"code":"quota_exceeded"`) {
		t.Fatalf("超仓库配额应 quota_exceeded: %s", w.Body.String())
	}

	// 导出上限：配置 0 字节级别以下不可行（导出最小 zip > 100 字节），
	// 用 export limit=1 字节逼出 quota_exceeded。
	env.deps.Config.CloudBagRepoQuota = 0
	env.deps.Config.CloudBagExportLimit = 1
	env.router = newTestRouterWithDeps(env.deps)
	_, okFiles := cloudBagPrepareVersion(t, env.router, token, slug, map[string][]byte{"mod-info.txt": modInfo})
	w = cloudBagPush(t, env.router, token, slug, "0", "m", "op-export", okFiles)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("推版本应成功: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos/"+slug+"/versions/1/export.rwmod", "", token)
	if !strings.Contains(w.Body.String(), `"code":"quota_exceeded"`) {
		t.Fatalf("超导出上限应 quota_exceeded: %s", w.Body.String())
	}
}

// cloudBagSessionFor 为指定文件建会话。
func cloudBagSessionFor(t *testing.T, env *testEnv, token, slug, path string) string {
	t.Helper()
	data := []byte("x")
	w := cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/sessions",
		fmt.Sprintf(`{"files":[{"path":%q,"sha256":%q}]}`, path, cloudBagSHAOf(data)), token)
	var envResp cloudBagEnvelope
	_ = json.Unmarshal(w.Body.Bytes(), &envResp)
	var session struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(envResp.Data, &session)
	return session.SessionID
}

// TestCloudBagModeration 审核权限：非管理员 403、隐藏后匿名 404、成员可见。
func TestCloudBagModeration(t *testing.T) {
	env := newTestEnv(t)
	ownerToken := cloudBagVerifiedUser(t, env).Token
	admin := cloudBagVerifiedUser(t, env)
	adminToken := admin.Token
	if err := env.db.Model(&gatewayUserRow{}).Where("id = ?", admin.ID).Update("role", 10).Error; err != nil {
		t.Fatalf("提升管理员失败: %v", err)
	}
	slug := cloudBagCreateRepo(t, env.router, ownerToken, "审核测试")

	// 非管理员 → 403。
	w := cloudBagDo(t, env.router, http.MethodPut, "/api/community/cloudbag/moderation/repos/"+slug+"/curation", `{"featured":true,"reason":"x"}`, ownerToken)
	if w.Code != http.StatusForbidden {
		t.Fatalf("非管理员 curation 应 403: %d", w.Code)
	}
	// 管理员隐藏 + 精选。
	w = cloudBagDo(t, env.router, http.MethodPut, "/api/community/cloudbag/moderation/repos/"+slug, `{"status":"hidden","reason":"违规"}`, adminToken)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("管理员隐藏失败: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodPut, "/api/community/cloudbag/moderation/repos/"+slug+"/curation", `{"featured":true,"pinned":true,"reason":"精选"}`, adminToken)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("管理员精选失败: %s", w.Body.String())
	}
	// 隐藏后：匿名 404，owner 仍可见。
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos/"+slug, "", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("隐藏仓匿名读应 404: %d", w.Code)
	}
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos/"+slug, "", ownerToken)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("隐藏仓 owner 应可见: %s", w.Body.String())
	}
	// 审核事件留痕。
	var events int64
	env.db.Model(&store.CommunityModerationEvent{}).Where("target_type = ? AND action = ?", store.CloudBagModerationTarget, "hidden").Count(&events)
	if events != 1 {
		t.Fatalf("审核事件应留痕 1 条，实际 %d", events)
	}
}

// TestCloudBagVersionCursorPagination 版本列表 keyset 游标。
func TestCloudBagVersionCursorPagination(t *testing.T) {
	env := newTestEnv(t)
	token := cloudBagVerifiedUser(t, env).Token
	slug := cloudBagCreateRepo(t, env.router, token, "游标测试")
	modInfo := []byte(cloudBagTestModInfo)
	for i := 0; i < 3; i++ {
		w := cloudBagPushFiles(t, env.router, token, slug, i, fmt.Sprintf("v%d", i+1), fmt.Sprintf("op-%d", i), map[string][]byte{"mod-info.txt": modInfo})
		if !strings.Contains(w.Body.String(), `"success":true`) {
			t.Fatalf("第 %d 版本失败: %s", i+1, w.Body.String())
		}
	}
	w := cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos/"+slug+"/versions?limit=2", "", token)
	var page1 struct {
		Data struct {
			Items      []struct{ VersionNo int } `json:"items"`
			NextCursor string                    `json:"nextCursor"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &page1)
	if len(page1.Data.Items) != 2 || page1.Data.NextCursor == "" {
		t.Fatalf("第一页应 2 条且有游标: %s", w.Body.String())
	}
	if page1.Data.Items[0].VersionNo != 3 {
		t.Fatalf("第一页应为最新版本: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos/"+slug+"/versions?limit=2&cursor="+page1.Data.NextCursor, "", token)
	var page2 struct {
		Data struct {
			Items      []struct{ VersionNo int } `json:"items"`
			NextCursor string                    `json:"nextCursor"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &page2)
	if len(page2.Data.Items) != 1 || page2.Data.Items[0].VersionNo != 1 || page2.Data.NextCursor != "" {
		t.Fatalf("第二页应为 v1 且无游标: %s", w.Body.String())
	}
	// 坏游标。
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos/"+slug+"/versions?cursor=eHx5fHo", "", token)
	if !strings.Contains(w.Body.String(), `"success":false`) {
		t.Fatalf("坏游标应拒绝: %s", w.Body.String())
	}
}

// TestCloudBagConcurrentPushConflict 并发同 base 推版本：先者成 head，
// 后者落 conflict（契约 §5.3）。
func TestCloudBagConcurrentPushConflict(t *testing.T) {
	env := newTestEnv(t)
	owner := cloudBagVerifiedUser(t, env)
	slug := cloudBagCreateRepo(t, env.router, owner.Token, "并发测试")
	modInfo := []byte(cloudBagTestModInfo)
	sessionID, files := cloudBagPrepareVersion(t, env.router, owner.Token, slug, map[string][]byte{"mod-info.txt": modInfo})
	_ = sessionID

	type result struct {
		applied  bool
		conflict bool
	}
	results := make(chan result, 2)
	for i := 0; i < 2; i++ {
		opID := fmt.Sprintf("race-%d-%d", time.Now().UnixNano(), i)
		go func(op string) {
			r := result{}
			// SQLite busy 重试（见 store 层并发测试说明）；重试会再次走
			// base 校验，落后者自然落到 conflict 分支。
			// 注意：handler 把 cloudBagCommitVersion 的任何 error 都映射成同一句
			// 「版本提交失败，请稍后重试」（不泄露 DB 原文），所以只能按 HTTP 500 重试；
			// 真实（非 busy）失败若持续存在，会在循环耗尽后由下面的
			// applied==1 && conflict==1 断言判失败——这里同时保留最后一次响应体便于定位。
			lastBody := ""
			for attempt := 0; attempt < 20; attempt++ {
				w := cloudBagPush(t, env.router, owner.Token, slug, "0", "并发提交", op, files)
				body := w.Body.String()
				if w.Code == http.StatusInternalServerError || strings.Contains(body, "版本提交失败") {
					lastBody = body
					time.Sleep(25 * time.Millisecond)
					continue
				}
				if strings.Contains(body, `"resultVersionNo":1`) {
					r.applied = true
				}
				if strings.Contains(body, `"code":"version_conflict"`) {
					r.conflict = true
				}
				lastBody = ""
				break
			}
			if lastBody != "" {
				// 重试耗尽仍无确定结果：把最后一次响应体带出去，避免「静默绿」
				results <- result{}
				t.Errorf("并发提交重试耗尽仍失败（最后一次响应）: %s", lastBody)
				return
			}
			results <- r
		}(opID)
	}
	applied, conflict := 0, 0
	for i := 0; i < 2; i++ {
		r := <-results
		if r.applied {
			applied++
		}
		if r.conflict {
			conflict++
		}
	}
	if applied != 1 || conflict != 1 {
		t.Fatalf("并发同 base 应恰好 1 applied + 1 conflict，实际 applied=%d conflict=%d", applied, conflict)
	}
	// head 只推进一次。
	w := cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos/"+slug, "", owner.Token)
	if !strings.Contains(w.Body.String(), `"headVersionNo":1`) || !strings.Contains(w.Body.String(), `"versionCount":1`) {
		t.Fatalf("head 应为 1 且只有一个版本: %s", w.Body.String())
	}
}

// TestCloudBagRepoSearchLikeEscaping 回归「关键词/标签搜索下发 ESCAPE」：
// 关键词里的 %、_、! 必须按字面量匹配，且 SQL 里的转义字符必须是两种方言都合法的
// 单字符（反斜杠在 MariaDB 是未终止字符串、在 SQLite 是双字符）。
func TestCloudBagRepoSearchLikeEscaping(t *testing.T) {
	env := newTestEnv(t)
	token := cloudBagVerifiedUser(t, env).Token
	slugPercent := cloudBagCreateRepo(t, env.router, token, "100%tank")
	_ = cloudBagCreateRepo(t, env.router, token, "100Xtank")
	slugUnder := cloudBagCreateRepo(t, env.router, token, "100_tank")

	searchQ := func(q string) []string {
		t.Helper()
		w := cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos?mine=1&q="+url.QueryEscape(q), "", token)
		var resp cloudBagEnvelope
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || !resp.Success {
			t.Fatalf("搜索 q=%q 失败: %s", q, w.Body.String())
		}
		var data struct {
			Items []struct {
				Slug string `json:"slug"`
			} `json:"items"`
		}
		_ = json.Unmarshal(resp.Data, &data)
		slugs := make([]string, 0, len(data.Items))
		for _, item := range data.Items {
			slugs = append(slugs, item.Slug)
		}
		return slugs
	}

	// % 是字面量：不转义的话会命中全部三个仓库。
	if got := searchQ("100%tank"); len(got) != 1 || got[0] != slugPercent {
		t.Fatalf("q=100%%tank 应只命中 %% 字面量仓库，实际 %v", got)
	}
	// _ 是字面量：不转义的话 100_tank 还会命中 100Xtank。
	if got := searchQ("100_tank"); len(got) != 1 || got[0] != slugUnder {
		t.Fatalf("q=100_tank 应只命中 _ 字面量仓库，实际 %v", got)
	}
	// 转义字符自身：! 必须被转义（否则 !t 会被当作转义序列）。
	if got := searchQ("100!tank"); len(got) != 0 {
		t.Fatalf("q=100!tank 不应命中任何仓库，实际 %v", got)
	}

	// 标签搜索同一语义（独立 SQL 语句）。
	for _, body := range []string{`{"title":"tag-underscore","tags":["a_b"]}`, `{"title":"tag-plain","tags":["axb"]}`} {
		w := cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos", body, token)
		if !strings.Contains(w.Body.String(), `"success":true`) {
			t.Fatalf("建仓失败: %s", w.Body.String())
		}
	}
	w := cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos?mine=1&tag=a_b", "", token)
	var resp cloudBagEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || !resp.Success {
		t.Fatalf("标签搜索失败: %s", w.Body.String())
	}
	var data struct {
		Total int `json:"total"`
	}
	_ = json.Unmarshal(resp.Data, &data)
	if data.Total != 1 {
		t.Fatalf("tag=a_b 应只命中 1 个仓库（_ 为字面量），实际 %d: %s", data.Total, w.Body.String())
	}
}

// TestCloudBagRejectsCaseOnlyDuplicatePaths 回归 MariaDB 大小写不敏感唯一索引：
// 同一版本内 A.txt 与 a.txt 在 MariaDB 会撞 (version_id,path) 唯一键、整笔 500，
// 在 SQLite 不会。应用层统一按大小写折叠去重，两引擎行为一致。
func TestCloudBagRejectsCaseOnlyDuplicatePaths(t *testing.T) {
	env := newTestEnv(t)
	token := cloudBagVerifiedUser(t, env).Token
	slug := cloudBagCreateRepo(t, env.router, token, "大小写重复路径")
	sha := cloudBagSHAOf([]byte("x"))
	files := fmt.Sprintf(
		`[{"path":"mod-info.txt","sha256":%q},{"path":"units/Tank.ini","sha256":%q},{"path":"units/tank.ini","sha256":%q}]`,
		sha, sha, sha,
	)
	w := cloudBagPush(t, env.router, token, slug, "0", "重复路径", "op-case-dup", files)
	if !strings.Contains(w.Body.String(), `"code":"invalid_path"`) {
		t.Fatalf("大小写重复路径应 invalid_path: %s", w.Body.String())
	}
}

// TestCloudBagShareRevokeHidesExistence 回归存在性探测：撤销分享时「角色不足」与
// 「不存在」必须同形回 404，不能靠 403/404 区分分享行是否存在。
func TestCloudBagShareRevokeHidesExistence(t *testing.T) {
	env := newTestEnv(t)
	owner := cloudBagVerifiedUser(t, env)
	viewer := cloudBagVerifiedUser(t, env)
	slug := cloudBagCreateRepo(t, env.router, owner.Token, "分享权限探测")

	w := cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/shares",
		`{"expires_in_days":1}`, owner.Token)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("创建分享失败: %s", w.Body.String())
	}
	var resp cloudBagEnvelope
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	var shareData struct {
		Share struct {
			ID int `json:"id"`
		} `json:"share"`
	}
	_ = json.Unmarshal(resp.Data, &shareData)
	if shareData.Share.ID < 1 {
		t.Fatalf("分享响应缺少 id: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/members",
		fmt.Sprintf(`{"uid":%d,"role":"viewer"}`, viewer.ID), owner.Token)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("添加 viewer 失败: %s", w.Body.String())
	}

	// 角色不足 → 404；不存在 → 404（两者同形，不泄露存在性）
	w = cloudBagDo(t, env.router, http.MethodDelete, "/api/community/cloudbag/shares/"+strconv.Itoa(shareData.Share.ID), "", viewer.Token)
	if w.Code != http.StatusNotFound {
		t.Fatalf("viewer 撤销分享应 404（不区分无权），实际 %d: %s", w.Code, w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodDelete, "/api/community/cloudbag/shares/99999999", "", viewer.Token)
	if w.Code != http.StatusNotFound {
		t.Fatalf("不存在的分享应 404，实际 %d: %s", w.Code, w.Body.String())
	}

	// owner 仍可撤销
	w = cloudBagDo(t, env.router, http.MethodDelete, "/api/community/cloudbag/shares/"+strconv.Itoa(shareData.Share.ID), "", owner.Token)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("owner 撤销分享应成功: %s", w.Body.String())
	}
}

// cloudBagRootUser 注册一名 root 角色用户（role=100）。
func cloudBagRootUser(t *testing.T, env *testEnv) cloudBagUser {
	t.Helper()
	root := cloudBagVerifiedUser(t, env)
	if err := env.db.Model(&gatewayUserRow{}).Where("id = ?", root.ID).Update("role", platform.RoleRootUser).Error; err != nil {
		t.Fatalf("提升 root 失败: %v", err)
	}
	return root
}

// TestCloudBagHardDeleteRepo 覆盖 ?hard=1（契约 §1.10/§4）：root 硬删必须成功且
// 清干净元数据、归还对象引用与整仓配额、写审核留痕。
// 回归点：cloudbag_version_files 没有 repo_id 列，清理循环若对它拼 repo_id 谓词，
// 第一张表就报错、整笔事务回滚 → 端点永远 500。
func TestCloudBagHardDeleteRepo(t *testing.T) {
	env := newTestEnv(t)
	ownerToken := cloudBagVerifiedUser(t, env).Token
	root := cloudBagRootUser(t, env)
	slug := cloudBagCreateRepo(t, env.router, ownerToken, "硬删测试")

	modInfo := []byte(cloudBagTestModInfo)
	_, files := cloudBagPrepareVersion(t, env.router, ownerToken, slug,
		map[string][]byte{"mod-info.txt": modInfo, "units/tank.ini": []byte("[core]\nname: t\n")})
	w := cloudBagPush(t, env.router, ownerToken, slug, "0", "首版", "op-hard-1", files)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("首版应成功: %s", w.Body.String())
	}
	var repo store.CloudBagRepository
	if err := env.db.Where("slug = ?", slug).First(&repo).Error; err != nil {
		t.Fatalf("读取仓库失败: %v", err)
	}

	// 非 root 的 owner 带 hard=1 → 403（硬删是 root 专属）。
	w = cloudBagDo(t, env.router, http.MethodDelete, "/api/community/cloudbag/repos/"+slug+"?hard=1", "", ownerToken)
	if w.Code != http.StatusForbidden {
		t.Fatalf("非 root 硬删应 403，实际 %d: %s", w.Code, w.Body.String())
	}

	w = cloudBagDo(t, env.router, http.MethodDelete, "/api/community/cloudbag/repos/"+slug+"?hard=1", "", root.Token)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("root 硬删失败: %s", w.Body.String())
	}

	// 元数据整仓清空（含无 repo_id 列的 version_files）。
	for _, check := range []struct {
		name  string
		count func() int64
	}{
		{"cloudbag_version_files", func() int64 {
			var n int64
			env.db.Unscoped().Model(&store.CloudBagVersionFile{}).
				Where("version_id IN (?)", env.db.Unscoped().Model(&store.CloudBagVersion{}).Select("id").Where("repo_id = ?", repo.Id)).
				Count(&n)
			return n
		}},
		{"cloudbag_versions", func() int64 {
			var n int64
			env.db.Unscoped().Model(&store.CloudBagVersion{}).Where("repo_id = ?", repo.Id).Count(&n)
			return n
		}},
		{"cloudbag_repo_members", func() int64 {
			var n int64
			env.db.Unscoped().Model(&store.CloudBagRepoMember{}).Where("repo_id = ?", repo.Id).Count(&n)
			return n
		}},
		{"cloudbag_repositories", func() int64 {
			var n int64
			env.db.Unscoped().Model(&store.CloudBagRepository{}).Where("id = ?", repo.Id).Count(&n)
			return n
		}},
	} {
		if got := check.count(); got != 0 {
			t.Fatalf("硬删后 %s 应清空，实际 %d 行", check.name, got)
		}
	}

	// 对象引用归还：ref_count 归零（对象文件留给 GC）。
	var objects []store.CloudBagObject
	if err := env.db.Find(&objects).Error; err != nil {
		t.Fatalf("读取对象失败: %v", err)
	}
	if len(objects) == 0 {
		t.Fatalf("应有对象行残留等待 GC")
	}
	for _, object := range objects {
		if object.RefCount != 0 {
			t.Fatalf("对象 %s 引用未归还：ref_count=%d", object.SHA256, object.RefCount)
		}
	}

	// 整仓配额归还：repo 账户 used_bytes 归零。
	var account store.CloudBagQuotaAccount
	if err := env.db.Where("scope = ? AND user_id = ?", store.CloudBagQuotaScopeRepo, repo.Id).First(&account).Error; err == nil {
		if account.UsedBytes != 0 {
			t.Fatalf("硬删后仓库配额应归零，实际 %d", account.UsedBytes)
		}
	}

	// 审核留痕 + slug 可复用。
	var events int64
	env.db.Model(&store.CommunityModerationEvent{}).
		Where("target_type = ? AND target_id = ? AND action = ?", store.CloudBagModerationTarget, repo.Id, "delete").Count(&events)
	if events != 1 {
		t.Fatalf("硬删应留 1 条审核事件，实际 %d", events)
	}
}

// TestCloudBagRepoQuotaSecondVersion 回归：仓库级配额必须从第 2 个版本起继续生效。
// 旧实现在插入本版本清单**之后**才查「本仓历史引用对象」，新版本必然落进 existing
// → delta 恒为 0 → ReserveCloudBagRepoQuotaTx 提前返回 → 只有首版计费。
func TestCloudBagRepoQuotaSecondVersion(t *testing.T) {
	env := newTestEnv(t)
	token := cloudBagVerifiedUser(t, env).Token
	slug := cloudBagCreateRepo(t, env.router, token, "仓库配额二版")
	modInfo := []byte(cloudBagTestModInfo)

	_, filesV1 := cloudBagPrepareVersion(t, env.router, token, slug,
		map[string][]byte{"mod-info.txt": modInfo, "a.txt": bytes.Repeat([]byte("a"), 64)})
	w := cloudBagPush(t, env.router, token, slug, "0", "v1", "op-qv-1", filesV1)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("首版应成功: %s", w.Body.String())
	}
	used := cloudBagRepoUsedBytesOf(t, env, token, slug)
	if used <= 0 {
		t.Fatalf("首版应计入仓库配额，实际 usedBytes=%d", used)
	}

	// 配额收紧到「恰好等于首版实占」：第二版新增 80 字节必须被拒。
	env.deps.Config.CloudBagRepoQuota = used
	env.router = newTestRouterWithDeps(env.deps)
	_, filesV2 := cloudBagPrepareVersion(t, env.router, token, slug,
		map[string][]byte{"mod-info.txt": modInfo, "b.txt": bytes.Repeat([]byte("b"), 80)})
	w = cloudBagPush(t, env.router, token, slug, "1", "v2", "op-qv-2", filesV2)
	if !strings.Contains(w.Body.String(), `"code":"quota_exceeded"`) {
		t.Fatalf("第 2 版新增 80 字节在零余量下应 quota_exceeded: %s", w.Body.String())
	}

	// 余量放宽 80 字节后同一第二版应放行：证明失败来自配额而非其它原因。
	env.deps.Config.CloudBagRepoQuota = used + 80
	env.router = newTestRouterWithDeps(env.deps)
	w = cloudBagPush(t, env.router, token, slug, "1", "v2", "op-qv-3", filesV2)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("放宽 80 字节后第二版应成功: %s", w.Body.String())
	}
	if got := cloudBagRepoUsedBytesOf(t, env, token, slug); got != used+80 {
		t.Fatalf("第二版后仓库实占应为 %d，实际 %d", used+80, got)
	}
}

// cloudBagRepoUsedBytesOf 读仓库级配额实占（GET /repos/:slug 的 quota.usedBytes）。
func cloudBagRepoUsedBytesOf(t *testing.T, env *testEnv, token, slug string) int64 {
	t.Helper()
	w := cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos/"+slug, "", token)
	var resp cloudBagEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || !resp.Success {
		t.Fatalf("读取仓库失败: %s", w.Body.String())
	}
	var data struct {
		Repo struct {
			Quota struct {
				UsedBytes int64 `json:"usedBytes"`
			} `json:"quota"`
		} `json:"repo"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("解析仓库配额失败: %v", err)
	}
	return data.Repo.Quota.UsedBytes
}

// TestCloudBagOwnerMemberImmutable 覆盖契约 §1.2：owner 成员行不可经 API 变更。
// POST /repos/:slug/members 对「已存在行」无条件 Updates(role)，是唯一缺口。
func TestCloudBagOwnerMemberImmutable(t *testing.T) {
	env := newTestEnv(t)
	owner := cloudBagVerifiedUser(t, env)
	slug := cloudBagCreateRepo(t, env.router, owner.Token, "owner 保护")

	// owner 把自己降级为 viewer → 必须拒绝，且角色保持 owner。
	w := cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/members",
		fmt.Sprintf(`{"uid":%d,"role":"viewer"}`, owner.ID), owner.Token)
	if strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("owner 不应能被 POST members 降级: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos/"+slug+"/members", "", owner.Token)
	if !strings.Contains(w.Body.String(), `"role":"owner"`) {
		t.Fatalf("owner 角色应保持 owner: %s", w.Body.String())
	}

	// 普通成员：添加 → 改角色 → 同角色重复设置（MariaDB affected-rows=0 的回归点）都应成功。
	member := cloudBagVerifiedUser(t, env)
	w = cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/members",
		fmt.Sprintf(`{"uid":%d,"role":"viewer"}`, member.ID), owner.Token)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("添加成员失败: %s", w.Body.String())
	}
	for i := 0; i < 2; i++ {
		w = cloudBagDo(t, env.router, http.MethodPut, "/api/community/cloudbag/repos/"+slug+"/members/"+strconv.Itoa(member.ID),
			`{"role":"editor"}`, owner.Token)
		if !strings.Contains(w.Body.String(), `"success":true`) {
			t.Fatalf("成员改角色第 %d 次应成功: %s", i+1, w.Body.String())
		}
	}
}

// TestCloudBagReleaseRevokeIdempotent 回归：撤回幂等（重复撤回应成功而非 404）。
// 旧实现按 UPDATE 的 RowsAffected 判存在性，MariaDB 上 SET 值未变 → 0 → 误判 404。
func TestCloudBagReleaseRevokeIdempotent(t *testing.T) {
	env := newTestEnv(t)
	token := cloudBagVerifiedUser(t, env).Token
	slug := cloudBagCreateRepo(t, env.router, token, "撤回幂等")
	_, files := cloudBagPrepareVersion(t, env.router, token, slug, map[string][]byte{"mod-info.txt": []byte(cloudBagTestModInfo)})
	w := cloudBagPush(t, env.router, token, slug, "0", "首版", "op-rel-1", files)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("首版应成功: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/releases",
		`{"version_no":1,"name":"v1","notes":"首个发布"}`, token)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("创建发布失败: %s", w.Body.String())
	}
	var created cloudBagEnvelope
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	var releaseData struct {
		Release struct {
			ID int `json:"id"`
		} `json:"release"`
	}
	_ = json.Unmarshal(created.Data, &releaseData)
	if releaseData.Release.ID < 1 {
		t.Fatalf("发布响应缺少 id: %s", w.Body.String())
	}
	path := "/api/community/cloudbag/repos/" + slug + "/releases/" + strconv.Itoa(releaseData.Release.ID)
	for i := 0; i < 2; i++ {
		w = cloudBagDo(t, env.router, http.MethodDelete, path, "", token)
		if !strings.Contains(w.Body.String(), `"success":true`) {
			t.Fatalf("第 %d 次撤回应成功（撤回幂等）: %s", i+1, w.Body.String())
		}
	}
}

// TestCloudBagShareTokenWorksForAnyVisibility 回归（round 3）：分享 token 本身即读能力，
// 不再要求 visibility=link。旧实现下私有仓库（建仓默认可见性）创建的分享链接调用
// /shares/:token/meta 与 /download 恒 404——创建成功的链接是不可用链接，
// 而网页端与深链都会产出这种链接。
func TestCloudBagShareTokenWorksForAnyVisibility(t *testing.T) {
	env := newTestEnv(t)
	owner := cloudBagVerifiedUser(t, env)
	slug := cloudBagCreateRepo(t, env.router, owner.Token, "分享可用性")
	if w := cloudBagPushFiles(t, env.router, owner.Token, slug, 0, "首版", "op-share-vis-1",
		map[string][]byte{"mod-info.txt": []byte(cloudBagTestModInfo)}); !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("首版应成功: %s", w.Body.String())
	}
	w := cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/shares", `{"expires_in_days":1}`, owner.Token)
	var resp cloudBagEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || !resp.Success {
		t.Fatalf("创建分享失败: %s", w.Body.String())
	}
	var shareData struct {
		Share struct {
			ID    int    `json:"id"`
			Token string `json:"token"`
		} `json:"share"`
	}
	_ = json.Unmarshal(resp.Data, &shareData)
	if shareData.Share.Token == "" || shareData.Share.ID < 1 {
		t.Fatalf("分享响应缺少 id/token: %s", w.Body.String())
	}

	// 匿名带 token：meta 与 download 都必须成功（旧实现恒 404）。
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/shares/"+shareData.Share.Token+"/meta", "", "")
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("私有仓库分享 meta 应可匿名读取: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/shares/"+shareData.Share.Token+"/download", "", "")
	if w.Code != http.StatusOK || w.Body.Len() == 0 {
		t.Fatalf("分享 download 应成功，实际 %d: %s", w.Code, w.Body.String())
	}

	// 撤销后必须 404（token 失效语义不变）。
	w = cloudBagDo(t, env.router, http.MethodDelete, "/api/community/cloudbag/shares/"+strconv.Itoa(shareData.Share.ID), "", owner.Token)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("撤销分享失败: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/shares/"+shareData.Share.Token+"/meta", "", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("撤销后 meta 应 404，实际 %d: %s", w.Code, w.Body.String())
	}
}

// TestCloudBagRePublishReturnsSameId 回归（round 3）：同版本二次发布走更新分支时，
// 响应必须是实际落库行（旧实现返回新建构体，Id 恒 0 → 网页端「撤回发布」永不渲染，
// DELETE /releases/0 也会被 404 拦住）。
func TestCloudBagRePublishReturnsSameId(t *testing.T) {
	env := newTestEnv(t)
	token := cloudBagVerifiedUser(t, env).Token
	slug := cloudBagCreateRepo(t, env.router, token, "重复发布")
	_, files := cloudBagPrepareVersion(t, env.router, token, slug, map[string][]byte{"mod-info.txt": []byte(cloudBagTestModInfo)})
	if w := cloudBagPush(t, env.router, token, slug, "0", "首版", "op-republish-1", files); !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("首版应成功: %s", w.Body.String())
	}
	publish := func(notes string) int {
		t.Helper()
		w := cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/releases",
			fmt.Sprintf(`{"version_no":1,"name":"v1","notes":%q}`, notes), token)
		var envelope cloudBagEnvelope
		if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil || !envelope.Success {
			t.Fatalf("发布失败: %s", w.Body.String())
		}
		var data struct {
			Release struct {
				ID int `json:"id"`
			} `json:"release"`
		}
		_ = json.Unmarshal(envelope.Data, &data)
		if data.Release.ID < 1 {
			t.Fatalf("发布响应 id 必须非 0（更新分支旧实现恒 0）: %s", w.Body.String())
		}
		return data.Release.ID
	}
	first := publish("首次发布")
	second := publish("再次发布")
	if first != second {
		t.Fatalf("同版本二次发布应返回同一行 id：%d != %d", first, second)
	}
	w := cloudBagDo(t, env.router, http.MethodDelete, "/api/community/cloudbag/repos/"+slug+"/releases/"+strconv.Itoa(second), "", token)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("用响应里的 id 撤回应成功: %s", w.Body.String())
	}
}

// TestCloudBagModerationReasonLengthLimit 回归（round 3）：CommunityModerationEvent.Reason
// 是 size:500；SQLite 不校验 varchar 长度，部署目标 MariaDB 严格模式下 >500 字节会
// 报 1406 并回滚整笔审核。两个云书包审核处理器必须与 community_moderation.go 同口径拒绝。
func TestCloudBagModerationReasonLengthLimit(t *testing.T) {
	env := newTestEnv(t)
	admin := cloudBagVerifiedUser(t, env)
	if err := env.db.Model(&gatewayUserRow{}).Where("id = ?", admin.ID).Update("role", 10).Error; err != nil {
		t.Fatalf("提升管理员失败: %v", err)
	}
	slug := cloudBagCreateRepo(t, env.router, cloudBagVerifiedUser(t, env).Token, "原因上限")
	tooLong := strings.Repeat("测", 200) // 600 字节 > 500

	w := cloudBagDo(t, env.router, http.MethodPut, "/api/community/cloudbag/moderation/repos/"+slug,
		fmt.Sprintf(`{"status":"hidden","reason":%q}`, tooLong), admin.Token)
	if !strings.Contains(w.Body.String(), "500 字节") {
		t.Fatalf("超长审核原因应被业务错误拒绝: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodPut, "/api/community/cloudbag/moderation/repos/"+slug+"/curation",
		fmt.Sprintf(`{"featured":true,"reason":%q}`, tooLong), admin.Token)
	if !strings.Contains(w.Body.String(), "500 字节") {
		t.Fatalf("curation 同口径拒绝: %s", w.Body.String())
	}
	var events int64
	env.db.Model(&store.CommunityModerationEvent{}).Where("target_type = ?", store.CloudBagModerationTarget).Count(&events)
	if events != 0 {
		t.Fatalf("被拒绝的审核不得留痕，实际 %d 条", events)
	}

	// 边界内（300 字节）仍可正常审核。
	legal := strings.Repeat("测", 100)
	w = cloudBagDo(t, env.router, http.MethodPut, "/api/community/cloudbag/moderation/repos/"+slug,
		fmt.Sprintf(`{"status":"hidden","reason":%q}`, legal), admin.Token)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("合法原因应成功: %s", w.Body.String())
	}
}

// TestCloudBagSensitiveTextFilter 云书包的用户可见文本必须与帖子共用同一张敏感词表
// （community_base.go 的 checkSensitiveText / SensitiveWords 网关选项）：
// 仓库标题·简介会进公开广场，发布名称·说明与版本说明会进公开的版本/发布列表，
// 不过滤即是一条绕开社区内容审核的公开文本通道。
func TestCloudBagSensitiveTextFilter(t *testing.T) {
	env := newTestEnv(t)
	token := cloudBagVerifiedUser(t, env).Token
	if err := env.db.Create(&gatewayOptionRow{Key: "SensitiveWords", Value: "违禁词, 另一个词"}).Error; err != nil {
		t.Fatalf("写入敏感词表失败: %v", err)
	}
	modInfo := []byte(cloudBagTestModInfo)

	// 建仓：命中敏感词的标题/简介被拒，文案与帖子一致。
	w := cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos",
		`{"title":"含违禁词的仓库","description":"正常简介"}`, token)
	if !strings.Contains(w.Body.String(), "不允许发布的词语") || strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("命中敏感词的仓库标题必须被拒: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos",
		`{"title":"干净仓库","description":"简介里也有违禁词"}`, token)
	if !strings.Contains(w.Body.String(), "不允许发布的词语") {
		t.Fatalf("命中敏感词的仓库简介必须被拒: %s", w.Body.String())
	}

	slug := cloudBagCreateRepo(t, env.router, token, "敏感词基线仓")
	// 改名：标题/简介同口径。
	w = cloudBagDo(t, env.router, http.MethodPut, "/api/community/cloudbag/repos/"+slug,
		`{"title":"改名带违禁词"}`, token)
	if !strings.Contains(w.Body.String(), "不允许发布的词语") {
		t.Fatalf("改名命中敏感词必须被拒: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodPut, "/api/community/cloudbag/repos/"+slug,
		`{"description":"改简介带另一个词"}`, token)
	if !strings.Contains(w.Body.String(), "不允许发布的词语") {
		t.Fatalf("改简介命中敏感词必须被拒: %s", w.Body.String())
	}
	// 干净改名照常放行（过滤不能把所有写操作堵死）。
	if w := cloudBagDo(t, env.router, http.MethodPut, "/api/community/cloudbag/repos/"+slug,
		`{"title":"干净的新名字"}`, token); !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("未命中敏感词的改名不应被拒: %s", w.Body.String())
	}

	// 版本说明。
	_, files := cloudBagPrepareVersion(t, env.router, token, slug, map[string][]byte{"mod-info.txt": modInfo})
	if w := cloudBagPush(t, env.router, token, slug, "0", "说明含违禁词", "op-bad-msg", files); !strings.Contains(w.Body.String(), "不允许发布的词语") {
		t.Fatalf("命中敏感词的版本说明必须被拒: %s", w.Body.String())
	}
	if w := cloudBagPush(t, env.router, token, slug, "0", "干净说明", "op-ok-msg", files); !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("干净版本说明不应被拒: %s", w.Body.String())
	}

	// 发布名称 / 说明。
	w = cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/releases",
		`{"version_no":1,"name":"含违禁词的发布","notes":"正常"}`, token)
	if !strings.Contains(w.Body.String(), "不允许发布的词语") {
		t.Fatalf("命中敏感词的发布名称必须被拒: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/releases",
		`{"version_no":1,"name":"正常发布","notes":"说明含另一个词"}`, token)
	if !strings.Contains(w.Body.String(), "不允许发布的词语") {
		t.Fatalf("命中敏感词的发布说明必须被拒: %s", w.Body.String())
	}
	if w := cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/releases",
		`{"version_no":1,"name":"正常发布","notes":"干净的说明"}`, token); !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("干净发布不应被拒: %s", w.Body.String())
	}
}
