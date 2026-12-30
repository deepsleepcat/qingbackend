package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"ohmytx/community/internal/identity"
	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
)

const operationsTestOrigin = "https://community.example.test"

type operationsGatewayMock http.HandlerFunc

func (mock operationsGatewayMock) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer r.Body.Close()
	}
	w := httptest.NewRecorder()
	mock(w, r)
	return w.Result(), nil
}

type operationsTestPrincipal struct {
	gatewayUser
	token string
}

type operationsTestEnv struct {
	*testEnv
	principals map[string]gatewayUser
	selfCalls  int
}

func newOperationsTestEnv(t *testing.T) *operationsTestEnv {
	t.Helper()
	env := &operationsTestEnv{testEnv: newTestEnv(t), principals: make(map[string]gatewayUser)}
	// These RC.37 columns belong to the gateway; add them only to this temporary SQLite fixture.
	for _, column := range []string{"auth_version INTEGER NOT NULL DEFAULT 1", "access_token TEXT", "created_at INTEGER NOT NULL DEFAULT 0", "last_login_at INTEGER NOT NULL DEFAULT 0"} {
		if err := env.db.Exec("ALTER TABLE users ADD COLUMN " + column).Error; err != nil {
			t.Fatalf("extend test gateway schema: %v", err)
		}
	}
	env.deps.Config.GatewayURL = "https://gateway.example.test"
	env.deps.Config.PublicOrigin = operationsTestOrigin
	env.server = newServer(env.deps)
	env.router = buildRouter(env.server)
	env.server.gateway.Transport = operationsGatewayMock(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/user/self" {
			t.Error("unexpected gateway request")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		env.selfCalls++
		// Resolve the bearer independently of the claimed ID so the community ID check is exercised.
		user, ok := env.principals[r.Header.Get("Authorization")]
		if !ok || r.Header.Get("New-API-User") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": user})
	})
	return env
}

func (e *operationsTestEnv) account(name string, role int) operationsTestPrincipal {
	e.t.Helper()
	row := gatewayUserRow{Username: name, Role: role, Status: platform.UserStatusEnabled}
	if err := e.db.Create(&row).Error; err != nil {
		e.t.Fatalf("seed test account: %v", err)
	}
	p := operationsTestPrincipal{gatewayUser: gatewayUser{ID: row.Id, Username: name, Role: role, Status: row.Status}, token: newTestPwd()}
	e.principals["Bearer "+p.token] = p.gatewayUser
	return p
}

