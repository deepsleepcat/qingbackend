// qingbackend 是云仓库轻后端：host 模式提供本地 SQLite 后端与极简管理页，
// agent 模式提供玩家本机到主机的反向代理。
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"ohmytx/community/internal/config"
	"ohmytx/community/internal/httpapi"
	"ohmytx/community/internal/identity"
	"ohmytx/community/internal/localapi"
	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
)

type localUser struct {
	Id          int            `gorm:"primaryKey"`
	Username    string         `gorm:"column:username;uniqueIndex;not null"`
	Password    string         `gorm:"column:password;not null"`
	DisplayName string         `gorm:"column:display_name"`
	Role        int            `gorm:"column:role;default:1"`
	Status      int            `gorm:"column:status;default:1"`
	Group       string         `gorm:"column:group;default:default"`
	Email       string         `gorm:"column:email"`
	Quota       int            `gorm:"column:quota"`
	AffCode     string         `gorm:"column:aff_code"`
	InviterId   int            `gorm:"column:inviter_id"`
	DeletedAt   gorm.DeletedAt `gorm:"index"`
}

func (localUser) TableName() string { return "users" }

type localOption struct {
	Key   string `gorm:"column:key;primaryKey"`
	Value string `gorm:"column:value"`
}

func (localOption) TableName() string { return "options" }

func main() {
	initConsoleUTF8()
	mode := flag.String("mode", "", "运行模式: host 或 agent（留空时按可执行文件名自动判断）")
	listen := flag.String("listen", "", "监听地址（host 默认 0.0.0.0:3000；agent 默认 127.0.0.1:3000）")
	host := flag.String("host", "", "agent 模式目标主机地址，例如 http://192.168.1.10:3000")
	data := flag.String("data", "", "数据目录（host 默认 <exe目录>/data）")
	flag.Parse()

	modeValue := strings.ToLower(strings.TrimSpace(*mode))
	if modeValue == "" {
		exeName := strings.ToLower(filepath.Base(os.Args[0]))
		if strings.Contains(exeName, "agent") || strings.Contains(exeName, "代理") {
			modeValue = "agent"
		} else {
			modeValue = "host"
		}
	}

	var err error
	switch modeValue {
	case "host":
		err = runHost(*listen, *data)
	case "agent":
		err = runAgent(*listen, *host)
	default:
		err = fmt.Errorf("未知模式 %q，只支持 host 或 agent", *mode)
	}
	if err != nil {
		slog.Error("轻后端启动失败", "error", err)
		os.Exit(1)
	}
}

