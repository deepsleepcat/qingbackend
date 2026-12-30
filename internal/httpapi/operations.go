package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
	"ohmytx/community/internal/version"
)

const operationsActorKey = "operations_actor"

func apiFailure(c *gin.Context, status int, code, message string) {
	c.AbortWithStatusJSON(status, gin.H{"success": false, "code": code, "message": message, "request_id": c.GetString("request_id")})
}

func operationsOK(c *gin.Context, data any) {
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": data})
}

func decodeOneJSON(body io.Reader, dst any) bool {
	decoder := json.NewDecoder(body)
	return decoder.Decode(dst) == nil && errors.Is(decoder.Decode(new(json.RawMessage)), io.EOF)
}

func (s *Server) databaseReady(ctx context.Context) bool {
	if s.deps.DB == nil {
		return false
	}
	db, err := s.deps.DB.DB()
	return err == nil && db.PingContext(ctx) == nil
}

func (s *Server) registerOperationsRoutes(router *gin.Engine) {
	group := router.Group("/api/ops", NoStore(), s.operationsAuth)
	group.GET("/status", s.operationsStatus)
	group.GET("/users", s.operationsUsers)
	group.GET("/audit", s.operationsAudit)
	group.POST("/users/:id/:action", s.operationsUpdate)
}

func opsPermissions(actor platform.OperationsUser) []string {
	permissions := []string{"ops.view", "users.manage", "audit.view"}
	if actor.CanResetPassword() {
		permissions = append(permissions, "auth.manage")
	}
	return permissions
}

func (s *Server) operationsAuth(c *gin.Context) {
	if c.Request.Method != http.MethodGet && (s.deps.Config.PublicOrigin == "" || c.GetHeader("Origin") != s.deps.Config.PublicOrigin) {
		apiFailure(c, http.StatusForbidden, "origin_denied", "请求来源未获授权")
		return
	}
	id, idErr := strconv.Atoi(c.GetHeader("New-API-User"))
	scheme, token, found := strings.Cut(c.GetHeader("Authorization"), " ")
	if idErr != nil || id <= 0 || !found || !strings.EqualFold(scheme, "Bearer") || token == "" || len(token) > 4096 {
		apiFailure(c, http.StatusUnauthorized, "session_required", "请重新登录")
		return
	}
	ctx := c.Request.Context()
	user, status, retryAfter := s.gatewaySelf(ctx, gatewayBearer(id, token))
	if status == http.StatusTooManyRequests {
		gatewayRateLimited(c, retryAfter)
		return
	}
	if status == http.StatusServiceUnavailable {
		apiFailure(c, status, "gateway_unavailable", "认证服务暂不可用")
		return
	}
	if status != http.StatusOK || user.ID != id {
		apiFailure(c, http.StatusUnauthorized, "session_required", "请重新登录")
		return
	}
	actor, err := platform.GetOperationsUser(s.deps.DB.WithContext(ctx), user.ID)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		apiFailure(c, http.StatusServiceUnavailable, "database_unavailable", "数据库暂不可用")
		return
	}
	if !actor.CanOperate() || actor.Role != user.Role || user.Status != platform.UserStatusEnabled {
		apiFailure(c, http.StatusForbidden, "permission_denied", "没有运维权限")
		return
	}
	c.Set(operationsActorKey, actor)
	c.Next()
}

func operationsActor(c *gin.Context) platform.OperationsUser {
	return c.MustGet(operationsActorKey).(platform.OperationsUser)
}

func pageParams(c *gin.Context) (int64, int, bool) {
	limit, before := 20, int64(0)
	var err error
	if raw := c.Query("limit"); raw != "" {
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 100 {
			return 0, 0, false
		}
	}
	if raw := c.Query("before"); raw != "" {
		before, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || before < 1 {
			return 0, 0, false
		}
	}
	return before, limit, true
}

