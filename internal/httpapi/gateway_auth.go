package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"ohmytx/community/internal/identity"
	"ohmytx/community/internal/platform"
)

var errGatewayResponse = errors.New("unexpected gateway response")

const gatewayCredentialsRejected = "AUTH_CREDENTIALS_REJECTED"

type gatewayLogin struct {
	Username      string `json:"username"`
	Password      string `json:"password,omitempty"`
	Encrypted     string `json:"password_encrypted,omitempty"`
	EncryptionKey string `json:"encryption_key_id,omitempty"`
}

type gatewayUser struct {
	ID       int    `json:"id"`
	Username string `json:"username"`
	Role     int    `json:"role"`
	Status   int    `json:"status"`
}

type gatewayAuthReply struct {
	Success *bool  `json:"success"`
	Code    string `json:"code"`
	Data    *struct {
		AccessToken string      `json:"access_token"`
		User        gatewayUser `json:"user"`
		Session     struct {
			SID string `json:"sid"`
		} `json:"session"`
	} `json:"data"`
}

func newGatewayClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &http.Client{Transport: transport, Timeout: 8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (s *Server) gatewayRequest(ctx context.Context, method, path string, body []byte, headers http.Header) (int, http.Header, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.deps.Config.GatewayURL+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, err
	}
	if headers != nil {
		req.Header = headers.Clone()
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.gateway.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	const maxGatewayResponse = 1 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxGatewayResponse+1))
	if err != nil || len(data) > maxGatewayResponse || resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return 0, nil, nil, errGatewayResponse
	}
	return resp.StatusCode, resp.Header, data, nil
}

func gatewayBearer(userID int, token string) http.Header {
	return http.Header{"Authorization": {"Bearer " + token}, "New-Api-User": {strconv.Itoa(userID)}}
}

func (s *Server) gatewaySelf(ctx context.Context, headers http.Header) (gatewayUser, int, string) {
	code, responseHeaders, data, err := s.gatewayRequest(ctx, http.MethodGet, "/api/user/self", nil, headers)
	var reply struct {
		Success bool        `json:"success"`
		Data    gatewayUser `json:"data"`
	}
	switch {
	case err != nil || code >= 500:
		return gatewayUser{}, http.StatusServiceUnavailable, ""
	case code == http.StatusTooManyRequests:
		return gatewayUser{}, code, responseHeaders.Get("Retry-After")
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return gatewayUser{}, http.StatusUnauthorized, ""
	case code != http.StatusOK || json.Unmarshal(data, &reply) != nil:
		return gatewayUser{}, http.StatusServiceUnavailable, ""
	case !reply.Success || reply.Data.ID <= 0:
		return gatewayUser{}, http.StatusUnauthorized, ""
	default:
		return reply.Data, http.StatusOK, ""
	}
}

func gatewayRateLimited(c *gin.Context, retryAfter string) {
	if retryAfter != "" {
		c.Header("Retry-After", retryAfter)
	}
	apiFailure(c, http.StatusTooManyRequests, "rate_limited", "请求过于频繁，请稍后再试")
}

func (s *Server) webLogin(c *gin.Context) {
	if origin := c.GetHeader("Origin"); origin != "" && origin != s.deps.Config.PublicOrigin {
		apiFailure(c, http.StatusForbidden, "origin_denied", "请求来源未获授权")
		return
	}
	s.delegatedLogin(c, "web")
}

