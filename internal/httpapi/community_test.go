package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"ohmytx/community/internal/config"
	"ohmytx/community/internal/identity"
	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
)

// ---------------------------------------------------------------------------
// 测试夹具：一个真实的 NewRouter + SQLite 社区库 + 网关 users/options 夹具表。
// 网关表只按投影列建夹具（与 store 包的 db_test.go 同一手法），
// 生产代码不允许迁移它们，这里只为让只读投影有东西可读。
// ---------------------------------------------------------------------------

// fixtureGatewayUserRow 网关 users 表的 6 列夹具（deleted_at 与网关
// schema 对齐，软删除过滤的查询依赖该列存在）。
type fixtureGatewayUserRow struct {
	Id          int            `gorm:"column:id;primaryKey"`
	Username    string         `gorm:"column:username"`
	DisplayName string         `gorm:"column:display_name"`
	Role        int            `gorm:"column:role"`
	Status      int            `gorm:"column:status"`
	Group       string         `gorm:"column:group"`
	DeletedAt   gorm.DeletedAt `gorm:"index"`
}

func (fixtureGatewayUserRow) TableName() string { return "users" }

// fixtureOptionRow 网关 options 表夹具（只读投影用）。
type fixtureOptionRow struct {
	Key   string `gorm:"column:key;primaryKey"`
	Value string `gorm:"column:value"`
}

func (fixtureOptionRow) TableName() string { return "options" }

var communityTestUserSeq atomic.Int64

// communityTestUser 是一次测试里的登录态：用户行 + 明文会话令牌。
// 令牌由 identity.SessionService 签发（sk- 前缀），库内只落摘要。
type communityTestUser struct {
	Id          int
	Username    string
	DisplayName string
	Role        int
	Token       string
}

type communityTestServer struct {
	t           *testing.T
	engine      *gin.Engine
	db          *gorm.DB
	sessions    *identity.SessionService
	emails      *identity.EmailService
	options     *platform.Options
	resourceDir string
}

// newCommunityTestServer 每个用例独立一套服务：库、目录、限流器互不串扰。
func newCommunityTestServer(t *testing.T) *communityTestServer {
	t.Helper()
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	db, err := store.Open(config.Config{SQLitePath: filepath.Join(dir, "community-test.db")})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	if err := store.Migrate(db); err != nil {
		t.Fatalf("迁移测试库失败: %v", err)
	}
	if err := db.AutoMigrate(&fixtureGatewayUserRow{}, &fixtureOptionRow{}); err != nil {
		t.Fatalf("建网关夹具表失败: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, raw := db.DB(); raw == nil {
			_ = sqlDB.Close()
		}
		// 同 main_test.go：Close 后自行 RemoveAll，规避 Windows 的
		// TempDir「目录非空」随机清理失败。
		_ = os.RemoveAll(dir)
	})

	// 会话密钥由用例名派生：非真实凭据，仅为 HMAC/加密提供确定性输入。
	keySecret := "test-only-session-key:" + t.Name()
	sessions := identity.NewSessionService(db, keySecret)
	emails := identity.NewEmailService(db)
	resourceDir := filepath.Join(dir, "resources")
	cfg := config.Config{
		ResourceDir: resourceDir,
		AvatarDir:   filepath.Join(dir, "avatars"),
	}
	server := newServer(Deps{
		Config:   cfg,
		DB:       db,
		Users:    store.NewUserStore(db),
		Sessions: sessions,
		Emails:   emails,
		Options:  platform.NewOptions(db),
	})
	engine := buildRouter(server)
	server.registerCommunityRoutes(engine)
	return &communityTestServer{t: t, engine: engine, db: db, sessions: sessions, emails: emails, options: platform.NewOptions(db), resourceDir: resourceDir}
}

