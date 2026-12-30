package httpapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"math/rand"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// 头像上传与公开访问（/api/avatar）契约回归。
// 移植自 new-api/controller/biz_avatar_test.go 的桌面端（BizAuth）路径；
// 旧用例里依赖控制台 cookie 会话（/api/user/avatar、/api/user/self、
// DeleteSelf）的部分属于网关控制台能力，社区模块没有对应端点，不移植。

// tinyPNG 生成 1x1 透明 PNG（标准库编码，无外部依赖）
func tinyPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png encode: %v", err)
	}
	return buf.Bytes()
}

func multipartUpload(t *testing.T, r http.Handler, path, field, filename, token string, data []byte) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile(field, filename)
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatalf("write form file: %v", err)
	}
	mw.Close()
	req := httptest.NewRequest("POST", path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestUploadAndGetAvatar(t *testing.T) {
	env := newTestEnv(t)
	pwd := newTestPwd()
	registered := env.loginNewAccount(t, newTestUser(), pwd)
	token := registered.Data.Token

	pngData := tinyPNG(t)

	// multipart 上传成功
	w := multipartUpload(t, env.router, "/api/avatar", "file", "a.png", token, pngData)
	var up struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    struct {
			Url string `json:"url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &up); err != nil {
		t.Fatalf("upload parse: %v", err)
	}
	if !up.Success {
		t.Fatalf("upload failed: %s", up.Message)
	}
	objectKey := strings.TrimPrefix(up.Data.Url, "/api/avatar/")
	if !strings.HasPrefix(up.Data.Url, "/api/avatar/") || !avatarObjectNamePattern.MatchString(objectKey) {
		t.Fatalf("avatar url = %q, want a server-generated PNG object URL", up.Data.Url)
	}

	// 公开读取成功且 Content-Type 正确
	req := httptest.NewRequest("GET", up.Data.Url, nil)
	w2 := httptest.NewRecorder()
	env.router.ServeHTTP(w2, req)
	if w2.Code != http.StatusOK {
		t.Fatalf("get avatar status = %d, body = %s", w2.Code, w2.Body.String())
	}
	if ct := w2.Header().Get("Content-Type"); ct != "image/png" {
		t.Fatalf("get avatar content-type = %q, want image/png", ct)
	}
	if nosniff := w2.Header().Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Fatalf("get avatar nosniff header = %q, want nosniff", nosniff)
	}
	if cc := w2.Header().Get("Cache-Control"); cc != "public, max-age=31536000, immutable" {
		t.Fatalf("get avatar cache-control = %q, want immutable object cache", cc)
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(w2.Body.Bytes()))
	if err != nil || config.Width != avatarOutputSize || config.Height != avatarOutputSize {
		t.Fatalf("stored avatar should be normalized to %dx%d PNG, got %dx%d, err=%v", avatarOutputSize, avatarOutputSize, config.Width, config.Height, err)
	}
	me := doJSON(t, env.router, "GET", "/api/me", "", token)
	var meResp struct {
		Success bool `json:"success"`
		Data    struct {
			AvatarUrl string `json:"avatar_url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(me.Body.Bytes(), &meResp); err != nil || !meResp.Success || meResp.Data.AvatarUrl != up.Data.Url {
		t.Fatalf("/api/me should return the active avatar URL, body=%s err=%v", me.Body.String(), err)
	}

	// dataUrl 上传格式可用
	dataUrl := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngData)
	body := fmt.Sprintf(`{"dataUrl":"%s"}`, dataUrl)
	w = doJSON(t, env.router, "POST", "/api/avatar", body, token)
	var up2 struct {
		Success bool `json:"success"`
		Data    struct {
			Url string `json:"url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &up2); err != nil {
		t.Fatalf("dataUrl upload parse: %v", err)
	}
	if !up2.Success || up2.Data.Url == up.Data.Url {
		t.Fatalf("dataUrl upload should replace the active avatar, body=%s", w.Body.String())
	}
	oldAvatar := httptest.NewRecorder()
	env.router.ServeHTTP(oldAvatar, httptest.NewRequest("GET", up.Data.Url, nil))
	if oldAvatar.Code != http.StatusNotFound {
		t.Fatalf("replaced avatar URL should no longer resolve, got %d", oldAvatar.Code)
	}

	// 无令牌上传 → 401
	w = multipartUpload(t, env.router, "/api/avatar", "file", "a.png", "", pngData)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("upload without token status = %d, want 401", w.Code)
	}

	// Content-Length 预检：声明超限（>maxAvatarBodySize）的请求体在解析前即被拒绝
	bigReq := httptest.NewRequest("POST", "/api/avatar", bytes.NewBuffer(pngData))
	bigReq.Header.Set("Authorization", "Bearer "+token)
	bigReq.ContentLength = maxAvatarBodySize + 1
	bigW := httptest.NewRecorder()
	env.router.ServeHTTP(bigW, bigReq)
	var bigResp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(bigW.Body.Bytes(), &bigResp)
	if bigResp.Success {
		t.Fatal("oversized Content-Length should be rejected before body parse")
	}
	if !strings.Contains(bigResp.Message, "超过 2MB") {
		t.Fatalf("oversized Content-Length should say size-limit message, got %q", bigResp.Message)
	}

	// 预检阈值边界：等于 maxAvatarBodySize 的请求应放行到解析阶段
	// （返回格式错误而非"超过 2MB 限制"）
	edgeReq := httptest.NewRequest("POST", "/api/avatar", bytes.NewBuffer(pngData))
	edgeReq.Header.Set("Authorization", "Bearer "+token)
	edgeReq.ContentLength = maxAvatarBodySize
	edgeW := httptest.NewRecorder()
	env.router.ServeHTTP(edgeW, edgeReq)
	var edgeResp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(edgeW.Body.Bytes(), &edgeResp)
	if strings.Contains(edgeResp.Message, "超过 2MB") {
		t.Fatalf("body at maxAvatarBodySize should pass precheck, got %s", edgeResp.Message)
	}
}

func TestUploadAvatarRateLimit(t *testing.T) {
	env := newTestEnv(t)
	token, _ := registerAndGetToken(t, env)
	pngData := tinyPNG(t)

	// 每用户 10 次/分钟：前 10 次成功，第 11 次被限流
	for i := 0; i < 10; i++ {
		w := multipartUpload(t, env.router, "/api/avatar", "file", "a.png", token, pngData)
		var resp struct {
			Success bool `json:"success"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		if !resp.Success {
			t.Fatalf("avatar upload %d should succeed, body = %s", i+1, w.Body.String())
		}
	}
	w := multipartUpload(t, env.router, "/api/avatar", "file", "a.png", token, pngData)
	var resp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Success {
		t.Fatal("11th avatar upload should be rate limited")
	}
	if !strings.Contains(resp.Message, "频繁") {
		t.Fatalf("rate limit message wrong: %s", resp.Message)
	}
}

func TestUploadAvatarChunkedOversizeJSON(t *testing.T) {
	env := newTestEnv(t)
	token, _ := registerAndGetToken(t, env)

	// chunked（Content-Length=-1）超限 dataUrl：MaxBytesReader 截断，
	// 应返回大小文案而非格式错误
	huge := `{"dataUrl":"data:image/png;base64,` + strings.Repeat("A", 3<<20) + `"}`
	req := httptest.NewRequest("POST", "/api/avatar", strings.NewReader(huge))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.ContentLength = -1 // chunked
	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, req)
	var resp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Success {
		t.Fatal("chunked oversized dataUrl should fail")
	}
	if !strings.Contains(resp.Message, "超过 2MB") {
		t.Fatalf("chunked oversized dataUrl should say size-limit message, got %q", resp.Message)
	}
}

