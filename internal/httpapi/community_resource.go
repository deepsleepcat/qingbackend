package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
)

// 资源上传/下载/删除（逐字平移自 fork 的 controller/community_resource.go
// 与 community_delete.go）。对象键由服务端生成，绝不从客户端路径推导；
// 配额账本的预留/实占边界与 fork 完全一致。

// 资源配额上限：fork 里是可变包级变量但从未被写入，这里固化为常量。
const (
	communityUserResourceLimit   = communityUserResourceMax
	communityGlobalResourceLimit = communityGlobalResourceMax
)

// resourceKeyCharset 与 fork 的 common.GenerateRandomCharsKey 的 keyChars
// 相同：48 位大小写字母数字随机串。
const resourceKeyCharset = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"

// communityResourceDir 资源落盘目录，来自启动配置（不再读进程环境变量）。
func (s *Server) communityResourceDir() string {
	return s.deps.Config.ResourceDir
}

var communityResourceExtensions = map[string]struct {
	contentTypes map[string]struct{}
}{
	".png":   {contentTypes: map[string]struct{}{"image/png": {}}},
	".jpg":   {contentTypes: map[string]struct{}{"image/jpeg": {}}},
	".jpeg":  {contentTypes: map[string]struct{}{"image/jpeg": {}}},
	".webp":  {contentTypes: map[string]struct{}{"image/webp": {}}},
	".gif":   {contentTypes: map[string]struct{}{"image/gif": {}}},
	".txt":   {contentTypes: map[string]struct{}{"text/plain": {}}},
	".json":  {contentTypes: map[string]struct{}{"application/json": {}, "text/plain": {}}},
	".zip":   {contentTypes: map[string]struct{}{"application/zip": {}, "application/x-zip-compressed": {}}},
	".rwmod": {contentTypes: map[string]struct{}{"application/zip": {}, "application/x-zip-compressed": {}}},
}

// resourceObjectPath 把对象键解析为目录内的绝对路径，
// 拒绝空键、路径分隔符与目录穿越，并把结果钳制在资源目录之内。
func (s *Server) resourceObjectPath(objectKey string) (string, error) {
	if objectKey == "" || strings.ContainsAny(objectKey, `/\\`) || strings.Contains(objectKey, "..") {
		return "", errors.New("资源对象无效")
	}
	root, err := filepath.Abs(s.communityResourceDir())
	if err != nil {
		return "", err
	}
	path, err := filepath.Abs(filepath.Join(s.communityResourceDir(), objectKey))
	if err != nil || !strings.HasPrefix(path, root+string(os.PathSeparator)) {
		return "", errors.New("资源对象无效")
	}
	return path, nil
}