// createUser 造一个账号（可指定角色/是否完成社区邮箱验证）并签发会话令牌。
func (s *communityTestServer) createUser(role int, verified bool) *communityTestUser {
	s.t.Helper()
	id := int(communityTestUserSeq.Add(1))
	username := "u" + strconv.FormatInt(time.Now().UnixNano()%1_000_000_000, 10) + strconv.Itoa(id%1000)
	row := fixtureGatewayUserRow{
		Id:          int(time.Now().UnixNano()%1_000_000) + id*1_000_000,
		Username:    username,
		DisplayName: "社区测试用户" + strconv.Itoa(id),
		Role:        role,
		Status:      platform.UserStatusEnabled,
		Group:       "default",
	}
	if err := s.db.Create(&row).Error; err != nil {
		s.t.Fatalf("创建测试账号失败: %v", err)
	}
	if verified {
		email := fmt.Sprintf("community-test-%d-%d@example.invalid", row.Id, id)
		if err := s.emails.RecordVerifiedIdentity(row.Id, email); err != nil {
			s.t.Fatalf("登记社区邮箱身份失败: %v", err)
		}
	}
	token, _, err := s.sessions.Create(row.Id, username, identity.SessionSourceWeb, "community-test")
	if err != nil {
		s.t.Fatalf("签发测试会话失败: %v", err)
	}
	return &communityTestUser{Id: row.Id, Username: username, DisplayName: row.DisplayName, Role: role, Token: token}
}

// disableUser 模拟网关侧封禁账号。
func (s *communityTestServer) disableUser(user *communityTestUser) {
	s.t.Helper()
	if err := s.db.Model(&fixtureGatewayUserRow{}).Where("id = ?", user.Id).
		Update("status", platform.UserStatusDisabled).Error; err != nil {
		s.t.Fatalf("封禁测试账号失败: %v", err)
	}
}

// setGatewayOption 写入一条网关选项（敏感词等只读配置的夹具入口）。
func (s *communityTestServer) setGatewayOption(key, value string) {
	s.t.Helper()
	if err := s.db.Where("`key` = ?", key).Delete(&fixtureOptionRow{}).Error; err != nil {
		s.t.Fatalf("清理网关选项失败: %v", err)
	}
	if err := s.db.Create(&fixtureOptionRow{Key: key, Value: value}).Error; err != nil {
		s.t.Fatalf("写入网关选项失败: %v", err)
	}
}

// do 发送 JSON 请求；user 为 nil 表示匿名。
func (s *communityTestServer) do(method, path, body string, user *communityTestUser) *httptest.ResponseRecorder {
	s.t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if user != nil {
		req.Header.Set("Authorization", "Bearer "+user.Token)
	}
	w := httptest.NewRecorder()
	s.engine.ServeHTTP(w, req)
	return w
}

