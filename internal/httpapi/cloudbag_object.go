package httpapi

import (
	"archive/zip"
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"ohmytx/community/internal/store"
)

// 云书包对象域：同步会话（无状态令牌）、blob 上传（内容寻址 + 原子落盘 +
// 三级配额）、单文件预览、版本导出打包。
//
// 安全纪律（契约 §5.1）：
//   - 永不在持有 DB 事务期间做文件 I/O；预留独立事务，失败 defer 清退；
//   - 临时文件同目录 CreateTemp → fsync → os.Rename 同卷原子；
//   - 磁盘路径仅由服务端 sha256 推导，绝不解析客户端路径。

type cloudBagSessionRequest struct {
	Files []cloudBagFileInput `json:"files"`
}

type cloudBagFileInput struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// CreateCloudBagSession POST /repos/:slug/sessions：校验期望文件清单并签发
// 24h 无状态会话令牌（HMAC 绑定 repo+user+清单摘要）。会话中断后续传 =
// 重新上传同 sha（内容寻址幂等跳过），无需服务端会话表。
func (s *Server) CreateCloudBagSession(c *gin.Context) {
	access, ok := s.cloudBagResolveRepo(c, c.Param("slug"), store.CloudBagRoleRank(store.CloudBagRoleEditor), false)
	if !ok {
		return
	}
	var body cloudBagSessionRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		cloudBagFail(c, http.StatusOK, "", "请求体无效")
		return
	}
	files, code, message := s.cloudBagNormalizeFileInputs(body.Files)
	if code != "" {
		cloudBagFail(c, http.StatusOK, code, message)
		return
	}
	if len(files) == 0 {
		cloudBagFail(c, http.StatusOK, "", "文件清单不能为空")
		return
	}
	if !validateCloudBagRepoTree(effectiveCloudBagRepoType(access.repo), files) {
		cloudBagFail(c, http.StatusOK, cloudBagCodeManifestParseFailed, "集合必须按一级目录包含完整模组，且不能含模组外文件")
		return
	}
	userID := c.GetInt("id")
	exp := time.Now().Add(cloudBagSessionTTL * time.Second).Unix()
	token := cloudBagSessionToken(s.deps.Config.SessionKeySecret, int64(access.repo.Id), int64(userID), exp)
	items := make([]gin.H, 0, len(files))
	for _, file := range files {
		items = append(items, gin.H{"path": file.Path, "sha256": file.SHA256, "state": "pending"})
	}
	cloudBagOK(c, gin.H{
		"sessionId": token,
		"status":    "open",
		"expiresAt": exp,
		"files":     items,
	})
}