func (e *operationsTestEnv) request(method, path, body, origin string, claimedID int, bearer string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if claimedID != 0 {
		req.Header.Set("New-API-User", strconv.Itoa(claimedID))
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	return w
}

type operationsTestResponse struct {
	Success   bool            `json:"success"`
	Code      string          `json:"code"`
	RequestID string          `json:"request_id"`
	Data      json.RawMessage `json:"data"`
}

func expectOperationsResponse(t *testing.T, w *httptest.ResponseRecorder, status int, code string) operationsTestResponse {
	t.Helper()
	var reply operationsTestResponse
	if json.Unmarshal(w.Body.Bytes(), &reply) != nil {
		t.Fatalf("invalid JSON response (status %d)", w.Code)
	}
	if w.Code != status || reply.Code != code || reply.Success != (code == "") {
		t.Fatalf("want status=%d and code=%q; got status=%d success=%t code_matches=%t", status, code, w.Code, reply.Success, reply.Code == code)
	}
	if requestID := w.Header().Get(requestIDHeader); requestID == "" || (code != "" && reply.RequestID != requestID) {
		t.Fatal("missing or inconsistent request ID")
	}
	return reply
}

type operationsTestAccountState struct {
	Status      int
	AuthVersion int64
	AccessToken *string
	Password    string
}

func (e *operationsTestEnv) accountState(t *testing.T, userID int) operationsTestAccountState {
	t.Helper()
	var state operationsTestAccountState
	if err := e.db.Table("users").Select("status, auth_version, access_token, password").Where("id = ?", userID).Take(&state).Error; err != nil {
		t.Fatalf("read test account state: %v", err)
	}
	return state
}

func (e *operationsTestEnv) expectAudit(t *testing.T, w *httptest.ResponseRecorder, want store.OperationsAudit) {
	t.Helper()
	var events []store.OperationsAudit
	if err := e.db.Where("request_id = ?", w.Header().Get(requestIDHeader)).Find(&events).Error; err != nil {
		t.Fatalf("read audit: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("want one correlated audit row, got %d", len(events))
	}
	got := events[0]
	if got.Actor != want.Actor || got.Action != want.Action || got.TargetID != want.TargetID || got.Target != want.Target || got.Source != want.Source || got.Result != want.Result || got.Reason != want.Reason {
		t.Fatal("correlated audit row did not match the expected actor, action, target, source or outcome")
	}
}

func TestOperationsLegacyGatewaySchema(t *testing.T) {
	env := newTestEnv(t)
	if err := env.db.Exec("ALTER TABLE users ADD COLUMN access_token TEXT").Error; err != nil {
		t.Fatalf("add legacy gateway access token column: %v", err)
	}
	root := gatewayUserRow{Username: "legacy-root", Role: platform.RoleRootUser, Status: platform.UserStatusEnabled, Email: "root@example.test"}
	target := gatewayUserRow{Username: "legacy-target", Role: platform.RoleCommonUser, Status: platform.UserStatusEnabled, Email: "target@example.test"}
	for _, row := range []*gatewayUserRow{&root, &target} {
		if err := env.db.Create(row).Error; err != nil {
			t.Fatalf("seed legacy gateway user: %v", err)
		}
	}
	if err := env.db.Exec("UPDATE users SET access_token = ? WHERE id = ?", "legacy-token", target.Id).Error; err != nil {
		t.Fatalf("seed legacy gateway access token: %v", err)
	}

	login, err := platform.FindOperationsLogin(env.db, "target@example.test")
	if err != nil || login.ID != target.Id || login.AuthVersion != 0 {
		t.Fatalf("legacy email lookup failed (found=%t, version=%d)", err == nil, login.AuthVersion)
	}
	locked, err := platform.LockOperationsUser(env.db, target.Id)
	if err != nil || locked.ID != target.Id {
		t.Fatalf("legacy user lock failed (found=%t)", err == nil)
	}
	users, err := platform.ListOperationsUsers(env.db, "legacy-target", "username", "active", 0, 10)
	if err != nil || len(users) != 1 || users[0].ID != target.Id || users[0].CreatedAt != 0 || users[0].LastLoginAt != 0 {
		t.Fatalf("legacy user listing failed (count=%d, query_failed=%t)", len(users), err != nil)
	}

	wire, err := env.sessions.CreateVerified(context.Background(), login, identity.SessionSourceDesktop)
	if err != nil {
		t.Fatalf("create verified legacy session: %v", err)
	}
	if session, err := env.sessions.Validate(wire); err != nil || session.UserId != target.Id || session.UserAuthVersion == nil || *session.UserAuthVersion != 0 {
		t.Fatalf("validate verified legacy session failed (valid=%t)", err == nil)
	}

	rootUser, err := platform.GetOperationsUser(env.db, root.Id)
	if err != nil {
		t.Fatalf("load legacy root: %v", err)
	}
	if err := platform.UpdateOperationsUser(env.db, rootUser, login, "ban", ""); err != nil {
		t.Fatalf("ban legacy user: %v", err)
	}
	banned, err := platform.GetOperationsUser(env.db, target.Id)
	if err != nil {
		t.Fatalf("load banned legacy user: %v", err)
	}
	if err := platform.UpdateOperationsUser(env.db, rootUser, banned, "unban", ""); err != nil {
		t.Fatalf("unban legacy user: %v", err)
	}
	var state struct {
		AccessToken *string `gorm:"column:access_token"`
	}
	if err := env.db.Table("users").Select("access_token").Where("id = ?", target.Id).Take(&state).Error; err != nil || state.AccessToken != nil {
		t.Fatalf("legacy user mutation did not clear access token (query_failed=%t, token_present=%t)", err != nil, state.AccessToken != nil)
	}
}

func TestOperationsAuthorization(t *testing.T) {
	env := newOperationsTestEnv(t)
	admin := env.account("ops-admin", platform.RoleAdminUser)
	peer := env.account("ops-peer", platform.RoleAdminUser)
	root := env.account("ops-root", platform.RoleRootUser)
	normal := env.account("ops-normal", platform.RoleCommonUser)
	target := env.account("ops-target", platform.RoleCommonUser)

	for _, path := range []string{"/api/ops/status", "/api/ops/users", "/api/ops/audit"} {
		w := env.request(http.MethodGet, path, "", "", 0, "")
		expectOperationsResponse(t, w, http.StatusUnauthorized, "session_required")
	}
	if env.selfCalls != 0 {
		t.Fatal("anonymous reads reached the gateway")
	}

	for _, tc := range []struct {
		name, action, origin, code string
		actor                      operationsTestPrincipal
		claimedID, targetID        int
		status, gatewayCalls       int
	}{
		{"anonymous write", "ban", operationsTestOrigin, "session_required", operationsTestPrincipal{}, 0, target.ID, http.StatusUnauthorized, 0},
		{"bearer and claimed user mismatch", "ban", operationsTestOrigin, "session_required", admin, normal.ID, target.ID, http.StatusUnauthorized, 1},
		{"normal user", "ban", operationsTestOrigin, "permission_denied", normal, normal.ID, target.ID, http.StatusForbidden, 1},
		{"untrusted origin", "ban", "https://untrusted.example.test", "origin_denied", admin, admin.ID, target.ID, http.StatusForbidden, 0},
		{"equal role", "ban", operationsTestOrigin, "permission_denied", admin, admin.ID, peer.ID, http.StatusForbidden, 1},
		{"higher role", "ban", operationsTestOrigin, "permission_denied", admin, admin.ID, root.ID, http.StatusForbidden, 1},
		{"admin password reset", "reset-password", operationsTestOrigin, "permission_denied", admin, admin.ID, target.ID, http.StatusForbidden, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := env.accountState(t, tc.targetID)
			calls := env.selfCalls
			body := ""
			if tc.action == "reset-password" {
				body = fmt.Sprintf(`{"password":%q}`, newTestPwd()+newTestPwd())
			}
			path := fmt.Sprintf("/api/ops/users/%d/%s", tc.targetID, tc.action)
			w := env.request(http.MethodPost, path, body, tc.origin, tc.claimedID, tc.actor.token)
			expectOperationsResponse(t, w, tc.status, tc.code)
			if got := env.selfCalls - calls; got != tc.gatewayCalls {
				t.Errorf("gateway self calls = %d, want %d", got, tc.gatewayCalls)
			}
			if !reflect.DeepEqual(env.accountState(t, tc.targetID), before) {
				t.Fatal("denied operation changed the target account")
			}
		})
	}
}

func TestOperationsAdminMutation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failAudit bool
	}{{"ban and unban", false}, {"audit insert failure rolls back ban", true}} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOperationsTestEnv(t)
			admin := env.account("ops-admin", platform.RoleAdminUser)
			target := env.account("ops-target", platform.RoleCommonUser)
			if err := env.db.Exec("UPDATE users SET access_token = ? WHERE id = ?", target.token, target.ID).Error; err != nil {
				t.Fatalf("seed gateway access token: %v", err)
			}
			wire, session, err := env.sessions.Create(target.ID, target.Username, identity.SessionSourceDesktop, "test-device")
			if err != nil {
				t.Fatalf("seed community session: %v", err)
			}
			before := env.accountState(t, target.ID)
			post := func(action string) *httptest.ResponseRecorder {
				return env.request(http.MethodPost, fmt.Sprintf("/api/ops/users/%d/%s", target.ID, action), "", operationsTestOrigin, admin.ID, admin.token)
			}
			audit := store.OperationsAudit{Actor: admin.Username, Target: target.Username, TargetID: target.ID, Source: "web", Action: "ban"}

			if tc.failAudit {
				// Fail the last transactional write, after both the account update and session deletion.
				if err := env.db.Exec(`CREATE TRIGGER fail_success_audit BEFORE INSERT ON ohmytx_operations_audit
					WHEN NEW.result = 'success' BEGIN SELECT RAISE(ABORT, 'synthetic audit failure'); END`).Error; err != nil {
					t.Fatalf("install test audit trigger: %v", err)
				}
				w := post("ban")
				expectOperationsResponse(t, w, http.StatusServiceUnavailable, "transaction_failed")
				if !reflect.DeepEqual(env.accountState(t, target.ID), before) {
					t.Error("failed transaction changed the account state")
				}
				if got, err := env.sessions.Validate(wire); err != nil || !reflect.DeepEqual(got, session) {
					t.Error("failed transaction changed or revoked the original community session")
				}
				audit.Result, audit.Reason = "failure", "transaction_failed"
				env.expectAudit(t, w, audit)
				return
			}

			for i, action := range []string{"ban", "unban"} {
				w := post(action)
				reply := expectOperationsResponse(t, w, http.StatusOK, "")
				if string(reply.Data) != "null" {
					t.Error("successful operation should return null data")
				}
				wantStatus := platform.UserStatusDisabled
				if action == "unban" {
					wantStatus = platform.UserStatusEnabled
				}
				got := env.accountState(t, target.ID)
				if got.Status != wantStatus || got.AuthVersion != before.AuthVersion+int64(i)+1 || got.AccessToken != nil {
					t.Errorf("%s did not persist the expected status, auth version and access token revocation", action)
				}
				var count int64
				if err := env.db.Model(&store.CommunitySession{}).Where("user_id = ?", target.ID).Count(&count).Error; err != nil || count != 0 {
					t.Errorf("%s: expected no target community sessions (count=%d, query_failed=%t)", action, count, err != nil)
				}
				audit.Action, audit.Result, audit.Reason = action, "success", "applied"
				env.expectAudit(t, w, audit)
			}
		})
	}
}