func runHost(listen, dataDir string) error {
	if strings.TrimSpace(listen) == "" {
		listen = "0.0.0.0:3000"
	}
	if strings.TrimSpace(dataDir) == "" {
		exe, err := os.Executable()
		if err != nil {
			exe = "."
		}
		dataDir = filepath.Join(filepath.Dir(exe), "data")
	}
	absData, err := filepath.Abs(dataDir)
	if err != nil {
		return err
	}
	for _, sub := range []string{"", "cloudbag", "resources", "avatars"} {
		if err := os.MkdirAll(filepath.Join(absData, sub), 0o755); err != nil {
			return err
		}
	}
	secret, err := loadOrCreateSecret(filepath.Join(absData, "session.key"))
	if err != nil {
		return err
	}
	cfg := config.Config{
		Listen:               listen,
		Environment:          "local",
		LocalMode:            true,
		SQLitePath:           filepath.Join(absData, "qing.db"),
		SessionKeySecret:     secret,
		SystemName:           "铁锈工坊轻后端",
		ResourceDir:          filepath.Join(absData, "resources"),
		AvatarDir:            filepath.Join(absData, "avatars"),
		CloudbagDir:          filepath.Join(absData, "cloudbag"),
		CloudBagRepoQuota:    2 << 30,
		CloudBagUserQuota:    10 << 30,
		CloudBagGlobalQuota:  50 << 30,
		CloudBagExportLimit:  512 << 20,
		PublicOrigin:         "http://localhost:3000",
	}
	db, err := store.Open(cfg)
	if err != nil {
		return err
	}
	if err := store.Migrate(db); err != nil {
		return err
	}
	if err := db.AutoMigrate(&localUser{}, &localOption{}); err != nil {
		return err
	}
	users := store.NewUserStore(db)
	sessions := identity.NewSessionService(db, cfg.SessionKeySecret)
	emails := identity.NewEmailService(db)

	rootCreds, err := bootstrapRoot(db, emails, absData)
	if err != nil {
		return err
	}
	if n, err := sessions.CleanupExpired(); err != nil {
		slog.Warn("清理过期会话失败", "error", err)
	} else if n > 0 {
		slog.Info("已清理过期会话", "count", n)
	}
	if err := emails.CleanupExpired(); err != nil {
		slog.Warn("清理过期邮箱验证失败", "error", err)
	}
	if err := store.ReconcileCloudBag(db); err != nil {
		slog.Warn("对账云仓库配额失败", "error", err)
	}
	runCloudBagCleanup(db, cfg.CloudbagDir)

	deps := httpapi.Deps{
		Config:       cfg,
		DB:           db,
		DatabaseName: "sqlite",
		Users:        users,
		Sessions:     sessions,
		Emails:       emails,
		Options:      platform.NewOptions(db),
		Mailer:       platform.NewMailer(cfg.SMTP, cfg.SystemName),
	}
	gin.SetMode(gin.ReleaseMode)
	engine := httpapi.NewRouter(deps)
	localapi.Register(engine, localapi.Deps{
		DB:       db,
		Sessions: sessions,
		Emails:   emails,
		Config:   cfg,
		DataDir:  absData,
		Listen:   listen,
	})

	server := &http.Server{
		Addr:              listen,
		Handler:           engine,
		ReadHeaderTimeout: 10 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				runCloudBagCleanup(db, cfg.CloudbagDir)
			}
		}
	}()

	_, port, _ := net.SplitHostPort(listen)
	if port == "" {
		port = "3000"
	}
	addresses := localapi.LocalAddresses(listen)
	fmt.Println("============================================================")
	fmt.Println(" 铁锈工坊 · 轻后端主机已启动")
	fmt.Println("------------------------------------------------------------")
	fmt.Printf(" 管理页面:   http://localhost:%s/admin\n", port)
	fmt.Printf(" 管理员账号: %s\n", rootCreds.Username)
	if rootCreds.Password != "" {
		fmt.Printf(" 管理员密码: %s\n", rootCreds.Password)
	} else {
		fmt.Printf(" 管理员密码: 未找到密码文件，请查看 %s\n", rootCreds.File)
	}
	if len(addresses) > 0 {
		fmt.Printf(" 局域网地址: %s\n", strings.Join(addresses, "  "))
		fmt.Printf(" 玩家接入:   把 %s 写入玩家端 exe 同目录的 host.txt\n", addresses[0])
	}
	fmt.Printf(" 数据目录:   %s\n", absData)
	fmt.Println("============================================================")
	err = server.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func runAgent(listen, host string) error {
	if strings.TrimSpace(listen) == "" {
		listen = "127.0.0.1:3000"
	}
	host = strings.TrimRight(strings.TrimSpace(host), "/")
	if host == "" {
		// 便携版双击场景：优先读取 exe 同目录的 host.txt，否则在控制台提示输入。
		if exe, err := os.Executable(); err == nil {
			if raw, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "host.txt")); err == nil {
				host = strings.TrimRight(strings.TrimSpace(string(raw)), "/")
			}
		}
	}
	if host == "" {
		fmt.Print("请输入主机地址（例如 http://192.168.1.9:3000）：")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		host = strings.TrimRight(strings.TrimSpace(line), "/")
	}
	if host == "" {
		return errors.New("agent 模式必须指定主机地址，例如 -host http://192.168.1.10:3000")
	}
	target, err := url.Parse(host)
	if err != nil || target.Host == "" || (target.Scheme != "http" && target.Scheme != "https") {
		return fmt.Errorf("无效的主机地址 %q，需要 http:// 或 https:// 开头", host)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1
	if transport, ok := http.DefaultTransport.(*http.Transport); ok {
		clone := transport.Clone()
		clone.DisableCompression = true
		proxy.Transport = clone
	}
	director := proxy.Director
	proxy.Director = func(req *http.Request) {
		director(req)
		req.Host = target.Host
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		slog.Warn("代理请求失败", "path", r.URL.Path, "error", err)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"success":false,"message":"无法连接主机，请确认主机已启动且地址正确","data":null}`))
	}

	go func() {
		client := &http.Client{Timeout: 3 * time.Second}
		resp, err := client.Get(host + "/health")
		if err != nil {
			slog.Warn("暂时无法连接主机，代理仍会继续运行", "host", host, "error", err)
			return
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			slog.Info("主机健康检查通过", "host", host)
		} else {
			slog.Warn("主机健康检查返回异常状态", "host", host, "status", resp.StatusCode)
		}
	}()

	server := &http.Server{
		Addr:              listen,
		Handler:           proxy,
		ReadHeaderTimeout: 10 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	slog.Info("轻后端代理模式已启动", "listen", listen, "host", host)
	err = server.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

type rootCredentials struct {
	Username string
	Password string
	File     string
}

func bootstrapRoot(db *gorm.DB, emails *identity.EmailService, dataDir string) (rootCredentials, error) {
	creds := rootCredentials{File: filepath.Join(dataDir, "root-password.txt")}
	var count int64
	if err := db.Model(&localUser{}).Count(&count).Error; err != nil {
		return creds, err
	}
	if count > 0 {
		if raw, err := os.ReadFile(creds.File); err == nil {
			for _, line := range strings.Split(string(raw), "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "username=") {
					creds.Username = strings.TrimPrefix(line, "username=")
				} else if strings.HasPrefix(line, "password=") {
					creds.Password = strings.TrimPrefix(line, "password=")
				}
			}
		}
		if creds.Username == "" {
			creds.Username = "admin"
		}
		if creds.Password == "" {
			creds.Password = os.Getenv("QING_ROOT_PASSWORD")
		}
		return creds, nil
	}
	username := strings.TrimSpace(os.Getenv("QING_ROOT_USER"))
	if username == "" {
		username = "admin"
	}
	password := os.Getenv("QING_ROOT_PASSWORD")
	generated := false
	if password == "" {
		random, err := randomString(12)
		if err != nil {
			return creds, err
		}
		password = random
		generated = true
	}
	userId, err := platform.RegisterAccount(db, platform.RegisterAccountInput{
		Username:    username,
		Password:    password,
		DisplayName: username,
		Quota:       0,
	})
	if err != nil {
		return creds, fmt.Errorf("创建管理员账号失败: %w", err)
	}
	if err := db.Exec(`UPDATE users SET role = 100, status = 1, "group" = 'default' WHERE id = ?`, userId).Error; err != nil {
		return creds, err
	}
	if err := emails.RecordVerifiedIdentity(userId, strings.ToLower(username)+"@local.invalid"); err != nil {
		return creds, err
	}
	creds.Username = username
	creds.Password = password
	if generated {
		content := "username=" + username + "\npassword=" + password + "\n"
		if err := os.WriteFile(creds.File, []byte(content), 0o600); err != nil {
			return creds, err
		}
	}
	return creds, nil
}

func loadOrCreateSecret(path string) (string, error) {
	if data, err := os.ReadFile(path); err == nil {
		if secret := strings.TrimSpace(string(data)); secret != "" {
			return secret, nil
		}
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	secret := hex.EncodeToString(buf)
	if err := os.WriteFile(path, []byte(secret), 0o600); err != nil {
		return "", err
	}
	return secret, nil
}

const randomCharset = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

func randomString(n int) (string, error) {
	out := make([]byte, 0, n)
	for i := 0; i < n; i++ {
		idx, err := rand.Int(rand.Reader, big.NewInt(int64(len(randomCharset))))
		if err != nil {
			return "", err
		}
		out = append(out, randomCharset[idx.Int64()])
	}
	return string(out), nil
}

func runCloudBagCleanup(db *gorm.DB, cloudbagDir string) {
	const grace = 24 * time.Hour
	if n, err := store.CollectCloudBagGarbage(db, cloudbagDir, grace); err != nil {
		slog.Warn("回收云仓库孤儿对象失败", "error", err)
	} else if n > 0 {
		slog.Info("已回收云仓库孤儿对象", "count", n)
	}
	if n := store.CleanCloudBagTempFiles(cloudbagDir, grace); n > 0 {
		slog.Info("已清理云仓库临时文件", "count", n)
	}
	if n := store.CollectCloudBagOrphanBlobs(db, cloudbagDir, grace); n > 0 {
		slog.Info("已回收云仓库孤儿 blob", "count", n)
	}
	if n := store.RecoverCloudBagQuarantines(db, cloudbagDir); n > 0 {
		slog.Info("已恢复云仓库隔离区文件", "count", n)
	}
	if n, err := store.RecoverStaleCloudBagReservations(db); err != nil {
		slog.Warn("回收云仓库遗留预扣失败", "error", err)
	} else if n > 0 {
		slog.Info("已回收云仓库遗留预扣", "count", n)
	}
}
