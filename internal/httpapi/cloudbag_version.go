package httpapi

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/gin-gonic/gin"
	"net/http"
	"ohmytx/community/internal/store"
	"strconv"
	"strings"
	"unicode/utf8"
)

// 云书包版本域：推版本（原子事务 §5.3）、版本列表（keyset 游标）、版本详情、
// 文件树、文件级 diff、同步结果轮询。
//
// 语义（契约 §6）：版本不可变，编辑只能追加；回滚 = 复制旧树新建版本；
// 冲突 = HTTP 200 + success:false + code=version_conflict（J3）；
// 幂等 = uniqueIndex(repo_id,user_id,client_op_id)，重放返回首次结果。

// base64RawURLEncodeString / base64RawURLDecodeString 树游标的编解码。
func base64RawURLEncodeString(raw string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func base64RawURLDecodeString(raw string) (string, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return "", err
	}
	return string(decoded), nil
}

// sha256Bytes 摘要工具。
func sha256Bytes(raw []byte) []byte {
	sum := sha256.Sum256(raw)
	return sum[:]
}

// 请求键名与契约 §3.2 逐字一致（snake_case）：桌面 cloudBagApi.ts 与网页
// cloudBagApi.js 均按契约发送 base_version_no/client_op_id/restore_from。
type cloudBagVersionRequest struct {
	BaseVersionNo int                 `json:"base_version_no"`
	Message       string              `json:"message"`
	ClientOpId    string              `json:"client_op_id"`
	Files         []cloudBagFileInput `json:"files"`
	RestoreFrom   int                 `json:"restore_from"`
}

// errCloudBagConflict 是推版本事务内发现 base 失配的内部信号；
// 事务已回滚，由调用方写入 conflict 记录并回应答。
var errCloudBagConflict = errors.New("base version mismatch")

