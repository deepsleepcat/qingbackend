package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"ohmytx/community/internal/identity"
	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
)

func TestLocalRegistrationAtomic(t *testing.T) {
	e := newTestEnv(t)
	e.deps.Config.LocalMode = true
	r := NewRouter(e.deps)
	register := func(name, email string, want bool) {
		t.Helper()
		body := fmt.Sprintf(`{"username":%q,"password":"test-pass-123","email":%q}`, name, email)
		w := doJSON(t, r, "POST", "/api/auth/register", body, "")
		var result struct{ Success bool }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Success != want {
			t.Fatalf("unexpected registration result for %s: %d, success=%v", name, w.Code, result.Success)
		}
	}
	register("first", "test@example.org", true)
	register("second", "TEST@example.org", false)
	register("second", "", true)
	if err := e.db.Exec(`CREATE TRIGGER reject_email BEFORE INSERT ON community_account_emails BEGIN SELECT RAISE(ABORT, 'test'); END`).Error; err != nil {
		t.Fatal(err)
	}
	register("third", "", false)
	if err := e.db.Exec(`DROP TRIGGER reject_email`).Error; err != nil {
		t.Fatal(err)
	}
	register("third", "", true)
}

func TestLocalAuthRemainsUnlimited(t *testing.T) {
	e := newTestEnv(t)
	e.deps.Config.LocalMode = true
	r := NewRouter(e.deps)
	for _, path := range []string{"/api/auth/login", "/api/auth/register"} {
		for i := 0; i <= criticalRateLimitNum; i++ {
			if w := doJSON(t, r, "POST", path, "{}", ""); w.Code != 200 {
				t.Fatalf("%s request %d: %d", path, i+1, w.Code)
			}
		}
	}
}

// 产品协议层（/api/auth/*、/api/me）契约回归。
// 移植自 new-api/controller/biz_auth_test.go；依赖 cookie 会话与网关
// tokens 表的断言改为社区会话服务（community_sessions）路径。

