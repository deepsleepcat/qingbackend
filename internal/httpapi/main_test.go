package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"ohmytx/community/internal/config"
	"ohmytx/community/internal/identity"
	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
	"ohmytx/community/internal/testutil"
)

// 产品协议层测试基座。每个用例独享一份临时 SQLite 库与路由实例：
// 限流器挂在 Server 上，独立实例保证用例之间互不污染（支持 -count=N）。
// 密码/用户名在运行时生成，源码不落任何凭据字面量。

const testCommunitySessionSecret = "httpapi-test-community-session-secret-0123456789abcdef"

// gatewayUserRow 是网关 users 表的测试夹具：6 列只读投影 + 登录/注册
// 必需的 password/email/aff_code/quota/inviter_id。生产代码用固定列 INSERT
// 访问该表（platform/accounts.go），这里只在测试库中建出同构列。
// role/status 带数据库默认值 1，注册 INSERT 不带这两列时即为启用普通用户。
type gatewayUserRow struct {
	Id          int            `gorm:"column:id;primaryKey"`
	Username    string         `gorm:"column:username"`
	DisplayName string         `gorm:"column:display_name"`
	Role        int            `gorm:"column:role;default:1"`
	Status      int            `gorm:"column:status;default:1"`
	Group       string         `gorm:"column:group;default:default"`
	Password    string         `gorm:"column:password"`
	Email       string         `gorm:"column:email"`
	AffCode     string         `gorm:"column:aff_code"`
	Quota       int            `gorm:"column:quota;default:0"`
	InviterId   int            `gorm:"column:inviter_id;default:0"`
	DeletedAt   gorm.DeletedAt `gorm:"index"`
}

func (gatewayUserRow) TableName() string { return "users" }

// gatewayOptionRow 是网关 options 表的测试夹具（只读）。
type gatewayOptionRow struct {
	Key   string `gorm:"column:key;primaryKey"`
	Value string `gorm:"column:value"`
}

func (gatewayOptionRow) TableName() string { return "options" }

// setOption 写入一个网关选项（测试用，社区服务本身对该表只读）。
func setOption(t *testing.T, db *gorm.DB, key, value string) {
	t.Helper()
	if err := db.Create(&gatewayOptionRow{Key: key, Value: value}).Error; err != nil {
		t.Fatalf("写入选项 %s 失败: %v", key, err)
	}
}

type testEnv struct {
	t        *testing.T
	db       *gorm.DB
	router   http.Handler
	server   *Server
	deps     Deps
	sessions *identity.SessionService
	emails   *identity.EmailService
}

// newTestRouterWithDeps 用现有依赖重建路由（用例修改 Config 后需要重建）。
func newTestRouterWithDeps(deps Deps) *gin.Engine {
	return NewRouter(deps)
}

// newTestEnv 建立隔离的测试环境：临时目录 + SQLite + 全部社区表 +
// 网关 users/options 夹具表 + 完整路由。
func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	dir := testutil.TempDir(t)
	db, err := store.Open(config.Config{SQLitePath: filepath.Join(dir, "community.db")})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	if err := store.Migrate(db); err != nil {
		t.Fatalf("迁移社区表失败: %v", err)
	}
	return newTestEnvWithDB(t, db, dir)
}

// newTestEnvWithDB 用**已迁移**的库 + 本地目录构建完整测试环境（SQLite 主路径与
// MariaDB opt-in 用例共用；调用方负责库/目录的生命周期）。
func newTestEnvWithDB(t *testing.T, db *gorm.DB, dir string) *testEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	if err := db.AutoMigrate(&gatewayUserRow{}, &gatewayOptionRow{}); err != nil {
		t.Fatalf("建网关夹具表失败: %v", err)
	}
	cfg := config.Config{
		SessionKeySecret: testCommunitySessionSecret,
		SystemName:       "铁锈工坊测试",
		AvatarDir:        filepath.Join(dir, "avatars"),
		ResourceDir:      filepath.Join(dir, "resources"),
		CloudbagDir:      filepath.Join(dir, "cloudbag"),
	}
	sessions := identity.NewSessionService(db, cfg.SessionKeySecret)
	deps := Deps{
		Config:   cfg,
		DB:       db,
		Users:    store.NewUserStore(db),
		Sessions: sessions,
		Emails:   identity.NewEmailService(db),
		Options:  platform.NewOptions(db),
		Mailer:   platform.NewMailer(cfg.SMTP, cfg.SystemName),
	}
	server := newServer(deps)
	testRateLimitReset = func() { server.limiter.resetForTest() }
	env := &testEnv{t: t, db: db, router: buildRouter(server), server: server, deps: deps, sessions: sessions, emails: deps.Emails}
	return env
}

func newLegacyTestEnv(t *testing.T) *testEnv {
	t.Helper()
	env := newTestEnv(t)
	router := env.router.(*gin.Engine)
	env.server.registerCommunityRoutes(router)
	env.server.RegisterRenovationCommunityRoutes(router)
	router.POST("/api/auth/register", env.server.CriticalRateLimit(), env.server.TurnstileCheck(), env.server.BizRegister)
	router.POST("/api/usage", env.server.BizAuth(), env.server.ReportUsage)
	return env
}

// seedUser 直接向 users 夹具表插入账号，返回 id。role/status 传 0 时用启用普通用户。
func (e *testEnv) seedUser(username, password string, role, status int) int {
	e.t.Helper()
	if role == 0 {
		role = platform.RoleCommonUser
	}
	if status == 0 {
		status = platform.UserStatusEnabled
	}
	hash, err := platform.HashPassword(password)
	if err != nil {
		e.t.Fatalf("哈希测试密码失败: %v", err)
	}
	row := gatewayUserRow{
		Username:    username,
		DisplayName: username,
		Role:        role,
		Status:      status,
		Group:       "default",
		Password:    hash,
		AffCode:     "t" + strconv.Itoa(int(time.Now().UnixNano()%1_000_000)),
	}
	if err := e.db.Create(&row).Error; err != nil {
		e.t.Fatalf("插入测试账号失败: %v", err)
	}
	return row.Id
}

// newTestPwd 运行时生成测试密码（8~20 位、唯一），避免源码出现凭据字面量。
func newTestPwd() string {
	return "Test" + strconv.FormatInt(time.Now().UnixNano()%1_000_000_000_000, 10)
}

// newTestUser 生成唯一测试用户名（<=12 字符），保证 -count=N 可重复执行。
func newTestUser() string {
	return "u" + strconv.FormatInt(time.Now().UnixNano()%1_000_000_000, 10)
}

func regBody(username, password string) string {
	return fmt.Sprintf(`{"username":"%s","password":"%s"}`, username, password)
}

type authResp struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Data    struct {
		Token string `json:"token"`
		User  struct {
			Id       int    `json:"id"`
			Username string `json:"username"`
		} `json:"user"`
	} `json:"data"`
}

func doJSON(t *testing.T, r http.Handler, method, path, body, token string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func (e *testEnv) loginNewAccount(t *testing.T, username, password string) authResp {
	t.Helper()
	id := e.seedUser(username, password, 0, 0)
	w := doJSON(t, e.router, http.MethodPost, "/api/auth/login", regBody(username, password), "")
	var resp authResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("登录响应解析失败: %v body=%s", err, w.Body.String())
	}
	if w.Code != http.StatusOK || !resp.Success || resp.Data.Token == "" || resp.Data.User.Id != id {
		t.Fatalf("网关账号登录失败: status=%d message=%s", w.Code, resp.Message)
	}
	return resp
}
