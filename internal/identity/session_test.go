package identity

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"ohmytx/community/internal/config"
	"ohmytx/community/internal/store"
)

const testSecret = "community-session-secret-for-tests"

func newTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(config.Config{SQLitePath: filepath.Join(dir, "identity.db")})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	if err := store.Migrate(db); err != nil {
		t.Fatalf("迁移测试库失败: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
		// Windows 上刚关闭的 SQLite 文件可能被 AV/索引服务短暂持有，t.TempDir
		// 自带的 RemoveAll 偶发「The directory is not empty」误报并判测试失败
		// （2026-10-04 全量实跑见 TestVerificationCodeAttemptLimit：断言全过、
		// 纯清理阶段竞态；针对性重跑 3 次全过）。本 cleanup 按 LIFO 先于
		// TempDir 清理执行：这里带重试地先删一遍，成功后 TempDir 的 RemoveAll
		// 对已消失路径返回 nil，消除抖动；重试耗尽则维持原行为，不触任何断言。
		for attempt := 0; attempt < 5; attempt++ {
			if err := os.RemoveAll(dir); err == nil {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	})
	return db
}

func TestSessionCreateValidateRoundTrip(t *testing.T) {
	db := newTestDB(t)
	svc := NewSessionService(db, testSecret)

	wire, session, err := svc.Create(7, "rootuser", SessionSourceWeb, "")
	if err != nil {
		t.Fatalf("签发会话失败: %v", err)
	}
	if !strings.HasPrefix(wire, "sk-") || len(wire) != 51 {
		t.Fatalf("令牌格式必须是 sk- + 48 位，实际 %q", wire)
	}
	if session.Id == 0 {
		t.Fatalf("会话没有落库")
	}

	var stored store.CommunitySession
	if err := db.Where("id = ?", session.Id).Take(&stored).Error; err != nil {
		t.Fatalf("读取会话失败: %v", err)
	}
	plain := strings.TrimPrefix(wire, "sk-")
	if stored.KeyHash == plain || strings.Contains(stored.KeyHash, plain) {
		t.Fatalf("库里不能保存明文令牌")
	}
	if stored.KeyPreview == "" {
		t.Fatalf("应保留排障用前缀")
	}

	got, err := svc.Validate(wire)
	if err != nil {
		t.Fatalf("校验会话失败: %v", err)
	}
	if got.UserId != 7 || got.Source != SessionSourceWeb || got.DeviceName != "" {
		t.Fatalf("会话字段不正确: %+v", got)
	}

	if _, err := NewSessionService(db, "another-secret").Validate(wire); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("换了服务端密钥后必须判无效，实际: %v", err)
	}
	forged := "sk-" + strings.Repeat("a", 48)
	if _, err := svc.Validate(forged); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("伪造令牌必须判无效，实际: %v", err)
	}
}

func TestSessionEvictsOldestWhenLimitExceeded(t *testing.T) {
	db := newTestDB(t)
	svc := NewSessionService(db, testSecret)

	first, _, err := svc.Create(11, "creator", SessionSourceWeb, "")
	if err != nil {
		t.Fatalf("签发失败: %v", err)
	}
	for i := 0; i < MaxActiveSessions; i++ {
		if _, _, err := svc.Create(11, "creator", SessionSourceWeb, ""); err != nil {
			t.Fatalf("第 %d 次签发失败: %v", i+2, err)
		}
	}
	if _, err := svc.Validate(first); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("最早的会话应被清理，实际: %v", err)
	}
}

func TestSessionExpiredAndDisabled(t *testing.T) {
	db := newTestDB(t)
	svc := NewSessionService(db, testSecret)

	wire, session, err := svc.Create(21, "creator", SessionSourceWeb, "")
	if err != nil {
		t.Fatalf("签发失败: %v", err)
	}

	// 把当前时间推进到过期之后
	svc.now = func() int64 { return session.ExpiredTime + 1 }
	if _, err := svc.Validate(wire); !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("过期会话应返回过期错误，实际: %v", err)
	}

	svc.now = func() int64 { return session.CreatedTime }
	if err := db.Model(&store.CommunitySession{}).Where("id = ?", session.Id).
		Update("status", SessionStatusDisabled).Error; err != nil {
		t.Fatalf("禁用会话失败: %v", err)
	}
	if _, err := svc.Validate(wire); !errors.Is(err, ErrSessionUnavailable) {
		t.Fatalf("被禁用的会话应返回不可用，实际: %v", err)
	}
}

func TestSessionRevoke(t *testing.T) {
	db := newTestDB(t)
	svc := NewSessionService(db, testSecret)

	wire, session, err := svc.Create(31, "creator", SessionSourceWeb, "")
	if err != nil {
		t.Fatalf("签发失败: %v", err)
	}
	if err := svc.Revoke(32, session.Id); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("不能撤销他人的会话，实际: %v", err)
	}
	if err := svc.Revoke(31, session.Id); err != nil {
		t.Fatalf("撤销失败: %v", err)
	}
	if _, err := svc.Validate(wire); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("撤销后必须判无效，实际: %v", err)
	}
}

func TestSessionRevokeAllForUser(t *testing.T) {
	db := newTestDB(t)
	svc := NewSessionService(db, testSecret)

	first, _, err := svc.Create(41, "creator", SessionSourceWeb, "")
	if err != nil {
		t.Fatalf("签发失败: %v", err)
	}
	second, _, err := svc.Create(41, "creator", SessionSourceWeb, "phone")
	if err != nil {
		t.Fatalf("签发失败: %v", err)
	}
	if err := svc.RevokeAllForUser(41); err != nil {
		t.Fatalf("批量撤销失败: %v", err)
	}
	for _, wire := range []string{first, second} {
		if _, err := svc.Validate(wire); !errors.Is(err, ErrSessionInvalid) {
			t.Fatalf("批量撤销后必须判无效，实际: %v", err)
		}
	}
}