func TestBizRegisterAndLogin(t *testing.T) {
	env := newLegacyTestEnv(t)
	pwd := newTestPwd()
	username := newTestUser()

	// 注册成功并签发 sk- 令牌
	w := doJSON(t, env.router, "POST", "/api/auth/register", regBody(username, pwd), "")
	if w.Code != http.StatusOK {
		t.Fatalf("register status = %d, body = %s", w.Code, w.Body.String())
	}
	var resp authResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("register response parse: %v", err)
	}
	if !resp.Success {
		t.Fatalf("register failed: %s", resp.Message)
	}
	if !strings.HasPrefix(resp.Data.Token, "sk-") {
		t.Fatalf("register token should start with sk-, got %q", resp.Data.Token)
	}
	if resp.Data.User.Id == 0 || resp.Data.User.Username != username {
		t.Fatalf("register user info wrong: %+v", resp.Data.User)
	}
	regToken := resp.Data.Token

	// 重复用户名注册失败
	w = doJSON(t, env.router, "POST", "/api/auth/register", regBody(username, pwd), "")
	var dup authResp
	_ = json.Unmarshal(w.Body.Bytes(), &dup)
	if dup.Success {
		t.Fatal("duplicate username should fail")
	}

	// 登录成功并签发新的专用社区会话令牌，绝不复用注册令牌。
	w = doJSON(t, env.router, "POST", "/api/auth/login", regBody(username, pwd), "")
	var login authResp
	if err := json.Unmarshal(w.Body.Bytes(), &login); err != nil {
		t.Fatalf("login response parse: %v", err)
	}
	if !login.Success {
		t.Fatalf("login failed: %s", login.Message)
	}
	if login.Data.Token == regToken {
		t.Fatal("login must issue a new dedicated community session token")
	}
	if _, err := env.sessions.Validate(regToken); err != nil {
		t.Fatalf("registration token should be a valid community session: %v", err)
	}
	if _, err := env.sessions.Validate(login.Data.Token); err != nil {
		t.Fatalf("login token should be a valid community session: %v", err)
	}

	// 注销当前会话后，同一令牌不能再访问社区资料接口。
	w = doJSON(t, env.router, "POST", "/api/auth/logout", "", login.Data.Token)
	var logout struct {
		Success bool `json:"success"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &logout)
	if !logout.Success {
		t.Fatalf("logout failed: %s", w.Body.String())
	}
	w = doJSON(t, env.router, "GET", "/api/me", "", login.Data.Token)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("logged-out token should be rejected, got %d body=%s", w.Code, w.Body.String())
	}

	// 错误密码
	w = doJSON(t, env.router, "POST", "/api/auth/login", regBody(username, "wrong-"+pwd), "")
	var badLogin authResp
	_ = json.Unmarshal(w.Body.Bytes(), &badLogin)
	if badLogin.Success {
		t.Fatal("wrong password should fail")
	}
	// 统一文案：不泄露用户是否存在
	if badLogin.Message != "用户名或密码错误，或用户已被封禁" {
		t.Fatalf("wrong password message = %q, want unified message", badLogin.Message)
	}

	// 不存在的用户
	w = doJSON(t, env.router, "POST", "/api/auth/login", regBody("nobody", pwd), "")
	var noUser authResp
	_ = json.Unmarshal(w.Body.Bytes(), &noUser)
	if noUser.Success {
		t.Fatal("unknown user should fail")
	}

	// 登录令牌可调 /api/me
	w = doJSON(t, env.router, "GET", "/api/me", "", regToken)
	var me struct {
		Success bool           `json:"success"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &me); err != nil {
		t.Fatalf("me response parse: %v", err)
	}
	if !me.Success {
		t.Fatalf("me failed: %s", w.Body.String())
	}
	if me.Data["username"] != username {
		t.Fatalf("me username = %v, want %s", me.Data["username"], username)
	}
	if me.Data["id"].(float64) != float64(resp.Data.User.Id) {
		t.Fatalf("me id mismatch: %v", me.Data["id"])
	}
	// 白名单响应：敏感字段必须不存在（而非空值）
	for _, field := range []string{"password", "original_password", "verification_code", "access_token", "aff_code", "setting", "remark"} {
		if _, has := me.Data[field]; has {
			t.Fatalf("me response must not contain field %q, got %v", field, me.Data[field])
		}
	}

	// 无令牌调 /api/me → 401
	w = doJSON(t, env.router, "GET", "/api/me", "", "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("me without token status = %d, want 401", w.Code)
	}

	// 伪造令牌 → 401
	w = doJSON(t, env.router, "GET", "/api/me", "", "sk-forgedinvalidtoken")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("me with forged token status = %d, want 401", w.Code)
	}

	// 无 sk- 前缀的原始 key（Bearer xxx）也应有效（后端解析兼容）
	rawKey := strings.TrimPrefix(regToken, "sk-")
	w = doJSON(t, env.router, "GET", "/api/me", "", rawKey)
	var meRaw struct {
		Success bool `json:"success"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &meRaw)
	if !meRaw.Success {
		t.Fatalf("me with raw key should succeed, body = %s", w.Body.String())
	}

	// scheme 大小写不敏感（bearer 小写）与多余空白兼容
	lowerReq := httptest.NewRequest("GET", "/api/me", nil)
	lowerReq.Header.Set("Authorization", "bearer "+regToken)
	lowerW := httptest.NewRecorder()
	env.router.ServeHTTP(lowerW, lowerReq)
	var meLower struct {
		Success bool `json:"success"`
	}
	_ = json.Unmarshal(lowerW.Body.Bytes(), &meLower)
	if !meLower.Success {
		t.Fatalf("me with lowercase bearer should succeed, body = %s", lowerW.Body.String())
	}

	// 非 Bearer scheme 拒绝
	basicReq := httptest.NewRequest("GET", "/api/me", nil)
	basicReq.Header.Set("Authorization", "Basic "+regToken)
	basicW := httptest.NewRecorder()
	env.router.ServeHTTP(basicW, basicReq)
	if basicW.Code != http.StatusUnauthorized {
		t.Fatalf("me with Basic scheme status = %d, want 401", basicW.Code)
	}
}

func TestVersionedSessionReadsUserOnce(t *testing.T) {
	env := newLegacyTestEnv(t)
	if err := env.db.Exec("ALTER TABLE users ADD COLUMN auth_version INTEGER NOT NULL DEFAULT 1").Error; err != nil {
		t.Fatal(err)
	}
	username := newTestUser()
	id := env.seedUser(username, newTestPwd(), 0, 0)
	account, err := platform.GetOperationsUser(env.db, id)
	if err != nil {
		t.Fatal(err)
	}
	token, err := env.sessions.CreateVerified(context.Background(), account, identity.SessionSourceDesktop)
	if err != nil {
		t.Fatal(err)
	}

	var userReads int
	queries := env.db.Callback().Query()
	const countReads = "test:versioned_session_user_reads"
	if err := queries.After("gorm:after_query").Register(countReads, func(tx *gorm.DB) {
		if tx.Statement.Table == "users" {
			userReads++
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := queries.Remove(countReads); err != nil {
			t.Error(err)
		}
	})

	w := doJSON(t, env.router, http.MethodGet, "/api/me", "", token)
	var me struct {
		Success bool `json:"success"`
		Data    struct {
			ID       int    `json:"id"`
			Username string `json:"username"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &me); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || !me.Success || me.Data.ID != id || me.Data.Username != username {
		t.Fatalf("/api/me returned unexpected identity (HTTP %d)", w.Code)
	}
	if userReads != 1 {
		t.Errorf("/api/me user reads=%d; want 1", userReads)
	}
	userReads = 0
	w = doJSON(t, env.router, http.MethodGet, "/api/community/posts", "", token)
	if w.Code != http.StatusOK || userReads != 1 {
		t.Fatalf("/api/community/posts: status=%d, user reads=%d; want 200, 1", w.Code, userReads)
	}

	for _, tc := range []struct {
		name   string
		patch  map[string]any
		status int
	}{
		{"banned", map[string]any{"status": platform.UserStatusDisabled}, http.StatusUnauthorized},
		{"unbanned", map[string]any{"status": platform.UserStatusEnabled}, http.StatusOK},
		{"deleted", map[string]any{"deleted_at": time.Now()}, http.StatusUnauthorized},
		{"restored", map[string]any{"deleted_at": nil}, http.StatusOK},
		{"stale", map[string]any{"auth_version": account.AuthVersion + 1}, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := env.db.Unscoped().Model(&gatewayUserRow{}).Where("id = ?", id).Updates(tc.patch).Error; err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{"/api/me", "/api/community/posts"} {
				userReads = 0
				w := doJSON(t, env.router, http.MethodGet, path, "", token)
				if w.Code != tc.status || userReads != 1 {
					t.Fatalf("%s: status=%d, user reads=%d; want %d, 1", path, w.Code, userReads, tc.status)
				}
				if tc.status == http.StatusUnauthorized {
					want := "令牌无效"
					if path == "/api/me" {
						want += "：" + identity.ErrSessionUnavailable.Error()
					}
					assertSessionResponse(t, w, tc.status, want)
				}
			}
		})
	}
}