func TestOperationsUsersLiteralPrefixPagination(t *testing.T) {
	env := newOperationsTestEnv(t)
	admin := env.account("ops-admin", platform.RoleAdminUser)
	first := env.account("literal%_!first", platform.RoleCommonUser)
	second := env.account("literal%_!second", platform.RoleCommonUser)
	env.account("literalX_!percent-decoy", platform.RoleCommonUser)
	env.account("literal%X!underscore-decoy", platform.RoleCommonUser)

	query := url.Values{"q": {"literal%_!"}, "limit": {"1"}}
	for _, want := range []struct {
		id     int
		cursor string
	}{{second.ID, strconv.Itoa(second.ID)}, {first.ID, ""}} {
		w := env.request(http.MethodGet, "/api/ops/users?"+query.Encode(), "", "", admin.ID, admin.token)
		reply := expectOperationsResponse(t, w, http.StatusOK, "")
		var page struct {
			Items []struct{ ID int } `json:"items"`
			Next  string             `json:"next_cursor"`
		}
		if json.Unmarshal(reply.Data, &page) != nil || len(page.Items) != 1 || page.Items[0].ID != want.id || page.Next != want.cursor {
			t.Fatalf("unexpected page for literal prefix; want only account ID %d with cursor %q", want.id, want.cursor)
		}
		query.Set("before", page.Next)
	}
}

func TestOperationsLoginFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name, path, source, code, reason string
		ambiguous                        bool
	}{
		{"intermediate desktop verification", "/api/auth/login", "desktop", "additional_auth_required", "additional_verification_or_incomplete_session", false},
		{"ambiguous desktop email", "/api/auth/login", "desktop", "invalid_credentials", "ambiguous_identity", true},
		{"ambiguous web email", "/api/user/login", "web", "invalid_credentials", "ambiguous_identity", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOperationsTestEnv(t)
			user := env.account("desktop-user", platform.RoleCommonUser)
			login := user.Username
			want := store.OperationsAudit{Action: "login", Target: user.Username, TargetID: user.ID, Source: tc.source, Result: "failure", Reason: tc.reason}
			if tc.ambiguous {
				other := env.account("desktop-other", platform.RoleCommonUser)
				login = "shared@example.test"
				if err := env.db.Exec("UPDATE users SET email = ? WHERE id IN (?, ?)", login, user.ID, other.ID).Error; err != nil {
					t.Fatalf("seed shared email: %v", err)
				}
				want.Target, want.TargetID = "", 0
			}

			env.server.gateway.Transport = operationsGatewayMock(func(w http.ResponseWriter, r *http.Request) {
				if tc.ambiguous || r.Method != http.MethodPost || r.URL.Path != "/api/user/login" {
					t.Error("unexpected gateway request")
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_, _ = w.Write([]byte(`{"success":true,"data":{"require_2fa":true}}`))
			})
			w := env.request(http.MethodPost, tc.path, regBody(login, newTestPwd()), "", 0, "")
			reply := expectOperationsResponse(t, w, http.StatusOK, tc.code)
			if len(reply.Data) != 0 && string(reply.Data) != "null" {
				t.Error("failed desktop login returned session data")
			}
			var count int64
			if err := env.db.Model(&store.CommunitySession{}).Count(&count).Error; err != nil || count != 0 {
				t.Errorf("failed desktop login: expected no community sessions (count=%d, query_failed=%t)", count, err != nil)
			}
			env.expectAudit(t, w, want)
		})
	}
}

