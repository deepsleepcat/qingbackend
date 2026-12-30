package identity

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strings"
	"sync"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
)

// 邮箱验证码语义与旧实现一致：10 分钟有效、单次消费、5 次尝试上限。
const (
	EmailVerificationPurpose = "v"
	VerificationValidMinutes = 10
	MaxVerificationAttempts  = 5
)

var (
	// ErrEmailNotBound 表示该账号还没有社区邮箱身份。
	ErrEmailNotBound = errors.New("尚未绑定社区邮箱")
	// ErrEmailAlreadyTaken 表示邮箱已被其他账号占用。
	ErrEmailAlreadyTaken = errors.New("邮箱地址已被占用")
)

// EmailService 管理社区邮箱身份与验证码。
type EmailService struct {
	db        *gorm.DB
	now       func() int64
	bindLocks [256]sync.Mutex
}

// NewEmailService 构造邮箱身份服务。
func NewEmailService(db *gorm.DB) *EmailService {
	return &EmailService{
		db:  db,
		now: func() int64 { return nowUnix() },
	}
}

// NormalizeEmail 统一邮箱写法（小写、去首尾空格）。
func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func emailHash(email string) string {
	sum := sha256.Sum256([]byte(email))
	return hex.EncodeToString(sum[:])
}

// IssueCode 写入（或覆盖）某邮箱某个用途的验证码，只保存盐化摘要。
func (s *EmailService) IssueCode(email, purpose, code string) error {
	email = NormalizeEmail(email)
	if email == "" || purpose == "" || code == "" {
		return errors.New("验证码参数无效")
	}
	salt, err := platform.NewSalt()
	if err != nil {
		return err
	}
	now := s.now()
	verification := store.EmailVerification{
		Email:     email,
		Purpose:   purpose,
		CodeHash:  platform.VerificationHash(code, salt),
		CodeSalt:  salt,
		ExpiresAt: now + int64(VerificationValidMinutes)*60,
	}
	updates := clause.Assignments(map[string]any{
		"code_hash":   verification.CodeHash,
		"code_salt":   verification.CodeSalt,
		"attempts":    0,
		"expires_at":  verification.ExpiresAt,
		"consumed_at": 0,
		"updated_at":  now,
	})
	return s.db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "email"}, {Name: "purpose"}},
		DoUpdates: updates,
	}).Create(&verification).Error
}

// ConsumeCode 校验并消费验证码；失败的尝试会累加计数。
func (s *EmailService) ConsumeCode(email, purpose, code string) (bool, error) {
	email = NormalizeEmail(email)
	if email == "" || purpose == "" || code == "" {
		return false, nil
	}
	var valid bool
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var innerErr error
		valid, innerErr = consumeCodeTx(tx, email, purpose, code, s.now())
		return innerErr
	})
	return valid, err
}

// CleanupExpired 删除已过期或已消费的验证码记录。
func (s *EmailService) CleanupExpired() error {
	return s.db.Where("expires_at <= ? OR consumed_at > 0", s.now()).
		Delete(&store.EmailVerification{}).Error
}

// DeleteCode 删除某邮箱某用途的验证码：发送邮件失败时回滚签发，
// 避免留下一个仍可使用的码。
func (s *EmailService) DeleteCode(email, purpose string) error {
	canonical := NormalizeEmail(email)
	if canonical == "" {
		return nil
	}
	return s.db.Where("email = ? AND purpose = ?", canonical, purpose).
		Delete(&store.EmailVerification{}).Error
}

func (s *EmailService) RegisterLocalAccount(in platform.RegisterAccountInput, email string, role int) (int, error) {
	email = NormalizeEmail(email)
	taken, err := s.IsEmailTaken(email, 0)
	if err != nil {
		return 0, err
	}
	if taken {
		return 0, ErrEmailAlreadyTaken
	}
	var id int
	err = s.db.Transaction(func(tx *gorm.DB) error {
		userID, err := platform.RegisterAccount(tx, in)
		if err != nil {
			return err
		}
		if err := tx.Exec(`UPDATE users SET role = ?, status = 1, "group" = 'default' WHERE id = ?`, role, userID).Error; err != nil {
			return err
		}
		id = userID
		return upsertIdentity(tx, userID, email, s.now())
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}

// RecordVerifiedIdentity 注册流程专用：验证码已在注册事务外消费成功，
// 这里直接落社区邮箱身份（已验证状态）。
func (s *EmailService) RecordVerifiedIdentity(userId int, email string) error {
	email = NormalizeEmail(email)
	if userId <= 0 || email == "" {
		return errors.New("邮箱身份参数无效")
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		return upsertIdentity(tx, userId, email, s.now())
	})
}

// Identity 返回账号的社区邮箱身份；未绑定时返回 ErrEmailNotBound。
func (s *EmailService) Identity(userId int) (*store.CommunityAccountEmail, error) {
	if userId <= 0 {
		return nil, ErrEmailNotBound
	}
	var identity store.CommunityAccountEmail
	err := s.db.Where("user_id = ?", userId).Take(&identity).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrEmailNotBound
	}
	if err != nil {
		return nil, err
	}
	return &identity, nil
}