func TestLegacySessionAccountChecks(t *testing.T) {
	env := newLegacyTestEnv(t)
	username := newTestUser()
	id := env.seedUser(username, newTestPwd(), 0, 0)
	legacyToken, _, err := env.sessions.Create(id, username, identity.SessionSourceDesktop, "")
	if err != nil {
		t.Fatal(err)
	}
	account, err := platform.GetOperationsUser(env.db, id)
	if err != nil {
		t.Fatal(err)
	}
	zeroToken, err := env.sessions.CreateVerified(context.Background(), account, identity.SessionSourceDesktop)
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{legacyToken, zeroToken} {
		assertSessionResponse(t, doJSON(t, env.router, http.MethodGet, "/api/me", "", token), http.StatusOK, "")
	}
	if err := env.db.Exec("ALTER TABLE users ADD COLUMN auth_version INTEGER NOT NULL DEFAULT 0").Error; err != nil {
		t.Fatal(err)
	}
	assertSessionResponse(t, doJSON(t, env.router, http.MethodGet, "/api/me", "", zeroToken), http.StatusOK, "")
	if err := env.db.Exec("UPDATE users SET auth_version = 1, status = ? WHERE id = ?", platform.UserStatusDisabled, id).Error; err != nil {
		t.Fatal(err)
	}
	assertSessionResponse(t, doJSON(t, env.router, http.MethodGet, "/api/me", "", legacyToken), http.StatusForbidden, "用户已被封禁")
	assertSessionResponse(t, doJSON(t, env.router, http.MethodGet, "/api/community/posts", "", legacyToken), http.StatusForbidden, "用户已被封禁或不存在")
	if err := env.db.Exec("UPDATE users SET status = ? WHERE id = ?", platform.UserStatusEnabled, id).Error; err != nil {
		t.Fatal(err)
	}
	assertSessionResponse(t, doJSON(t, env.router, http.MethodGet, "/api/me", "", zeroToken), http.StatusUnauthorized, "令牌无效："+identity.ErrSessionUnavailable.Error())
	if err := env.db.Delete(&gatewayUserRow{}, id).Error; err != nil {
		t.Fatal(err)
	}
	assertSessionResponse(t, doJSON(t, env.router, http.MethodGet, "/api/me", "", legacyToken), http.StatusUnauthorized, "用户不存在")
	assertSessionResponse(t, doJSON(t, env.router, http.MethodGet, "/api/community/posts", "", legacyToken), http.StatusForbidden, "用户已被封禁或不存在")
}