func TestOperationsLoginCredentialRejection(t *testing.T) {
	env := newOperationsTestEnv(t)
	active := env.account("active-user", platform.RoleCommonUser)
	disabled := env.account("disabled-user", platform.RoleCommonUser)
	deleted := env.account("deleted-user", platform.RoleCommonUser)
	if err := env.db.Exec("UPDATE users SET status = ? WHERE id = ?", platform.UserStatusDisabled, disabled.ID).Error; err != nil {
		t.Fatalf("disable test user: %v", err)
	}
	if err := env.db.Exec("UPDATE users SET deleted_at = ? WHERE id = ?", time.Now(), deleted.ID).Error; err != nil {
		t.Fatalf("delete test user: %v", err)
	}
	env.server.gateway.Transport = operationsGatewayMock(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/user/login" {
			t.Error("unexpected gateway request")
		}
		w.Header().Set("Set-Cookie", "qa_only=not_a_session; Path=/")
		_, _ = w.Write([]byte(`{"success":false,"code":"AUTH_CREDENTIALS_REJECTED","message":"upstream rejection"}`))
	})
	wantPublic := map[string]any{"success": false, "code": "invalid_credentials", "message": "用户名或密码错误，或用户已被封禁"}
	for _, source := range []struct{ name, path string }{{"web", "/api/user/login"}, {"desktop", "/api/auth/login"}} {
		for _, tc := range []struct {
			login, target, reason string
			id                    int
		}{
			{active.Username, active.Username, "password_or_hash_rejected", active.ID},
			{disabled.Username, disabled.Username, "account_disabled", disabled.ID},
			{deleted.Username, deleted.Username, "account_deleted", deleted.ID},
			{"missing-user", "", "account_not_found", 0},
		} {
			t.Run(source.name+"/"+tc.reason, func(t *testing.T) {
				w := env.request(http.MethodPost, source.path, regBody(tc.login, newTestPwd()), "", 0, "")
				expectOperationsResponse(t, w, http.StatusOK, "invalid_credentials")
				var public map[string]any
				if json.Unmarshal(w.Body.Bytes(), &public) != nil {
					t.Fatal("missing public JSON")
				}
				delete(public, "request_id")
				if !reflect.DeepEqual(public, wantPublic) || len(w.Header().Values("Set-Cookie")) != 0 {
					t.Error("credential rejection exposed account details or session state")
				}
				env.expectAudit(t, w, store.OperationsAudit{Action: "login", TargetID: tc.id, Target: tc.target, Source: source.name, Result: "failure", Reason: tc.reason})
			})
		}
	}
	var count int64
	if err := env.db.Model(&store.CommunitySession{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("credential rejection must not issue a Community session (count=%d, query_failed=%t)", count, err != nil)
	}
}

func TestOperationsLoginDoesNotTrustUnmarkedOrConflictingRejection(t *testing.T) {
	const policy = `{"success":false,"message":"verification required"}`
	for _, source := range []struct{ name, path string }{{"web", "/api/user/login"}, {"desktop", "/api/auth/login"}} {
		for _, tc := range []struct {
			name, reply, code, reason string
			upstream, status          int
		}{
			{"unmarked policy", policy, "gateway_login_rejected", "gateway_rejected_credentials_or_policy", http.StatusOK, http.StatusOK},
			{"missing success", `{"code":"AUTH_CREDENTIALS_REJECTED"}`, "gateway_unavailable", "gateway_unavailable", http.StatusOK, http.StatusServiceUnavailable},
			{"conflicting success", `{"success":true,"code":"AUTH_CREDENTIALS_REJECTED"}`, "gateway_unavailable", "gateway_unavailable", http.StatusOK, http.StatusServiceUnavailable},
			{"conflicting status", `{"success":false,"code":"AUTH_CREDENTIALS_REJECTED"}`, "gateway_unavailable", "gateway_unavailable", http.StatusForbidden, http.StatusServiceUnavailable},
		} {
			t.Run(source.name+"/"+tc.name, func(t *testing.T) {
				env := newOperationsTestEnv(t)
				env.server.gateway.Transport = operationsGatewayMock(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodPost || r.URL.Path != "/api/user/login" {
						t.Error("unexpected gateway request")
					}
					w.WriteHeader(tc.upstream)
					_, _ = w.Write([]byte(tc.reply))
				})
				w := env.request(http.MethodPost, source.path, regBody("missing-user", newTestPwd()), "", 0, "")
				if source.name == "web" && tc.reply == policy {
					if w.Code != tc.status || w.Body.String() != policy || w.Header().Get(requestIDHeader) == "" {
						t.Error("web policy response must retain the gateway contract")
					}
				} else {
					expectOperationsResponse(t, w, tc.status, tc.code)
				}
				if len(w.Header().Values("Set-Cookie")) != 0 {
					t.Error("unverified gateway response returned a session cookie")
				}
				env.expectAudit(t, w, store.OperationsAudit{Action: "login", Source: source.name, Result: "failure", Reason: tc.reason})
			})
		}
	}
}