// cloudBagNormalizeFileInputs 校验并去重文件清单。
func (s *Server) cloudBagNormalizeFileInputs(inputs []cloudBagFileInput) ([]cloudBagFileRef, string, string) {
	if len(inputs) > cloudBagFilesMax {
		return nil, "", "文件数量超过上限"
	}
	seen := make(map[string]struct{}, len(inputs))
	files := make([]cloudBagFileRef, 0, len(inputs))
	for _, input := range inputs {
		path, err := validateCloudBagPath(strings.TrimSpace(input.Path))
		if err != nil {
			return nil, cloudBagCodeForPathError(err), "文件路径不合法：" + input.Path
		}
		sha := strings.ToLower(strings.TrimSpace(input.SHA256))
		if !cloudBagValidSHA(sha) {
			return nil, cloudBagCodeObjectHashMismatch, "文件摘要无效：" + input.Path
		}
		// 与数据库完整二进制 path_key 索引使用同一 simple-lower 规则。
		seenKey := string(store.CloudBagPathKey(path))
		if _, dup := seen[seenKey]; dup {
			return nil, cloudBagCodeInvalidPath, "文件清单存在重复路径（大小写不敏感）：" + input.Path
		}
		seen[seenKey] = struct{}{}
		files = append(files, cloudBagFileRef{Path: path, SHA256: sha, Extension: strings.ToLower(path[strings.LastIndexByte(path, '.'):])})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, "", ""
}

// cloudBagValidSHA 判断 64 位十六进制摘要。
func cloudBagValidSHA(sha string) bool {
	if len(sha) != 64 {
		return false
	}
	for _, r := range sha {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

// UploadCloudBagBlob POST /repos/:slug/blobs：multipart 单文件 ≤50MiB，
// 表单字段 file + sha256 + session_id。新登记顺序为：预留配额（独立事务）→ CreateTemp +
// 校验 sha/嗅探（当前只 Close，不做 fsync）→ 事务登记 object + CommitQuota 提交行 →
// rename 发布到 canonical。**登记先于发布是硬约束**（不变式 I1，见
// store.collectCloudBagGarbage 的隔离删除协议）：文件先于行发布会让 GC 的隔离协议
// 在「隔离后复查行」与「rename 后插入行」之间永久删掉新行引用的文件。
//
// 同 sha 去重不占配额，但**必须在发布与应答之前**对同一行完成一次原子加注
// （store.ClaimCloudBagObject：touch_seq+1、touched_at=now）——跨进程提交点，
// 见 store/cloudbag_claim.go 与 GC-CLOSURE §10（原 §6 P-4 残余）：未加注就去重应答会在
// 「并发新登记者的发布失败补偿删行」与「本请求发布文件」之间产生
// 「应答成功但对象行已亡」。加注失败（行已被补偿/GC 删除）或登记 INSERT 冲突时
// 回到登记/加注重试循环。发布失败走 cloudBagCompensateRegisteredBlob。
func (s *Server) UploadCloudBagBlob(c *gin.Context) {
	access, ok := s.cloudBagResolveRepo(c, c.Param("slug"), store.CloudBagRoleRank(store.CloudBagRoleEditor), false)
	if !ok {
		return
	}
	userID := c.GetInt("id")
	// 尺寸上限必须先于任何表单字段读取（与 community_resource.go:97-102 同一纪律）：
	// c.PostForm → req.ParseMultipartForm(engine.MaxMultipartMemory)（gin.New 默认 32MB）
	// 会把超限部分先落到容器 /tmp——在「任何上限生效之前」就能被放大的已认证磁盘耗尽。
	// 另外 ContentLength 不可信（chunked 时为 -1，会直接跳过长度检查），
	// 所以 MaxBytesReader 是唯一无条件生效的兜底。
	if c.Request.ContentLength > cloudBagBlobBodyMax {
		cloudBagFail(c, http.StatusOK, cloudBagCodeFileTooLarge, "单文件超过 50MiB 限制")
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, cloudBagBlobBodyMax)
	if !verifyCloudBagSessionToken(s.deps.Config.SessionKeySecret, strings.TrimSpace(c.PostForm("session_id")), access.repo.Id, userID) {
		cloudBagForbidden(c)
		return
	}
	file, header, err := c.Request.FormFile("file")
	if err != nil {
		cloudBagFail(c, http.StatusOK, "", "请选择要上传的文件")
		return
	}
	defer file.Close()
	if header.Size > cloudBagBlobMax {
		cloudBagFail(c, http.StatusOK, cloudBagCodeFileTooLarge, "单文件超过 50MiB 限制")
		return
	}
	name := filepath.Base(strings.TrimSpace(header.Filename))
	if name == "" || name == "." || strings.ContainsRune(name, 0) || utf8.RuneCountInString(name) > cloudBagPathMaxRunes {
		cloudBagFail(c, http.StatusOK, cloudBagCodeInvalidPath, "文件名无效")
		return
	}
	extIndex := strings.LastIndexByte(strings.ToLower(name), '.')
	if extIndex < 0 {
		cloudBagFail(c, http.StatusOK, cloudBagCodeUnsupportedExtension, "该文件类型不在模组资产白名单内")
		return
	}
	ext := strings.ToLower(name)[extIndex:]
	rule, ok := cloudBagExtensionRules[ext]
	if !ok {
		cloudBagFail(c, http.StatusOK, cloudBagCodeUnsupportedExtension, "该文件类型不在模组资产白名单内")
		return
	}
	declared := strings.ToLower(strings.TrimSpace(c.PostForm("sha256")))
	if !cloudBagValidSHA(declared) {
		cloudBagFail(c, http.StatusOK, cloudBagCodeObjectHashMismatch, "文件摘要无效，请重试上传")
		return
	}
	if err := os.MkdirAll(s.deps.Config.CloudbagDir, 0o700); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "对象目录创建失败"})
		return
	}
	tmp, err := os.CreateTemp(s.deps.Config.CloudbagDir, ".upload-*")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "临时文件创建失败"})
		return
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	defer tmp.Close()
	digest := sha256.New()
	// LimitReader(上限+1)：超出即拒绝，防压缩炸弹式无限流。
	reader := io.TeeReader(io.LimitReader(file, cloudBagBlobMax+1), digest)
	written, err := io.Copy(tmp, reader)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "文件读取失败"})
		return
	}
	if written == 0 || written > cloudBagBlobMax {
		cloudBagFail(c, http.StatusOK, cloudBagCodeFileTooLarge, "文件为空或超过 50MiB 限制")
		return
	}
	actual := hex.EncodeToString(digest.Sum(nil))
	if declared != actual {
		cloudBagFail(c, http.StatusOK, cloudBagCodeObjectHashMismatch, "文件校验不一致，请重试上传")
		return
	}
	// 内容嗅探核对扩展名（MIME 欺骗防线）。
	var sniff [512]byte
	sniffFile, err := os.Open(tmpPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "文件校验失败"})
		return
	}
	n, _ := sniffFile.Read(sniff[:])
	sniffFile.Close()
	if n == 0 {
		cloudBagFail(c, http.StatusOK, cloudBagCodeObjectHashMismatch, "文件校验不一致，请重试上传")
		return
	}
	// contentType 同时用作对象行的存储字段；判定走 cloudBagSniffAllowed（对 DetectContentType
	// 无签名的白名单格式做显式魔数/结构判定）。
	contentType := strings.Split(http.DetectContentType(sniff[:n]), ";")[0]
	if !cloudBagSniffAllowed(ext, rule, sniff[:n]) {
		cloudBagFail(c, http.StatusOK, cloudBagCodeUnsupportedExtension, "文件内容与扩展名不匹配")
		return
	}
	// 去重与登记共用一个「加注-登记」循环（上限 uploadAttempts 轮）：
	//   - 读到对象行：先 store.ClaimCloudBagObject 原子加注（touch_seq+1、
	//     touched_at=now），加注成功才允许发布/自愈文件并应答 deduplicated:true。
	//     这是跨进程提交点：补偿只删 touch_seq=0 的行、GC 只回收 touched_at 已过
	//     宽限期的行，加注之后二者都不可能删该行（GC-CLOSURE §10）。
	//   - 加注失败（行在 find 与加注之间被并发补偿/GC 删除）：回到登记路径重建行，
	//     绝不应答未加注的去重成功。
	//   - 登记 INSERT 冲突（find 到 INSERT 之间他人登记）：回到循环重新 find+加注。
	// 新登记顺序不可颠倒（不变式 I1：行存在 ⇒ 文件最终存在）；预留失败 defer 清退。
	finalPath, err := store.CloudBagObjectPath(s.deps.Config.CloudbagDir, actual)
	if err != nil {
		cloudBagFail(c, http.StatusOK, cloudBagCodeObjectHashMismatch, "文件校验不一致，请重试上传")
		return
	}
	userLimit, _, globalLimit, _ := s.cloudBagLimits()
	const uploadAttempts = 8
	reserved := false
	defer func() {
		if reserved {
			_ = s.deps.DB.Transaction(func(tx *gorm.DB) error {
				return store.ReleaseCloudBagReservationTx(tx, userID, written)
			})
		}
	}()
	for attempt := 0; attempt < uploadAttempts; attempt++ {
		existing, findErr := s.cloudBagFindObject(actual)
		if findErr == nil && existing != nil {
			if cloudBagUploadProbeHook != nil {
				cloudBagUploadProbeHook(actual, true)
			}
			claimed, claimErr := store.ClaimCloudBagObject(s.deps.DB, existing.Id, actual)
			if claimErr != nil {
				if store.IsCloudBagRetryableError(claimErr) {
					// 死锁(1213)/锁等待超时(1205)/SQLite BUSY 都是整条语句已回滚的
					// 瞬时错误：消耗本轮有界重试（上限 uploadAttempts），回到
					// find+claim；真正错误在下方原样失败。
					time.Sleep(time.Duration(attempt+1) * 5 * time.Millisecond)
					continue
				}
				c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "对象登记失败"})
				return
			}
			if !claimed {
				continue // 行刚被并发补偿/GC 删除：重试将重建行，绝不应答未加注的去重成功
			}
			if pathErr := s.cloudBagEnsureObjectFile(actual, tmpPath); pathErr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "对象保存失败"})
				return
			}
			cloudBagOK(c, gin.H{"blob": gin.H{"sha256": actual, "size": existing.Size, "deduplicated": true}})
			return
		}
		if cloudBagUploadProbeHook != nil {
			cloudBagUploadProbeHook(actual, false)
		}
		// 预留（独立事务，失败 defer 清退）→ 事务登记（先提交行）→ rename 发布（后落盘）。
		// 两个小事务都按锁冲突有界重放（死锁/锁等待超时/SQLite BUSY 已整笔回滚）。
		if err := store.RetryCloudBagLockConflict(4, func() error {
			return s.deps.DB.Transaction(func(tx *gorm.DB) error {
				return store.ReserveCloudBagQuotaTx(tx, userID, written, userLimit, globalLimit)
			})
		}); err != nil {
			if errors.Is(err, store.ErrCloudBagQuotaExceeded) {
				cloudBagFail(c, http.StatusOK, cloudBagCodeQuotaExceeded, "云书包空间不足")
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "配额检查失败，请稍后重试"})
			return
		}
		reserved = true
		var objectID int
		err = store.RetryCloudBagLockConflict(4, func() error {
			objectID = 0
			return s.deps.DB.Transaction(func(tx *gorm.DB) error {
				// 显式 insert-or-noop（固定 SQL + 参数绑定）：inserted=true 才是本次
				// 真实新行；重复（false）不计费、不绑定既有行主键、不进入补偿
				// （其行属既有上传者）。顺序固定为「对象 INSERT → 配额账户写 →
				// 回读主键」：中间不插一致读，避免 MariaDB 读视图先于账户写造成 1020。
				inserted, insertErr := store.InsertCloudBagObjectIfAbsentTx(tx, store.CloudBagObject{
					SHA256: actual, Size: written, ContentType: contentType, OwnerUserId: userID,
				})
				if insertErr != nil {
					return insertErr
				}
				if !inserted {
					// 并发同 sha：本次不重复计费；行可能随即被对方补偿删除，必须回到
					// 循环重新 find+加注后才可应答去重成功。
					return errCloudBagDeduplicated
				}
				if err := store.CommitCloudBagQuotaTx(tx, userID, written); err != nil {
					return err
				}
				id, idErr := store.CloudBagObjectIDBySHA(tx, actual)
				if idErr != nil {
					return idErr
				}
				objectID = id
				return nil
			})
		})
		if err != nil {
			_ = s.deps.DB.Transaction(func(tx *gorm.DB) error {
				return store.ReleaseCloudBagReservationTx(tx, userID, written)
			})
			reserved = false
			if errors.Is(err, errCloudBagDeduplicated) {
				continue
			}
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "对象登记失败"})
			return
		}
		reserved = false // 预留已转实占
		// 仅测试注入：登记已提交、文件尚未发布，用于锁定「登记先于发布」的顺序（生产 nil）。
		if cloudBagUploadPublishHook != nil {
			cloudBagUploadPublishHook(actual)
		}
		if err := os.MkdirAll(filepath.Dir(finalPath), 0o700); err != nil {
			s.cloudBagCompensateRegisteredBlob(objectID, userID, written)
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "对象目录创建失败"})
			return
		}
		if err := os.Rename(tmpPath, finalPath); err != nil {
			s.cloudBagCompensateRegisteredBlob(objectID, userID, written)
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "对象保存失败"})
			return
		}
		cloudBagOK(c, gin.H{"blob": gin.H{"sha256": actual, "size": written, "deduplicated": false}})
		return
	}
	c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "对象登记冲突，请重试"})
}