func (s *Server) operationsUsers(c *gin.Context) {
	before, limit, ok := pageParams(c)
	q, col, state := strings.TrimSpace(c.Query("q")), c.DefaultQuery("field", "username"), c.Query("status")
	if !ok || len(q) > 320 || (col != "email" && col != "username") || (state != "" && state != "active" && state != "banned" && state != "deleted") {
		apiFailure(c, http.StatusBadRequest, "invalid_filter", "筛选条件无效")
		return
	}
	db := s.deps.DB.WithContext(c.Request.Context())
	items, err := platform.ListOperationsUsers(db, q, col, state, before, limit+1)
	if err != nil {
		apiFailure(c, http.StatusServiceUnavailable, "database_unavailable", "无法读取用户列表")
		return
	}
	var next string
	if len(items) > limit {
		items = items[:limit]
		next = strconv.Itoa(items[limit-1].ID)
	}
	if len(items) > 0 {
		ids := make([]int, len(items))
		for i, item := range items {
			ids[i] = item.ID
		}
		var failures []struct {
			TargetID int
			Total    int64
		}
		err := db.Model(&store.OperationsAudit{}).Select("target_id, COUNT(*) AS total").Where("target_id IN ? AND action = ? AND result = ?", ids, "login", "failure").Group("target_id").Scan(&failures).Error
		if err != nil {
			apiFailure(c, http.StatusServiceUnavailable, "database_unavailable", "无法读取登录诊断")
			return
		}
		counts := make(map[int]int64, len(failures))
		for _, row := range failures {
			counts[row.TargetID] = row.Total
		}
		for i := range items {
			items[i].LoginFailures = counts[items[i].ID]
		}
	}
	operationsOK(c, gin.H{"items": items, "next_cursor": next})
}

func (s *Server) operationsAudit(c *gin.Context) {
	before, limit, ok := pageParams(c)
	result, source := c.Query("result"), c.Query("source")
	if !ok || (result != "" && result != "success" && result != "failure" && result != "denied") || (source != "" && source != "web" && source != "desktop") {
		apiFailure(c, http.StatusBadRequest, "invalid_filter", "筛选条件无效")
		return
	}
	db := s.deps.DB.WithContext(c.Request.Context()).Model(&store.OperationsAudit{})
	if before > 0 {
		db = db.Where("id < ?", before)
	}
	if result != "" {
		db = db.Where("result = ?", result)
	}
	if source != "" {
		db = db.Where("source = ?", source)
	}
	items := make([]store.OperationsAudit, 0)
	if err := db.Order("id DESC").Limit(limit + 1).Find(&items).Error; err != nil {
		apiFailure(c, http.StatusServiceUnavailable, "database_unavailable", "无法读取审计记录")
		return
	}
	var next string
	if len(items) > limit {
		items = items[:limit]
		next = strconv.FormatInt(items[limit-1].ID, 10)
	}
	operationsOK(c, gin.H{"items": items, "next_cursor": next})
}

func operationAudit(c *gin.Context, actor, action, source string) store.OperationsAudit {
	var address string
	if ip := net.ParseIP(c.ClientIP()); ip != nil {
		address = ip.String()
	}
	return store.OperationsAudit{Time: time.Now().UTC(), Actor: actor, Action: action, Source: source, Address: address, RequestID: c.GetString("request_id")}
}

func (s *Server) writeAudit(c *gin.Context, event store.OperationsAudit) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), time.Second)
	defer cancel()
	if err := s.deps.DB.WithContext(ctx).Create(&event).Error; err != nil {
		log.Printf("operations audit unavailable: request_id=%s", event.RequestID)
	}
}

func (s *Server) auditLogin(c *gin.Context, source string, target platform.OperationsUser, result, reason string) {
	event := operationAudit(c, "", "login", source)
	event.Target, event.TargetID, event.Result, event.Reason = target.Username, target.ID, result, reason
	if result == "success" {
		event.Actor = target.Username
	}
	s.writeAudit(c, event)
}

