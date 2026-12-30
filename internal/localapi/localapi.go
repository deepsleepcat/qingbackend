// Package localapi 提供轻后端本地模式的管理页面与极简管理 API。
package localapi

import (
	_ "embed"
	"net"
	"net/http"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"ohmytx/community/internal/config"
	"ohmytx/community/internal/identity"
	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
	"ohmytx/community/internal/version"
)

//go:embed admin.html
var adminHTML []byte

// Deps 是本地管理接口需要的依赖。
type Deps struct {
	DB       *gorm.DB
	Sessions *identity.SessionService
	Emails   *identity.EmailService
	Config   config.Config
	DataDir  string
	Listen   string
}

type handler struct {
	deps Deps
}

// Register 在既有路由上挂载管理页面与管理 API。
func Register(engine *gin.Engine, deps Deps) {
	h := &handler{deps: deps}
	engine.GET("/", func(c *gin.Context) {
		c.Redirect(http.StatusFound, "/admin")
	})
	engine.GET("/admin", h.adminPage)
	engine.GET("/admin/", h.adminPage)
	group := engine.Group("/api/local", h.requireAdmin)
	group.GET("/info", h.info)
	group.GET("/accounts", h.accounts)
	group.POST("/accounts", h.createAccount)
	group.GET("/repos", h.repos)
}

func (h *handler) adminPage(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Data(http.StatusOK, "text/html; charset=utf-8", adminHTML)
}

func fail(c *gin.Context, status int, message string) {
	c.AbortWithStatusJSON(status, gin.H{"success": false, "message": message, "data": nil})
}

func (h *handler) requireAdmin(c *gin.Context) {
	scheme, token, ok := strings.Cut(c.GetHeader("Authorization"), " ")
	token = strings.TrimSpace(token)
	if !ok || !strings.EqualFold(strings.TrimSpace(scheme), "Bearer") || token == "" {
		fail(c, http.StatusUnauthorized, "请先登录")
		return
	}
	session, user, err := h.deps.Sessions.ValidateWithUser(token)
	if err != nil || session == nil {
		fail(c, http.StatusUnauthorized, "登录已失效，请重新登录")
		return
	}
	if user == nil {
		user, err = store.NewUserStore(h.deps.DB).GetByID(session.UserId)
		if err != nil {
			fail(c, http.StatusUnauthorized, "登录已失效，请重新登录")
			return
		}
	}
	if user.Status != platform.UserStatusEnabled || user.Role < platform.RoleRootUser {
		fail(c, http.StatusForbidden, "需要管理员账号")
		return
	}
	c.Set("local_admin", user)
	c.Next()
}

func (h *handler) info(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var userCount, repoCount int64
	h.deps.DB.Table("users").Where("deleted_at IS NULL").Count(&userCount)
	h.deps.DB.Table("cloudbag_repositories").Where("deleted_at IS NULL").Count(&repoCount)
	addresses := LocalAddresses(h.deps.Listen)
	agentHint := "qingbackend.exe -mode agent -host http://<主机IP>:3000"
	if len(addresses) > 0 {
		agentHint = "qingbackend.exe -mode agent -host " + addresses[0]
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": gin.H{
			"version":    version.Version,
			"listen":     h.deps.Listen,
			"dataDir":    h.deps.DataDir,
			"addresses":  addresses,
			"userCount":  userCount,
			"repoCount":  repoCount,
			"agentHint":  agentHint,
		},
	})
}

// LocalAddresses 返回本机非回环 IPv4 的访问地址列表。
func LocalAddresses(listen string) []string {
	_, port, err := net.SplitHostPort(listen)
	if err != nil || port == "" {
		port = "3000"
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	type candidate struct {
		url      string
		priority int
	}
	candidates := make([]candidate, 0, 4)
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		ifacePenalty := 0
		lowerName := strings.ToLower(iface.Name)
		for _, keyword := range []string{"virtualbox", "vmware", "vethernet", "hyper-v", "docker", "wsl"} {
			if strings.Contains(lowerName, keyword) {
				ifacePenalty = 10
				break
			}
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok || ipNet.IP.IsLoopback() || ipNet.IP.IsLinkLocalUnicast() {
				continue
			}
			ip4 := ipNet.IP.To4()
			if ip4 == nil {
				continue
			}
			priority := 3
			switch {
			case ip4[0] == 192 && ip4[1] == 168 && ip4[2] == 56:
				// VirtualBox Host-Only 默认网段，通常只给本机虚拟机用，排在真实局域网后面。
				priority = 5
			case ip4[0] == 192 && ip4[1] == 168:
				priority = 0
			case ip4[0] == 10:
				priority = 1
			case ip4[0] == 172 && ip4[1] >= 16 && ip4[1] <= 31:
				priority = 2
			}
			candidates = append(candidates, candidate{url: "http://" + ip4.String() + ":" + port, priority: priority + ifacePenalty})
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].priority < candidates[j].priority })
	out := make([]string, 0, len(candidates))
	for _, item := range candidates {
		out = append(out, item.url)
	}
	return out
}