// cloudBagUploadPublishHook 仅为回归测试注入「对象行已提交、文件尚未发布」的观察点，
// 生产路径恒为 nil；测试通过它锁定「登记先于发布」的顺序。
var cloudBagUploadPublishHook func(sha string)

// cloudBagUploadProbeHook 仅为回归测试注入「find 已返回、claim/登记之前」的并发交错
// （参数：sha 与本次是否读到对象行）。生产路径恒为 nil；补偿时序回归用它把
// 「B 已读到 A 的行、A 的补偿刚删行」放进确定性重放。
var cloudBagUploadProbeHook func(sha string, rowSeen bool)

// cloudBagCompensateRegisteredBlob 上传登记已提交、但文件发布失败时的补偿。
//
// 判定与删除在一条条件 DELETE 内完成（store.CompensateCloudBagObjectTx）：按本请求
// INSERT 主键精确定位新行，要求 ref_count=0、touch_seq=0（无并发 dedup 复用者已加注）、
// cloudbag_version_files 无引用；只有 RowsAffected=1 才在同一事务内退实占。
// 删不到行（已被加注/已被引用/已删除）绝不删行也绝不退额：
//   - 已加注的行被复用方依赖（对方已/将要应答 deduplicated:true），删行会造成
//     「应答成功但行已亡」并丢失对象引用；保留后若始终无版本引用，由 GC 宽限后回收；
//   - 被 cloudbag_version_files 引用的行属于已提交版本，绝不退额。
//
// canonical 是否存在于本判定完全无关：不使用 os.Lstat(canonical) 之类的「读-再-动作」
// 守卫——读与动作之间的并发窗口只能缩小不能关闭（原 §6 P-4 的根因，§10 已关闭）。
// 行能否删除完全由同一行上的原子条件决定，dedup 复用方在发布前必须先加注。
func (s *Server) cloudBagCompensateRegisteredBlob(objectID, userID int, size int64) {
	if objectID <= 0 {
		return
	}
	_ = store.RetryCloudBagLockConflict(4, func() error {
		return s.deps.DB.Transaction(func(tx *gorm.DB) error {
			removed, err := store.CompensateCloudBagObjectTx(tx, objectID)
			if err != nil {
				return err
			}
			if !removed {
				return nil // 已加注/已引用/已删除：保留行与计费（宽限后由 GC 归还），绝不退额
			}
			return store.ReleaseCloudBagQuotaTx(tx, userID, size)
		})
	})
}

