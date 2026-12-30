package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/mail"
	"strings"

	"github.com/gin-gonic/gin"

	"ohmytx/community/internal/identity"
	"ohmytx/community/internal/platform"
)

// 产品协议兼容层（桌面端契约）：/api/auth/*、/api/me。
// 响应统一为 { success, message, data }；注册/登录签发只能访问社区 API
// 的会话令牌（sk- + 48 位），与网关控制台的 JWT 互不相通。

// bizRegisterRequest 与旧实现的 model.User JSON 字段对齐（客户端只发这些）。
type bizRegisterRequest struct {
	Username         string `json:"username"`
	Password         string `json:"password"`
	Email            string `json:"email"`
	VerificationCode string `json:"verification_code"`
	AffCode          string `json:"aff_code"`
}

type bizLoginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// 注册入参边界与 fork 的 model.User validate 标签逐字对齐
// （validator 对字符串按 rune 计数）：username max=12、password min=8/max=20、
// email max=50。密码不再另设 72 字节上限：fork 同样使用 bcrypt，超长截断行为两端一致。
const (
	bizAuthBodyLimit    = 1 << 16
	bizUsernameMaxRunes = 12
	bizPasswordMinRunes = 8
	bizPasswordMaxRunes = 20
	bizEmailMaxRunes    = 50
)

// BizRegister POST /api/auth/register：注册并签发社区会话令牌。
func (s *Server) BizRegister(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, bizAuthBodyLimit)
	if !s.deps.Options.Bool(platform.OptionRegisterEnabled, true) {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "管理员关闭了新用户注册"})
		return
	}
	if !s.deps.Options.Bool(platform.OptionPasswordRegisterEnabled, true) {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "管理员关闭了通过密码进行注册"})
		return
	}
	var req bizRegisterRequest
	if err := json.NewDecoder(c.Request.Body).Decode(&req); err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "无效的参数"})
		return
	}
	if message := validateBizRegisterInput(req); message != "" {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": message})
		return
	}
	// 产品协议要求用户名可见可寻址：显式拒绝空用户名（fork 在 Struct 校验之后做同样检查）。
	if strings.TrimSpace(req.Username) == "" {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "用户名不能为空"})
		return
	}
	if s.deps.Config.LocalMode {
		s.localRegister(c, req)
		return
	}
	emailVerification := s.deps.Options.Bool(platform.OptionEmailVerificationEnabled, false)
	if emailVerification {
		if req.Email == "" || req.VerificationCode == "" {
			c.JSON(http.StatusOK, gin.H{"success": false, "message": "管理员开启了邮箱验证，请输入邮箱地址和验证码"})
			return
		}
		req.Email = identity.NormalizeEmail(req.Email)
	}
	exists, err := platform.AccountExistsOrDeleted(s.deps.DB, req.Username, req.Email)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "数据库错误，请稍后重试"})
		return
	}
	if exists {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "用户名已存在，或已注销"})
		return
	}
	if emailVerification {
		valid, err := s.deps.Emails.ConsumeCode(req.Email, identity.EmailVerificationPurpose, req.VerificationCode)
		if err != nil {
			c.JSON(http.StatusOK, gin.H{"success": false, "message": "验证码校验失败，请稍后重试"})
			return
		}
		if !valid {
			c.JSON(http.StatusOK, gin.H{"success": false, "message": "验证码错误或已过期"})
			return
		}
	}
	inviterId := platform.FindUserIdByAffCode(s.deps.DB, req.AffCode)
	userId, err := platform.RegisterAccount(s.deps.DB, platform.RegisterAccountInput{
		Username:    req.Username,
		Password:    req.Password,
		DisplayName: req.Username,
		Quota:       s.deps.Options.Int(platform.OptionQuotaForNewUser, 0),
		InviterId:   inviterId,
	})
	if err != nil {
		// 不向外透传 DB 错误（可能带方言/约束细节），统一可读文案。
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "注册失败，请稍后重试"})
		return
	}
	// 注册赠送与邀请赠送（管理员配置了才生效；不写网关 logs 流水）。
	s.grantRegisterQuotas(userId, inviterId)
	if emailVerification {
		// 社区邮箱身份与控制台账号邮箱独立：注册即验证，直接落社区身份表。
		if err := s.deps.Emails.RecordVerifiedIdentity(userId, req.Email); err != nil {
			// 账号已创建：注册不回滚，用户可稍后在设置里重新绑定邮箱。
			c.JSON(http.StatusOK, gin.H{"success": false, "message": "注册成功但邮箱记录失败，请在设置中重新绑定"})
			return
		}
	}
	wireKey, _, err := s.deps.Sessions.Create(userId, req.Username, identity.SessionSourceWeb, "")
	if err != nil {
		// 账号已创建但令牌失败：提示改用登录兜底，避免客户端盲目重试注册撞"已存在"。
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "注册成功但令牌签发失败，请使用登录接口获取令牌"})
		return
	}
	user, err := s.deps.Users.GetByID(userId)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "用户注册失败或用户ID获取失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": gin.H{
			"token": wireKey,
			"user":  s.bizCleanUser(user),
		},
	})
}

