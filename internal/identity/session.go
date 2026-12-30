// Package identity 负责社区身份：会话令牌与社区邮箱身份。
//
// 数据边界：只读写社区自有表（community_sessions / community_account_emails /
// email_verifications），从不写网关的 users 表。
package identity

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
)

// 会话语义：30 天有效、每账号最多保留 5 个活跃客户端会话。
const (
	SessionLifetimeSeconds int64 = 30 * 24 * 60 * 60
	MaxActiveSessions            = 5

	SessionStatusEnabled  = 1
	SessionStatusDisabled = 2

	SessionSourceWeb     = "web"
	SessionSourceDesktop = "desktop"
)

var (
	// ErrSessionMissing 表示请求未携带令牌明文（客户端契约文案，与 fork 一致）。
	ErrSessionMissing = errors.New("未提供令牌")
	// ErrSessionInvalid 表示令牌不存在或格式不正确（客户端契约文案，与 fork 一致）。
	ErrSessionInvalid = errors.New("无效的令牌")
	// ErrSessionExpired 表示令牌已过期。
	ErrSessionExpired = errors.New("该令牌已过期")
	// ErrSessionUnavailable 表示令牌被禁用。
	ErrSessionUnavailable = errors.New("该令牌状态不可用")
)

// SessionService 管理社区会话令牌的生命周期。
type SessionService struct {
	db     *gorm.DB
	secret string
	now    func() int64
	locks  [1024]sync.Mutex
}

// NewSessionService 构造会话服务；sessionKeySecret 用于令牌摘要。
func NewSessionService(db *gorm.DB, sessionKeySecret string) *SessionService {
	return &SessionService{
		db:     db,
		secret: sessionKeySecret,
		now:    func() int64 { return time.Now().Unix() },
	}
}

// Create 签发会话：返回的明文只在本次响应中出现一次，库里只留摘要。
func (s *SessionService) Create(userId int, username, source, deviceName string) (string, *store.CommunitySession, error) {
	return s.createOn(s.db, userId, username, source, deviceName, nil)
}

func (s *SessionService) CreateVerified(ctx context.Context, account platform.OperationsUser, source string) (string, error) {
	wire, _, err := s.createOn(s.db.WithContext(ctx), account.ID, account.Username, source, "", &account.AuthVersion)
	return wire, err
}

func (s *SessionService) createOn(db *gorm.DB, userId int, username, source, deviceName string, expectedVersion *int64) (string, *store.CommunitySession, error) {
	if userId <= 0 {
		return "", nil, ErrSessionInvalid
	}
	unlock := s.lockUser(userId)
	defer unlock()

	key, err := platform.GenerateSessionKey()
	if err != nil {
		return "", nil, err
	}
	now := s.now()
	session := &store.CommunitySession{
		UserId:       userId,
		KeyHash:      platform.SessionKeyHash(s.secret, key),
		KeyPreview:   platform.KeyPreview(key),
		Name:         truncateRunes(username+"的社区会话", 128),
		Source:       truncateRunes(source, 32),
		DeviceName:   truncateRunes(deviceName, 64),
		Status:       SessionStatusEnabled,
		CreatedTime:  now,
		AccessedTime: now,
		ExpiredTime:  now + SessionLifetimeSeconds,
	}

	err = db.Transaction(func(tx *gorm.DB) error {
		if expectedVersion != nil {
			account, err := platform.LockOperationsUser(tx, userId)
			if err != nil {
				return err
			}
			if !account.Active() || account.AuthVersion != *expectedVersion {
				return ErrSessionUnavailable
			}
			session.UserAuthVersion = expectedVersion
		}
		if err := tx.Create(session).Error; err != nil {
			return err
		}
		// 先清掉已过期的会话，再只保留最新的若干个。
		if err := tx.Where("user_id = ? AND expired_time > 0 AND expired_time <= ?", userId, now).
			Delete(&store.CommunitySession{}).Error; err != nil {
			return err
		}
		quota := MaxActiveSessions
		activeWhere := "user_id = ? AND status = ? AND expired_time > ?"
		activeArgs := []interface{}{userId, SessionStatusEnabled, now}
		var active []store.CommunitySession
		if err := tx.Where(activeWhere, activeArgs...).
			Order("created_time desc, id desc").Find(&active).Error; err != nil {
			return err
		}
		for index := quota; index < len(active); index++ {
			if err := tx.Delete(&active[index]).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return "", nil, err
	}
	return "sk-" + key, session, nil
}

// Validate 用令牌明文查出对应会话。
func (s *SessionService) Validate(wireKey string) (*store.CommunitySession, error) {
	session, _, err := s.ValidateWithUser(wireKey)
	return session, err
}

// ValidateWithUser returns a verified user for versioned sessions only.
func (s *SessionService) ValidateWithUser(wireKey string) (*store.CommunitySession, *platform.User, error) {
	key := strings.TrimPrefix(strings.TrimSpace(wireKey), "sk-")
	if key == "" {
		return nil, nil, ErrSessionMissing
	}
	if len(key) > 128 {
		return nil, nil, ErrSessionInvalid
	}

	var session store.CommunitySession
	err := s.db.Where("key_hash = ?", platform.SessionKeyHash(s.secret, key)).Take(&session).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, ErrSessionInvalid
	}
	if err != nil {
		return nil, nil, err
	}
	if session.Status != SessionStatusEnabled {
		return nil, nil, ErrSessionUnavailable
	}
	if session.ExpiredTime > 0 && session.ExpiredTime < s.now() {
		return nil, nil, ErrSessionExpired
	}
	if session.UserAuthVersion == nil {
		return &session, nil, nil
	}
	user, err := store.GetUserAtAuthVersion(s.db, session.UserId, *session.UserAuthVersion)
	if err != nil || !user.IsEnabled() {
		return nil, nil, ErrSessionUnavailable
	}
	return &session, user, nil
}

// Revoke 撤销指定的本人会话（登出）。
func (s *SessionService) Revoke(userId, sessionId int) error {
	if userId <= 0 || sessionId <= 0 {
		return ErrSessionInvalid
	}
	result := s.db.Where("id = ? AND user_id = ?", sessionId, userId).Delete(&store.CommunitySession{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrSessionInvalid
	}
	return nil
}

// RevokeAllForUser 撤销某账号的全部会话（用于账号清理）。
func (s *SessionService) RevokeAllForUser(userId int) error {
	if userId <= 0 {
		return ErrSessionInvalid
	}
	return s.db.Where("user_id = ?", userId).Delete(&store.CommunitySession{}).Error
}

// ActiveCountForUser 返回未过期的会话数量。
func (s *SessionService) ActiveCountForUser(userId int) (int64, error) {
	if userId <= 0 {
		return 0, ErrSessionInvalid
	}
	var count int64
	err := s.db.Model(&store.CommunitySession{}).
		Where("user_id = ? AND status = ? AND expired_time > ?", userId, SessionStatusEnabled, s.now()).
		Count(&count).Error
	return count, err
}

// CleanupExpired 删除已过期会话，返回删除条数。
func (s *SessionService) CleanupExpired() (int64, error) {
	result := s.db.Where("expired_time > 0 AND expired_time <= ?", s.now()).Delete(&store.CommunitySession{})
	return result.RowsAffected, result.Error
}

func (s *SessionService) lockUser(userId int) func() {
	index := userId % len(s.locks)
	if index < 0 {
		index = -index
	}
	s.locks[index].Lock()
	return s.locks[index].Unlock
}

func nowUnix() int64 { return time.Now().Unix() }

func truncateRunes(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}