func (s *Server) delegatedLogin(c *gin.Context, source string) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, bizAuthBodyLimit)
	var input gatewayLogin
	if !decodeOneJSON(c.Request.Body, &input) || strings.TrimSpace(input.Username) == "" || len(input.Username) > 320 ||
		(input.Password == "" && (input.Encrypted == "" || input.EncryptionKey == "")) ||
		(input.Password != "" && (input.Encrypted != "" || input.EncryptionKey != "")) {
		apiFailure(c, http.StatusBadRequest, "invalid_parameters", "无效的参数")
		return
	}
	input.Username = strings.TrimSpace(input.Username)
	ctx := c.Request.Context()
	lookupCtx, cancel := context.WithTimeout(ctx, time.Second)
	snapshot, lookupErr := platform.FindOperationsLogin(s.deps.DB.WithContext(lookupCtx), input.Username)
	cancel()
	if errors.Is(lookupErr, platform.ErrOperationsAmbiguous) {
		s.auditLogin(c, source, snapshot, "failure", "ambiguous_identity")
		apiFailure(c, http.StatusOK, "invalid_credentials", "用户名或密码错误，或用户已被封禁")
		return
	}
	if lookupErr != nil && !errors.Is(lookupErr, gorm.ErrRecordNotFound) {
		s.auditLogin(c, source, snapshot, "failure", "database_unavailable")
		apiFailure(c, http.StatusServiceUnavailable, "database_unavailable", "登录暂不可用，请稍后重试")
		return
	}
	if snapshot.ID > 0 {
		input.Username = snapshot.Username
	}
	path := "/api/user/login"
	if captcha := c.Query("turnstile"); captcha != "" {
		path += "?" + url.Values{"turnstile": {captcha}}.Encode()
	}
	body, _ := json.Marshal(input)
	headers := http.Header{}
	headers.Set("User-Agent", c.GetHeader("User-Agent"))
	headers.Set("X-Forwarded-For", c.ClientIP())
	headers.Set(requestIDHeader, c.GetString("request_id"))
	if public, err := url.Parse(s.deps.Config.PublicOrigin); err == nil && public.Host != "" {
		headers.Set("X-Forwarded-Host", public.Host)
		headers.Set("X-Forwarded-Proto", public.Scheme)
	}
	if source == "web" && c.GetHeader("Origin") != "" {
		headers.Set("Origin", s.deps.Config.PublicOrigin)
	}
	code, upstreamHeaders, raw, err := s.gatewayRequest(ctx, http.MethodPost, path, body, headers)
	if err == nil && code == http.StatusTooManyRequests {
		s.auditLogin(c, source, snapshot, "failure", "gateway_rate_limit")
		gatewayRateLimited(c, upstreamHeaders.Get("Retry-After"))
		return
	}
	var reply gatewayAuthReply
	if err != nil || code >= 500 || json.Unmarshal(raw, &reply) != nil || reply.Success == nil ||
		(reply.Code == gatewayCredentialsRejected && (code != http.StatusOK || *reply.Success)) {
		s.auditLogin(c, source, snapshot, "failure", "gateway_unavailable")
		apiFailure(c, http.StatusServiceUnavailable, "gateway_unavailable", "登录暂不可用，请稍后重试")
		return
	}
	if reply.Code == gatewayCredentialsRejected {
		s.auditLogin(c, source, snapshot, "failure", credentialRejectionReason(snapshot))
		apiFailure(c, http.StatusOK, "invalid_credentials", "用户名或密码错误，或用户已被封禁")
		return
	}
	reason := "gateway_rejected_credentials_or_policy"
	if *reply.Success {
		reason = "additional_verification_or_incomplete_session"
	}
	complete := code == http.StatusOK && *reply.Success && reply.Data != nil && reply.Data.User.ID > 0 && reply.Data.AccessToken != "" && reply.Data.Session.SID != ""
	if complete && snapshot.ID != reply.Data.User.ID {
		proof := gatewayBearer(reply.Data.User.ID, reply.Data.AccessToken)
		logoutStatus, retryAfter := s.logoutGatewaySession(ctx, proof, reply.Data.Session.SID)
		if logoutStatus == http.StatusTooManyRequests {
			s.auditLogin(c, source, snapshot, "failure", "gateway_logout_rate_limit")
			gatewayRateLimited(c, retryAfter)
			return
		}
		reason := "identity_mismatch"
		if logoutStatus != http.StatusOK {
			reason = "gateway_session_unverified"
		}
		s.auditLogin(c, source, snapshot, "failure", reason)
		apiFailure(c, http.StatusOK, "invalid_credentials", "用户名或密码错误，或用户已被封禁")
		return
	}
	if source == "web" {
		if complete {
			s.auditLogin(c, source, snapshot, "success", "authenticated")
		} else {
			s.auditLogin(c, source, snapshot, "failure", reason)
		}
		for _, cookie := range upstreamHeaders.Values("Set-Cookie") {
			c.Writer.Header().Add("Set-Cookie", cookie)
		}
		if value := upstreamHeaders.Get("Retry-After"); value != "" {
			c.Header("Retry-After", value)
		}
		c.Data(code, "application/json; charset=utf-8", raw)
		return
	}
	if !complete {
		s.auditLogin(c, source, snapshot, "failure", reason)
		if *reply.Success {
			apiFailure(c, http.StatusOK, "additional_auth_required", "账号需要额外验证，请在网页完成登录")
		} else {
			apiFailure(c, http.StatusOK, "gateway_login_rejected", "登录未通过，请在网页查看提示")
		}
		return
	}
	id := reply.Data.User.ID
	proof := gatewayBearer(id, reply.Data.AccessToken)
	userInfo, authStatus, selfRetryAfter := s.gatewaySelf(ctx, proof)
	logoutStatus, logoutRetryAfter := s.logoutGatewaySession(ctx, proof, reply.Data.Session.SID)
	if logoutStatus == http.StatusTooManyRequests {
		s.auditLogin(c, source, snapshot, "failure", "gateway_logout_rate_limit")
		gatewayRateLimited(c, logoutRetryAfter)
		return
	}
	if authStatus == http.StatusTooManyRequests {
		s.auditLogin(c, source, snapshot, "failure", "gateway_self_rate_limit")
		gatewayRateLimited(c, selfRetryAfter)
		return
	}
	if logoutStatus != http.StatusOK || authStatus != http.StatusOK || userInfo.ID != id {
		s.auditLogin(c, source, snapshot, "failure", "gateway_session_unverified")
		apiFailure(c, http.StatusServiceUnavailable, "gateway_session_unverified", "登录暂不可用，请稍后重试")
		return
	}
	user, err := s.deps.Users.GetByID(id)
	if err != nil {
		s.auditLogin(c, source, snapshot, "failure", "account_unavailable")
		apiFailure(c, http.StatusServiceUnavailable, "account_unavailable", "登录暂不可用，请稍后重试")
		return
	}
	wire, err := s.deps.Sessions.CreateVerified(ctx, snapshot, identity.SessionSourceDesktop)
	if err != nil {
		s.auditLogin(c, source, snapshot, "failure", "session_not_issued")
		apiFailure(c, http.StatusOK, "session_not_issued", "令牌签发失败")
		return
	}
	s.auditLogin(c, source, snapshot, "success", "authenticated")
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": gin.H{"token": wire, "user": s.bizCleanUser(user)}})
}

