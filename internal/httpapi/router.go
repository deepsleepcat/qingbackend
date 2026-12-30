// Package httpapi 装配社区服务的 HTTP 层：路由与中间件。
package httpapi

import (
	"context"
	"io"
	"log"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"ohmytx/community/internal/config"
	"ohmytx/community/internal/identity"
	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
	"ohmytx/community/internal/version"
)

// Deps 是路由需要的依赖集合。
type Deps struct {
	Config             config.Config
	DB                 *gorm.DB
	DatabaseName       string
	Users              platform.UserStore
	Sessions           *identity.SessionService
	Emails             *identity.EmailService
	Options            *platform.Options
	Mailer             *platform.Mailer
	DashboardLogSource func() (*store.DashboardLogSource, error)
}

// Server 持有 HTTP 层的依赖与进程内限流器/锁。
type Server struct {
	deps         Deps
	gateway      *http.Client
	binaryDigest string
	limiter      inMemoryRateLimiter
	// 帖子与资源目录的进程内锁：与旧实现同粒度，保证同一资源的
	// 写路径在本进程内串行（跨进程由数据库行锁兜底）。
	postLocks     [128]sync.Mutex
	resourceLocks [128]sync.Mutex
}

// NewRouter 构建社区服务的路由。
//
// 仅挂载云仓库及其客户端账号接口。
func NewRouter(deps Deps) *gin.Engine {
	return buildRouter(newServer(deps))
}

// newServer 构建 Server 实例（限流桶归属其上）。
func newServer(deps Deps) *Server {
	server := &Server{deps: deps, gateway: newGatewayClient()}
	if deps.Config.GatewayURL != "" {
		server.binaryDigest = executableDigest()
	}
	server.limiter.init(20 * time.Minute)
	return server
}

// buildRouter 在给定 Server 上注册全部路由（测试通过持有 Server 重置限流桶）。
func buildRouter(server *Server) *gin.Engine {

	router := gin.New()
	// c.ClientIP() 是所有按 IP 限流（登录/注册/验证码/上传下载）与
	// Turnstile remoteip 的取值来源。gin 默认信任任意来源的 X-Forwarded-For，
	// 直连客户端可以逐请求伪造该头换 IP 绕过限流，必须显式收窄：
	//   - 未开启 TRUST_PROXY_HEADERS：不采信任何转发头，按 TCP 对端取 IP；
	//   - 开启后：只信任 TRUSTED_PROXY_CIDRS 列出的反代来源；未配置该变量时退回
	//     环回地址（同机反代）。容器编排下反代对端是容器 IP，必须显式注入网段，
	//     否则不受信任 → 不采信 XFF → 全部请求取到同一个对端地址，
	//     所有按 IP 限流桶坍缩为单桶（契约 §8.6 H-1）。
	// 两种取值都是合法 CIDR/空表，SetTrustedProxies 不会返回错误。
	if server.deps.Config.TrustProxy {
		trusted := server.deps.Config.TrustedProxyCIDRs
		if len(trusted) == 0 {
			trusted = []string{"127.0.0.1", "::1"}
		}
		_ = router.SetTrustedProxies(trusted)
	} else {
		_ = router.SetTrustedProxies(nil)
	}
	router.Use(gin.CustomRecoveryWithWriter(io.Discard, panicResponder))
	router.Use(RequestID())
	router.Use(SecurityHeaders(server.deps.Config.TrustProxy))
	router.Use(CORS(server.deps.Config.CORSOrigins))

	router.GET("/health", NoStore(), server.health)
	server.registerAccountRoutes(router)
	if server.deps.Config.GatewayURL != "" {
		router.POST("/api/user/login", NoStore(), server.webLogin)
		server.registerOperationsRoutes(router)
	}
	server.registerCloudBagRoutes(router)
	return router
}

// registerAccountRoutes 为云仓库客户端接入网关账号。
func (s *Server) registerAccountRoutes(router *gin.Engine) {
	auth := router.Group("/api/auth")
	{
		if s.deps.Config.GatewayURL == "" {
			auth.POST("/login", NoStore(), s.CriticalRateLimit(), s.TurnstileCheck(), s.BizLogin)
		} else {
			auth.POST("/login", NoStore(), s.CriticalRateLimit(), func(c *gin.Context) { s.delegatedLogin(c, "desktop") })
		}
		if s.deps.Config.LocalMode {
			// 本地模式开放注册：不限流、不校验 Turnstile，注册即写入已验证邮箱。
			auth.POST("/register", NoStore(), s.BizRegister)
		}
		auth.GET("/verification", s.CriticalRateLimit(), s.TurnstileCheck(), s.BizRequestEmailVerification)
		auth.POST("/email/bind", s.BizAuth(), s.BizBindEmail)
		auth.POST("/logout", s.BizAuth(), s.BizLogout)
	}
	router.GET("/api/me", s.BizAuth(), s.BizMe)
	router.POST("/api/avatar", s.BizAuth(), s.UploadAvatar)
	router.GET("/api/avatar/:name", s.GetAvatar)
}

