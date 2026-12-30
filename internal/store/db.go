// Package store 负责社区服务的数据库连接、迁移与查询实现。
//
// 表归属（务必遵守）：
//   - 社区服务拥有并迁移：community_*、cloudbag_*、
//     email_verifications、user_avatars、biz_usage_records、community_sessions、
//     community_account_emails；
//   - 网关拥有：users、tokens、channels、options、logs 等。
//     社区服务只读 users 的 4 个列（见 platform.User），绝不迁移、绝不写入。
package store

import (
	"fmt"
	stdlog "log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"ohmytx/community/internal/config"
)

// OwnedModels 返回社区服务负责建表与迁移的表清单。
//
// 这份清单是「表归属」的可执行版本：platform.User 绝不能出现在这里，
// 否则 GORM 会给网关的 users 表补列。store 包内有测试守护这一点。
func OwnedModels() []any {
	models := []any{
		&CommunitySession{},
		&OperationsAudit{},
		&CommunityAccountEmail{},
		&EmailVerification{},
		&CommunityPost{},
		&CommunityComment{},
		&CommunityResource{},
		&CommunityPostMeta{},
		&CommunityTag{},
		&CommunityPostTag{},
		&CommunityPostLike{},
		&CommunityUserFollow{},
		&CommunityModerationEvent{},
		&CommunityResourceQuotaAccount{},
		&CloudBagRepository{},
		&CloudBagRepoMember{},
		&CloudBagObject{},
		&CloudBagVersion{},
		&CloudBagVersionFile{},
		&CloudBagRelease{},
		&CloudBagShareLink{},
		&CloudBagSyncOp{},
		&CloudBagQuotaLedger{},
		&CloudBagQuotaAccount{},
		&UserAvatar{},
		&BizUsageRecord{},
	}
	models = append(models, DashboardModels()...)
	return append(models, RenovationCommunityModels()...)
}

// Open 按配置打开数据库连接。SQLite 用于本地开发与测试，MySQL/MariaDB 用于生产。
func Open(cfg config.Config) (*gorm.DB, error) {
	if cfg.UseSQLite() {
		return openSQLite(cfg.SQLitePath)
	}
	return openMySQL(cfg.SQLDSN)
}

// newGormLogger 让日志只关注真正的异常：
// 「记录不存在」是正常业务分支（例如探测账号），不应打印成错误。
func newGormLogger() logger.Interface {
	return logger.New(
		stdlog.New(os.Stderr, "", stdlog.LstdFlags),
		logger.Config{
			SlowThreshold:             200 * time.Millisecond,
			LogLevel:                  logger.Warn,
			IgnoreRecordNotFoundError: true,
			ParameterizedQueries:      true,
			Colorful:                  false,
		},
	)
}

func openSQLite(path string) (*gorm.DB, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, fmt.Errorf("SQLite 路径不能为空")
	}
	if dir := filepath.Dir(path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("创建 SQLite 目录失败: %w", err)
		}
	}
	// 与网关相同的 pragma：WAL + 忙等待，保证多进程访问同一文件时行为可预期。
	dsn := path + "?_pragma=busy_timeout(30000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: newGormLogger()})
	if err != nil {
		return nil, fmt.Errorf("打开 SQLite 失败: %w", err)
	}
	return db, nil
}

func openMySQL(dsn string) (*gorm.DB, error) {
	if !strings.Contains(dsn, "parseTime=") {
		separator := "?"
		if strings.Contains(dsn, "?") {
			separator = "&"
		}
		dsn += separator + "parseTime=true"
	}
	// DisableWithReturning：MariaDB ≥10.5 时 GORM 会给 INSERT 追加 RETURNING，
	// 使 OnConflict(DoNothing)→`ON DUPLICATE KEY UPDATE pk=pk` 的重复路径 RowsAffected
	// 按返回行数报 1（而非 SQL affected-rows 的 0），并把**既有行主键**回填进待插入
	// 结构体——上传 dedup 判定失效（同 sha 并发全按新登记重复计费），且发布失败补偿
	// 会把既有他 owner 的行绑成本次 objectID（E2E D-A）。禁用后恢复标准语义
	// （重复 0、成功 1、重复不回填主键），主键由 LastInsertId 回填；SQLite 不受影响。
	db, err := gorm.Open(mysql.New(mysql.Config{DSN: dsn, DisableWithReturning: true}), &gorm.Config{Logger: newGormLogger()})
	if err != nil {
		return nil, fmt.Errorf("打开数据库连接失败: %w", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("获取数据库连接池失败: %w", err)
	}
	sqlDB.SetMaxIdleConns(10)
	sqlDB.SetMaxOpenConns(50)
	sqlDB.SetConnMaxLifetime(time.Hour)
	return db, nil
}

// Migrate 只迁移社区服务自己的表，不清理历史身份表或会话列。
func Migrate(db *gorm.DB) error {
	if err := prepareCloudBagPathKeys(db); err != nil {
		return err
	}
	if err := db.AutoMigrate(OwnedModels()...); err != nil {
		return fmt.Errorf("迁移社区表失败: %w", err)
	}
	return finishCloudBagPathKeys(db)
}