// errCloudBagDeduplicated 表示登记 INSERT 命中并发同 sha 行：不得直接应答成功，
// 必须回到上传循环重新 find + ClaimCloudBagObject 加注后才可按去重应答。
var errCloudBagDeduplicated = errors.New("对象已由并发请求登记")

// cloudBagFindObject 按 sha 查对象行。
func (s *Server) cloudBagFindObject(sha string) (*store.CloudBagObject, error) {
	var object store.CloudBagObject
	if err := s.deps.DB.Where("sha256 = ?", sha).First(&object).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &object, nil
}

// cloudBagEnsureObjectFile 保证对象文件在盘上：缺失时用刚上传的临时文件自愈。
func (s *Server) cloudBagEnsureObjectFile(sha, fromTmp string) error {
	path, err := store.CloudBagObjectPath(s.deps.Config.CloudbagDir, sha)
	if err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.Rename(fromTmp, path)
}

// cloudBagVersionOr404 按 version_no 加载仓库内版本。
// 访问经钉住版本的分享 token 放行时（access.shareVersionId > 0），任何不是该版本
// 的读取一律 404：详情/树/文件/diff（含 against）/export 全部钉死到分享版本，
// token 不得放大为整仓读（契约 §3.2「version_id 非空=钉住具体版本」的最小授权语义）。
func (s *Server) cloudBagVersionOr404(c *gin.Context, access *cloudBagAccess, noParam string) (*store.CloudBagVersion, bool) {
	versionNo, err := strconvAtoiPositive(noParam)
	if err != nil {
		cloudBagNotFound(c)
		return nil, false
	}
	var version store.CloudBagVersion
	if err := s.deps.DB.Where("repo_id = ? AND version_no = ?", access.repo.Id, versionNo).First(&version).Error; err != nil {
		cloudBagNotFound(c)
		return nil, false
	}
	if access.shareVersionId != 0 && version.Id != access.shareVersionId {
		cloudBagNotFound(c)
		return nil, false
	}
	return &version, true
}