// registerCommunityRoutes 社区内容域（读公开、写需验证邮箱、审核需角色）。
func (s *Server) registerCommunityRoutes(router *gin.Engine) {
	community := router.Group("/api/community")
	community.Use(NoStore())
	{
		community.GET("/boards", s.ListCommunityBoards)
		community.GET("/tags", s.ListCommunityTags)
		community.GET("/rankings", s.ListCommunityRankings)
		community.GET("/posts", s.TryCommunityAuth(), s.ListCommunityPosts)
		// 字面路径必须先于 /posts/:id 注册，避免 Gin 把 following/mine 当作帖子 id。
		following := community.Group("")
		following.Use(s.CommunityAuth())
		following.GET("/posts/following", s.VerifiedCommunityUser(), s.ListCommunityFollowing)
		following.GET("/posts/mine", s.VerifiedCommunityUser(), s.ListCommunityMinePosts)
		community.GET("/posts/:id", s.TryCommunityAuth(), s.GetCommunityPost)

		community.GET("/posts/:id/comments", s.ListCommunityComments)
		community.GET("/resources/:id/download", s.DownloadRateLimit(), s.DownloadCommunityResource)

		write := community.Group("")
		write.Use(s.CommunityAuth(), s.VerifiedCommunityUser())
		{
			write.POST("/posts", s.UploadRateLimit(), s.CreateCommunityPost)
			write.PUT("/posts/:id", s.UpdateCommunityPost)
			write.DELETE("/posts/:id", s.DeleteCommunityPost)
			write.POST("/posts/:id/comments", s.CreateCommunityComment)
			write.PUT("/comments/:id", s.UpdateCommunityComment)
			write.DELETE("/comments/:id", s.DeleteCommunityComment)
			write.POST("/posts/:id/resources", s.UploadRateLimit(), s.UploadCommunityResource)
			write.DELETE("/resources/:id", s.DeleteCommunityResource)
			write.POST("/posts/:id/like", s.LikeCommunityPost)
			write.DELETE("/posts/:id/like", s.UnlikeCommunityPost)
			write.POST("/authors/:id/follow", s.FollowCommunityAuthor)
			write.DELETE("/authors/:id/follow", s.UnfollowCommunityAuthor)
			write.PUT("/posts/:id/comments/:comment_id/accept", s.AcceptCommunityComment)
		}

		// 审核接口：处理器内部再做角色判定（社区管理员/官方两级）。
		moderation := community.Group("/moderation")
		moderation.Use(s.CommunityAuth(), s.VerifiedCommunityUser())
		{
			moderation.GET("/posts", s.ListCommunityModerationPosts)
			moderation.GET("/comments", s.ListCommunityModerationComments)
			moderation.GET("/resources", s.ListCommunityModerationResources)
			moderation.PUT("/posts/:id", s.ModerateCommunityPost)
			moderation.PUT("/posts/:id/curation", s.SetCommunityPostCuration)
			moderation.PUT("/comments/:id", s.ModerateCommunityComment)
			moderation.PUT("/resources/:id", s.ModerateCommunityResource)
		}
	}
}