// validateBizRegisterInput 复刻 fork 的 common.Validate.Struct(model.User) 行为：
// 失败明细沿用 validator 的固定英文格式，多个失败按字段声明顺序用 \n 连接，
// 整体文案为「输入不合法 <明细>」，桌面端可能按该文案提示，须逐字一致。
// 邮箱格式校验（isPlausibleEmail）由调用方在邮箱验证分支另行执行。
func validateBizRegisterInput(req bizRegisterRequest) string {
	var failures []string
	if runes := len([]rune(req.Username)); runes > bizUsernameMaxRunes {
		failures = append(failures, "Key: 'User.Username' Error:Field validation for 'Username' failed on the 'max' tag")
	}
	if runes := len([]rune(req.Password)); runes < bizPasswordMinRunes {
		failures = append(failures, "Key: 'User.Password' Error:Field validation for 'Password' failed on the 'min' tag")
	} else if runes > bizPasswordMaxRunes {
		failures = append(failures, "Key: 'User.Password' Error:Field validation for 'Password' failed on the 'max' tag")
	}
	if runes := len([]rune(req.Email)); runes > bizEmailMaxRunes {
		failures = append(failures, "Key: 'User.Email' Error:Field validation for 'Email' failed on the 'max' tag")
	}
	if len(failures) == 0 {
		return ""
	}
	return "输入不合法 " + strings.Join(failures, "\n")
}

// isPlausibleEmail 轻量格式校验：注册与验证码端点共用。
func isPlausibleEmail(email string) bool {
	address, err := mail.ParseAddress(strings.TrimSpace(email))
	if err != nil || address.Address != strings.TrimSpace(email) {
		return false
	}
	parts := strings.Split(address.Address, "@")
	return len(parts) == 2 && parts[0] != "" && parts[1] != ""
}

// grantRegisterQuotas 新用户与邀请人的额度赠送（默认全为 0，不生效）。
// 赠送失败不回滚注册结果，但必须落日志留痕：静默丢失用户额度无法事后追查。
func (s *Server) grantRegisterQuotas(userId, inviterId int) {
	if quota := s.deps.Options.Int(platform.OptionQuotaForInvitee, 0); quota > 0 {
		if err := platform.GrantQuota(s.deps.DB, userId, quota); err != nil {
			log.Printf("register quota grant failed: kind=invitee user_id=%d quota=%d err=%v", userId, quota, err)
		}
	}
	if quota := s.deps.Options.Int(platform.OptionQuotaForInviter, 0); quota > 0 && inviterId > 0 {
		if err := platform.GrantQuota(s.deps.DB, inviterId, quota); err != nil {
			log.Printf("register quota grant failed: kind=inviter user_id=%d quota=%d err=%v", inviterId, quota, err)
		}
	}
}

