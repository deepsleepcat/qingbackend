package store

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/glebarez/sqlite"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// DashboardLogSource 是仪表盘只读账本连接。未配置独立连接时复用账号 DB。
type DashboardLogSource struct {
	DB          *gorm.DB
	Independent bool
	close       func() error
}

// Close 只关闭独立连接；复用社区 DB 时为空操作。
func (s *DashboardLogSource) Close() error {
	if s == nil || s.close == nil {
		return nil
	}
	return s.close()
}

// DashboardIdentityDomainMirror 是网关身份域标记的只读投影。
// 该结构只用于 SELECT，不进入 DashboardModels 或社区迁移清单。
type DashboardIdentityDomainMirror struct {
	ID             string `gorm:"column:id;primaryKey"`
	DomainID       string `gorm:"column:domain_id"`
	UsageStartedAt int64  `gorm:"column:usage_started_at"`
}

func (DashboardIdentityDomainMirror) TableName() string { return "dashboard_identity_domains" }

// OpenDashboardLogSource 从环境变量打开账本来源。
// COMMUNITY_DASHBOARD_LOG_SQL_DSN 与 COMMUNITY_DASHBOARD_LOG_SQLITE_PATH 不能同时设置。
// 未设置时复用 base，避免为默认拓扑重复打开连接。
func OpenDashboardLogSource(base *gorm.DB) (*DashboardLogSource, error) {
	if base == nil {
		return nil, errors.New("仪表盘账号数据库为空")
	}
	dsn := strings.TrimSpace(os.Getenv("COMMUNITY_DASHBOARD_LOG_SQL_DSN"))
	path := strings.TrimSpace(os.Getenv("COMMUNITY_DASHBOARD_LOG_SQLITE_PATH"))
	if dsn != "" && path != "" {
		return nil, errors.New("仪表盘日志连接配置冲突")
	}
	if dsn == "" && path == "" {
		return &DashboardLogSource{DB: base}, nil
	}

	var db *gorm.DB
	var err error
	if path != "" {
		if dir := filepath.Dir(path); dir != "." && dir != "" {
			// 只读连接不创建目录；目录不存在时应明确不可用。
			if _, statErr := os.Stat(dir); statErr != nil {
				return nil, fmt.Errorf("仪表盘日志目录不可用: %w", statErr)
			}
		}
		absolute, pathErr := filepath.Abs(path)
		if pathErr != nil {
			return nil, errors.New("仪表盘日志路径无效")
		}
		if _, statErr := os.Stat(absolute); statErr != nil {
			return nil, errors.New("仪表盘日志文件不存在或不可访问")
		}
		uriPath := filepath.ToSlash(absolute)
		if !strings.HasPrefix(uriPath, "/") {
			uriPath = "/" + uriPath
		}
		uri := url.URL{Scheme: "file", Path: uriPath}
		params := url.Values{"mode": {"ro"}, "_pragma": {"busy_timeout(30000)", "query_only(1)"}}
		uri.RawQuery = params.Encode()
		db, err = gorm.Open(sqlite.Open(uri.String()), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	} else {
		if !strings.Contains(dsn, "parseTime=") {
			separator := "?"
			if strings.Contains(dsn, "?") {
				separator = "&"
			}
			dsn += separator + "parseTime=true"
		}
		db, err = gorm.Open(mysql.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	}
	if err != nil {
		return nil, fmt.Errorf("打开仪表盘日志库失败: %w", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("获取仪表盘日志连接池失败: %w", err)
	}
	sqlDB.SetMaxIdleConns(1)
	sqlDB.SetMaxOpenConns(2)
	return &DashboardLogSource{
		DB:          db,
		Independent: true,
		close:       sqlDB.Close,
	}, nil
}

// ValidateDashboardLogIdentity 要求日志来源与账号库携带同一网关身份域标记，
// 并确认新账本表真实存在。独立库缺少标记或与账号库不一致时返回 unavailable，
// 不把同名平台 ID 当作可靠映射。
func ValidateDashboardLogIdentity(logDB, accountDB *gorm.DB) error {
	if logDB == nil || accountDB == nil {
		return errors.New("仪表盘日志身份域无效")
	}
	if !logDB.Migrator().HasTable((&DashboardUsageEvent{}).TableName()) {
		return errors.New("仪表盘账本表尚未迁移")
	}
	if !logDB.Migrator().HasTable((&DashboardIdentityDomainMirror{}).TableName()) ||
		!accountDB.Migrator().HasTable((&DashboardIdentityDomainMirror{}).TableName()) {
		return errors.New("仪表盘身份域标记尚未由网关创建")
	}
	var fromAccount, fromLog DashboardIdentityDomainMirror
	if err := accountDB.Where("id = ?", "gateway").Take(&fromAccount).Error; err != nil {
		return fmt.Errorf("读取账号身份域失败: %w", err)
	}
	if err := logDB.Where("id = ?", "gateway").Take(&fromLog).Error; err != nil {
		return fmt.Errorf("读取日志身份域失败: %w", err)
	}
	if fromAccount.DomainID == "" || fromAccount.UsageStartedAt <= 0 ||
		fromAccount.DomainID != fromLog.DomainID || fromAccount.UsageStartedAt != fromLog.UsageStartedAt {
		return errors.New("仪表盘日志库与账号库身份域不一致")
	}
	return nil
}