func TestOperationsLoginGatewayFailure(t *testing.T) {
	for _, source := range []struct{ name, path string }{{"web", "/api/user/login"}, {"desktop", "/api/auth/login"}} {
		for _, tc := range []struct {
			name, reason, code string
			upstream, status   int
		}{
			{"empty rate limit", "gateway_rate_limit", "rate_limited", http.StatusTooManyRequests, http.StatusTooManyRequests},
			{"bad response", "gateway_unavailable", "gateway_unavailable", http.StatusBadGateway, http.StatusServiceUnavailable},
		} {
			t.Run(source.name+"/"+tc.name, func(t *testing.T) {
				env := newOperationsTestEnv(t)
				user := env.account("login-failure-user", platform.RoleCommonUser)
				env.server.gateway.Transport = operationsGatewayMock(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodPost || r.URL.Path != "/api/user/login" {
						t.Error("unexpected gateway request")
					}
					if tc.upstream == http.StatusTooManyRequests {
						w.Header().Set("Retry-After", "60")
					}
					w.WriteHeader(tc.upstream)
				})
				w := env.request(http.MethodPost, source.path, regBody(user.Username, newTestPwd()), "", 0, "")
				expectOperationsResponse(t, w, tc.status, tc.code)
				if tc.upstream == http.StatusTooManyRequests && w.Header().Get("Retry-After") != "60" {
					t.Error("missing upstream retry window")
				}
				env.expectAudit(t, w, store.OperationsAudit{Action: "login", Target: user.Username, TargetID: user.ID, Source: source.name, Result: "failure", Reason: tc.reason})
			})
		}
	}
}

func TestOperationsLoginDatabaseLookupFailure(t *testing.T) {
	for _, source := range []struct{ name, path string }{{"web", "/api/user/login"}, {"desktop", "/api/auth/login"}} {
		t.Run(source.name, func(t *testing.T) {
			env := newOperationsTestEnv(t)
			user := env.account("login-db-failure-user", platform.RoleCommonUser)
			if err := env.db.Exec("ALTER TABLE users RENAME TO unavailable_users").Error; err != nil {
				t.Fatalf("make the fixture's account table unavailable: %v", err)
			}
			env.server.gateway.Transport = operationsGatewayMock(func(w http.ResponseWriter, _ *http.Request) {
				t.Error("database lookup failure must not call the gateway")
				w.WriteHeader(http.StatusBadGateway)
			})
			w := env.request(http.MethodPost, source.path, regBody(user.Username, newTestPwd()), "", 0, "")
			reply := expectOperationsResponse(t, w, http.StatusServiceUnavailable, "database_unavailable")
			if len(w.Header().Values("Set-Cookie")) != 0 || (len(reply.Data) != 0 && string(reply.Data) != "null") {
				t.Error("database lookup failure must not return session data or cookies")
			}
			var count int64
			if err := env.db.Model(&store.CommunitySession{}).Count(&count).Error; err != nil || count != 0 {
				t.Errorf("want no community sessions, got %d (query_failed=%t)", count, err != nil)
			}
			env.expectAudit(t, w, store.OperationsAudit{Action: "login", Source: source.name, Result: "failure", Reason: "database_unavailable"})
		})
	}
}

func TestOperationsAuthPreservesGatewayRateLimit(t *testing.T) {
	env := newOperationsTestEnv(t)
	admin := env.account("ops-admin", platform.RoleAdminUser)
	env.server.gateway.Transport = operationsGatewayMock(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/user/self" {
			t.Error("unexpected gateway request")
		}
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	w := env.request(http.MethodGet, "/api/ops/status", "", "", admin.ID, admin.token)
	expectOperationsResponse(t, w, http.StatusTooManyRequests, "rate_limited")
	if w.Header().Get("Retry-After") != "30" {
		t.Error("missing upstream retry window")
	}
}