// strconvAtoiPositive 严格解析正整数。
func strconvAtoiPositive(raw string) (int, error) {
	value, err := strconv.Atoi(raw)
	if err != nil || value < 1 {
		return 0, errors.New("版本号无效")
	}
	return value, nil
}

// GetCloudBagVersionFile GET /repos/:slug/versions/:no/file?path=：
// 白名单扩展；图片 ≤2MiB、文本类 ≤512KiB，其余走 export。
func (s *Server) GetCloudBagVersionFile(c *gin.Context) {
	access, ok := s.cloudBagResolveRepo(c, c.Param("slug"), 0, true)
	if !ok {
		return
	}
	version, ok := s.cloudBagVersionOr404(c, access, c.Param("no"))
	if !ok {
		return
	}
	path, err := validateCloudBagPath(strings.TrimSpace(c.Query("path")))
	if err != nil {
		cloudBagFail(c, http.StatusOK, cloudBagCodeForPathError(err), "文件路径不合法")
		return
	}
	limit, allowed := cloudBagPreviewLimit(strings.ToLower(path[strings.LastIndexByte(path, '.'):]))
	if !allowed {
		cloudBagFail(c, http.StatusOK, cloudBagCodeUnsupportedExtension, "该文件不支持在线预览，请使用导出")
		return
	}
	var entry store.CloudBagVersionFile
	if err := s.deps.DB.Where("version_id = ? AND path_key = ?", version.Id, store.CloudBagPathKey(path)).First(&entry).Error; err != nil {
		cloudBagNotFound(c)
		return
	}
	if entry.Size > limit {
		cloudBagFail(c, http.StatusOK, cloudBagCodeFileTooLarge, "文件超过预览大小限制，请使用导出")
		return
	}
	objectPath, err := store.CloudBagObjectPath(s.deps.Config.CloudbagDir, entry.SHA256)
	if err != nil {
		cloudBagNotFound(c)
		return
	}
	file, err := os.Open(objectPath)
	if err != nil {
		cloudBagNotFound(c)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		cloudBagNotFound(c)
		return
	}
	etag := `"cbf-` + entry.SHA256 + `"`
	if cloudBagETag(c, etag) {
		return
	}
	c.Header("Content-Type", cloudBagContentTypeFor(strings.ToLower(path[strings.LastIndexByte(path, '.'):])))
	c.Header("Cache-Control", "private, no-store")
	c.Header("X-Content-Type-Options", "nosniff")
	http.ServeContent(c.Writer, c.Request, path, time.Unix(version.CreatedAt, 0), file)
}