func (s *Server) logoutGatewaySession(ctx context.Context, proof http.Header, sid string) (int, string) {
	proof.Set("X-Auth-Session", sid)
	proof.Set("Origin", s.deps.Config.PublicOrigin)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	defer cancel()
	code, responseHeaders, data, err := s.gatewayRequest(ctx, http.MethodPost, "/api/user/auth/logout", []byte("{}"), proof)
	if err == nil && code == http.StatusTooManyRequests {
		return code, responseHeaders.Get("Retry-After")
	}
	var reply struct {
		Success bool `json:"success"`
		Data    struct {
			RevokedSID string `json:"revoked_sid"`
		} `json:"data"`
	}
	if err != nil || code != http.StatusOK || json.Unmarshal(data, &reply) != nil || !reply.Success || reply.Data.RevokedSID == "" || reply.Data.RevokedSID != sid {
		return http.StatusServiceUnavailable, ""
	}
	return http.StatusOK, ""
}

func credentialRejectionReason(account platform.OperationsUser) string {
	switch {
	case account.ID == 0:
		return "account_not_found"
	case account.DeletedAt != nil:
		return "account_deleted"
	case account.Status != platform.UserStatusEnabled:
		return "account_disabled"
	default:
		return "password_or_hash_rejected"
	}
}