// CreateCloudBagVersion POST /repos/:slug/versions。
func (s *Server) CreateCloudBagVersion(c *gin.Context) {
	access, ok := s.cloudBagResolveRepo(c, c.Param("slug"), store.CloudBagRoleRank(store.CloudBagRoleEditor), false)
	if !ok {
		return
	}
	userID := c.GetInt("id")
	var body cloudBagVersionRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		cloudBagFail(c, http.StatusOK, "", "请求体无效")
		return
	}
	message := strings.TrimSpace(body.Message)
	// 回滚可以不填说明：服务端补「revert of #seq」（契约 §6）。
	if (message == "" && body.RestoreFrom <= 0) || utf8.RuneCountInString(message) > cloudBagMessageMax {
		cloudBagFail(c, http.StatusOK, "", "版本说明必填且不超过 600 字")
		return
	}
	// 版本说明会出现在公开的版本列表（ListCloudBagVersions 的 message）：与帖子共用
	// 同一张敏感词表，云书包不得成为绕开社区内容过滤的公开文本通道。
	if s.checkCloudBagText(message) {
		cloudBagFail(c, http.StatusOK, "", "内容包含不允许发布的词语")
		return
	}
	if !cloudBagClientOpIDRE.MatchString(body.ClientOpId) {
		cloudBagFail(c, http.StatusOK, "", "clientOpId 无效")
		return
	}
	if body.RestoreFrom < 0 || body.BaseVersionNo < 0 {
		cloudBagFail(c, http.StatusOK, "", "版本号无效")
		return
	}
	// 幂等前置检查：重放直接返回首次结果（「同步至少一次、生效至多一次」）。
	if op, found := s.cloudBagFindSyncOp(access.repo.Id, userID, body.ClientOpId); found {
		s.cloudBagSyncOpResult(c, op, true)
		return
	}

	var files []cloudBagFileRef
	manifest := &cloudBagManifest{BrokenRefs: []string{}}
	manifestHash := ""
	opType := store.CloudBagSyncOpPush
	if body.RestoreFrom > 0 {
		opType = store.CloudBagSyncOpRestore
		source, err := s.cloudBagVersionByNo(access.repo.Id, body.RestoreFrom)
		if err != nil {
			cloudBagFail(c, http.StatusOK, cloudBagCodeNotFound, "要回滚的版本不存在")
			return
		}
		// 回滚 = 复制旧版本树新建版本，绝不改写历史。
		entries, err := s.cloudBagVersionFiles(source.Id)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "版本清单读取失败"})
			return
		}
		if len(entries) == 0 {
			cloudBagFail(c, http.StatusOK, cloudBagCodeNotFound, "要回滚的版本不存在")
			return
		}
		for _, entry := range entries {
			files = append(files, cloudBagFileRef{Path: entry.Path, SHA256: entry.SHA256, Size: entry.Size, ObjectId: entry.ObjectId, Extension: strings.ToLower(entry.Path[strings.LastIndexByte(entry.Path, '.'):])})
		}
		manifest = parseCloudBagManifestOrEmpty(source.ManifestJSON)
		manifestHash = source.ManifestHash
		if message == "" {
			message = "revert of #" + strconv.Itoa(body.RestoreFrom)
		}
		if len(body.Files) > 0 {
			// 空数组语义等于「无清单」：客户端 rollback 会显式发送 files:[]（JSON 数组
			// 反序列化为非 nil 空切片），以 != nil 判定会把合法回滚误判为非法。
			cloudBagFail(c, http.StatusOK, cloudBagCodeInvalidPath, "回滚请求不应携带文件清单")
			return
		}
	} else {
		normalized, code, msg := s.cloudBagNormalizeFileInputs(body.Files)
		if code != "" {
			cloudBagFail(c, http.StatusOK, code, msg)
			return
		}
		if len(normalized) == 0 {
			cloudBagFail(c, http.StatusOK, "", "文件清单不能为空")
			return
		}
			files = normalized
		}


	// 对象必须已全部上传（缺一即拒，拒绝半推状态）。
	if err := s.cloudBagAttachObjects(files); err != nil {
		cloudBagFail(c, http.StatusOK, cloudBagCodeObjectHashMismatch, "存在尚未上传或校验失败的文件，请重新上传后再提交")
		return
	}
	// 按**最终路径**复核对象实际内容（P-3）：上传期嗅探以客户端上传文件名为准，而对象
	// 内容寻址、可在提交时被重命名/复用，必须在这里按最终路径类型再核一次，拒绝 PNG
	// 字节挂 `a.ini` 等错配。复用于 push 与 restore 两条提交路径。
	if err := s.cloudBagVerifyObjectContents(files); err != nil {
		if errors.Is(err, errCloudBagContentMismatch) {
			cloudBagFail(c, http.StatusOK, cloudBagCodeUnsupportedExtension, "文件内容与扩展名不匹配")
		} else {
			cloudBagFail(c, http.StatusOK, cloudBagCodeObjectHashMismatch, "存在尚未上传或校验失败的文件，请重新上传后再提交")
		}
		return
	}
	if body.RestoreFrom <= 0 || effectiveCloudBagRepoType(access.repo) != store.CloudBagRepoTypeMod {
		parsed, okParse := s.cloudBagManifestForRepo(effectiveCloudBagRepoType(access.repo), files)
		if !okParse {
			message := "mod-info.txt 解析失败，无法识别模组信息"
			if effectiveCloudBagRepoType(access.repo) == store.CloudBagRepoTypeCollection {
				message = "集合内至少需要一个完整模组（每个模组必须有 mod-info.txt）"
			} else if effectiveCloudBagRepoType(access.repo) == store.CloudBagRepoTypeAsset {
				message = "素材仓没有可识别的铁锈资源"
			}
			cloudBagFail(c, http.StatusOK, cloudBagCodeManifestParseFailed, message)
			return
		}
		manifest = parsed
		raw, _ := json.Marshal(manifest)
		manifestHash = hashManifestJSON(raw)
	}
	totalSize := int64(0)
	for _, file := range files {
		totalSize += file.Size
	}

	conflict, replayed, conflictDetail, err := s.cloudBagCommitVersion(access.repo, userID, body.BaseVersionNo, files, message, manifest, manifestHash, totalSize, opType, body.ClientOpId, body.RestoreFrom)
	if err != nil {
		if errors.Is(err, store.ErrCloudBagQuotaExceeded) {
			cloudBagFail(c, http.StatusOK, cloudBagCodeQuotaExceeded, "云书包空间不足")
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "版本提交失败，请稍后重试"})
		return
	}
	if conflict {
		// 幂等竞态兜底：conflict 写入也可能撞唯一键（同 op 并发重放），回读为准。
		if op, found := s.cloudBagFindSyncOp(access.repo.Id, userID, body.ClientOpId); found {
			s.cloudBagSyncOpResult(c, op, true)
			return
		}
		// 首次冲突与重放同形：data 携带 head 清单摘要（契约 §3.3），客户端才能渲染差异栏。
		// detail 由事务内加锁读到的最新 head 生成（不是请求开始时的快照），也不重复写第二次。
		if strings.TrimSpace(conflictDetail) != "" {
			c.JSON(http.StatusOK, gin.H{
				"success": false, "message": "远端已有新版本，请先查看差异再选择合并方式",
				"code": cloudBagCodeVersionConflict, "data": json.RawMessage(conflictDetail),
			})
			return
		}
		cloudBagFail(c, http.StatusOK, cloudBagCodeVersionConflict, "远端已有新版本，请先查看差异再选择合并方式")
		return
	}
	if op, found := s.cloudBagFindSyncOp(access.repo.Id, userID, body.ClientOpId); found {
		// replayed 区分「首次执行」（本次真落库，replay=false）与「并发幂等重放」
		// （撞唯一键、由先提交者生效，replay=true）。旧实现无条件传 true，导致首次
		// 推送的成功响应也谎报 replay=true（契约 §7.1 语义：replay=幂等重放）。
		s.cloudBagSyncOpResult(c, op, replayed)
		return
	}
	c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "同步记录缺失，请重试"})
}

