package platform

import (
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net/smtp"
	"strings"
	"time"

	"ohmytx/community/internal/config"
)

// Mailer 按配置发送验证码邮件。
// 行为与网关分支的 common.SendEmail 保持一致（主题 base64、HTML 正文、
// 465/SSL 走隐式 TLS，Outlook/onmicrosoft 服务器走 AUTH LOGIN）。
type Mailer struct {
	cfg        config.SMTPConfig
	systemName string
}

// NewMailer 构造发信器；cfg 不完整时 Enabled() 为 false。
func NewMailer(cfg config.SMTPConfig, systemName string) *Mailer {
	return &Mailer{cfg: cfg, systemName: systemName}
}

// Enabled 表示 SMTP 配置是否足以发信。
func (m *Mailer) Enabled() bool {
	if m == nil {
		return false
	}
	return strings.TrimSpace(m.cfg.Server) != "" && strings.TrimSpace(m.cfg.Account) != ""
}

// Send 发送一封 HTML 邮件。receiver 支持分号分隔的多个地址。
func (m *Mailer) Send(subject, receiver, htmlBody string) error {
	if !m.Enabled() {
		return errors.New("SMTP 服务器未配置")
	}
	from := strings.TrimSpace(m.cfg.From)
	if from == "" {
		from = m.cfg.Account
	}
	messageID, err := m.messageID()
	if err != nil {
		return err
	}

	encodedSubject := fmt.Sprintf("=?UTF-8?B?%s?=", base64.StdEncoding.EncodeToString([]byte(subject)))
	message := []byte(fmt.Sprintf("To: %s\r\n"+
		"From: %s<%s>\r\n"+
		"Subject: %s\r\n"+
		"Date: %s\r\n"+
		"Message-ID: %s\r\n"+
		"Content-Type: text/html; charset=UTF-8\r\n\r\n%s\r\n",
		receiver, m.systemName, from, encodedSubject, time.Now().Format(time.RFC1123Z), messageID, htmlBody))

	server := strings.TrimSpace(m.cfg.Server)
	addr := fmt.Sprintf("%s:%d", server, m.cfg.Port)
	useImplicitTLS := m.cfg.SSL || m.cfg.Port == 465
	if useImplicitTLS {
		return sendWithImplicitTLS(addr, server, from, receiver, message, m.auth())
	}
	auth := m.auth()
	if isOutlookServer(server) {
		auth = newLoginAuth(m.cfg.Account, m.cfg.Token)
	}
	// net/smtp 会在服务器声明支持时自动升级 STARTTLS。
	return smtp.SendMail(addr, auth, from, strings.Split(receiver, ";"), message)
}

func (m *Mailer) auth() smtp.Auth {
	return smtp.PlainAuth("", m.cfg.Account, m.cfg.Token, strings.TrimSpace(m.cfg.Server))
}

func (m *Mailer) messageID() (string, error) {
	from := strings.TrimSpace(m.cfg.From)
	if from == "" {
		from = m.cfg.Account
	}
	parts := strings.Split(from, "@")
	if len(parts) < 2 {
		return "", errors.New("SMTP 发件地址无效")
	}
	suffix, err := GenerateRandomString(12, keyChars)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("<%d.%s@%s>", time.Now().UnixNano(), suffix, parts[1]), nil
}

func sendWithImplicitTLS(addr, server, from, receiver string, message []byte, auth smtp.Auth) error {
	conn, err := tls.Dial("tcp", addr, &tls.Config{ServerName: server})
	if err != nil {
		return err
	}
	client, err := smtp.NewClient(conn, server)
	if err != nil {
		_ = conn.Close()
		return err
	}
	defer func() { _ = client.Close() }()

	if err := client.Auth(auth); err != nil {
		return err
	}
	if err := client.Mail(from); err != nil {
		return err
	}
	for _, addr := range strings.Split(receiver, ";") {
		if err := client.Rcpt(addr); err != nil {
			return err
		}
	}
	writer, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := writer.Write(message); err != nil {
		return err
	}
	return writer.Close()
}

func isOutlookServer(server string) bool {
	server = strings.ToLower(server)
	return strings.Contains(server, "outlook") || strings.Contains(server, "onmicrosoft")
}

// loginAuth 兼容只支持 AUTH LOGIN 的服务器（Outlook/OFB 等）。
type loginAuth struct {
	username, password string
}

func newLoginAuth(username, password string) smtp.Auth {
	return &loginAuth{username, password}
}

func (a *loginAuth) Start(_ *smtp.ServerInfo) (string, []byte, error) {
	return "LOGIN", []byte{}, nil
}

func (a *loginAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	switch strings.ToLower(strings.TrimSpace(string(fromServer))) {
	case "username:":
		return []byte(a.username), nil
	case "password:":
		return []byte(a.password), nil
	default:
		return nil, errors.New("SMTP 服务器返回了未预期的认证步骤")
	}
}