// BizLogin POST /api/auth/login：登录并返回社区会话令牌。
func (s *Server) BizLogin(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, bizAuthBodyLimit)
	if !s.deps.Options.Bool(platform.OptionPasswordLoginEnabled, true) {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "管理员关闭了密码登录"})
		return
	}
	var req bizLoginRequest
	if err := json.NewDecoder(c.Request.Body).Decode(&req); err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "无效的参数"})
		return
	}
	if req.Username == "" || req.Password == "" {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "无效的参数"})
		return
	}
	account, err := platform.FindLoginAccount(s.deps.DB, req.Username)
	invalidMessage := "用户名或密码错误，或用户已被封禁"
	if err != nil {
		if errors.Is(err, platform.ErrAccountNotFound) {
			c.JSON(http.StatusOK, gin.H{"success": false, "message": invalidMessage})
			return
		}
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "数据库错误，请稍后重试"})
		return
	}
	if !platform.VerifyPassword(req.Password, account.Password) || account.Status != platform.UserStatusEnabled {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": invalidMessage})
		return
	}
	wireKey, _, err := s.deps.Sessions.Create(account.Id, account.Username, identity.SessionSourceWeb, "")
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "令牌签发失败"})
		return
	}
	user, err := s.deps.Users.GetByID(account.Id)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "用户不存在"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": gin.H{
			"token": wireKey,
			"user":  s.bizCleanUser(user),
		},
	})
}

// BizMe GET /api/me（需 Bearer 令牌）：产品端当前用户信息。
// 白名单字段构造响应——保证密码等敏感字段绝不进入响应。
func (s *Server) BizMe(c *gin.Context) {
	user := c.MustGet(contextKeyCommunityUser).(*platform.User)
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": s.bizCleanUser(user)})
}

// BizLogout POST /api/auth/logout：只撤销当前会话。
func (s *Server) BizLogout(c *gin.Context) {
	if err := s.deps.Sessions.Revoke(c.GetInt("id"), c.GetInt("token_id")); err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "退出登录失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": nil})
}

// localRegister 本地模式注册：跳过邮箱验证码，注册即写入已验证邮箱，并签发会话。
func (s *Server) localRegister(c *gin.Context, req bizRegisterRequest) {
	username := strings.TrimSpace(req.Username)
	email := identity.NormalizeEmail(req.Email)
	if email == "" {
		email = strings.ToLower(username) + "@local.invalid"
	}
	exists, err := platform.AccountExistsOrDeleted(s.deps.DB, username, req.Email)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "数据库错误，请稍后重试"})
		return
	}
	if exists {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "用户名已存在，或已注销"})
		return
	}
	userId, err := platform.RegisterAccount(s.deps.DB, platform.RegisterAccountInput{
		Username:    username,
		Password:    req.Password,
		DisplayName: username,
		Quota:       0,
	})
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "注册失败，请稍后重试"})
		return
	}
	// platform.RegisterAccount 只写网关注册固定列；本地 users 表没有数据库默认值，必须显式补齐。
	if err := s.deps.DB.Exec(`UPDATE users SET role = 1, status = 1, "group" = 'default' WHERE id = ?`, userId).Error; err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "注册失败，请稍后重试"})
		return
	}
	if err := s.deps.Emails.RecordVerifiedIdentity(userId, email); err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "注册成功但邮箱记录失败，请在设置中重新绑定"})
		return
	}
	wireKey, _, err := s.deps.Sessions.Create(userId, username, identity.SessionSourceWeb, "")
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "注册成功但令牌签发失败，请使用登录接口获取令牌"})
		return
	}
	user, err := s.deps.Users.GetByID(userId)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "用户注册失败或用户ID获取失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": gin.H{
			"token": wireKey,
			"user":  s.bizCleanUser(user),
		},
	})
}

// BizRequestEmailVerification GET /api/auth/verification：注册与绑定邮箱共用的验证码端点。
func (s *Server) BizRequestEmailVerification(c *gin.Context) {
	if s.deps.Config.LocalMode {
		c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": nil})
		return
	}
	s.SendEmailVerification(c)
}

// BizBindEmail POST /api/auth/email/bind：给当前账号绑定并验证社区邮箱，
// 使只读浏览之外的发布能力解锁。
func (s *Server) BizBindEmail(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, bizAuthBodyLimit)
	var request struct {
		Email            string `json:"email"`
		VerificationCode string `json:"verification_code"`
	}
	if err := json.NewDecoder(c.Request.Body).Decode(&request); err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "无效的参数"})
		return
	}
	bound, err := s.deps.Emails.BindVerifiedEmail(c.GetInt("id"), request.Email, request.VerificationCode)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "邮箱认证失败，请稍后重试"})
		return
	}
	if !bound {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "验证码无效、已过期，或邮箱已被占用"})
		return
	}
	user, err := s.deps.Users.GetByID(c.GetInt("id"))
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "用户不存在"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": s.bizCleanUser(user)})
}