// registerCloudBagRoutes 云书包域（契约：docs/CLOUD-BAG-API-DATA-CONTRACT.md §3）。
//
// 挂载纪律：只挂在社区服务自己的鉴权链上，绝不注册到网关 relay 鉴权路径。
//   - 读：TryCommunityAuth（匿名可读 public / link+token；归属与可见性在
//     cloudBagResolveRepo 内强制）；
//   - 写：CommunityAuth + VerifiedCommunityUser（发帖门禁同源）；
//   - 分享匿名端点：只读 token + DownloadRateLimit，同资源下载限流。
func (s *Server) registerCloudBagRoutes(router *gin.Engine) {
	cb := router.Group("/api/community/cloudbag")
	cb.Use(NoStore())
	{
		read := cb.Group("")
		read.Use(s.TryCommunityAuth())
		read.GET("/repos", s.ListCloudBagRepos)
		read.GET("/repos/:slug", s.GetCloudBagRepo)
		read.GET("/repos/:slug/members", s.ListCloudBagMembers)
		read.GET("/repos/:slug/versions", s.ListCloudBagVersions)
		read.GET("/repos/:slug/versions/:no", s.GetCloudBagVersion)
		read.GET("/repos/:slug/versions/:no/tree", s.ListCloudBagVersionTree)
		read.GET("/repos/:slug/versions/:no/diff", s.DiffCloudBagVersion)
		read.GET("/repos/:slug/versions/:no/file", s.GetCloudBagVersionFile)
		read.GET("/repos/:slug/versions/:no/export.rwmod", s.DownloadRateLimit(), s.ExportCloudBagVersion)
		read.GET("/repos/:slug/sync/poll", s.PollCloudBagSync)
		read.GET("/repos/:slug/releases", s.ListCloudBagReleases)
		read.GET("/repos/:slug/shares", s.ListCloudBagShares)
		// 匿名分享（ref = 明文 token）：与资源下载同源限流。
		read.GET("/shares/:ref/meta", s.DownloadRateLimit(), s.GetCloudBagShareMeta)
		read.GET("/shares/:ref/download", s.DownloadRateLimit(), s.DownloadCloudBagShare)

		write := cb.Group("")
		write.Use(s.CommunityAuth(), s.VerifiedCommunityUser())
		{
			write.POST("/repos", s.UploadRateLimit(), s.CreateCloudBagRepo)
			// 限流覆盖范围（与实现逐条一致，勿再声称「全部写端点」，否则门禁/审查会按
			// 不存在的纪律判定）：创建与「产生数据」的写路径挂 UploadRateLimit ——
			// POST repos/members/sessions/blobs/versions/releases/shares；
			// 变更/删除类（PUT/DELETE repos、members、releases、shares）不挂，
			// 它们只影响既有行、不放大存储，且挂上后与批量清理类调用（如逐条移除成员）
			// 会互相拖累。如需收紧，先评估客户端批量场景再统一加。
			write.PUT("/repos/:slug", s.UpdateCloudBagRepo)
			write.DELETE("/repos/:slug", s.DeleteCloudBagRepo)
			write.POST("/repos/:slug/members", s.UploadRateLimit(), s.CreateCloudBagMember)
			write.PUT("/repos/:slug/members/:uid", s.UpdateCloudBagMember)
			write.DELETE("/repos/:slug/members/:uid", s.DeleteCloudBagMember)
			write.POST("/repos/:slug/sessions", s.UploadRateLimit(), s.CreateCloudBagSession)
			write.POST("/repos/:slug/blobs", s.UploadRateLimit(), s.UploadCloudBagBlob)
			write.POST("/repos/:slug/versions", s.UploadRateLimit(), s.CreateCloudBagVersion)
			write.POST("/repos/:slug/releases", s.UploadRateLimit(), s.CreateCloudBagRelease)
			write.DELETE("/repos/:slug/releases/:rid", s.DeleteCloudBagRelease)
			write.POST("/repos/:slug/shares", s.UploadRateLimit(), s.CreateCloudBagShare)
			write.DELETE("/shares/:ref", s.DeleteCloudBagShare)
		}

		// 审核接口：处理器内部再做角色判定（role≥10），事件留痕。
		moderation := cb.Group("/moderation")
		moderation.Use(s.CommunityAuth(), s.VerifiedCommunityUser())
		{
			moderation.PUT("/repos/:slug", s.ModerateCloudBagRepo)
			moderation.PUT("/repos/:slug/curation", s.SetCloudBagRepoCuration)
		}
	}
}

// panicResponder 统一 panic 响应形状，避免把内部错误细节泄露给客户端。
// gin.Logger 未安装且 CustomRecovery 不落日志，这里必须自己留痕，
// 否则线上 handler panic 只剩一个静默 500，无法定位。
func panicResponder(c *gin.Context, _ any) {
	log.Printf("handler panic: method=%s route=%s request_id=%s\n%s",
		c.Request.Method, c.FullPath(), c.GetString("request_id"), debug.Stack())
	c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
		"success": false,
		"message": "服务器内部错误，请稍后重试",
	})
}

func (s *Server) health(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), time.Second)
	defer cancel()
	if !s.databaseReady(ctx) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"ok": false, "message": "database unavailable", "version": version.Version})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "message": "ok", "version": version.Version})
}