// uploadResource 以 multipart 形式向帖子传资源。
func (s *communityTestServer) uploadResource(user *communityTestUser, postId int, filename string, content []byte) *httptest.ResponseRecorder {
	s.t.Helper()
	var buffer bytes.Buffer
	writer := multipart.NewWriter(&buffer)
	file, err := writer.CreateFormFile("file", filename)
	if err != nil {
		s.t.Fatalf("构造 multipart 文件失败: %v", err)
	}
	if _, err := file.Write(content); err != nil {
		s.t.Fatalf("写入 multipart 内容失败: %v", err)
	}
	if err := writer.Close(); err != nil {
		s.t.Fatalf("收尾 multipart 失败: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/community/posts/"+strconv.Itoa(postId)+"/resources", &buffer)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if user != nil {
		req.Header.Set("Authorization", "Bearer "+user.Token)
	}
	w := httptest.NewRecorder()
	s.engine.ServeHTTP(w, req)
	return w
}

// resourceFilesOnDisk 列出资源目录中的落盘文件名。
func (s *communityTestServer) resourceFilesOnDisk() []string {
	s.t.Helper()
	entries, err := os.ReadDir(s.resourceDir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		s.t.Fatalf("读取资源目录失败: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// quotaBytes 读取配额账本某一行（scope: store.CommunityQuotaScope*）的指定列。
func (s *communityTestServer) quotaBytes(scope string, userID int, column string) int64 {
	s.t.Helper()
	var value int64
	if err := s.db.Table("community_resource_quota_accounts").
		Select(column).
		Where("scope = ? AND user_id = ?", scope, userID).
		Scan(&value).Error; err != nil {
		s.t.Fatalf("读取配额账本失败: %v", err)
	}
	return value
}

// seedQuotaBytes 预置配额账本一行的实占（ensureQuotaAccount 见行存在即不回填）。
func (s *communityTestServer) seedQuotaBytes(scope string, userID int, used int64) {
	s.t.Helper()
	row := store.CommunityResourceQuotaAccount{Scope: scope, UserId: userID, UsedBytes: used}
	if err := s.db.Create(&row).Error; err != nil {
		s.t.Fatalf("预置配额账本失败: %v", err)
	}
}

// createPost 用最简参数发一帖，返回帖子 id（失败直接终止用例）。
func (s *communityTestServer) createPost(user *communityTestUser, board, title, body string) int {
	s.t.Helper()
	payload, _ := json.Marshal(map[string]interface{}{"board": board, "title": title, "body": body})
	w := s.do(http.MethodPost, "/api/community/posts", string(payload), user)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"success":true`) {
		s.t.Fatalf("发帖失败: status=%d body=%s", w.Code, w.Body.String())
	}
	var created struct {
		Data struct {
			Id int `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.Data.Id < 1 {
		s.t.Fatalf("解析帖子 id 失败: %s", w.Body.String())
	}
	return created.Data.Id
}

// createComment 以最简参数发一条评论，返回评论 id（失败直接终止用例）。
func (s *communityTestServer) createComment(user *communityTestUser, postId int, body string) int {
	s.t.Helper()
	payload, _ := json.Marshal(map[string]interface{}{"body": body})
	w := s.do(http.MethodPost, "/api/community/posts/"+strconv.Itoa(postId)+"/comments", string(payload), user)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"success":true`) {
		s.t.Fatalf("评论失败: status=%d body=%s", w.Code, w.Body.String())
	}
	var created struct {
		Data struct {
			Id int `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.Data.Id < 1 {
		s.t.Fatalf("解析评论 id 失败: %s", w.Body.String())
	}
	return created.Data.Id
}

// ---------------------------------------------------------------------------
// 移植自 fork controller/community_test.go 的行为契约。
// ---------------------------------------------------------------------------

// 移植 TestCommunityPublicReadAndVerifiedWrite：匿名可读、未验证写 403、
// 服务端定作者、客户端不能伪造 status、非作者更新 404。
func TestCommunityPublicReadAndVerifiedWrite(t *testing.T) {
	server := newCommunityTestServer(t)
	unverified := server.createUser(platform.RoleCommonUser, false)
	verified := server.createUser(platform.RoleCommonUser, true)

	if w := server.do(http.MethodGet, "/api/community/posts", "", nil); w.Code != http.StatusOK {
		t.Fatalf("匿名公开列表 status=%d body=%s", w.Code, w.Body.String())
	}

	// 未验证邮箱的写请求无论全局开关如何都必须拒绝。
	w := server.do(http.MethodPost, "/api/community/posts", `{"board":"discussion","title":"未认证发帖","body":"必须被拒绝"}`, unverified)
	if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("未验证用户发帖必须被拒: status=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "邮箱认证") {
		t.Fatalf("403 文案必须指明邮箱认证门禁: %s", w.Body.String())
	}

	// 已验证用户发帖成功，作者与服务端绑定。
	body := `{"board":"discussion","title":"测试帖子","body":"正文 **内容**"}`
	w = server.do(http.MethodPost, "/api/community/posts", body, verified)
	var created struct {
		Success bool `json:"success"`
		Data    struct {
			Id           int    `json:"id"`
			AuthorUserId int    `json:"author_user_id"`
			Body         string `json:"body"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || !created.Success {
		t.Fatalf("已验证发帖失败: %s", w.Body.String())
	}
	if created.Data.AuthorUserId != verified.Id || created.Data.Body != "正文 **内容**" || created.Data.Id == 0 {
		t.Fatalf("服务端作者/正文/id 不符: %+v", created.Data)
	}

	// 客户端伪造 author_user_id/status 不生效。
	spoof := `{"board":"help","title":"修改标题","body":"修改正文","author_user_id":999999,"status":"hidden"}`
	w = server.do(http.MethodPut, "/api/community/posts/"+strconv.Itoa(created.Data.Id), spoof, verified)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("作者更新失败: %s", w.Body.String())
	}
	var post store.CommunityPost
	if err := server.db.First(&post, created.Data.Id).Error; err != nil {
		t.Fatalf("回读帖子失败: %v", err)
	}
	if post.AuthorUserId != verified.Id || post.Status != store.CommunityPostStatusVisible {
		t.Fatalf("客户端不得控制作者或状态: %+v", post)
	}

	// 非作者更新返回 404。
	other := server.createUser(platform.RoleCommonUser, true)
	w = server.do(http.MethodPut, "/api/community/posts/"+strconv.Itoa(created.Data.Id), `{"board":"help","title":"越权","body":"越权"}`, other)
	if w.Code != http.StatusNotFound {
		t.Fatalf("非作者更新 status=%d, want 404 body=%s", w.Code, w.Body.String())
	}
}

// 移植 TestCommunityResourceValidationAndDownload：扩展名与内容不符拒、
// 合法上传元数据、下载内容与安全响应头、删除后下载 404。
func TestCommunityResourceValidationAndDownload(t *testing.T) {
	server := newCommunityTestServer(t)
	user := server.createUser(platform.RoleCommonUser, true)
	postId := server.createPost(user, "resource", "资源帖", "分享一个文本资源")

	// 扩展名是图片、内容是文本 → MIME 校验拒绝。
	w := server.uploadResource(user, postId, "escape.png", []byte("not an image"))
	if strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("MIME 不符的图片必须被拒: %s", w.Body.String())
	}

	w = server.uploadResource(user, postId, "readme.txt", []byte("safe resource"))
	var uploaded struct {
		Success bool `json:"success"`
		Data    struct {
			Id          int    `json:"id"`
			DownloadURL string `json:"download_url"`
			DisplayName string `json:"display_name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &uploaded); err != nil || !uploaded.Success {
		t.Fatalf("合法资源上传失败: %s", w.Body.String())
	}
	if uploaded.Data.DisplayName != "readme.txt" || uploaded.Data.Id == 0 || uploaded.Data.DownloadURL == "" {
		t.Fatalf("资源元数据错误: %+v", uploaded.Data)
	}

	w = server.do(http.MethodGet, uploaded.Data.DownloadURL, "", nil)
	if w.Code != http.StatusOK || w.Body.String() != "safe resource" {
		t.Fatalf("资源下载失败: status=%d body=%q", w.Code, w.Body.String())
	}
	if w.Header().Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(w.Header().Get("Content-Disposition"), "readme.txt") {
		t.Fatalf("下载响应头不安全: %+v", w.Header())
	}

	w = server.do(http.MethodDelete, "/api/community/resources/"+strconv.Itoa(uploaded.Data.Id), "", user)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("资源删除失败: %s", w.Body.String())
	}
	w = server.do(http.MethodGet, uploaded.Data.DownloadURL, "", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("删除后下载 status=%d, want 404", w.Code)
	}
}

// 新增边界：上传的文件名与大小边界。
//   - 路径分隔符经 filepath.Base 中和（与 fork 同一实现），落库名不含分隔符；
//   - 文件名含 NUL 直接拒绝；
//   - 超过 50MB 拒绝且不落任何资源记录。
func TestCommunityResourceUploadNameAndSizeBoundaries(t *testing.T) {
	server := newCommunityTestServer(t)
	user := server.createUser(platform.RoleCommonUser, true)
	postId := server.createPost(user, "resource", "上传边界帖", "上传边界正文")

	// 文件名带路径分隔符：不得把目录信息带进落库的显示名。
	w := server.uploadResource(user, postId, "sub/dir/readme.txt", []byte("path payload"))
	var uploaded struct {
		Success bool `json:"success"`
		Data    struct {
			DisplayName string `json:"display_name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &uploaded); err != nil || !uploaded.Success {
		t.Fatalf("含路径分隔符的文件名应被中和后接受: %s", w.Body.String())
	}
	if uploaded.Data.DisplayName != "readme.txt" || strings.ContainsAny(uploaded.Data.DisplayName, `/\`) {
		t.Fatalf("显示名必须只剩基础文件名: %+v", uploaded.Data)
	}

	// 文件名含 NUL：必须被拒（multipart 解析或处理器校验任一层拦截都算安全），
	// 且不得新增资源记录。
	var rowsBefore int64
	if err := server.db.Model(&store.CommunityResource{}).Count(&rowsBefore).Error; err != nil {
		t.Fatalf("统计资源记录失败: %v", err)
	}
	w = server.uploadResource(user, postId, "bad\x00name.txt", []byte("nul payload"))
	if strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("NUL 文件名必须被拒: status=%d body=%s", w.Code, w.Body.String())
	}
	var rowsAfter int64
	if err := server.db.Model(&store.CommunityResource{}).Count(&rowsAfter).Error; err != nil || rowsAfter != rowsBefore {
		t.Fatalf("NUL 文件名上传不得新增资源记录: before=%d after=%d err=%v", rowsBefore, rowsAfter, err)
	}

	// 超过 50MB：拒绝且不产生资源记录、不动配额账本。
	oversize := make([]byte, communityResourceMaxSize+1024)
	w = server.uploadResource(user, postId, "big.txt", oversize)
	if strings.Contains(w.Body.String(), `"success":true`) || !strings.Contains(w.Body.String(), "50MB") {
		t.Fatalf("超 50MB 上传必须被拒: status=%d body=%s", w.Code, w.Body.String())
	}
	var rowsOversize int64
	if err := server.db.Model(&store.CommunityResource{}).Count(&rowsOversize).Error; err != nil || rowsOversize != rowsAfter {
		t.Fatalf("被拒上传不得新增资源记录: before=%d after=%d err=%v", rowsAfter, rowsOversize, err)
	}
}

// 新增边界：配额满后上传被拒，且账本实占/预留均不变。
func TestCommunityResourceQuotaFullRejectsUploadAndKeepsLedger(t *testing.T) {
	server := newCommunityTestServer(t)
	user := server.createUser(platform.RoleCommonUser, true)
	postId := server.createPost(user, "resource", "配额满帖", "配额满正文")

	server.seedQuotaBytes(store.CommunityQuotaScopeUser, user.Id, communityUserResourceLimit)

	w := server.uploadResource(user, postId, "blocked.txt", []byte("quota blocked"))
	if strings.Contains(w.Body.String(), `"success":true`) || !strings.Contains(w.Body.String(), "空间已达到上限") {
		t.Fatalf("配额满上传必须被拒: status=%d body=%s", w.Code, w.Body.String())
	}
	if got := server.quotaBytes(store.CommunityQuotaScopeUser, user.Id, "used_bytes"); got != communityUserResourceLimit {
		t.Fatalf("实占不得变化: got=%d want=%d", got, int64(communityUserResourceLimit))
	}
	if got := server.quotaBytes(store.CommunityQuotaScopeUser, user.Id, "reserved_bytes"); got != 0 {
		t.Fatalf("被拒上传不得留下预留: got=%d", got)
	}
}

// 新增边界：删除帖子后资源文件被清理、配额实占归还。
func TestCommunityDeletePostCleansResourceFilesAndReturnsQuota(t *testing.T) {
	server := newCommunityTestServer(t)
	user := server.createUser(platform.RoleCommonUser, true)
	postId := server.createPost(user, "resource", "删除清理帖", "删除清理正文")

	w := server.uploadResource(user, postId, "cleanup.txt", []byte("cleanup payload"))
	var uploaded struct {
		Success bool `json:"success"`
		Data    struct {
			Id int `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &uploaded); err != nil || !uploaded.Success {
		t.Fatalf("上传失败: %s", w.Body.String())
	}
	if files := server.resourceFilesOnDisk(); len(files) != 1 {
		t.Fatalf("上传后资源目录应有且只有一个文件: %v", files)
	}
	if got := server.quotaBytes(store.CommunityQuotaScopeUser, user.Id, "used_bytes"); got != int64(len("cleanup payload")) {
		t.Fatalf("上传后实占不符: got=%d", got)
	}

	w = server.do(http.MethodDelete, "/api/community/posts/"+strconv.Itoa(postId), "", user)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("删帖失败: %s", w.Body.String())
	}
	if files := server.resourceFilesOnDisk(); len(files) != 0 {
		t.Fatalf("删帖后资源文件必须被清理: %v", files)
	}
	if got := server.quotaBytes(store.CommunityQuotaScopeUser, user.Id, "used_bytes"); got != 0 {
		t.Fatalf("删帖后实占必须归还: got=%d", got)
	}
	if got := server.quotaBytes(store.CommunityQuotaScopeGlobal, 0, "used_bytes"); got != 0 {
		t.Fatalf("删帖后全站实占必须归还: got=%d", got)
	}
	w = server.do(http.MethodGet, "/api/community/resources/"+strconv.Itoa(uploaded.Data.Id)+"/download", "", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("删帖后资源下载 status=%d, want 404", w.Code)
	}
}
