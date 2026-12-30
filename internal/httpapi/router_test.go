package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"ohmytx/community/internal/config"
	"ohmytx/community/internal/version"
)

func newTestRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	return NewRouter(Deps{Config: config.Config{}})
}

func TestHealthShapeMatchesDesktopContract(t *testing.T) {
	router := newTestEnv(t).router
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("健康检查应返回 200，实际 %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("健康检查响应不是 JSON: %v", err)
	}
	if body["ok"] != true {
		t.Fatalf("健康检查必须返回 ok=true，实际: %v", body)
	}
	if body["message"] != "ok" {
		t.Fatalf("健康检查 message 契约不符: %v", body)
	}
	if _, hasVersion := body["version"]; !hasVersion {
		t.Fatalf("健康检查必须带 version 字段")
	}
	if _, wrapped := body["data"]; wrapped {
		t.Fatalf("健康检查是裸响应，不应包 envelope")
	}
	if version.Version == "" {
		t.Fatalf("版本号不能为空")
	}
}

func TestCloudBagOnlyRoutes(t *testing.T) {
	for _, route := range newTestRouter().Routes() {
		path := route.Path
		switch path {
		case "/health", "/api/me", "/api/avatar", "/api/avatar/:name",
			"/api/auth/login", "/api/auth/logout", "/api/auth/verification", "/api/auth/email/bind":
			continue
		}
		if !strings.HasPrefix(path, "/api/community/cloudbag/") {
			t.Errorf("unexpected public route: %s %s", route.Method, path)
		}
	}

	env := newTestEnv(t)
	owner := cloudBagVerifiedUser(t, env)
	w := doJSON(t, env.router, http.MethodGet, "/api/community/cloudbag/repos?mine=1", "", owner.Token)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("gateway account could not access CloudBag: %d %s", w.Code, w.Body.String())
	}
	for _, route := range []struct{ method, path string }{
		{http.MethodPost, "/api/auth/register"},
		{http.MethodPost, "/api/usage"},
		{http.MethodGet, "/api/community/posts"},
		{http.MethodPost, "/api/community/posts/1/comments"},
		{http.MethodGet, "/api/community/resources/1/download"},
		{http.MethodGet, "/api/community/moderation/posts"},
		{http.MethodGet, "/api/community/dashboard"},
		{http.MethodGet, "/api/community/account/profile"},
	} {
		resp := doJSON(t, env.router, route.method, route.path, "", owner.Token)
		if resp.Code != http.StatusNotFound {
			t.Errorf("retired route %s %s: got %d, want 404", route.method, route.path, resp.Code)
		}
	}
}

func TestSecurityHeadersAndRequestID(t *testing.T) {
	router := newTestRouter()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	router.ServeHTTP(rec, req)

	headers := rec.Header()
	if headers.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("缺少 X-Content-Type-Options")
	}
	if headers.Get("X-Frame-Options") != "DENY" {
		t.Fatalf("缺少 X-Frame-Options")
	}
	if !strings.Contains(headers.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatalf("缺少 CSP frame-ancestors")
	}
	if headers.Get(requestIDHeader) == "" {
		t.Fatalf("缺少请求 id 响应头")
	}
}

// TestCORSIgnoresUnlistedOrigins 保证默认（同源部署）不会给任意来源发 CORS 放行头。
func TestCORSIgnoresUnlistedOrigins(t *testing.T) {
	router := newTestRouter()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Header.Set("Origin", "https://evil.example")
	router.ServeHTTP(rec, req)

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("未列入白名单的来源不应获得放行，实际: %q", got)
	}
}

func TestCORSAllowsConfiguredOrigin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := NewRouter(Deps{Config: config.Config{CORSOrigins: []string{"https://community.example"}}})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodOptions, "/health", nil)
	req.Header.Set("Origin", "https://community.example")
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("预检请求应返回 204，实际 %d", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://community.example" {
		t.Fatalf("白名单来源应获得放行，实际: %q", got)
	}
}

// clientIPProbe 把 c.ClientIP() 的取值暴露出来，用于验证 gin 的
// 受信任代理配置（所有按 IP 限流都依赖这个值）。
func clientIPProbe(trustProxy bool) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := NewRouter(Deps{Config: config.Config{TrustProxy: trustProxy}})
	router.GET("/__ip_probe", func(c *gin.Context) {
		c.String(http.StatusOK, c.ClientIP())
	})
	return router
}

// TestClientIPIgnoresForwardedHeaderByDefault 未开启 TRUST_PROXY_HEADERS 时，
// 伪造 X-Forwarded-For 不能改变 ClientIP()，否则逐请求换头即可绕过限流。
func TestClientIPIgnoresForwardedHeaderByDefault(t *testing.T) {
	router := clientIPProbe(false)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/__ip_probe", nil)
	req.Header.Set("X-Forwarded-For", "203.0.113.7, 10.0.0.1")
	req.Header.Set("X-Real-IP", "203.0.113.8")
	router.ServeHTTP(rec, req)

	if rec.Body.String() == "203.0.113.7" || rec.Body.String() == "203.0.113.8" {
		t.Fatalf("直连场景不得采信转发头，ClientIP=%q", rec.Body.String())
	}
	if rec.Body.String() != "192.0.2.1" {
		t.Fatalf("ClientIP 应取 TCP 对端地址，实际 %q", rec.Body.String())
	}
}

// TestClientIPTustsLoopbackProxyWhenEnabled 开启 TRUST_PROXY_HEADERS 后，
// 仅环回上的反代提供的 X-Forwarded-For 生效（同机分流部署形态）。
func TestClientIPTustsLoopbackProxyWhenEnabled(t *testing.T) {
	router := clientIPProbe(true)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/__ip_probe", nil)
	req.RemoteAddr = "127.0.0.1:51000"
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	router.ServeHTTP(rec, req)

	if rec.Body.String() != "203.0.113.7" {
		t.Fatalf("信任代理时应采用反代提供的 X-Forwarded-For，实际 %q", rec.Body.String())
	}
}
