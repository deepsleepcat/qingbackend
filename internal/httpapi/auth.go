package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"ohmytx/community/internal/platform"
)

// 社区 API 只接受社区登录接口签发的 Bearer sk-<48位> 会话令牌。
// 产品协议层（/api/me 等）也只接受这类令牌。

const contextKeyCommunityUser = "community_user"

func (s *Server) setCommunityUser(c *gin.Context, user *platform.User) {
	c.Set("id", user.Id)
	c.Set("role", user.Role)
	c.Set("username", user.Username)
	c.Set("status", user.Status)
	c.Set("group", user.Group)
	c.Set(contextKeyCommunityUser, user)
}

// resolveCommunityUser 解析当前登录账号。
// 返回值：账号、会话 id（仅桌面端会话有）、HTTP 状态、错误文案。
func (s *Server) resolveCommunityUser(c *gin.Context) (*platform.User, int, int, string) {
	scheme, credential, found := strings.Cut(c.GetHeader("Authorization"), " ")
	if !found || !strings.EqualFold(strings.TrimSpace(scheme), "Bearer") {
		return nil, 0, http.StatusUnauthorized, "请先登录"
	}
	cred := strings.TrimSpace(credential)
	if strings.HasPrefix(cred, "sk-") {
		session, user, err := s.deps.Sessions.ValidateWithUser(cred)
		if err != nil || session == nil {
			return nil, 0, http.StatusUnauthorized, "令牌无效"
		}
		if user == nil {
			user, err = s.deps.Users.GetByID(session.UserId)
		}
		if err != nil || !user.IsEnabled() {
			return nil, 0, http.StatusForbidden, "用户已被封禁或不存在"
		}
		return user, session.Id, 0, ""
	}
	return nil, 0, http.StatusUnauthorized, "令牌无效"
}

func (s *Server) hasCommunityAuthInput(c *gin.Context) bool {
	// 旧实现的 New-API-User 头只是会话一致性校验，前端未登录也固定发送；
	// 新协议下只认 Bearer 凭证。
	return strings.TrimSpace(c.GetHeader("Authorization")) != ""
}

// CommunityAuth 要求有效登录态，且总是从数据库解析当前账号。
func (s *Server) CommunityAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		user, tokenID, status, message := s.resolveCommunityUser(c)
		if user == nil {
			c.JSON(status, gin.H{"success": false, "message": message})
			c.Abort()
			return
		}
		s.setCommunityUser(c, user)
		if tokenID > 0 {
			c.Set("token_id", tokenID)
		}
		c.Next()
	}
}

// TryCommunityAuth 有有效凭证且通过时写入登录态；匿名访问公开读接口时直接放行。
func (s *Server) TryCommunityAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		user, tokenID, status, message := s.resolveCommunityUser(c)
		if user == nil {
			if s.hasCommunityAuthInput(c) {
				c.JSON(status, gin.H{"success": false, "message": message})
				c.Abort()
				return
			}
			c.Next()
			return
		}
		s.setCommunityUser(c, user)
		if tokenID > 0 {
			c.Set("token_id", tokenID)
		}
		c.Next()
	}
}

// VerifiedCommunityUser 要求当前账号已通过社区邮箱验证（发帖门禁）。
// 邮箱身份在 community_account_emails（社区自有），与网关控制台的账号邮箱独立。
func (s *Server) VerifiedCommunityUser() gin.HandlerFunc {
	return func(c *gin.Context) {
		var user *platform.User
		if value, ok := c.Get(contextKeyCommunityUser); ok {
			user, _ = value.(*platform.User)
		}
		if user == nil {
			resolved, err := s.deps.Users.GetByID(c.GetInt("id"))
			if err == nil {
				user = resolved
			}
		}
		if user == nil || !user.IsEnabled() {
			c.JSON(http.StatusForbidden, gin.H{
				"success": false,
				"message": "请先在个人设置中完成邮箱认证后再发布社区内容",
			})
			c.Abort()
			return
		}
		verified, err := s.deps.Emails.IsVerified(user.Id)
		if err != nil || !verified {
			c.JSON(http.StatusForbidden, gin.H{
				"success": false,
				"message": "请先在个人设置中完成邮箱认证后再发布社区内容",
			})
			c.Abort()
			return
		}
		c.Set(contextKeyCommunityUser, user)
		c.Next()
	}
}