func assertSessionResponse(t *testing.T, w *httptest.ResponseRecorder, status int, message string) {
	t.Helper()
	var response struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if w.Code != status || response.Message != message {
		t.Fatalf("status=%d, message=%q; want %d, %q", w.Code, response.Message, status, message)
	}
}

func TestBizRegisterBadInput(t *testing.T) {
	env := newLegacyTestEnv(t)
	pwd := newTestPwd()

	cases := []struct {
		name string
		body string
	}{
		{"empty username", regBody("", pwd)},
		{"short password", regBody("bob", "short")},
		// 与 fork 的 validator 边界对齐：username max=12 rune、password max=20 rune。
		{"long username", regBody(strings.Repeat("u", 13), pwd)},
		{"long password", regBody("bob", strings.Repeat("p", 21))},
		{"invalid json", `{not json`},
		{"empty body", ``},
		// 请求体超 64KB 上限（MaxBytesReader 截断未闭合 JSON → 解码失败被拒，不 5xx）
		{"oversized body", `{"username":"a","password":"` + strings.Repeat("b", 70000)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := doJSON(t, env.router, "POST", "/api/auth/register", tc.body, "")
			var resp struct {
				Success bool `json:"success"`
			}
			_ = json.Unmarshal(w.Body.Bytes(), &resp)
			if resp.Success {
				t.Fatalf("register should fail for %s, body = %s", tc.name, w.Body.String())
			}
		})
	}
}