func TestUploadAvatarLargeDataUrl(t *testing.T) {
	env := newTestEnv(t)
	token, _ := registerAndGetToken(t, env)

	// 构造 ~2.1MB 的 PNG（真随机数据不可压缩，接近原始大小），
	// dataUrl 上传边界回归：Content-Length 预检不得误伤 dataUrl 路径
	bigImg := image.NewRGBA(image.Rect(0, 0, 750, 750))
	rng := rand.New(rand.NewSource(42))
	for i := 0; i < 750*750*4; i++ {
		bigImg.Pix[i] = byte(rng.Intn(256))
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, bigImg); err != nil {
		t.Fatalf("big png encode: %v", err)
	}
	if buf.Len() <= maxAvatarSize {
		t.Fatalf("test image too small: %d bytes, want > 2MB", buf.Len())
	}

	// 完整且小于 2MB 的 PNG 应成功；截断 PNG 虽有正确魔数也必须被真实解码拒绝。
	validImg := image.NewRGBA(image.Rect(0, 0, 512, 512))
	for i := range validImg.Pix {
		validImg.Pix[i] = byte(rng.Intn(256))
	}
	var validBuf bytes.Buffer
	if err := png.Encode(&validBuf, validImg); err != nil {
		t.Fatalf("valid png encode: %v", err)
	}
	dataUrl := "data:image/png;base64," + base64.StdEncoding.EncodeToString(validBuf.Bytes())
	body := fmt.Sprintf(`{"dataUrl":"%s"}`, dataUrl)
	w := doJSON(t, env.router, "POST", "/api/avatar", body, token)
	var up struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &up)
	if !up.Success {
		t.Fatalf("complete dataUrl avatar should succeed, got: %s", up.Message)
	}
	truncated := buf.Bytes()[:maxAvatarSize-1024]
	truncatedBody := fmt.Sprintf(`{"dataUrl":"data:image/png;base64,%s"}`, base64.StdEncoding.EncodeToString(truncated))
	w = doJSON(t, env.router, "POST", "/api/avatar", truncatedBody, token)
	_ = json.Unmarshal(w.Body.Bytes(), &up)
	if up.Success || !strings.Contains(up.Message, "图片无效") {
		t.Fatalf("truncated PNG should be rejected, got: %s", up.Message)
	}

	// 超过 2MB 的图 dataUrl 应被大小检查拒绝（不是格式错误）
	dataUrl2 := "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
	body2 := fmt.Sprintf(`{"dataUrl":"%s"}`, dataUrl2)
	w = doJSON(t, env.router, "POST", "/api/avatar", body2, token)
	var up2 struct {
		Success bool `json:"success"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &up2)
	if up2.Success {
		t.Fatal("dataUrl upload over 2MB should fail")
	}
}

func TestUploadAvatarRejectsInvalid(t *testing.T) {
	env := newTestEnv(t)
	pwd := newTestPwd()
	registered := env.loginNewAccount(t, newTestUser(), pwd)
	token := registered.Data.Token

	// 非图片内容
	w := multipartUpload(t, env.router, "/api/avatar", "file", "evil.txt", token, []byte("hello world, not an image"))
	var resp struct {
		Success bool `json:"success"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Success {
		t.Fatal("non-image upload should fail")
	}

	// 超大文件（2MB+1，PNG 魔数开头保证先通过类型嗅探再被大小拦截）
	huge := make([]byte, 2<<20+1)
	copy(huge, []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A})
	w = multipartUpload(t, env.router, "/api/avatar", "file", "huge.png", token, huge)
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Success {
		t.Fatal("oversized upload should fail")
	}

	// 非法 dataUrl
	w = doJSON(t, env.router, "POST", "/api/avatar", `{"dataUrl":"not-a-real-data-url"}`, token)
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Success {
		t.Fatal("invalid dataUrl should fail")
	}
}