type accountItem struct {
	Id          int    `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"displayName"`
	Role        int    `json:"role"`
	Status      int    `json:"status"`
}

func (h *handler) accounts(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var rows []accountItem
	if err := h.deps.DB.Table("users").
		Select("id, username, display_name, role, status").
		Where("deleted_at IS NULL").
		Order("id ASC").
		Scan(&rows).Error; err != nil {
		fail(c, http.StatusInternalServerError, "读取账号失败")
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": gin.H{"items": rows}})
}

func (h *handler) createAccount(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var req struct {
		Username    string `json:"username"`
		Password    string `json:"password"`
		DisplayName string `json:"displayName"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "无效的参数")
		return
	}
	username := strings.TrimSpace(req.Username)
	displayName := strings.TrimSpace(req.DisplayName)
	if displayName == "" {
		displayName = username
	}
	if n := len([]rune(username)); n < 2 || n > 32 {
		fail(c, http.StatusBadRequest, "用户名长度需为 2-32 个字符")
		return
	}
	if n := len([]rune(req.Password)); n < 8 || n > 64 {
		fail(c, http.StatusBadRequest, "密码长度需为 8-64 个字符")
		return
	}
	if n := len([]rune(displayName)); n > 64 {
		fail(c, http.StatusBadRequest, "显示名过长")
		return
	}
	exists, err := platform.AccountExistsOrDeleted(h.deps.DB, username, "")
	if err != nil {
		fail(c, http.StatusInternalServerError, "数据库错误，请稍后重试")
		return
	}
	if exists {
		fail(c, http.StatusBadRequest, "用户名已存在，或已注销")
		return
	}
	userId, err := platform.RegisterAccount(h.deps.DB, platform.RegisterAccountInput{
		Username:    username,
		Password:    req.Password,
		DisplayName: displayName,
		Quota:       0,
	})
	if err != nil {
		fail(c, http.StatusInternalServerError, "创建账号失败，请稍后重试")
		return
	}
	if err := h.deps.DB.Exec(`UPDATE users SET role = 1, status = 1, "group" = 'default' WHERE id = ?`, userId).Error; err != nil {
		fail(c, http.StatusInternalServerError, "创建账号失败，请稍后重试")
		return
	}
	if err := h.deps.Emails.RecordVerifiedIdentity(userId, strings.ToLower(username)+"@local.invalid"); err != nil {
		fail(c, http.StatusInternalServerError, "账号已创建，但邮箱记录失败")
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "已创建账号",
		"data": gin.H{
			"account": accountItem{Id: userId, Username: username, DisplayName: displayName, Role: 1, Status: 1},
		},
	})
}

type repoItem struct {
	Slug          string `json:"slug"`
	Title         string `json:"title"`
	OwnerUsername string `json:"ownerUsername"`
	Visibility    string `json:"visibility"`
	HeadVersionNo int    `json:"headVersionNo"`
	FileCount     int    `json:"fileCount"`
	VersionCount  int    `json:"versionCount"`
	TotalSize     int64  `json:"totalSize"`
	UpdatedAt     int64  `json:"updatedAt"`
}

func (h *handler) repos(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var rows []repoItem
	if err := h.deps.DB.Table("cloudbag_repositories AS r").
		Select("r.slug, r.title, COALESCE(u.username, '') AS owner_username, r.visibility, r.head_version_no, r.file_count, r.version_count, r.total_size, r.updated_at").
		Joins("LEFT JOIN users AS u ON u.id = r.owner_user_id").
		Where("r.deleted_at IS NULL").
		Order("r.updated_at DESC").
		Limit(200).
		Scan(&rows).Error; err != nil {
		fail(c, http.StatusInternalServerError, "读取仓库失败")
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": gin.H{"items": rows}})
}