// hashManifestJSON 计算 manifest 的 sha256（manifest_hash 列）。
func hashManifestJSON(raw []byte) string {
	return fmt.Sprintf("%x", sha256Bytes(raw))
}

// cloudBagVersionByNo 按 (repo, version_no) 加载版本。
func (s *Server) cloudBagVersionByNo(repoID, versionNo int) (*store.CloudBagVersion, error) {
	var version store.CloudBagVersion
	if err := s.deps.DB.Where("repo_id = ? AND version_no = ?", repoID, versionNo).First(&version).Error; err != nil {
		return nil, err
	}
	return &version, nil
}

// cloudBagFindSyncOp 查幂等日志行。
func (s *Server) cloudBagFindSyncOp(repoID, userID int, clientOpID string) (*store.CloudBagSyncOp, bool) {
	var op store.CloudBagSyncOp
	if err := s.deps.DB.Where("repo_id = ? AND user_id = ? AND client_op_id = ?", repoID, userID, clientOpID).First(&op).Error; err != nil {
		return nil, false
	}
	return &op, true
}

// cloudBagSyncOpResult 回写同步操作的结果信封。replay 必须如实反映本次调用是否
// 只是幂等重放（首次成功 false / 重放与并发竞态 true），契约 §7.1 的 replay 字段
// 表示「结果来自第一次执行的日志」，不是错误码（后端契约 §3.3 无 idempotent_replay 分支）。
func (s *Server) cloudBagSyncOpResult(c *gin.Context, op *store.CloudBagSyncOp, replay bool) {
	switch op.Status {
	case store.CloudBagSyncOpApplied:
		resultVersion := interface{}(nil)
		if op.ResultVersionNo != nil {
			resultVersion = *op.ResultVersionNo
		}
		sync := gin.H{
			"clientOpId": op.ClientOpId, "status": op.Status,
			"resultVersionNo": resultVersion, "replay": replay,
		}
		if op.ResultVersionNo != nil {
			if version, err := s.cloudBagVersionByNo(op.RepoId, *op.ResultVersionNo); err == nil {
				sync["version"] = cloudBagVersionResponse(version)
			}
		}
		cloudBagOK(c, gin.H{"sync": sync})
	case store.CloudBagSyncOpConflict:
		// 与首次冲突响应同形：重放需要同样的 headSummary。
		detail := gin.H{}
		_ = json.Unmarshal([]byte(op.ConflictDetail), &detail)
		c.JSON(http.StatusOK, gin.H{
			"success": false, "message": "远端已有新版本，请先查看差异再选择合并方式",
			"code": cloudBagCodeVersionConflict,
			"data": detail,
		})
	default:
		cloudBagFail(c, http.StatusOK, "", "同步操作未生效")
	}
}

// cloudBagAttachObjects 把清单里的 sha 绑定为对象行（缺失即失败）。
func (s *Server) cloudBagAttachObjects(files []cloudBagFileRef) error {
	shas := make([]string, 0, len(files))
	for _, file := range files {
		shas = append(shas, file.SHA256)
	}
	var objects []store.CloudBagObject
	if err := s.deps.DB.Where("sha256 IN ?", shas).Find(&objects).Error; err != nil {
		return err
	}
	bySha := make(map[string]store.CloudBagObject, len(objects))
	for _, object := range objects {
		bySha[object.SHA256] = object
	}
	for i := range files {
		object, ok := bySha[files[i].SHA256]
		if !ok {
			return errors.New("对象缺失")
		}
		files[i].ObjectId = object.Id
		files[i].Size = object.Size
	}
	return nil
}