// BizAuth 产品协议层鉴权：仅接受社区会话令牌（sk- 前缀）。
// 网页 JWT 不能访问 /api/me 等桌面产品接口，天然隔离两套客户端。
func (s *Server) BizAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		scheme, cred, found := strings.Cut(c.Request.Header.Get("Authorization"), " ")
		if !found || !strings.EqualFold(strings.TrimSpace(scheme), "Bearer") {
			c.JSON(http.StatusUnauthorized, gin.H{
				"success": false,
				"message": "令牌无效：未提供 Bearer 令牌",
			})
			c.Abort()
			return
		}
		key := strings.TrimPrefix(strings.TrimSpace(cred), "sk-")
		session, user, err := s.deps.Sessions.ValidateWithUser(key)
		if err != nil {
			// 与 fork 一致：明细跟在「令牌无效：」之后
			// （未提供令牌 / 无效的令牌 / 该令牌状态不可用 / 该令牌已过期），
			// 桌面端可能按完整文案展示，不得拆散或改写。
			c.JSON(http.StatusUnauthorized, gin.H{
				"success": false,
				"message": "令牌无效：" + err.Error(),
			})
			c.Abort()
			return
		}
		if user == nil {
			user, err = s.deps.Users.GetByID(session.UserId)
		}
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{
				"success": false,
				"message": "用户不存在",
			})
			c.Abort()
			return
		}
		if !user.IsEnabled() {
			c.JSON(http.StatusForbidden, gin.H{
				"success": false,
				"message": "用户已被封禁",
			})
			c.Abort()
			return
		}
		c.Set(contextKeyCommunityUser, user)
		c.Set("id", session.UserId)
		c.Set("token_id", session.Id)
		c.Next()
	}
}

type turnstileCheckResponse struct {
	Success bool `json:"success"`
}

// TurnstileCheck 与网关分支同语义，但开关与密钥来自网关 options（只读）。
// 旧实现用 cookie session 缓存校验结果；新协议没有会话 cookie，桌面端
// 部署保持关闭该开关（浏览器场景才可完成人机校验）。
func (s *Server) TurnstileCheck() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !s.deps.Options.Bool(platform.OptionTurnstileCheckEnabled, false) {
			c.Next()
			return
		}
		response := c.Query("turnstile")
		if response == "" {
			c.JSON(http.StatusOK, gin.H{
				"success": false,
				"message": "Turnstile token 为空",
			})
			c.Abort()
			return
		}
		client := &http.Client{Timeout: 8 * time.Second}
		rawRes, err := client.PostForm("https://challenges.cloudflare.com/turnstile/v0/siteverify", url.Values{
			"secret":   {s.deps.Options.String("TurnstileSecretKey", "")},
			"response": {response},
			"remoteip": {c.ClientIP()},
		})
		if err != nil {
			c.JSON(http.StatusOK, gin.H{
				"success": false,
				"message": "Turnstile 校验失败，请稍后重试",
			})
			c.Abort()
			return
		}
		defer rawRes.Body.Close()
		var res turnstileCheckResponse
		if err := json.NewDecoder(io.LimitReader(rawRes.Body, 64<<10)).Decode(&res); err != nil {
			c.JSON(http.StatusOK, gin.H{
				"success": false,
				"message": "Turnstile 校验失败，请稍后重试",
			})
			c.Abort()
			return
		}
		if !res.Success {
			c.JSON(http.StatusOK, gin.H{
				"success": false,
				"message": "Turnstile 校验失败，请刷新重试！",
			})
			c.Abort()
			return
		}
		c.Next()
	}
}