func TestDesktopLoginRequiresGatewaySessionRevocation(t *testing.T) {
	for _, tc := range []struct {
		name, ack, code, reason, retryAfter string
		selfStatus, logoutStatus, status    int
		failSessionInsert                   bool
	}{
		{"revoked", "match", "", "authenticated", "", http.StatusOK, http.StatusOK, http.StatusOK, false},
		{"refused", "", "gateway_session_unverified", "gateway_session_unverified", "", http.StatusOK, http.StatusForbidden, http.StatusServiceUnavailable, false},
		{"no acknowledgement", "", "gateway_session_unverified", "gateway_session_unverified", "", http.StatusOK, http.StatusOK, http.StatusServiceUnavailable, false},
		{"different session", "different", "gateway_session_unverified", "gateway_session_unverified", "", http.StatusOK, http.StatusOK, http.StatusServiceUnavailable, false},
		{"self rate limit", "match", "rate_limited", "gateway_self_rate_limit", "30", http.StatusTooManyRequests, http.StatusOK, http.StatusTooManyRequests, false},
		{"logout rate limit", "", "rate_limited", "gateway_logout_rate_limit", "60", http.StatusOK, http.StatusTooManyRequests, http.StatusTooManyRequests, false},
		{"session insert fails after revocation", "match", "session_not_issued", "session_not_issued", "", http.StatusOK, http.StatusOK, http.StatusOK, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOperationsTestEnv(t)
			user := env.account("desktop-user", platform.RoleCommonUser)
			if tc.failSessionInsert {
				if err := env.db.Exec(`CREATE TRIGGER fail_session_insert BEFORE INSERT ON community_sessions
					BEGIN SELECT RAISE(ABORT, 'synthetic session insert failure'); END`).Error; err != nil {
					t.Fatalf("install test session trigger: %v", err)
				}
			}
			sessionID := newTestPwd()
			var calls []string
			env.server.gateway.Transport = operationsGatewayMock(func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, r.Method+" "+r.URL.Path)
				switch r.URL.Path {
				case "/api/user/login":
					if r.Header.Get("Origin") != "" {
						t.Error("desktop login must not forward the client Origin")
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{
						"user": user.gatewayUser, "access_token": user.token, "session": map[string]string{"sid": sessionID},
					}})
				case "/api/user/self":
					if tc.selfStatus == http.StatusTooManyRequests {
						w.Header().Set("Retry-After", "30")
						w.WriteHeader(tc.selfStatus)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": user.gatewayUser})
				case "/api/user/auth/logout":
					if r.Header.Get("Origin") != operationsTestOrigin || r.Header.Get("X-Auth-Session") != sessionID ||
						r.Header.Get("Authorization") != "Bearer "+user.token || r.Header.Get("New-API-User") != strconv.Itoa(user.ID) || r.Header.Get("Cookie") != "" {
						t.Error("gateway logout requires the configured origin and the newly issued session proof")
						w.WriteHeader(http.StatusForbidden)
						return
					}
					if tc.logoutStatus == http.StatusTooManyRequests {
						w.Header().Set("Retry-After", "60")
					}
					w.WriteHeader(tc.logoutStatus)
					if tc.logoutStatus != http.StatusOK {
						return
					}
					reply := map[string]any{"success": true}
					switch tc.ack {
					case "match":
						reply["data"] = map[string]string{"revoked_sid": sessionID}
					case "different":
						reply["data"] = map[string]string{"revoked_sid": sessionID + "-other"}
					}
					_ = json.NewEncoder(w).Encode(reply)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})
			w := env.request(http.MethodPost, "/api/auth/login", regBody(user.Username, newTestPwd()), "https://untrusted.example.test", 0, "")
			if !reflect.DeepEqual(calls, []string{"POST /api/user/login", "GET /api/user/self", "POST /api/user/auth/logout"}) {
				t.Fatal("desktop login must authenticate, verify identity and then revoke the temporary gateway session")
			}
			reply := expectOperationsResponse(t, w, tc.status, tc.code)
			if got := w.Header().Get("Retry-After"); got != tc.retryAfter {
				t.Errorf("Retry-After = %q, want %q", got, tc.retryAfter)
			}
			want := store.OperationsAudit{Action: "login", Target: user.Username, TargetID: user.ID, Source: "desktop", Result: "failure", Reason: tc.reason}
			if len(w.Header().Values("Set-Cookie")) != 0 {
				t.Error("desktop login must not forward gateway cookies")
			}
			var wantCount int64
			if tc.code == "" {
				var session struct {
					Token string `json:"token"`
				}
				if json.Unmarshal(reply.Data, &session) != nil || session.Token == "" || session.Token == user.token {
					t.Error("confirmed revocation must return a community session, not the gateway token")
				}
				want.Actor, want.Result = user.Username, "success"
				wantCount = 1
			} else if len(reply.Data) != 0 && string(reply.Data) != "null" {
				t.Error("a failed login must not return session data")
			}
			var count int64
			if err := env.db.Model(&store.CommunitySession{}).Count(&count).Error; err != nil || count != wantCount {
				t.Errorf("want %d community sessions, got %d (query_failed=%t)", wantCount, count, err != nil)
			}
			env.expectAudit(t, w, want)
		})
	}
}

