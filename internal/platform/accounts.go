package platform

import (
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

// accounts.go 是「账号开通适配器」：社区服务对网关 users 表仅有的
// 两个特殊访问点——
//  1. 注册：INSERT 固定列（桌面端 /api/auth/register 契约要求注册即用）；
//  2. 登录：只读 password 哈希列做 bcrypt 或 Argon2id 校验，兼容控制台现有账号。
//
// 其余一切访问仍走 UserStore 的 6 列只读投影。账号生命周期的其余操作
// （改密、封禁、删除）归网关控制台。网关升级时核对本文件即可。

// accountCredentials 是登录场景的凭据投影（唯一允许读 password 列的结构体）。
// DeletedAt 与 fork 的 model.User 对齐：GORM 据此自动加 deleted_at IS NULL，
// 保证控制台注销（软删除）的账号无法再通过登录拿到新会话令牌。
type accountCredentials struct {
	Id        int            `gorm:"column:id;primaryKey"`
	Username  string         `gorm:"column:username"`
	Password  string         `gorm:"column:password"`
	Status    int            `gorm:"column:status"`
	DeletedAt gorm.DeletedAt `gorm:"index"`
}

func (accountCredentials) TableName() string { return "users" }

// ErrAccountNotFound 表示用户名/邮箱没有对应账号（含已注销）。
var ErrAccountNotFound = errors.New("用户不存在")

// FindLoginAccount 按用户名或控制台邮箱定位账号，只取凭据四列。
// 已注销（软删除）的账号视为不存在——fork 的 ValidateAndFill 经
// model.User.DeletedAt 默认排除软删除行，这里必须保持同一语义。
func FindLoginAccount(db *gorm.DB, identifier string) (*accountCredentials, error) {
	identifier = strings.TrimSpace(identifier)
	if identifier == "" {
		return nil, ErrAccountNotFound
	}
	var row accountCredentials
	err := db.Select("id", "username", "password", "status").
		Where("username = ? OR LOWER(email) = ?", identifier, strings.ToLower(identifier)).
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrAccountNotFound
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

const (
	argon2PHCAlgorithm = "argon2id"
	argon2PHCVersion   = "v=19"

	// 登录在 256 MiB 容器内运行；当前正式账号的 m=19456 约为 19 MiB。
	// 解析时限制成本，避免数据库中的异常哈希耗尽社区服务内存。
	maxArgon2MemoryKiB = 128 * 1024
	maxArgon2Time      = 10
	maxArgon2Threads   = 64
	maxArgon2HashBytes = 1 << 20
)

// VerifyPassword 校验网关 users 表中的 bcrypt 或 Argon2id 密码哈希。
func VerifyPassword(password, hash string) bool {
	if strings.HasPrefix(hash, "$argon2id$") {
		return verifyArgon2idPassword(password, hash)
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

func verifyArgon2idPassword(password, encodedHash string) bool {
	parts := strings.Split(encodedHash, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != argon2PHCAlgorithm || parts[2] != argon2PHCVersion {
		return false
	}

	memory, timeCost, threads, ok := parseArgon2idParameters(parts[3])
	if !ok {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) < 8 {
		return false
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(expected) == 0 || len(expected) > maxArgon2HashBytes {
		return false
	}

	derived := argon2.IDKey([]byte(password), salt, timeCost, memory, threads, uint32(len(expected)))
	return subtle.ConstantTimeCompare(derived, expected) == 1
}

func parseArgon2idParameters(encoded string) (memory, timeCost uint32, threads uint8, ok bool) {
	var memoryValue, timeValue, threadsValue uint64
	seen := make(map[string]bool, 3)
	for _, item := range strings.Split(encoded, ",") {
		pair := strings.SplitN(item, "=", 2)
		if len(pair) != 2 || seen[pair[0]] {
			return 0, 0, 0, false
		}
		seen[pair[0]] = true
		value, err := strconv.ParseUint(pair[1], 10, 32)
		if err != nil {
			return 0, 0, 0, false
		}
		switch pair[0] {
		case "m":
			memoryValue = value
		case "t":
			timeValue = value
		case "p":
			threadsValue = value
		default:
			return 0, 0, 0, false
		}
	}
	if !seen["m"] || !seen["t"] || !seen["p"] ||
		memoryValue == 0 || memoryValue > maxArgon2MemoryKiB ||
		timeValue == 0 || timeValue > maxArgon2Time ||
		threadsValue == 0 || threadsValue > maxArgon2Threads ||
		memoryValue < threadsValue*8 {
		return 0, 0, 0, false
	}
	return uint32(memoryValue), uint32(timeValue), uint8(threadsValue), true
}

// HashPassword 生成 bcrypt 哈希。
func HashPassword(password string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(hash), nil
}

// charsetAlnum 与网关 keyChars 一致（邀请码等短随机串沿用同一字符集）。
const charsetAlnum = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"

// RegisterAccountInput 是注册账号所需的最小字段集。
type RegisterAccountInput struct {
	Username    string
	Password    string
	DisplayName string
	Quota       int
	InviterId   int
}

// provisionedAccount 只承载注册 INSERT 的固定列；role/status/email 等
// 交给数据库默认值（与 rc37 的 users schema 兼容：auth_version 等新列
// 都有默认值，email_hash 列在 rc37 已不存在）。
type provisionedAccount struct {
	Id          int    `gorm:"column:id;primaryKey"`
	Username    string `gorm:"column:username"`
	Password    string `gorm:"column:password"`
	DisplayName string `gorm:"column:display_name"`
	Quota       int    `gorm:"column:quota"`
	AffCode     string `gorm:"column:aff_code"`
	InviterId   int    `gorm:"column:inviter_id"`
}

func (provisionedAccount) TableName() string { return "users" }

// RegisterAccount 在网关 users 表创建账号，返回新账号 id。
// 邮箱不写入 users（rc37 已移除 email_hash；社区邮箱身份在
// community_account_emails，见 identity.EmailService）。
func RegisterAccount(db *gorm.DB, in RegisterAccountInput) (int, error) {
	hash, err := HashPassword(in.Password)
	if err != nil {
		return 0, err
	}
	affCode, err := GenerateRandomString(4, charsetAlnum)
	if err != nil {
		return 0, err
	}
	row := provisionedAccount{
		Username:    in.Username,
		Password:    hash,
		DisplayName: in.DisplayName,
		Quota:       in.Quota,
		AffCode:     affCode,
		InviterId:   in.InviterId,
	}
	if err := db.Create(&row).Error; err != nil {
		return 0, err
	}
	return row.Id, nil
}

// AccountExistsOrDeleted 判断用户名或控制台邮箱是否已被占用（含软删除，
// 与网关控制台的唯一性判定一致；注销账号的用户名不可复用）。
func AccountExistsOrDeleted(db *gorm.DB, username, email string) (bool, error) {
	username = strings.TrimSpace(username)
	email = strings.ToLower(strings.TrimSpace(email))
	if username == "" && email == "" {
		return false, nil
	}
	query := db.Unscoped().Model(&accountCredentials{}).Select("id")
	if username != "" && email != "" {
		query = query.Where("username = ? OR LOWER(email) = ?", username, email)
	} else if username != "" {
		query = query.Where("username = ?", username)
	} else {
		query = query.Where("LOWER(email) = ?", email)
	}
	var count int64
	if err := query.Limit(1).Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

// FindUserIdByAffCode 按邀请码找邀请人；找不到返回 0（与旧实现一致，
// 注册不因邀请码无效而失败）。软删除的邀请人同样视为不存在（fork 的
// GetUserIdByAffCode 走 model.User，默认排除已注销账号）。
func FindUserIdByAffCode(db *gorm.DB, affCode string) int {
	affCode = strings.TrimSpace(affCode)
	if affCode == "" {
		return 0
	}
	var row struct {
		Id int `gorm:"column:id"`
	}
	if err := db.Select("id").Table("users").Where("aff_code = ? AND deleted_at IS NULL", affCode).First(&row).Error; err != nil {
		return 0
	}
	return row.Id
}

// GrantQuota 把注册赠送额度加到账号上。只在管理员配置了赠送金额时调用；
// 旧实现还会写网关 logs 表的赠送流水，这里刻意省略（logs 归网关）。
func GrantQuota(db *gorm.DB, userId, amount int) error {
	if userId <= 0 || amount == 0 {
		return nil
	}
	return db.Exec("UPDATE users SET quota = quota + ? WHERE id = ?", amount, userId).Error
}
