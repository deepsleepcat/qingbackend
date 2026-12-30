package httpapi

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// requestIDHeader 与网关保持同名，桌面端 IPC 会透传这个响应头。
const requestIDHeader = "X-Oneapi-Request-Id"

// RequestID 为每个请求生成一个短随机 id，写进响应头与上下文。
func RequestID() gin.HandlerFunc {
	return func(c *gin.Context) {
		id := newRequestID()
		c.Set("request_id", id)
		c.Writer.Header().Set(requestIDHeader, id)
		c.Next()
	}
}

func newRequestID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "unknown"
	}
	return hex.EncodeToString(buf)
}

// SecurityHeaders 与网关分支中的同名中间件保持一致：
// 对嵌入式站点和 API 客户端都安全，因此不设置限制资源的 CSP 指令。
func SecurityHeaders(trustProxy bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		headers := c.Writer.Header()
		headers.Set("X-Content-Type-Options", "nosniff")
		headers.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		headers.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), usb=()")
		headers.Set("X-Frame-Options", "DENY")
		headers.Set("Content-Security-Policy", "base-uri 'self'; frame-ancestors 'none'; object-src 'none'")
		if c.Request.TLS != nil || (trustProxy && c.GetHeader("X-Forwarded-Proto") == "https") {
			headers.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		c.Next()
	}
}

// NoStore 让社区响应不被中间代理或浏览器缓存。
func NoStore() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Writer.Header().Set("Cache-Control", "no-store")
		c.Next()
	}
}

// CORS 只对白名单内的来源放行，且仅在需要跨域的开发/独立站场景配置。
// 同源部署（反向代理按路径分流）时白名单为空，此中间件不做任何事。
func CORS(allowedOrigins []string) gin.HandlerFunc {
	return func(c *gin.Context) {
		origin := strings.TrimRight(c.GetHeader("Origin"), "/")
		if origin == "" {
			c.Next()
			return
		}
		if IsCredentialedOrigin(allowedOrigins, origin) {
			headers := c.Writer.Header()
			headers.Set("Access-Control-Allow-Origin", origin)
			headers.Set("Access-Control-Allow-Credentials", "true")
			headers.Add("Vary", "Origin")
			headers.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			headers.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, New-API-User")
			headers.Set("Access-Control-Expose-Headers", requestIDHeader+", Content-Disposition, Content-Length")
			headers.Set("Access-Control-Max-Age", "600")
		}
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}

// IsCredentialedOrigin 判断某个来源是否在允许携带凭据的白名单里。
// 设备审批页的跨域放行也复用这份清单，保证两处口径一致。
func IsCredentialedOrigin(allowedOrigins []string, origin string) bool {
	origin = strings.TrimRight(strings.TrimSpace(origin), "/")
	if origin == "" {
		return false
	}
	for _, allowed := range allowedOrigins {
		if strings.TrimRight(strings.TrimSpace(allowed), "/") == origin {
			return true
		}
	}
	return false
}
