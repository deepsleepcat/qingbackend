package store

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	mysqlDriver "github.com/go-sql-driver/mysql"
	"gorm.io/gorm"

	"ohmytx/community/internal/config"
)

type OperationsAudit struct {
	ID        int64     `json:"id" gorm:"primaryKey;index:idx_ops_target,priority:4;index:idx_ops_result,priority:2;index:idx_ops_source,priority:2"`
	Time      time.Time `json:"time" gorm:"autoCreateTime;not null"`
	Actor     string    `json:"actor" gorm:"size:191;not null"`
	Action    string    `json:"action" gorm:"size:32;not null;index:idx_ops_target,priority:2"`
	Target    string    `json:"target" gorm:"size:191;not null"`
	TargetID  int       `json:"-" gorm:"not null;index:idx_ops_target,priority:1"`
	Source    string    `json:"source" gorm:"size:16;not null;index:idx_ops_source,priority:1"`
	Address   string    `json:"address" gorm:"size:45;not null"`
	Result    string    `json:"result" gorm:"size:16;not null;index:idx_ops_target,priority:3;index:idx_ops_result,priority:1"`
	Reason    string    `json:"reason" gorm:"size:48;not null"`
	RequestID string    `json:"request_id" gorm:"size:64;not null;index"`
}

func (OperationsAudit) TableName() string { return "ohmytx_operations_audit" }

func ValidateEnvironment(cfg config.Config) error {
	switch cfg.Environment {
	case "local":
	case "production", "qa":
		if cfg.UseSQLite() || cfg.GatewayURL == "" || cfg.PublicOrigin == "" || cfg.SessionKeySecret == "" {
			return errors.New("database, gateway, public origin and session secret must be explicitly configured")
		}
	default:
		return errors.New("invalid OHMYTX_ENV")
	}
	if cfg.GatewayURL != "" && !validOrigin(cfg.GatewayURL, false) {
		return errors.New("invalid internal gateway URL")
	}
	if (cfg.PublicOrigin != "" && !validOrigin(cfg.PublicOrigin, true)) || (cfg.Environment == "production" && !strings.HasPrefix(cfg.PublicOrigin, "https://")) {
		return errors.New("invalid public origin")
	}
	if cfg.UseSQLite() {
		if cfg.GatewayURL != "" {
			return errors.New("gateway authentication requires a shared database")
		}
		return nil
	}
	if cfg.ExpectedDatabase == "" || (cfg.Environment == "production") != strings.EqualFold(cfg.ExpectedDatabase, "ohmytx") {
		return errors.New("database is not allowed for this environment")
	}
	dsn, err := mysqlDriver.ParseDSN(cfg.SQLDSN)
	if err != nil || dsn.DBName != cfg.ExpectedDatabase {
		return errors.New("configured database does not match environment")
	}
	return nil
}

func CheckEnvironment(db *gorm.DB, cfg config.Config) (string, error) {
	if cfg.UseSQLite() {
		return "sqlite", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var database string
	if err := db.WithContext(ctx).Raw("SELECT DATABASE()").Scan(&database).Error; err != nil {
		return "", errors.New("cannot identify connected database")
	}
	if database != cfg.ExpectedDatabase {
		return "", errors.New("connected database does not match environment configuration")
	}
	return database, nil
}

func validOrigin(value string, allowHTTPS bool) bool {
	u, err := url.Parse(value)
	return err == nil && (u.Scheme == "http" || allowHTTPS && u.Scheme == "https") &&
		u.Hostname() != "" && u.User == nil && u.Path == "" && !u.ForceQuery && u.RawQuery == "" && !strings.Contains(value, "#")
}