func TestGetAvatarSecurity(t *testing.T) {
	env := newTestEnv(t)

	// 非法对象名、路径穿越和过短的随机键都必须拒绝。
	for _, name := range []string{"abc.png", "1.txt", "1.exe", "1", "999999.png", "..%2f..%2fcommunity.db", "1.png/../../x"} {
		req := httptest.NewRequest("GET", "/api/avatar/"+name, nil)
		w := httptest.NewRecorder()
		env.router.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Fatalf("get avatar %q status = %d, want 404", name, w.Code)
		}
	}

	// 格式合法但没有元数据的对象同样不可读取。
	missing := strings.Repeat("a", avatarObjectKeySize) + ".png"
	req := httptest.NewRequest("GET", "/api/avatar/"+missing, nil)
	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing avatar status = %d, want 404", w.Code)
	}
}

func TestUploadAvatarOverwriteRemovesOld(t *testing.T) {
	env := newTestEnv(t)
	pwd := newTestPwd()
	registered := env.loginNewAccount(t, newTestUser(), pwd)
	token := registered.Data.Token

	pngData := tinyPNG(t)
	w := multipartUpload(t, env.router, "/api/avatar", "file", "a.png", token, pngData)
	var up struct {
		Success bool `json:"success"`
		Data    struct {
			Url string `json:"url"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &up)
	if !up.Success {
		t.Fatalf("png upload failed: %s", w.Body.String())
	}
	oldKey := strings.TrimPrefix(up.Data.Url, "/api/avatar/")
	oldPath, err := avatarObjectPath(env.deps.Config.AvatarDir, oldKey)
	if err != nil {
		t.Fatalf("resolve old avatar object: %v", err)
	}
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatalf("old avatar object should exist before replacement: %v", err)
	}

	// 再传 GIF；服务端统一规范化为新 PNG 对象。
	gifData := []byte{0x47, 0x49, 0x46, 0x38, 0x39, 0x61, 0x01, 0x00, 0x01, 0x00, 0x80, 0x00, 0x00, 0x00, 0x00, 0x00, 0xFF, 0xFF, 0xFF, 0x21, 0xF9, 0x04, 0x01, 0x00, 0x00, 0x00, 0x00, 0x2C, 0x00, 0x00, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x02, 0x02, 0x44, 0x01, 0x00, 0x3B}
	w = multipartUpload(t, env.router, "/api/avatar", "file", "a.gif", token, gifData)
	var up2 struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    struct {
			Url string `json:"url"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &up2)
	if !up2.Success || up2.Data.Url == up.Data.Url {
		t.Fatalf("replacement upload failed or kept old URL: %s", w.Body.String())
	}
	if _, err := os.Stat(oldPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old avatar object should be removed after replacement, err=%v", err)
	}
	oldResponse := httptest.NewRecorder()
	env.router.ServeHTTP(oldResponse, httptest.NewRequest("GET", up.Data.Url, nil))
	if oldResponse.Code != http.StatusNotFound {
		t.Fatalf("old avatar URL should not resolve after replacement, got %d", oldResponse.Code)
	}
}