// UploadCommunityResource POST /api/community/posts/:id/resources。
func (s *Server) UploadCommunityResource(c *gin.Context) {
	user, err := s.communityAuthor(c)
	if err != nil {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "message": "用户不存在"})
		return
	}
	if !s.rateLimitAllow("community-resource:"+strconv.Itoa(user.Id), 5, 60) {
		c.JSON(http.StatusTooManyRequests, gin.H{"success": false, "message": "资源上传过于频繁，请稍后再试"})
		return
	}
	postId, err := strconv.Atoi(c.Param("id"))
	if err != nil || postId < 1 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "帖子不存在"})
		return
	}
	unlockPost := s.lockPost(postId)
	defer unlockPost()
	var post store.CommunityPost
	if err := s.deps.DB.Where("id = ? AND author_user_id = ? AND status = ?", postId, user.Id, store.CommunityPostStatusVisible).First(&post).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "只能向自己的可见帖子添加资源"})
		return
	}
	if c.Request.ContentLength > communityResourceBodyMax {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "资源大小超过 50MB 限制"})
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, communityResourceBodyMax)
	file, header, err := c.Request.FormFile("file")
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "请选择要上传的资源文件"})
		return
	}
	defer file.Close()
	if header.Size > communityResourceMaxSize {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "资源大小超过 50MB 限制"})
		return
	}
	displayName := filepath.Base(strings.TrimSpace(header.Filename))
	if displayName == "." || displayName == "" || strings.ContainsRune(displayName, 0) || utf8.RuneCountInString(displayName) > 160 {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "资源文件名无效"})
		return
	}
	ext := strings.ToLower(filepath.Ext(displayName))
	rule, ok := communityResourceExtensions[ext]
	if !ok {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "不支持的资源类型"})
		return
	}
	if err := os.MkdirAll(s.communityResourceDir(), 0o700); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "资源目录创建失败"})
		return
	}
	unlock := s.lockResource(user.Id)
	defer unlock()
	tmp, err := os.CreateTemp(s.communityResourceDir(), ".upload-*")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "资源文件创建失败"})
		return
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	digest := sha256.New()
	reader := io.TeeReader(io.LimitReader(file, communityResourceMaxSize+1), digest)
	written, err := io.Copy(tmp, reader)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil || written == 0 || written > communityResourceMaxSize {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "资源读取失败或超过大小限制"})
		return
	}
	dataFile, err := os.Open(tmpPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "资源校验失败"})
		return
	}
	var sniff [512]byte
	n, _ := dataFile.Read(sniff[:])
	dataFile.Close()
	contentType := http.DetectContentType(sniff[:n])
	contentType = strings.Split(contentType, ";")[0]
	if _, allowed := rule.contentTypes[contentType]; !allowed {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "文件内容与扩展名不匹配"})
		return
	}
	objectKey, err := platform.GenerateRandomString(48, resourceKeyCharset)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "资源标识生成失败"})
		return
	}
	objectKey += ext
	finalPath, err := s.resourceObjectPath(objectKey)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "资源保存失败"})
		return
	}

	// 预扣配额（持久化行锁保证多进程安全）。只有配额不足才按「空间已满」
	// 回应；其余错误（数据库故障等）不得伪装成配额满误导用户。
	if err := store.ReserveResourceQuota(s.deps.DB, user.Id, written, communityUserResourceLimit, communityGlobalResourceLimit); err != nil {
		if !errors.Is(err, store.ErrCommunityQuotaExceeded) {
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "资源配额检查失败，请稍后重试"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "社区资源空间已达到上限，请稍后再试"})
		return
	}
	quotaReserved := true
	defer func() {
		if quotaReserved {
			_ = s.deps.DB.Transaction(func(tx *gorm.DB) error { return store.ReleaseResourceReservation(tx, user.Id, written) })
		}
	}()
	if err := os.Rename(tmpPath, finalPath); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "资源保存失败"})
		return
	}
	resource := store.CommunityResource{PostId: post.Id, AuthorUserId: user.Id, ObjectKey: objectKey, DisplayName: displayName, ContentType: contentType, Size: written, SHA256: hex.EncodeToString(digest.Sum(nil)), Status: store.CommunityResourceStatusVisible}
	if err := s.deps.DB.Transaction(func(tx *gorm.DB) error {
		var lockedPost store.CommunityPost
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ? AND status = ? AND deleted_at IS NULL", post.Id, store.CommunityPostStatusVisible).First(&lockedPost).Error; err != nil {
			return errors.New("帖子不存在或已下架")
		}
		if err := tx.Create(&resource).Error; err != nil {
			return err
		}
		if err := store.CommitResourceQuota(tx, user.Id, written); err != nil {
			return err
		}
		return tx.Model(&store.CommunityPost{}).Where("id = ?", post.Id).UpdateColumn("resource_count", gorm.Expr("resource_count + 1")).Error
	}); err != nil {
		_ = os.Remove(finalPath)
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "资源记录保存失败"})
		return
	}
	quotaReserved = false
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": communityResourceResponse(&resource)})
}

