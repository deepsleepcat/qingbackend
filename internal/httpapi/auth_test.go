package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"ohmytx/community/internal/identity"
	"ohmytx/community/internal/platform"
)

// 鉴权边界契约回归：社区 API 和产品 API 使用社区登录签发的 sk- 会话令牌；
// 网关网页登录令牌、撤销令牌和伪造令牌均不能访问这些接口。

// TestTryCommunityAuthAllowsAnonymousUserIdHeader 前端 axios 实例未登录时
// 也会固定携带 New-API-User: -1。该头不是凭证，公开读接口必须继续按匿名放行。
func TestTryCommunityAuthAllowsAnonymousUserIdHeader(t *testing.T) {
	server := &Server{}
	r := gin.New()
	r.GET("/public", server.TryCommunityAuth(), func(c *gin.Context) {
		c.String(http.StatusOK, "ok")
	})

	req := httptest.NewRequest(http.MethodGet, "/public", nil)
	req.Header.Set("New-API-User", "-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Body.String() != "ok" {
		t.Fatalf("anonymous request with default user header should pass: status=%d body=%s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/public", nil))
	if w.Code != http.StatusOK || w.Body.String() != "ok" {
		t.Fatalf("anonymous request without headers should pass: status=%d body=%s", w.Code, w.Body.String())
	}

	// 边界：带了 Authorization 头但令牌无效时，TryCommunityAuth 必须拒绝
	// 而不是放行（仓库列表是公开读接口）。
	env := newTestEnv(t)
	badW := doJSON(t, env.router, "GET", "/api/community/cloudbag/repos", "", "sk-forgedinvalidtoken")
	if badW.Code != http.StatusUnauthorized {
		t.Fatalf("request with invalid credentials should be rejected, got %d body=%s", badW.Code, badW.Body.String())
	}
}

// TestNoCommunityCacheSetsNoStoreHeader 社区路由组不能被中间层缓存。
func TestNoCommunityCacheSetsNoStoreHeader(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/community/posts", NoStore(), func(c *gin.Context) {
		c.String(http.StatusOK, "ok")
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/community/posts", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", got)
	}
}

// TestRevokedSkSessionRejectedAfterLogout 登出撤销后，同一枚 sk- 令牌
// 在社区路由上也不再被接受。
func TestRevokedSkSessionRejectedAfterLogout(t *testing.T) {
	env := newTestEnv(t)
	registered := env.loginNewAccount(t, newTestUser(), newTestPwd())

	// 登出
	w := doJSON(t, env.router, "POST", "/api/auth/logout", "", registered.Data.Token)
	if w.Code != http.StatusOK {
		t.Fatalf("logout status=%d body=%s", w.Code, w.Body.String())
	}

	// 同一令牌再访问社区路由（CommunityAuth）→ 401
	sessionReq := httptest.NewRequest(http.MethodGet, "/api/community/cloudbag/repos?mine=1", nil)
	sessionReq.Header.Set("Authorization", "Bearer "+registered.Data.Token)
	sessionW := httptest.NewRecorder()
	env.router.ServeHTTP(sessionW, sessionReq)
	if sessionW.Code != http.StatusUnauthorized {
		t.Fatalf("revoked sk- token should be rejected on community routes, got %d body=%s", sessionW.Code, sessionW.Body.String())
	}
	// 产品协议层同样拒绝
	meW := doJSON(t, env.router, "GET", "/api/me", "", registered.Data.Token)
	if meW.Code != http.StatusUnauthorized {
		t.Fatalf("revoked sk- token should be rejected on /api/me, got %d", meW.Code)
	}
}

// TestCommunityAuthAcceptsCommunitySession 社区路由只接受社区登录 API 签发的会话令牌。
func TestCommunityAuthAcceptsCommunitySession(t *testing.T) {
	env := newTestEnv(t)
	registered := env.loginNewAccount(t, newTestUser(), newTestPwd())

	req := httptest.NewRequest(http.MethodGet, "/api/community/cloudbag/repos", nil)
	req.Header.Set("Authorization", "Bearer "+registered.Data.Token)
	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("社区会话应当被接受，got %d body=%s", w.Code, w.Body.String())
	}

	jwtReq := httptest.NewRequest(http.MethodGet, "/api/community/cloudbag/repos", nil)
	jwtReq.Header.Set("Authorization", "Bearer eyJhbGciOiJIUzI1NiJ9.invalid.signature")
	jwtW := httptest.NewRecorder()
	env.router.ServeHTTP(jwtW, jwtReq)
	if jwtW.Code != http.StatusUnauthorized {
		t.Fatalf("网关网页登录令牌应被拒绝，got %d body=%s", jwtW.Code, jwtW.Body.String())
	}
}

// TestCommunityAuthReadsAccountFromDatabase 每次请求都回库读账号：
// 登录态有效但账号被封禁/删除后立即失效（不信任令牌里的声明）。
func TestCommunityAuthReadsAccountFromDatabase(t *testing.T) {
	env := newTestEnv(t)
	userId := env.seedUser(newTestUser(), newTestPwd(), 0, 0)
	token, _, err := env.sessions.Create(userId, "test-user", identity.SessionSourceWeb, "test")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	if err := env.db.Model(&gatewayUserRow{}).Where("id = ?", userId).Update("status", platform.UserStatusDisabled).Error; err != nil {
		t.Fatalf("disable user: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/community/cloudbag/repos?mine=1", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("disabled account with valid JWT should be rejected, got %d body=%s", w.Code, w.Body.String())
	}
}
