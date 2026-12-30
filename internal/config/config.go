// Package config 汇总社区服务的运行时配置。
// 所有配置来自环境变量，本地开发与容器部署共用同一套代码路径。
package config

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"strconv"
	"strings"
)

// Config 是社区服务的配置快照，进程启动时读取一次。
type Config struct {
	Listen               string
	Environment          string
	// LocalMode 表示轻后端本地模式：无网关、SQLite、本地账号注册即已验证邮箱。
	// 仅 cmd/qingbackend 显式开启，生产路径保持 false。
	LocalMode            bool
	ExpectedDatabase     string
	GatewayURL           string
	PublicOrigin         string
	DeploymentStatusPath string

	// SQLDSN 沿用网关的约定：留空或 "local" 表示 SQLite，
	// 其余按 MySQL/MariaDB（MySQL 协议）解析。
	// SQLitePath 仅在 SQLite 模式下生效。
	SQLDSN     string
	SQLitePath string

	// SessionKeySecret 是社区会话令牌的 HMAC 密钥。默认读取 SESSION_SECRET；
	// 单独配置可独立轮换社区会话密钥。
	SessionKeySecret string

	// SystemName 用于邮件发件人显示名等场景。
	SystemName string

	// ResourceDir / AvatarDir / CloudbagDir 是社区资源、头像与云书包对象的
	// 落盘目录。云书包对象路径仅由内容 sha256 推导（<dir>/<sha[:2]>/<sha[2:]>）。
	ResourceDir string
	AvatarDir   string
	CloudbagDir string

	// 云书包独立配额限值（契约 J7，与社区资源配额互不读写）：
	// 单文件 ≤50MiB 固定；单仓库 / 单用户 / 全站 / 单次导出可按环境调。
	CloudBagRepoQuota   int64
	CloudBagUserQuota   int64
	CloudBagGlobalQuota int64
	CloudBagExportLimit int64

	// TrustProxy 为真时信任 X-Forwarded-Proto/Host 来推断对外源。
	TrustProxy bool
	// TrustedProxyCIDRs 是采信 X-Forwarded-For 的反代来源（IP 或 CIDR 列表，见
	// TRUSTED_PROXY_CIDRS）。为空时退回环回地址（同机反代的默认安全值）；容器编排下
	// 反代与社区服务同处一个 compose 网络、TCP 对端是容器 IP 而非环回，必须显式注入
	// 该网段，否则 c.ClientIP() 对全部用户返回同一地址、所有按 IP 限流桶坍缩成单桶。
	TrustedProxyCIDRs []string
	// CORSOrigins 是允许跨域携带凭据的来源清单；同源部署时留空即可。
	CORSOrigins []string

	SMTP SMTPConfig
}

// SMTPConfig 是社区验证码邮件的发送配置。
type SMTPConfig struct {
	Server  string
	Port    int
	Account string
	Token   string
	From    string
	SSL     bool
}

// Load 从环境变量读取配置并填充默认值。
func Load() Config {
	sessionSecret := strings.TrimSpace(os.Getenv("SESSION_SECRET"))
	cfg := Config{
		Listen:               envOrDefault("COMMUNITY_LISTEN", "127.0.0.1:3100"),
		Environment:          envOrDefault("OHMYTX_ENV", "local"),
		ExpectedDatabase:     strings.TrimSpace(os.Getenv("OHMYTX_DATABASE")),
		GatewayURL:           strings.TrimRight(strings.TrimSpace(os.Getenv("OHMYTX_GATEWAY_URL")), "/"),
		PublicOrigin:         strings.TrimRight(strings.TrimSpace(os.Getenv("OHMYTX_PUBLIC_ORIGIN")), "/"),
		DeploymentStatusPath: strings.TrimSpace(os.Getenv("OHMYTX_DEPLOYMENT_STATUS_FILE")),
		SQLDSN:               strings.TrimSpace(os.Getenv("COMMUNITY_SQL_DSN")),
		SQLitePath:           envOrDefault("COMMUNITY_SQLITE_PATH", "data/community.db"),
		SessionKeySecret:     envOrDefault("COMMUNITY_SESSION_KEY_SECRET", sessionSecret),
		SystemName:           envOrDefault("COMMUNITY_SYSTEM_NAME", "铁锈工坊"),
		ResourceDir:          envOrDefault("COMMUNITY_RESOURCE_DIR", "data/community-resources"),
		AvatarDir:            envOrDefault("AVATAR_DIR", "data/avatars"),
		CloudbagDir:          envOrDefault("COMMUNITY_CLOUDBAG_DIR", "data/cloudbag"),
		CloudBagRepoQuota:    envInt64("COMMUNITY_CLOUDBAG_REPO_QUOTA", 512<<20),
		CloudBagUserQuota:    envInt64("COMMUNITY_CLOUDBAG_USER_QUOTA", 2<<30),
		CloudBagGlobalQuota:  envInt64("COMMUNITY_CLOUDBAG_GLOBAL_QUOTA", 5<<30),
		CloudBagExportLimit:  envInt64("COMMUNITY_CLOUDBAG_EXPORT_LIMIT", 512<<20),
		TrustProxy:           envBool("TRUST_PROXY_HEADERS", false),
		TrustedProxyCIDRs:    splitList(os.Getenv("TRUSTED_PROXY_CIDRS")),
		CORSOrigins:          splitList(os.Getenv("CORS_ALLOWED_ORIGINS")),
		SMTP: SMTPConfig{
			Server:  strings.TrimSpace(os.Getenv("SMTP_SERVER")),
			Port:    envInt("SMTP_PORT", 587),
			Account: strings.TrimSpace(os.Getenv("SMTP_ACCOUNT")),
			Token:   os.Getenv("SMTP_TOKEN"),
			From:    strings.TrimSpace(os.Getenv("SMTP_FROM")),
			SSL:     envBool("SMTP_SSL_ENABLED", false),
		},
	}
	if cfg.Environment == "local" && cfg.SessionKeySecret == "" {
		cfg.SessionKeySecret = randomFallbackSecret()
	}
	return cfg
}

// randomFallbackSecret 只在缺少配置时兜底，避免用空密钥做 HMAC。
func randomFallbackSecret() string {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		panic("failed to generate fallback session key secret: " + err.Error())
	}
	return hex.EncodeToString(buf)
}

// UseSQLite 表示当前配置走 SQLite（本地开发与测试）。
func (c Config) UseSQLite() bool {
	dsn := strings.TrimSpace(c.SQLDSN)
	return dsn == "" || strings.EqualFold(dsn, "local")
}

// EmailEnabled 表示验证码邮件通道是否已配置完整。
func (c Config) EmailEnabled() bool {
	return c.SMTP.Server != "" && c.SMTP.Account != "" && c.SMTP.Token != ""
}

func envOrDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envBool(key string, def bool) bool {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	parsed, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return parsed
}

func envInt(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	parsed, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return parsed
}

func envInt64(key string, def int64) int64 {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	parsed, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return def
	}
	return parsed
}

func splitList(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