// IsVerified 表示账号已完成社区邮箱验证（发帖门禁的依据）。
func (s *EmailService) IsVerified(userId int) (bool, error) {
	identity, err := s.Identity(userId)
	if errors.Is(err, ErrEmailNotBound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return identity.VerifiedAt > 0 && identity.Email != "", nil
}

// IsEmailTaken 判断邮箱是否已被其他账号占用。
func (s *EmailService) IsEmailTaken(email string, exceptUserId int) (bool, error) {
	email = NormalizeEmail(email)
	if email == "" {
		return false, nil
	}
	query := s.db.Model(&store.CommunityAccountEmail{}).
		Where("email_hash = ? OR LOWER(email) = ?", emailHash(email), email)
	if exceptUserId > 0 {
		query = query.Where("user_id <> ?", exceptUserId)
	}
	var count int64
	if err := query.Limit(1).Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

// BindVerifiedEmail 用验证码把邮箱绑定到账号（先占位检查、后消费验证码、再落库）。
func (s *EmailService) BindVerifiedEmail(userId int, email, code string) (bool, error) {
	email = NormalizeEmail(email)
	if userId <= 0 || email == "" || code == "" {
		return false, nil
	}
	unlock := s.lockEmail(email)
	defer unlock()

	bound := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var existing store.CommunityAccountEmail
		result := tx.Where("(email_hash = ? OR LOWER(email) = ?) AND user_id <> ?", emailHash(email), email, userId).
			Limit(1).Find(&existing)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 1 {
			return ErrEmailAlreadyTaken
		}

		valid, err := consumeCodeTx(tx, email, EmailVerificationPurpose, code, s.now())
		if err != nil {
			return err
		}
		if !valid {
			return nil
		}
		if err := upsertIdentity(tx, userId, email, s.now()); err != nil {
			return err
		}
		bound = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return bound, nil
}

func upsertIdentity(tx *gorm.DB, userId int, email string, now int64) error {
	var identity store.CommunityAccountEmail
	err := tx.Where("user_id = ?", userId).Take(&identity).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		created := store.CommunityAccountEmail{
			UserId:      userId,
			Email:       email,
			EmailHash:   emailHash(email),
			VerifiedAt:  now,
			CreatedTime: now,
			UpdatedTime: now,
		}
		if err := tx.Create(&created).Error; err != nil {
			if isEmailHashConflict(err) {
				return ErrEmailAlreadyTaken
			}
			return err
		}
		return nil
	case err != nil:
		return err
	}

	updates := map[string]any{
		"email":        email,
		"email_hash":   emailHash(email),
		"verified_at":  now,
		"updated_time": now,
	}
	if err := tx.Model(&store.CommunityAccountEmail{}).Where("id = ?", identity.Id).Updates(updates).Error; err != nil {
		if isEmailHashConflict(err) {
			return ErrEmailAlreadyTaken
		}
		return err
	}
	return nil
}

func consumeCodeTx(tx *gorm.DB, email, purpose, code string, now int64) (bool, error) {
	var verification store.EmailVerification
	err := tx.Where("email = ? AND purpose = ? AND expires_at > ? AND consumed_at = 0 AND attempts < ?",
		email, purpose, now, MaxVerificationAttempts).First(&verification).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	if platform.VerificationHash(code, verification.CodeSalt) != verification.CodeHash {
		result := tx.Model(&store.EmailVerification{}).
			Where("id = ? AND consumed_at = 0 AND attempts < ?", verification.Id, MaxVerificationAttempts).
			UpdateColumn("attempts", gorm.Expr("attempts + ?", 1))
		if result.Error != nil {
			return false, result.Error
		}
		return false, nil
	}

	result := tx.Model(&store.EmailVerification{}).
		Where("id = ? AND consumed_at = 0 AND attempts < ?", verification.Id, MaxVerificationAttempts).
		UpdateColumn("consumed_at", now)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

func isEmailHashConflict(err error) bool {
	message := strings.ToLower(err.Error())
	if !strings.Contains(message, "email_hash") {
		return false
	}
	return strings.Contains(message, "unique") || strings.Contains(message, "duplicate")
}

func (s *EmailService) lockEmail(email string) func() {
	hash := sha256.Sum256([]byte(email))
	index := binary.BigEndian.Uint16(hash[:2]) % uint16(len(s.bindLocks))
	s.bindLocks[index].Lock()
	return s.bindLocks[index].Unlock
}