func (s *Server) operationsUpdate(c *gin.Context) {
	actor := operationsActor(c)
	id, err := strconv.Atoi(c.Param("id"))
	action := c.Param("action")
	switch action {
	case "ban", "unban", "archive", "restore", "reset-password":
	default:
		apiFailure(c, http.StatusBadRequest, "invalid_action", "无效的账号操作")
		return
	}
	if err != nil || id <= 0 {
		apiFailure(c, http.StatusBadRequest, "invalid_user", "无效的账号标识")
		return
	}
	event := operationAudit(c, actor.Username, action, "web")
	event.TargetID = id
	if id == actor.ID || (action == "reset-password" && !actor.CanResetPassword()) {
		event.Result, event.Reason = "denied", "permission_denied"
		s.writeAudit(c, event)
		apiFailure(c, http.StatusForbidden, event.Reason, "无权操作此账号")
		return
	}
	var hash string
	if action == "reset-password" {
		if !s.rateLimitAllow("operations-reset:"+strconv.Itoa(actor.ID), 5, 60) {
			apiFailure(c, http.StatusTooManyRequests, "rate_limited", "请求过于频繁，请稍后再试")
			return
		}
		var input struct {
			Password string `json:"password"`
		}
		if !decodeOneJSON(http.MaxBytesReader(c.Writer, c.Request.Body, 2048), &input) || !utf8.ValidString(input.Password) || utf8.RuneCountInString(input.Password) < 12 || len(input.Password) > 72 {
			event.Result, event.Reason = "failure", "password_policy"
			s.writeAudit(c, event)
			apiFailure(c, http.StatusBadRequest, event.Reason, "新密码至少 12 个字符且不得超过 72 字节")
			return
		}
		hash, err = platform.HashPassword(input.Password)
		if err != nil {
			apiFailure(c, http.StatusServiceUnavailable, "hash_unavailable", "暂时无法更新密码")
			return
		}
	}
	err = s.deps.DB.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		current, target, err := platform.LockOperationsUsers(tx, actor.ID, id)
		if err != nil {
			return err
		}
		event.Target = target.Username
		if current.AuthVersion != actor.AuthVersion || current.Role != actor.Role {
			return platform.ErrOperationsDenied
		}
		if target.ID == 0 {
			return gorm.ErrRecordNotFound
		}
		if err := platform.UpdateOperationsUser(tx, current, target, action, hash); err != nil {
			return err
		}
		if err := tx.Where("user_id = ?", id).Delete(&store.CommunitySession{}).Error; err != nil {
			return err
		}
		event.Result, event.Reason = "success", "applied"
		return tx.Create(&event).Error
	})
	if err == nil {
		operationsOK(c, nil)
		return
	}
	event.ID = 0
	event.Result = "failure"
	status, message := http.StatusServiceUnavailable, "操作未完成，请稍后重试"
	switch {
	case errors.Is(err, platform.ErrOperationsDenied):
		status, event.Result, event.Reason, message = http.StatusForbidden, "denied", "permission_denied", "无权操作此账号"
	case errors.Is(err, platform.ErrOperationsState):
		status, event.Reason, message = http.StatusConflict, "state_conflict", "账号状态已变化或不允许此操作"
	case errors.Is(err, gorm.ErrRecordNotFound):
		status, event.Reason, message = http.StatusNotFound, "account_not_found", "账号不存在"
	default:
		event.Reason = "transaction_failed"
	}
	s.writeAudit(c, event)
	apiFailure(c, status, event.Reason, message)
}

type operationsCheck struct {
	Name      string     `json:"name"`
	Healthy   *bool      `json:"healthy"`
	Container string     `json:"container,omitempty"`
	Version   string     `json:"version,omitempty"`
	StartedAt *time.Time `json:"started_at,omitempty"`
	CheckedAt time.Time  `json:"checked_at"`
	Error     string     `json:"error,omitempty"`
}

type operationsRoute struct {
	Path     string `json:"path"`
	Upstream string `json:"upstream"`
}

type releaseStatus struct {
	SourceVersion   string            `json:"source_version,omitempty"`
	ConfigVersion   string            `json:"config_version,omitempty"`
	QAVersion       string            `json:"qa_version,omitempty"`
	DeployedAt      *time.Time        `json:"deployed_at,omitempty"`
	PreviousVersion string            `json:"previous_version,omitempty"`
	BinarySHA256    string            `json:"binary_sha256,omitempty"`
	ObservedAt      time.Time         `json:"observed_at"`
	Services        []operationsCheck `json:"services"`
	Routes          []operationsRoute `json:"routes"`
}

