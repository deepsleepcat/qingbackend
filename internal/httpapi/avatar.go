package httpapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	stddraw "image/draw"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	_ "image/gif"
	_ "image/jpeg"

	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
)

// 头像上传与公开访问。对象键由服务端生成，绝不从用户输入或本地路径推导；
// 公开端点只暴露「元数据仍存在」的对象。

const (
	maxAvatarSize       = 2 << 20
	maxAvatarDimension  = 4096
	maxAvatarPixels     = 16_000_000
	avatarOutputSize    = 512
	maxAvatarBodySize   = maxAvatarSize*4/3 + 8192
	avatarObjectKeySize = 48
)

var avatarObjectNamePattern = regexp.MustCompile(`^[A-Za-z0-9]{48}\.png$`)

var avatarLocks [1024]sync.Mutex

func (s *Server) avatarDir() string {
	return s.deps.Config.AvatarDir
}

func lockAvatar(userId int) func() {
	index := userId % len(avatarLocks)
	if index < 0 {
		index = -index
	}
	avatarLocks[index].Lock()
	return avatarLocks[index].Unlock
}

func avatarObjectPath(root, objectKey string) (string, error) {
	if !avatarObjectNamePattern.MatchString(objectKey) {
		return "", errors.New("avatar object is invalid")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	path, err := filepath.Abs(filepath.Join(root, objectKey))
	if err != nil || !strings.HasPrefix(path, absRoot+string(os.PathSeparator)) {
		return "", errors.New("avatar object is invalid")
	}
	return path, nil
}

func avatarURL(objectKey string) string {
	if !avatarObjectNamePattern.MatchString(objectKey) {
		return ""
	}
	return "/api/avatar/" + objectKey
}

// avatarURLForUser 拼接某用户的公开头像相对路径；没有头像时返回空串。
func (s *Server) avatarURLForUser(userId int) string {
	avatar, err := store.GetUserAvatarByUserId(s.deps.DB, userId)
	if err != nil {
		return ""
	}
	return avatarURL(avatar.ObjectKey)
}

func normalizeAvatar(data []byte) ([]byte, string, error) {
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width < 1 || config.Height < 1 {
		return nil, "", errors.New("头像图片无效")
	}
	if config.Width > maxAvatarDimension || config.Height > maxAvatarDimension || int64(config.Width)*int64(config.Height) > maxAvatarPixels {
		return nil, "", errors.New("头像分辨率超过限制")
	}
	decoded, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", errors.New("头像图片无效")
	}
	bounds := decoded.Bounds()
	side := bounds.Dx()
	if bounds.Dy() < side {
		side = bounds.Dy()
	}
	if side < 1 {
		return nil, "", errors.New("头像图片无效")
	}
	x := bounds.Min.X + (bounds.Dx()-side)/2
	y := bounds.Min.Y + (bounds.Dy()-side)/2
	cropped := image.NewRGBA(image.Rect(0, 0, side, side))
	stddraw.Draw(cropped, cropped.Bounds(), decoded, image.Point{X: x, Y: y}, stddraw.Src)
	output := image.NewRGBA(image.Rect(0, 0, avatarOutputSize, avatarOutputSize))
	xdraw.CatmullRom.Scale(output, output.Bounds(), cropped, cropped.Bounds(), stddraw.Over, nil)
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, output); err != nil {
		return nil, "", errors.New("头像编码失败")
	}
	if encoded.Len() == 0 || encoded.Len() > maxAvatarSize {
		return nil, "", errors.New("头像处理后超过 2MB 限制")
	}
	sum := sha256.Sum256(encoded.Bytes())
	return encoded.Bytes(), hex.EncodeToString(sum[:]), nil
}