// cloudBagVersionFiles 加载版本的文件清单（按 path 排序）。
func (s *Server) cloudBagVersionFiles(versionID int) ([]store.CloudBagVersionFile, error) {
	var files []store.CloudBagVersionFile
	if err := s.deps.DB.Where("version_id = ?", versionID).Order("path ASC").Find(&files).Error; err != nil {
		return nil, err
	}
	return files, nil
}

// cloudBagExportCap 是单次导出的独立预算，不消耗仓库存储余额。
func (s *Server) cloudBagExportCap(repoID int) int64 {
	_, _, _, exportLimit := s.cloudBagLimits()
	return exportLimit
}

// ExportCloudBagVersion GET /repos/:slug/versions/:no/export.rwmod：
// 服务端按版本树打包 .rwmod 流式下发；ETag = 打包内容 sha256。
func (s *Server) ExportCloudBagVersion(c *gin.Context) {
	access, ok := s.cloudBagResolveRepo(c, c.Param("slug"), 0, true)
	if !ok {
		return
	}
	version, ok := s.cloudBagVersionOr404(c, access, c.Param("no"))
	if !ok {
		return
	}
	query, queryErr := url.ParseQuery(c.Request.URL.RawQuery)
	modules, hasModule := query["module"]
	if queryErr != nil || hasModule && (len(modules) != 1 || strings.TrimSpace(modules[0]) == "") {
		cloudBagFail(c, http.StatusOK, cloudBagCodeInvalidPath, "模组选择无效")
		return
	}
	moduleRoot, moduleLabel, moduleErr := s.cloudBagResolveExportModule(access.repo, version, query.Get("module"))
	if moduleErr != nil {
		cloudBagFail(c, http.StatusOK, cloudBagCodeInvalidPath, "模组选择无效")
		return
	}
	downloadName := fmt.Sprintf("%s-v%d.rwmod", access.repo.Slug, version.VersionNo)
	if moduleRoot != "" {
		downloadName = fmt.Sprintf("%s-%s-v%d.rwmod", access.repo.Slug, moduleLabel, version.VersionNo)
	}
	if !s.cloudBagServeVersionArchive(c, access.repo, version, downloadName, access.share, moduleRoot) {
		return
	}
}