// TestBizRegisterWithRequiredEmailVerification 邮箱验证开启时：缺验证码拒绝；
// 带有效验证码注册成功后，邮箱身份落在社区自有表（community_account_emails），
// /api/me 的 email/email_verified 即来源于此（而非网关 users.email）。
func TestBizRegisterWithRequiredEmailVerification(t *testing.T) {
	env := newLegacyTestEnv(t)
	setOption(t, env.db, platform.OptionEmailVerificationEnabled, "true")

	username := newTestUser()
	password := newTestPwd()

	// 缺验证码必须拒绝
	w := doJSON(t, env.router, "POST", "/api/auth/register", regBody(username, password), "")
	var missing struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &missing)
	if missing.Success {
		t.Fatal("register without verification code should fail when email verification is on")
	}
	if missing.Message != "管理员开启了邮箱验证，请输入邮箱地址和验证码" {
		t.Fatalf("missing code message = %q", missing.Message)
	}

	// 换一个用户名，签发验证码后注册成功
	username = newTestUser()
	email := "register-" + strconv.FormatInt(time.Now().UnixNano(), 10) + "@example.invalid"
	code, err := platform.GenerateVerificationCode(12)
	if err != nil {
		t.Fatalf("generate verification code: %v", err)
	}
	if err := env.emails.IssueCode(email, identity.EmailVerificationPurpose, code); err != nil {
		t.Fatalf("issue registration verification: %v", err)
	}
	body := fmt.Sprintf(`{"username":"%s","password":"%s","email":"%s","verification_code":"%s"}`, username, password, email, code)
	w = doJSON(t, env.router, http.MethodPost, "/api/auth/register", body, "")
	var registered authResp
	if err := json.Unmarshal(w.Body.Bytes(), &registered); err != nil || !registered.Success {
		t.Fatalf("verified registration failed: body=%s err=%v", w.Body.String(), err)
	}
	identityRow, err := env.emails.Identity(registered.Data.User.Id)
	if err != nil {
		t.Fatalf("registration should persist a community email identity: %v", err)
	}
	if identityRow.Email != email || identityRow.VerifiedAt == 0 {
		t.Fatalf("community email identity wrong: %+v", identityRow)
	}
	// 注册后能立即登录（注册即用契约）
	w = doJSON(t, env.router, "POST", "/api/auth/login", regBody(username, password), "")
	var login authResp
	_ = json.Unmarshal(w.Body.Bytes(), &login)
	if !login.Success {
		t.Fatalf("registered account should be able to log in immediately: %s", login.Message)
	}
	// /api/me 的邮箱字段来自社区邮箱身份表
	w = doJSON(t, env.router, "GET", "/api/me", "", registered.Data.Token)
	var me struct {
		Success bool `json:"success"`
		Data    struct {
			Email         string `json:"email"`
			EmailVerified bool   `json:"email_verified"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &me)
	if !me.Success || me.Data.Email != email || !me.Data.EmailVerified {
		t.Fatalf("me should expose the verified community email: body=%s", w.Body.String())
	}
}

func TestBizEmailVerificationSendFailureCleansUpCode(t *testing.T) {
	env := newTestEnv(t)
	// The fixture mailer has no SMTP configuration, so Send fails without any network I/O.
	const email = "recipient@example.invalid"
	const purpose = identity.EmailVerificationPurpose
	unrelated := []struct{ email, purpose, code string }{
		{email, "other-purpose", "fixture-other-purpose"},
		{"other@example.invalid", purpose, "fixture-other-recipient"},
	}
	for _, v := range unrelated {
		if err := env.emails.IssueCode(v.email, v.purpose, v.code); err != nil {
			t.Fatal(err)
		}
	}
	if err := env.emails.IssueCode(email, purpose, "fixture-previous-code"); err != nil {
		t.Fatal(err)
	}

	w := doJSON(t, env.router, http.MethodGet, "/api/auth/verification?email="+url.QueryEscape(" Recipient@Example.INVALID "), "", "")
	var resp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || w.Code != http.StatusOK || resp.Success ||
		resp.Message != "验证码发送失败，请检查邮件服务配置后重试" {
		t.Fatalf("expected the mail delivery failure: status=%d body=%s decode err=%v", w.Code, w.Body.String(), err)
	}

	var remaining int64
	if err := env.db.Model(&store.EmailVerification{}).Where("email = ? AND purpose = ?", email, purpose).Count(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Errorf("failed delivery left %d verification records for the normalized email and purpose", remaining)
	}
	for _, v := range unrelated {
		if ok, err := env.emails.ConsumeCode(v.email, v.purpose, v.code); err != nil || !ok {
			t.Errorf("cleanup invalidated an unrelated code for %s/%s: ok=%v err=%v", v.email, v.purpose, ok, err)
		}
	}
}

func TestBizBindEmailWithCommunitySession(t *testing.T) {
	env := newTestEnv(t)
	password := newTestPwd()
	registered := env.loginNewAccount(t, newTestUser(), password)

	email := "bind-route-" + strconv.FormatInt(time.Now().UnixNano(), 10) + "@example.invalid"
	code, err := platform.GenerateVerificationCode(12)
	if err != nil {
		t.Fatalf("generate verification code: %v", err)
	}
	if err := env.emails.IssueCode(email, identity.EmailVerificationPurpose, code); err != nil {
		t.Fatalf("issue bind verification: %v", err)
	}
	body := fmt.Sprintf(`{"email":"%s","verification_code":"%s"}`, email, code)
	w := doJSON(t, env.router, http.MethodPost, "/api/auth/email/bind", body, registered.Data.Token)
	var bound struct {
		Success bool `json:"success"`
		Data    struct {
			Email         string `json:"email"`
			EmailVerified bool   `json:"email_verified"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &bound); err != nil || !bound.Success {
		t.Fatalf("bind email failed: body=%s err=%v", w.Body.String(), err)
	}
	if bound.Data.Email != email || !bound.Data.EmailVerified {
		t.Fatalf("bind response must contain the verified email: %+v", bound.Data)
	}
}

