package platform

import (
	"crypto/hmac"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/big"
)

// keyChars 与会话密钥的线上格式约定一致：sk- 后 48 位字母数字。
const keyChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

// SessionKeyLength 是社区会话密钥（去掉 sk- 前缀）的长度。
const SessionKeyLength = 48

var errInvalidRandomRequest = errors.New("随机串参数无效")

// GenerateSessionKey 生成 48 位字母数字密钥；客户端只接受 ^sk-[A-Za-z0-9]{48}$。
func GenerateSessionKey() (string, error) {
	return GenerateRandomString(SessionKeyLength, keyChars)
}

// GenerateRandomString 用密码学随机数从字符集中取定长随机串。
func GenerateRandomString(length int, charset string) (string, error) {
	if length <= 0 || charset == "" || len(charset) > 128 {
		return "", errInvalidRandomRequest
	}
	limit := big.NewInt(int64(len(charset)))
	out := make([]byte, length)
	for i := range out {
		n, err := crand.Int(crand.Reader, limit)
		if err != nil {
			return "", err
		}
		out[i] = charset[n.Int64()]
	}
	return string(out), nil
}

// SessionKeyHash 用服务端密钥对会话明文做 HMAC 摘要。
// 库中不保存明文，数据库泄露也无法直接冒用在线会话；
// 前缀串提供域分离，避免同密钥在不同用途之间交叉。
func SessionKeyHash(serverSecret, key string) string {
	mac := hmac.New(sha256.New, []byte(serverSecret))
	mac.Write([]byte("ohmytx/community/session-key/v1\x00"))
	mac.Write([]byte(key))
	return hex.EncodeToString(mac.Sum(nil))
}

// KeyPreview 返回用于排障的短前缀（不泄露足够信息用于认证）。
func KeyPreview(key string) string {
	if len(key) <= 8 {
		return "sk-****"
	}
	return "sk-" + key[:6] + "…"
}

// VerificationHash 与旧实现同构：sha256(salt + ":" + code)。
func VerificationHash(code, salt string) string {
	sum := sha256.Sum256([]byte(salt + ":" + code))
	return hex.EncodeToString(sum[:])
}

// NewSalt 生成 32 字节十六进制盐。
func NewSalt() (string, error) {
	buf := make([]byte, 32)
	if _, err := crand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// GenerateVerificationCode 生成 n 位十六进制验证码（旧实现等价熵源：uuid 去横线取前 n 位）。
func GenerateVerificationCode(length int) (string, error) {
	if length <= 0 || length > 32 {
		return "", errInvalidRandomRequest
	}
	buf := make([]byte, 16)
	if _, err := crand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf)[:length], nil
}