func validateCloudBagModuleQuery(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" || utf8.RuneCountInString(value) > cloudBagPathMaxRunes || strings.ContainsAny(value, "\\\\\x00") || strings.HasPrefix(value, "/") || (len(value) >= 2 && value[1] == ':') {
		return "", errCloudBagPath
	}
	if _, err := validateCloudBagPath(value + "/module.ini"); err != nil {
		return "", errCloudBagPath
	}
	segments := strings.Split(value, "/")
	for _, segment := range segments {
		if segment == "" || segment == "." || segment == ".." || cloudBagDeviceNameRE.MatchString(segment) || cloudBagPathSegmentBadRE.MatchString(segment) || strings.HasSuffix(segment, ".") || strings.HasSuffix(segment, " ") {
			return "", errCloudBagPath
		}
	}
	return strings.Join(segments, "/"), nil
}

// cloudBagResolveExportModule 只允许集合版本中服务端解析出的完整模组目录。
// module 可以传完整目录，也可以传唯一的末级名称；不能把任意路径当作目录，
// 也不能跨模块拼接文件。
func (s *Server) cloudBagResolveExportModule(repo *store.CloudBagRepository, version *store.CloudBagVersion, raw string) (string, string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", "", nil
	}
	if effectiveCloudBagRepoType(repo) != store.CloudBagRepoTypeCollection {
		return "", "", errCloudBagPath
	}
	requested, err := validateCloudBagModuleQuery(raw)
	if err != nil {
		return "", "", err
	}
	files, err := s.cloudBagVersionFiles(version.Id)
	if err != nil {
		return "", "", err
	}
	roots := make(map[string]struct{})
	for _, file := range files {
		if strings.EqualFold(file.Path[strings.LastIndexByte(file.Path, '/')+1:], "mod-info.txt") {
			roots[cloudBagModuleRoot(file.Path)] = struct{}{}
		}
	}
	matches := make([]string, 0, 1)
	for root := range roots {
		if root == requested || strings.HasSuffix(root, "/"+requested) {
			matches = append(matches, root)
		}
	}
	if len(matches) != 1 {
		return "", "", errCloudBagPath
	}
	root := matches[0]
	label := root
	if index := strings.LastIndexByte(label, '/'); index >= 0 {
		label = label[index+1:]
	}
	return root, label, nil
}