// TestCommunitySessionLimit 移植自旧 TestCommunitySessionLimitAndLegacyTokenMigration
// 的会话上限部分；旧用例中网关 tokens 表的 legacy scope 迁移属于网关侧逻辑，
// 社区模块没有 tokens 表，不再移植。
func TestCommunitySessionLimit(t *testing.T) {
	env := newTestEnv(t)
	pwd := newTestPwd()
	registered := env.loginNewAccount(t, newTestUser(), pwd)
	for range 5 {
		if _, _, err := env.sessions.Create(registered.Data.User.Id, registered.Data.User.Username, identity.SessionSourceWeb, ""); err != nil {
			t.Fatalf("create additional community session: %v", err)
		}
	}
	if _, err := env.sessions.Validate(registered.Data.Token); err == nil {
		t.Fatal("oldest community session must be revoked after exceeding the session limit")
	}
	var sessions int64
	if err := env.db.Model(&identitySessionCount{}).Where("user_id = ?", registered.Data.User.Id).Count(&sessions).Error; err != nil || sessions != 5 {
		t.Fatalf("active community sessions=%d err=%v, want 5", sessions, err)
	}
}

// identitySessionCount 只用于统计 community_sessions 行数的投影。
type identitySessionCount struct {
	Id int `gorm:"column:id"`
}

func (identitySessionCount) TableName() string { return "community_sessions" }

// TestHardDeleteRevokesCommunitySessions 账号行被移除后，其会话立即失效
// （BizAuth 回库读账号，读不到即 401）。
func TestHardDeleteRevokesCommunitySessions(t *testing.T) {
	env := newTestEnv(t)
	pwd := newTestPwd()
	registered := env.loginNewAccount(t, newTestUser(), pwd)
	if err := env.db.Unscoped().Where("id = ?", registered.Data.User.Id).Delete(&gatewayUserRow{}).Error; err != nil {
		t.Fatalf("hard delete user: %v", err)
	}
	w := doJSON(t, env.router, "GET", "/api/me", "", registered.Data.Token)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("hard-deleted account token should be revoked, got %d body=%s", w.Code, w.Body.String())
	}
}

// TestSoftDeleteRevokesCommunitySessions 控制台注销（软删除，只设
// deleted_at、不改 status）的账号：登录拒绝且文案不泄露存在性，
// 历史签发的社区会话一并失效（三条鉴权路径都经 GetByID 回库读账号）。
func TestSoftDeleteRevokesCommunitySessions(t *testing.T) {
	env := newTestEnv(t)
	pwd := newTestPwd()
	username := newTestUser()
	registered := env.loginNewAccount(t, username, pwd)
	if err := env.db.Where("id = ?", registered.Data.User.Id).Delete(&gatewayUserRow{}).Error; err != nil {
		t.Fatalf("soft delete user: %v", err)
	}

	// 已注销账号不能用原密码再领新令牌。
	w := doJSON(t, env.router, "POST", "/api/auth/login", regBody(username, pwd), "")
	var login authResp
	if err := json.Unmarshal(w.Body.Bytes(), &login); err != nil {
		t.Fatalf("login response parse: %v", err)
	}
	if login.Success {
		t.Fatalf("soft-deleted account must not be able to log in, body=%s", w.Body.String())
	}
	if login.Message != "用户名或密码错误，或用户已被封禁" {
		t.Fatalf("soft-deleted login message = %q, want unified message", login.Message)
	}

	// 注销前签发的会话同样失效。
	w = doJSON(t, env.router, "GET", "/api/me", "", registered.Data.Token)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("soft-deleted account token should be revoked, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestGetHealth(t *testing.T) {
	env := newTestEnv(t)
	w := doJSON(t, env.router, "GET", "/health", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("health status = %d", w.Code)
	}
	var resp struct {
		Ok      bool   `json:"ok"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("health response parse: %v", err)
	}
	if !resp.Ok {
		t.Fatalf("health ok should be true, body = %s", w.Body.String())
	}
}
