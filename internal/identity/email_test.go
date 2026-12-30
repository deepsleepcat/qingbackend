package identity

import (
	"errors"
	"testing"
)

func TestVerificationCodeSingleUseAndAttemptLimit(t *testing.T) {
	db := newTestDB(t)
	svc := NewEmailService(db)

	const email = "Creator@Example.com "
	if err := svc.IssueCode(email, EmailVerificationPurpose, "abc123"); err != nil {
		t.Fatalf("写验证码失败: %v", err)
	}

	if ok, err := svc.ConsumeCode("creator@example.com", EmailVerificationPurpose, "wrong"); err != nil || ok {
		t.Fatalf("错误验证码不应通过: ok=%v err=%v", ok, err)
	}
	if ok, err := svc.ConsumeCode("creator@example.com", EmailVerificationPurpose, "abc123"); err != nil || !ok {
		t.Fatalf("正确验证码应通过: ok=%v err=%v", ok, err)
	}
	// 单次消费：第二次必须失败
	if ok, err := svc.ConsumeCode("creator@example.com", EmailVerificationPurpose, "abc123"); err != nil || ok {
		t.Fatalf("验证码必须只能用一次: ok=%v err=%v", ok, err)
	}
}

func TestVerificationCodeAttemptLimit(t *testing.T) {
	db := newTestDB(t)
	svc := NewEmailService(db)

	if err := svc.IssueCode("creator@example.com", EmailVerificationPurpose, "abc123"); err != nil {
		t.Fatalf("写验证码失败: %v", err)
	}
	for i := 0; i < MaxVerificationAttempts; i++ {
		if ok, _ := svc.ConsumeCode("creator@example.com", EmailVerificationPurpose, "nope"); ok {
			t.Fatalf("错误验证码不应通过")
		}
	}
	// 尝试次数用尽后，即使给对验证码也不再受理
	if ok, err := svc.ConsumeCode("creator@example.com", EmailVerificationPurpose, "abc123"); err != nil || ok {
		t.Fatalf("超出尝试上限后应拒绝，实际 ok=%v err=%v", ok, err)
	}
}

func TestVerificationCodeExpiry(t *testing.T) {
	db := newTestDB(t)
	svc := NewEmailService(db)

	if err := svc.IssueCode("creator@example.com", EmailVerificationPurpose, "abc123"); err != nil {
		t.Fatalf("写验证码失败: %v", err)
	}
	svc.now = func() int64 { return nowUnix() + int64(VerificationValidMinutes)*60 + 1 }
	if ok, err := svc.ConsumeCode("creator@example.com", EmailVerificationPurpose, "abc123"); err != nil || ok {
		t.Fatalf("过期验证码应拒绝，实际 ok=%v err=%v", ok, err)
	}
}

func TestBindEmailCreatesCommunityIdentity(t *testing.T) {
	db := newTestDB(t)
	svc := NewEmailService(db)

	if _, err := svc.Identity(1001); !errors.Is(err, ErrEmailNotBound) {
		t.Fatalf("未绑定时应返回 ErrEmailNotBound，实际: %v", err)
	}
	if ok, err := svc.IsVerified(1001); err != nil || ok {
		t.Fatalf("未绑定不应视为已验证: ok=%v err=%v", ok, err)
	}

	if err := svc.IssueCode("user@example.com", EmailVerificationPurpose, "code01"); err != nil {
		t.Fatalf("写验证码失败: %v", err)
	}
	if ok, err := svc.BindVerifiedEmail(1001, "User@Example.com", "wrong"); err != nil || ok {
		t.Fatalf("错误验证码不应绑定成功: ok=%v err=%v", ok, err)
	}
	if err := svc.IssueCode("user@example.com", EmailVerificationPurpose, "code02"); err != nil {
		t.Fatalf("写验证码失败: %v", err)
	}
	if ok, err := svc.BindVerifiedEmail(1001, "user@example.com", "code02"); err != nil || !ok {
		t.Fatalf("正确验证码应绑定成功: ok=%v err=%v", ok, err)
	}

	identity, err := svc.Identity(1001)
	if err != nil {
		t.Fatalf("读取身份失败: %v", err)
	}
	if identity.Email != "user@example.com" || identity.VerifiedAt == 0 {
		t.Fatalf("身份字段不正确: %+v", identity)
	}
	if verified, err := svc.IsVerified(1001); err != nil || !verified {
		t.Fatalf("绑定后应视为已验证: verified=%v err=%v", verified, err)
	}
}

func TestBindEmailRejectsTakenEmail(t *testing.T) {
	db := newTestDB(t)
	svc := NewEmailService(db)

	// 账号 A 绑定成功
	if err := svc.IssueCode("shared@example.com", EmailVerificationPurpose, "aaaaaa"); err != nil {
		t.Fatalf("写验证码失败: %v", err)
	}
	if ok, err := svc.BindVerifiedEmail(2001, "shared@example.com", "aaaaaa"); err != nil || !ok {
		t.Fatalf("首次绑定应成功: ok=%v err=%v", ok, err)
	}

	// 账号 B 用同一个邮箱必须被拒绝
	if taken, err := svc.IsEmailTaken("shared@example.com", 2002); err != nil || !taken {
		t.Fatalf("邮箱应判定为已占用: taken=%v err=%v", taken, err)
	}
	if err := svc.IssueCode("shared@example.com", EmailVerificationPurpose, "bbbbbb"); err != nil {
		t.Fatalf("写验证码失败: %v", err)
	}
	if ok, err := svc.BindVerifiedEmail(2002, "shared@example.com", "bbbbbb"); !errors.Is(err, ErrEmailAlreadyTaken) || ok {
		t.Fatalf("占用邮箱应返回 ErrEmailAlreadyTaken: ok=%v err=%v", ok, err)
	}
	if _, err := svc.Identity(2002); !errors.Is(err, ErrEmailNotBound) {
		t.Fatalf("失败绑定不应留下身份记录，实际: %v", err)
	}
}

func TestBindEmailAllowsRebindingOwnEmail(t *testing.T) {
	db := newTestDB(t)
	svc := NewEmailService(db)

	if err := svc.IssueCode("first@example.com", EmailVerificationPurpose, "111111"); err != nil {
		t.Fatalf("写验证码失败: %v", err)
	}
	if ok, err := svc.BindVerifiedEmail(3001, "first@example.com", "111111"); err != nil || !ok {
		t.Fatalf("首次绑定应成功: ok=%v err=%v", ok, err)
	}

	if err := svc.IssueCode("second@example.com", EmailVerificationPurpose, "222222"); err != nil {
		t.Fatalf("写验证码失败: %v", err)
	}
	if ok, err := svc.BindVerifiedEmail(3001, "second@example.com", "222222"); err != nil || !ok {
		t.Fatalf("换绑自己的邮箱应成功: ok=%v err=%v", ok, err)
	}
	identity, err := svc.Identity(3001)
	if err != nil {
		t.Fatalf("读取身份失败: %v", err)
	}
	if identity.Email != "second@example.com" {
		t.Fatalf("换绑后邮箱未更新: %+v", identity)
	}
	// 旧邮箱应重新可用
	if taken, err := svc.IsEmailTaken("first@example.com", 0); err != nil || taken {
		t.Fatalf("旧邮箱应释放: taken=%v err=%v", taken, err)
	}
}