// cloudBagServeVersionArchive 先打包，后检查条件请求并原子占用分享次数。
// 返回 true 仅表示已开始发送归档，不承诺客户端完整接收；断线不退次数。
// moduleRoot 为空表示整套版本；非空表示集合内一个完整模组，写入 zip 时
// 剥掉其外层目录。
func (s *Server) cloudBagServeVersionArchive(c *gin.Context, repo *store.CloudBagRepository, version *store.CloudBagVersion, downloadName string, share *store.CloudBagShareLink, moduleRoot string) bool {
	if share != nil && c.GetHeader("Range") != "" {
		c.Status(http.StatusRequestedRangeNotSatisfiable)
		return false
	}
	files, err := s.cloudBagVersionFiles(version.Id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "版本清单读取失败"})
		return false
	}
	selectedSize := int64(0)
	for _, file := range files {
		if moduleRoot == "" || strings.HasPrefix(file.Path, moduleRoot+"/") {
			selectedSize += file.Size
		}
	}
	if selectedSize > s.cloudBagExportCap(repo.Id) {
		cloudBagFail(c, http.StatusOK, cloudBagCodeQuotaExceeded, "导出内容超过导出上限")
		return false
	}
	if err := os.MkdirAll(s.deps.Config.CloudbagDir, 0o700); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "导出目录创建失败"})
		return false
	}
	tmp, err := os.CreateTemp(s.deps.Config.CloudbagDir, ".export-*")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "导出文件创建失败"})
		return false
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	defer tmp.Close()
	digest := sha256.New()
	buffered := bufio.NewWriter(io.MultiWriter(tmp, digest))
	archive := zip.NewWriter(buffered)
	for _, entry := range files {
		archivePath := entry.Path
		if moduleRoot != "" {
			prefix := moduleRoot + "/"
			if !strings.HasPrefix(entry.Path, prefix) {
				continue
			}
			archivePath = strings.TrimPrefix(entry.Path, prefix)
		}
		// 纵深防御：`.ohmytx/` 同步锚点绝不进包（桌面契约 §10.7）。
		if archivePath == "" || strings.HasPrefix(strings.ToLower(archivePath), ".ohmytx/") {
			continue
		}
		objectPath, pathErr := store.CloudBagObjectPath(s.deps.Config.CloudbagDir, entry.SHA256)
		if pathErr != nil {
			archive.Close()
			cloudBagNotFound(c)
			return false
		}
		object, err := os.Open(objectPath)
		if err != nil {
			archive.Close()
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "对象文件缺失，请联系管理员"})
			return false
		}
		info, statErr := object.Stat()
		if statErr != nil || !info.Mode().IsRegular() {
			object.Close()
			archive.Close()
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "对象文件缺失，请联系管理员"})
			return false
		}
		header := &zip.FileHeader{Name: archivePath, Method: zip.Deflate, Modified: time.Unix(version.CreatedAt, 0)}
		writer, err := archive.CreateHeader(header)
		if err == nil {
			_, err = io.Copy(writer, object)
		}
		object.Close()
		if err != nil {
			archive.Close()
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "导出打包失败"})
			return false
		}
	}
	if err := archive.Close(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "导出打包失败"})
		return false
	}
	if err := buffered.Flush(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "导出打包失败"})
		return false
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "导出打包失败"})
		return false
	}
	etag := `"cbx-` + hex.EncodeToString(digest.Sum(nil)) + `"`
	return s.cloudBagSendArchive(c, tmp, version, downloadName, etag, share)
}

func (s *Server) cloudBagSendArchive(c *gin.Context, archive *os.File, version *store.CloudBagVersion, downloadName, etag string, share *store.CloudBagShareLink) bool {
	if share != nil {
		if match := c.GetHeader("If-Match"); match != "" && !cloudBagETagMatches(match, etag, false) {
			c.Status(http.StatusPreconditionFailed)
			return false
		}
	}
	if cloudBagETag(c, etag) {
		// 304（If-None-Match 命中）没有交付任何字节：不按交付计数，否则持链接者
		// 反复条件请求会空耗 max_downloads 配额（返回 false = 调用方不计数）。
		return false
	}
	if share != nil {
		if !s.cloudBagClaimShareDownload(c, share.Id) {
			return false
		}
		// Token downloads use ETag conditionals. Date validators are ignored, so
		// ServeContent cannot turn an occupied slot into a zero-body 304/412.
		request := c.Request.Clone(c.Request.Context())
		request.Header = c.Request.Header.Clone()
		for _, key := range []string{"If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since", "If-Range"} {
			request.Header.Del(key)
		}
		c.Request = request
	}
	c.Header("Content-Type", "application/zip")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "private, no-store")
	c.Header("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(downloadName))
	http.ServeContent(c.Writer, c.Request, downloadName, time.Unix(version.CreatedAt, 0), archive)
	return true
}