func executableDigest() string {
	file, err := os.Open("/proc/self/exe")
	if err != nil {
		return ""
	}
	defer file.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, file); err != nil {
		return ""
	}
	return hex.EncodeToString(sum.Sum(nil))
}

func readReleaseStatus(path, digest string) releaseStatus {
	var release releaseStatus
	if path == "" || digest == "" {
		return release
	}
	f, err := os.Open(path)
	if err != nil {
		return release
	}
	defer f.Close()
	if !decodeOneJSON(io.LimitReader(f, 64<<10), &release) || release.BinarySHA256 != digest {
		return releaseStatus{}
	}
	if age := time.Since(release.ObservedAt); age < 0 || age > 2*time.Minute {
		return releaseStatus{}
	}
	return release
}

type operationsLoginStatus struct {
	Path     string `json:"path"`
	Upstream string `json:"upstream,omitempty"`
	Unified  *bool  `json:"unified"`
}

func observedLoginStatus(routes []operationsRoute, path string) operationsLoginStatus {
	for _, match := range []string{"POST " + path, path} {
		for _, route := range routes {
			if route.Path == match && route.Upstream != "" {
				unified := route.Upstream == "community:3100"
				return operationsLoginStatus{Path: path, Upstream: route.Upstream, Unified: &unified}
			}
		}
	}
	return operationsLoginStatus{Path: path}
}

func (s *Server) operationsStatus(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
	defer cancel()
	dbReady := s.databaseReady(ctx)
	code, _, raw, err := s.gatewayRequest(ctx, http.MethodGet, "/api/status", nil, nil)
	var gateway struct {
		Success bool `json:"success"`
		Data    struct {
			Version string `json:"version"`
		} `json:"data"`
	}
	gatewayReady := err == nil && code == http.StatusOK && json.Unmarshal(raw, &gateway) == nil && gateway.Success
	release := readReleaseStatus(s.deps.Config.DeploymentStatusPath, s.binaryDigest)
	checks := []operationsCheck{
		{Name: "community", Healthy: &dbReady, Version: version.Version, CheckedAt: time.Now().UTC()},
		{Name: "MariaDB", Healthy: &dbReady, CheckedAt: time.Now().UTC()},
		{Name: "gateway", Healthy: &gatewayReady, Version: gateway.Data.Version, CheckedAt: time.Now().UTC()},
	}
	for _, observed := range release.Services {
		matched := false
		for i := range checks {
			if checks[i].Name != observed.Name {
				continue
			}
			checks[i].Container, checks[i].StartedAt = observed.Container, observed.StartedAt
			if checks[i].Version == "" {
				checks[i].Version = observed.Version
			}
			matched = true
			break
		}
		if !matched {
			checks = append(checks, observed)
		}
	}
	var healthy *bool
	if !dbReady || !gatewayReady {
		value := false
		healthy = &value
	} else if len(release.Services) > 0 {
		value, allKnown := true, true
		for _, check := range checks {
			if check.Healthy == nil {
				allKnown = false
			} else if !*check.Healthy {
				value = false
			}
		}
		if allKnown || !value {
			healthy = &value
		}
	}
	web := observedLoginStatus(release.Routes, "/api/user/login")
	desktop := observedLoginStatus(release.Routes, "/api/auth/login")
	var contract string
	if gatewayReady && gateway.Data.Version == "v1.0.0-rc.37" && web.Upstream == "community:3100" && desktop.Upstream == web.Upstream {
		contract = "gateway-rc37 / community-v1"
	}
	operationsOK(c, gin.H{
		"environment": s.deps.Config.Environment, "database": s.deps.DatabaseName, "version": version.Version,
		"affects_production": s.deps.Config.Environment == "production", "healthy": healthy, "binary_sha256": s.binaryDigest,
		"permissions": opsPermissions(operationsActor(c)), "services": checks, "routes": release.Routes,
		"source_version": release.SourceVersion, "config_version": release.ConfigVersion, "qa_version": release.QAVersion,
		"deployed_at": release.DeployedAt, "previous_version": release.PreviousVersion,
		// Gateway health and version establish neither password format's compatibility.
		"authentication": gin.H{"contract": contract, "bcrypt": nil, "argon2id": nil, "web": web, "desktop": desktop},
	})
}