func TestOperationsStatusDoesNotInferPasswordCompatibility(t *testing.T) {
	const digest = "current-binary"
	const gatewayVersion = "v1.0.0-rc.37"
	const expectedContract = "gateway-rc37 / community-v1"
	for _, tc := range []struct {
		name, digest, version, contract string
		age                             time.Duration
		unavailable                     bool
	}{
		{"gateway version only", "", gatewayVersion, "", 0, false},
		{"observed routes", digest, gatewayVersion, expectedContract, 0, false},
		{"stale routes", digest, gatewayVersion, "", 3 * time.Minute, false},
		{"future routes", digest, gatewayVersion, "", -time.Minute, false},
		{"different binary", "old-binary", gatewayVersion, "", 0, false},
		{"different gateway", digest, "different-version", "", 0, false},
		{"unreachable status", digest, gatewayVersion, "", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOperationsTestEnv(t)
			admin := env.account("ops-admin", platform.RoleAdminUser)
			self := env.server.gateway.Transport
			env.server.gateway.Transport = operationsGatewayMock(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/api/status" {
					if tc.unavailable {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]string{"version": tc.version}})
					return
				}
				self.(operationsGatewayMock)(w, r)
			})
			if tc.digest != "" {
				env.server.binaryDigest = digest
				env.server.deps.Config.DeploymentStatusPath = filepath.Join(t.TempDir(), "status.json")
				input, err := json.Marshal(releaseStatus{
					BinarySHA256: tc.digest, ObservedAt: time.Now().Add(-tc.age),
					Routes: []operationsRoute{{"POST /api/user/login", "community:3100"}, {"/api/auth/login", "community:3100"}},
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(env.server.deps.Config.DeploymentStatusPath, input, 0600); err != nil {
					t.Fatal(err)
				}
			}
			w := env.request(http.MethodGet, "/api/ops/status", "", "", admin.ID, admin.token)
			reply := expectOperationsResponse(t, w, http.StatusOK, "")
			var data struct {
				Authentication map[string]json.RawMessage `json:"authentication"`
			}
			if err := json.Unmarshal(reply.Data, &data); err != nil {
				t.Fatal(err)
			}
			for _, scheme := range []string{"bcrypt", "argon2id"} {
				if string(data.Authentication[scheme]) != "null" {
					t.Errorf("%s must be unknown without compatibility evidence", scheme)
				}
			}
			if got := string(data.Authentication["contract"]); got != strconv.Quote(tc.contract) {
				t.Errorf("contract = %s, want %q", got, tc.contract)
			}
		})
	}
}

func TestOperationsObservedLoginStatus(t *testing.T) {
	const digest = "current-binary"
	web := operationsRoute{"/api/user/login", "new-api:3000"}
	candidate := operationsRoute{"POST /api/user/login", "community:3100"}
	desktop := operationsRoute{"/api/auth/login", "community:3100"}
	wrongDesktop := operationsRoute{desktop.Path, "new-api:3000"}
	unified, legacy := true, false
	for _, tc := range []struct {
		name         string
		routes       []operationsRoute
		digest       string
		age          time.Duration
		web, desktop *bool
	}{
		{"no observation", nil, "", 0, nil, nil},
		{"candidate rule takes precedence", []operationsRoute{web, candidate, desktop}, digest, 0, &unified, &unified},
		{"legacy and reversed desktop", []operationsRoute{web, wrongDesktop}, digest, 0, &legacy, &legacy},
		{"only desktop observed", []operationsRoute{desktop}, digest, 0, nil, &unified},
		{"expired", []operationsRoute{candidate, desktop}, digest, 3 * time.Minute, nil, nil},
		{"future", []operationsRoute{candidate, desktop}, digest, -time.Minute, nil, nil},
		{"different binary", []operationsRoute{candidate, desktop}, "old-binary", 0, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "status.json")
			if tc.digest != "" {
				observedAt := time.Now().Add(-tc.age)
				healthy := true
				input, err := json.Marshal(releaseStatus{
					BinarySHA256: tc.digest, ObservedAt: observedAt, Routes: tc.routes,
					SourceVersion: "build-tree", ConfigVersion: "route-fingerprint", QAVersion: "qa-build",
					DeployedAt: &observedAt, PreviousVersion: "rollback-build",
					Services: []operationsCheck{{Name: "caddy", Healthy: &healthy, Container: "qa-caddy", StartedAt: &observedAt}},
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, input, 0600); err != nil {
					t.Fatal(err)
				}
			}
			release := readReleaseStatus(path, digest)
			for _, endpoint := range []struct {
				path string
				want *bool
			}{{web.Path, tc.web}, {desktop.Path, tc.desktop}} {
				got := observedLoginStatus(release.Routes, endpoint.path)
				var upstream string
				if endpoint.want != nil {
					upstream = "new-api:3000"
					if *endpoint.want {
						upstream = "community:3100"
					}
				}
				want := operationsLoginStatus{Path: endpoint.path, Upstream: upstream, Unified: endpoint.want}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("unexpected login status for %s: %+v", endpoint.path, got)
				}
			}
			if tc.digest != digest || tc.age != 0 {
				if !reflect.DeepEqual(release, releaseStatus{}) {
					t.Error("unverified release evidence must not be displayed")
				}
			} else if len(release.Services) != 1 || release.Services[0].Container != "qa-caddy" ||
				release.SourceVersion != "build-tree" || release.ConfigVersion != "route-fingerprint" ||
				release.PreviousVersion != "rollback-build" || release.QAVersion != "qa-build" || release.DeployedAt == nil {
				t.Error("verified release metadata was lost")
			}
		})
	}
}
