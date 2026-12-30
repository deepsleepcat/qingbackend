package httpapi

import (
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// 进程内限流器：与网关分支的 common.InMemoryRateLimiter 同一实现。
// 单实例部署（本期目标形态）下语义一致；多实例需要外部存储时再替换。
type inMemoryRateLimiter struct {
	store              map[string]*[]int64
	mutex              sync.Mutex
	expirationDuration time.Duration
}

func (l *inMemoryRateLimiter) init(expirationDuration time.Duration) {
	if l.store != nil {
		return
	}
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if l.store != nil {
		return
	}
	l.store = make(map[string]*[]int64)
	l.expirationDuration = expirationDuration
	if expirationDuration > 0 {
		go l.clearExpiredItems()
	}
}

func (l *inMemoryRateLimiter) clearExpiredItems() {
	for {
		time.Sleep(l.expirationDuration)
		l.mutex.Lock()
		now := time.Now().Unix()
		for key := range l.store {
			queue := l.store[key]
			size := len(*queue)
			if size == 0 || now-(*queue)[size-1] > int64(l.expirationDuration.Seconds()) {
				delete(l.store, key)
			}
		}
		l.mutex.Unlock()
	}
}

// request 的 duration 单位是秒；窗口内第 maxRequestNum 次之后的请求被拒绝。
func (l *inMemoryRateLimiter) request(key string, maxRequestNum int, duration int64) bool {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	queue, ok := l.store[key]
	now := time.Now().Unix()
	if ok {
		if len(*queue) < maxRequestNum {
			*queue = append(*queue, now)
			return true
		}
		if now-(*queue)[0] >= duration {
			*queue = (*queue)[1:]
			*queue = append(*queue, now)
			return true
		}
		return false
	}
	s := make([]int64, 0, maxRequestNum)
	l.store[key] = &s
	*(l.store[key]) = append(*(l.store[key]), now)
	return true
}

// resetForTest 清空全部限流桶（仅测试使用：每个用例独立的计数窗口）。
func (l *inMemoryRateLimiter) resetForTest() {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	l.store = make(map[string]*[]int64)
}

// 限流默认值与网关分支 common/constants.go 保持一致。
const (
	uploadRateLimitNum            = 10
	uploadRateLimitDuration int64 = 60

	downloadRateLimitNum            = 10
	downloadRateLimitDuration int64 = 60

	criticalRateLimitNum            = 20
	criticalRateLimitDuration int64 = 20 * 60
)

func rateLimitResponse(c *gin.Context, errorCode string) {
	body := gin.H{"success": false, "message": "请求过于频繁，请稍后再试"}
	if errorCode != "" {
		body["error_code"] = errorCode
	}
	c.JSON(http.StatusTooManyRequests, body)
}

func (s *Server) rateLimitFactory(maxRequestNum int, duration int64, mark string) gin.HandlerFunc {
	return s.rateLimitFactoryWithError(maxRequestNum, duration, mark, "")
}

func (s *Server) rateLimitFactoryWithError(maxRequestNum int, duration int64, mark, errorCode string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !s.rateLimitAllow(mark+c.ClientIP(), maxRequestNum, duration) {
			rateLimitResponse(c, errorCode)
			c.Abort()
			return
		}
		c.Next()
	}
}

// rateLimitAllow 在本地模式（轻后端）下完全不限流；其他模式走原有限流器。
func (s *Server) rateLimitAllow(key string, maxRequestNum int, duration int64) bool {
	if s.deps.Config.LocalMode {
		return true
	}
	return s.limiter.request(key, maxRequestNum, duration)
}

// CriticalRateLimit 登录/注册/验证码等敏感端点（20 次 / 20 分钟 / 每 IP）。
func (s *Server) CriticalRateLimit() gin.HandlerFunc {
	return s.rateLimitFactory(criticalRateLimitNum, criticalRateLimitDuration, "CT")
}

// DownloadRateLimit 资源下载（10 次 / 60 秒 / 每 IP）。
func (s *Server) DownloadRateLimit() gin.HandlerFunc {
	return s.rateLimitFactory(downloadRateLimitNum, downloadRateLimitDuration, "DW")
}

// UploadRateLimit 上传类写接口（10 次 / 60 秒 / 每 IP）。
func (s *Server) UploadRateLimit() gin.HandlerFunc {
	return s.rateLimitFactory(uploadRateLimitNum, uploadRateLimitDuration, "UP")
}