// DownloadCommunityResource GET /api/community/resources/:id/download。
func (s *Server) DownloadCommunityResource(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id < 1 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "资源不存在"})
		return
	}
	if !s.rateLimitAllow("community-download:"+c.ClientIP(), 30, 60) {
		c.JSON(http.StatusTooManyRequests, gin.H{"success": false, "message": "下载过于频繁，请稍后再试"})
		return
	}
	var resource store.CommunityResource
	if err := s.deps.DB.First(&resource, id).Error; err != nil || resource.Status != store.CommunityResourceStatusVisible {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "资源不存在"})
		return
	}
	var post store.CommunityPost
	if err := s.deps.DB.Where("id = ? AND status = ?", resource.PostId, store.CommunityPostStatusVisible).First(&post).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "资源不存在"})
		return
	}
	path, err := s.resourceObjectPath(resource.ObjectKey)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "资源不存在"})
		return
	}
	pathInfo, err := os.Lstat(path)
	if err != nil || !pathInfo.Mode().IsRegular() {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "资源文件不存在"})
		return
	}
	file, err := os.Open(path)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "资源文件不存在"})
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "资源文件不存在"})
		return
	}
	// 账本与累计值在发送 200/206 前同一事务写入；304/412/416 不计数。
	c.Writer = &communityDownloadWriter{ResponseWriter: c.Writer, record: func() error {
		return s.deps.DB.Transaction(func(tx *gorm.DB) error {
			if err := tx.Model(&store.CommunityResource{}).Where("id = ?", resource.Id).UpdateColumn("download_count", gorm.Expr("download_count + 1")).Error; err != nil { return err }
			return tx.Create(&store.CommunityResourceDownload{ResourceId: resource.Id, PostId: resource.PostId}).Error
		})
	}}
	c.Header("Content-Type", resource.ContentType)
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "private, no-store")
	c.Header("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(resource.DisplayName))
	http.ServeContent(c.Writer, c.Request, resource.DisplayName, info.ModTime(), file)
}

// DeleteCommunityResource DELETE /api/community/resources/:id。
// 作者自行删除走这里；管理员的隐藏/删除走审核端点，
// 删除与隐藏保持为两条独立的留痕动作。
func (s *Server) DeleteCommunityResource(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id < 1 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "资源不存在"})
		return
	}
	var resource store.CommunityResource
	if err := s.deps.DB.First(&resource, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "资源不存在"})
		return
	}
	unlockPost := s.lockPost(resource.PostId)
	defer unlockPost()
	path, pathErr := s.resourceObjectPath(resource.ObjectKey)
	if pathErr != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "资源对象无效"})
		return
	}
	userID := c.GetInt("id")
	if resource.AuthorUserId != userID {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "资源不存在或无权删除"})
		return
	}
	if err := s.deps.DB.Transaction(func(tx *gorm.DB) error {
		var lockedPost store.CommunityPost
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&lockedPost, resource.PostId).Error; err != nil {
			return err
		}
		var lockedResource store.CommunityResource
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&lockedResource, resource.Id).Error; err != nil {
			return errors.New("资源已删除")
		}
		deleted := tx.Where("id = ?", lockedResource.Id).Delete(&store.CommunityResource{})
		if deleted.Error != nil {
			return deleted.Error
		}
		if deleted.RowsAffected != 1 {
			return errors.New("资源已删除")
		}
		if err := store.ReleaseResourceQuota(tx, lockedResource.AuthorUserId, lockedResource.Size); err != nil {
			return err
		}
		var count int64
		if err := tx.Model(&store.CommunityResource{}).Where("post_id = ? AND status = ? AND deleted_at IS NULL", lockedResource.PostId, store.CommunityResourceStatusVisible).Count(&count).Error; err != nil {
			return err
		}
		return tx.Model(&store.CommunityPost{}).Where("id = ?", lockedResource.PostId).Update("resource_count", count).Error
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "资源删除失败"})
		return
	}
	_ = os.Remove(path)
	c.JSON(http.StatusOK, gin.H{"success": true, "message": ""})
}