func writeAvatarAtomically(root, path string, data []byte) error {
	tmp, err := os.CreateTemp(root, ".avatar-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// UploadAvatar POST /api/avatar：只替换当前登录账号的头像。
func (s *Server) UploadAvatar(c *gin.Context) {
	s.uploadAvatarForUser(c, c.GetInt("id"))
}

func (s *Server) uploadAvatarForUser(c *gin.Context, userId int) {
	if userId <= 0 {
		c.JSON(http.StatusUnauthorized, gin.H{"success": false, "message": "无权进行此操作，登录状态无效"})
		return
	}
	if !s.rateLimitAllow("bizAvatar:"+strconv.Itoa(userId), 10, 60) {
		c.JSON(http.StatusTooManyRequests, gin.H{"success": false, "message": "上传过于频繁，请稍后再试"})
		return
	}
	if c.Request.ContentLength > maxAvatarBodySize {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "头像大小超过 2MB 限制"})
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxAvatarBodySize)
	data, err := s.readAvatarData(c)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": err.Error()})
		return
	}
	if len(data) == 0 {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "头像内容为空"})
		return
	}
	if len(data) > maxAvatarSize {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "头像大小超过 2MB 限制"})
		return
	}
	normalized, digest, err := normalizeAvatar(data)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": err.Error()})
		return
	}
	root := s.avatarDir()
	if err := os.MkdirAll(root, 0o700); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "头像目录创建失败"})
		return
	}

	unlock := lockAvatar(userId)
	defer unlock()
	objectKey, err := platform.GenerateRandomString(avatarObjectKeySize, resourceKeyCharset)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "头像标识生成失败"})
		return
	}
	objectKey += ".png"
	path, err := avatarObjectPath(root, objectKey)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "头像保存失败"})
		return
	}
	if err := writeAvatarAtomically(root, path, normalized); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "头像保存失败"})
		return
	}

	newAvatar := store.UserAvatar{UserId: userId, ObjectKey: objectKey, ContentType: "image/png", Size: int64(len(normalized)), SHA256: digest}
	var oldObjectKey string
	err = s.deps.DB.Transaction(func(tx *gorm.DB) error {
		var existing store.UserAvatar
		err := tx.Where("user_id = ?", userId).First(&existing).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return tx.Create(&newAvatar).Error
		}
		oldObjectKey = existing.ObjectKey
		return tx.Model(&existing).Updates(map[string]interface{}{
			"object_key":   objectKey,
			"content_type": "image/png",
			"size":         int64(len(normalized)),
			"sha256":       digest,
		}).Error
	})
	if err != nil {
		_ = os.Remove(path)
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "头像记录保存失败"})
		return
	}
	if oldObjectKey != "" {
		if oldPath, pathErr := avatarObjectPath(root, oldObjectKey); pathErr == nil {
			if removeErr := os.Remove(oldPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				// 旧文件清理失败不影响本次上传成功，仅在服务端日志留痕。
				_ = removeErr
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": gin.H{"url": avatarURL(objectKey)}})
}

func (s *Server) readAvatarData(c *gin.Context) ([]byte, error) {
	if file, err := c.FormFile("file"); err == nil {
		src, err := file.Open()
		if err != nil {
			return nil, errors.New("头像读取失败")
		}
		defer src.Close()
		return io.ReadAll(io.LimitReader(src, maxAvatarSize+1))
	} else {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return nil, errors.New("头像大小超过 2MB 限制")
		}
	}
	var body struct {
		DataUrl string `json:"dataUrl"`
	}
	if err := json.NewDecoder(c.Request.Body).Decode(&body); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return nil, errors.New("头像大小超过 2MB 限制")
		}
		return nil, errors.New("无效的上传格式（支持 multipart file 字段或 JSON dataUrl）")
	}
	if body.DataUrl == "" {
		return nil, errors.New("头像内容为空")
	}
	comma := strings.Index(body.DataUrl, ",")
	if comma < 0 {
		return nil, errors.New("无效的 dataUrl")
	}
	data, err := base64.StdEncoding.DecodeString(body.DataUrl[comma+1:])
	if err != nil {
		return nil, errors.New("无效的 dataUrl 编码")
	}
	return data, nil
}

// GetAvatar GET /api/avatar/:name：只暴露仍有元数据记录的对象键，
// 绝不透出 AVATAR_DIR 下的任意文件。
func (s *Server) GetAvatar(c *gin.Context) {
	objectKey := c.Param("name")
	if !avatarObjectNamePattern.MatchString(objectKey) {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "头像不存在"})
		return
	}
	if _, err := store.GetUserAvatarByObjectKey(s.deps.DB, objectKey); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "头像不存在"})
		return
	}
	path, err := avatarObjectPath(s.avatarDir(), objectKey)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "头像不存在"})
		return
	}
	if _, err := os.Stat(path); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "头像不存在"})
		return
	}
	c.Header("Cache-Control", "public, max-age=31536000, immutable")
	c.Header("Content-Type", "image/png")
	c.Header("X-Content-Type-Options", "nosniff")
	c.File(path)
}
