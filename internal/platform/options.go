package platform

import (
	"errors"
	"strconv"
	"strings"

	"gorm.io/gorm"
)

// gatewayOption 是网关 options 表的只读投影，绝不迁移、绝不写入。
type gatewayOption struct {
	Key   string `gorm:"column:key;primaryKey"`
	Value string `gorm:"column:value"`
}

func (gatewayOption) TableName() string { return "options" }

// ErrOptionMissing 表示网关选项表里没有这个键。
var ErrOptionMissing = errors.New("option not found")

// Options 只读访问网关的 options 表（注册/登录开关、敏感词、配额赠送等）。
// 键名与网关一致；读不到时由调用方决定默认值。
// 网关控制台改配置后即刻生效（无缓存），这正是低频管理配置想要的语义。
type Options struct {
	db *gorm.DB
}

// NewOptions 构造只读选项访问器。
func NewOptions(db *gorm.DB) *Options {
	return &Options{db: db}
}

func (o *Options) raw(key string) (string, error) {
	if o == nil || o.db == nil {
		return "", ErrOptionMissing
	}
	var row gatewayOption
	if err := o.db.Select("key", "value").Where("`key` = ?", key).Take(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", ErrOptionMissing
		}
		return "", err
	}
	return row.Value, nil
}

// String 读取字符串选项。
func (o *Options) String(key, def string) string {
	value, err := o.raw(key)
	if err != nil {
		return def
	}
	return value
}

// Bool 读取布尔选项（网关以 "true"/"false" 字符串存储）。
func (o *Options) Bool(key string, def bool) bool {
	value, err := o.raw(key)
	if err != nil || strings.TrimSpace(value) == "" {
		return def
	}
	parsed, parseErr := strconv.ParseBool(strings.TrimSpace(value))
	if parseErr != nil {
		return def
	}
	return parsed
}

// Int 读取整数选项。
func (o *Options) Int(key string, def int) int {
	value, err := o.raw(key)
	if err != nil || strings.TrimSpace(value) == "" {
		return def
	}
	parsed, parseErr := strconv.Atoi(strings.TrimSpace(value))
	if parseErr != nil {
		return def
	}
	return parsed
}

// 以下键名与网关 options 表保持一致（只读）。
const (
	OptionRegisterEnabled          = "RegisterEnabled"
	OptionPasswordRegisterEnabled  = "PasswordRegisterEnabled"
	OptionPasswordLoginEnabled     = "PasswordLoginEnabled"
	OptionEmailVerificationEnabled = "EmailVerificationEnabled"
	OptionEmailDomainRestriction   = "EmailDomainRestrictionEnabled"
	OptionEmailDomainWhitelist     = "EmailDomainWhitelist"
	OptionEmailAliasRestriction    = "EmailAliasRestrictionEnabled"
	OptionQuotaForNewUser          = "QuotaForNewUser"
	OptionQuotaForInviter          = "QuotaForInviter"
	OptionQuotaForInvitee          = "QuotaForInvitee"
	OptionSensitiveWords           = "SensitiveWords"
	OptionTurnstileCheckEnabled    = "TurnstileCheckEnabled"
)