// SendEmailVerification 发送邮箱验证码（注册用 / 换绑用），限流 3 次/10 分钟/IP+邮箱。
func (s *Server) SendEmailVerification(c *gin.Context) {
	email := c.Query("email")
	canonicalEmail := identity.NormalizeEmail(email)
	if !s.rateLimitAllow("email-verification:"+c.ClientIP()+":"+canonicalEmail, 3, 600) {
		c.JSON(http.StatusTooManyRequests, gin.H{"success": false, "message": "验证码请求过于频繁，请稍后再试"})
		return
	}
	if !isPlausibleEmail(email) {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "无效的参数"})
		return
	}
	parts := strings.Split(canonicalEmail, "@")
	if len(parts) != 2 {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "无效的邮箱地址"})
		return
	}
	localPart, domainPart := parts[0], parts[1]
	if s.deps.Options.Bool(platform.OptionEmailDomainRestriction, false) {
		allowed := false
		for _, domain := range strings.Split(s.deps.Options.String(platform.OptionEmailDomainWhitelist, ""), ",") {
			if strings.TrimSpace(domain) == domainPart {
				allowed = true
				break
			}
		}
		if !allowed {
			c.JSON(http.StatusOK, gin.H{
				"success": false,
				"message": "The administrator has enabled the email domain name whitelist, and your email address is not allowed due to special symbols or it's not in the whitelist.",
			})
			return
		}
	}
	if s.deps.Options.Bool(platform.OptionEmailAliasRestriction, false) {
		if strings.Contains(localPart, "+") || strings.Contains(localPart, ".") {
			c.JSON(http.StatusOK, gin.H{
				"success": false,
				"message": "管理员已启用邮箱地址别名限制，您的邮箱地址由于包含特殊符号而被拒绝。",
			})
			return
		}
	}
	if taken, err := s.deps.Emails.IsEmailTaken(canonicalEmail, c.GetInt("id")); err == nil && taken {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "邮箱地址已被占用"})
		return
	}
	code, err := platform.GenerateVerificationCode(12)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "验证码生成失败，请稍后重试"})
		return
	}
	if err := s.deps.Emails.IssueCode(canonicalEmail, identity.EmailVerificationPurpose, code); err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "验证码生成失败，请稍后重试"})
		return
	}
	subject := fmt.Sprintf("%s邮箱验证邮件", s.deps.Config.SystemName)
	content := fmt.Sprintf("<p>您好，你正在进行%s邮箱验证。</p>"+
		"<p>您的验证码为: <strong>%s</strong></p>"+
		"<p>验证码 %d 分钟内有效，如果不是本人操作，请忽略。</p>",
		s.deps.Config.SystemName, code, identity.VerificationValidMinutes)
	if err := s.deps.Mailer.Send(subject, canonicalEmail, content); err != nil {
		_ = s.deps.Emails.DeleteCode(canonicalEmail, identity.EmailVerificationPurpose)
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "验证码发送失败，请检查邮件服务配置后重试"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": nil})
}

// bizCleanUser 白名单构造用户信息，避免把敏感字段带回给客户端。
// 邮箱与验证状态来自社区邮箱身份表（与网关控制台账号邮箱独立）。
func (s *Server) bizCleanUser(u *platform.User) gin.H {
	email := ""
	emailVerified := false
	if identity, err := s.deps.Emails.Identity(u.Id); err == nil && identity != nil {
		email = identity.Email
		emailVerified = identity.VerifiedAt > 0
	}
	return gin.H{
		"id":             u.Id,
		"username":       u.Username,
		"display_name":   u.DisplayName,
		"role":           u.Role,
		"status":         u.Status,
		"group":          u.Group,
		"email":          email,
		"email_verified": emailVerified,
		"avatar_url":     s.avatarURLForUser(u.Id),
	}
}
