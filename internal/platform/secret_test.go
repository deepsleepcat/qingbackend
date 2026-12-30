package platform

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"testing"
)

// 客户端对会话令牌的硬约束：sk- 后 48 位字母数字。
var sessionKeyPattern = regexp.MustCompile(`^sk-[A-Za-z0-9]{48}$`)

func TestGenerateSessionKeyMatchesClientContract(t *testing.T) {
	seen := make(map[string]struct{}, 64)
	for i := 0; i < 64; i++ {
		key, err := GenerateSessionKey()
		if err != nil {
			t.Fatalf("生成会话密钥失败: %v", err)
		}
		if !sessionKeyPattern.MatchString("sk-" + key) {
			t.Fatalf("会话密钥不符合客户端契约: %q", key)
		}
		if _, dup := seen[key]; dup {
			t.Fatalf("生成了重复密钥: %q", key)
		}
		seen[key] = struct{}{}
	}
}

func TestSessionKeyHashIsDeterministicAndSecretBound(t *testing.T) {
	const secretA = "secret-a"
	const secretB = "secret-b"
	const key = "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789ABCDEFGHIJKL"

	first := SessionKeyHash(secretA, key)
	if first != SessionKeyHash(secretA, key) {
		t.Fatalf("同一密钥与秘密必须得到相同摘要")
	}
	if first == SessionKeyHash(secretB, key) {
		t.Fatalf("不同秘密必须得到不同摘要")
	}
	if first == SessionKeyHash(secretA, key+"x") {
		t.Fatalf("不同令牌必须得到不同摘要")
	}
	if strings.Contains(first, key) {
		t.Fatalf("摘要不应包含明文")
	}
	if len(first) != 64 {
		t.Fatalf("摘要应为 64 位十六进制，实际 %d", len(first))
	}

	// 域分离：必须与「裸 HMAC」不同，避免同密钥跨用途复用。
	raw := hmac.New(sha256.New, []byte(secretA))
	raw.Write([]byte(key))
	if first == hex.EncodeToString(raw.Sum(nil)) {
		t.Fatalf("摘要必须带域分离前缀")
	}
}

func TestVerificationHashMatchesLegacyShape(t *testing.T) {
	const salt = "00112233445566778899aabbccddeeff"
	const code = "a1b2c3d4e5f6"

	sum := sha256.Sum256([]byte(salt + ":" + code))
	want := hex.EncodeToString(sum[:])
	if got := VerificationHash(code, salt); got != want {
		t.Fatalf("验证码摘要与旧实现不一致: got %s want %s", got, want)
	}
	if VerificationHash(code, salt) == VerificationHash(code+"1", salt) {
		t.Fatalf("不同验证码必须得到不同摘要")
	}
}

func TestGenerateVerificationCodeShape(t *testing.T) {
	for _, length := range []int{6, 12, 32} {
		code, err := GenerateVerificationCode(length)
		if err != nil {
			t.Fatalf("生成验证码失败: %v", err)
		}
		if len(code) != length {
			t.Fatalf("验证码长度错误: got %d want %d", len(code), length)
		}
		if strings.Trim(code, "0123456789abcdef") != "" {
			t.Fatalf("验证码应为十六进制: %q", code)
		}
	}
	if _, err := GenerateVerificationCode(0); err == nil {
		t.Fatalf("非法长度应报错")
	}
}

func TestNewSaltIsRandomAndLong(t *testing.T) {
	first, err := NewSalt()
	if err != nil {
		t.Fatalf("生成盐失败: %v", err)
	}
	second, err := NewSalt()
	if err != nil {
		t.Fatalf("生成盐失败: %v", err)
	}
	if first == second {
		t.Fatalf("两次生成的盐必须不同")
	}
	if len(first) != 64 {
		t.Fatalf("盐应为 32 字节十六进制，实际 %d", len(first))
	}
}
