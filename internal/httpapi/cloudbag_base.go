package httpapi

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
)

// 云书包（cloudbag）HTTP 层共享基础。契约：docs/CLOUD-BAG-API-DATA-CONTRACT.md §3。
// 信封沿用 {success, message, data}，新增 data 平级字段 code（机器可读）；
// 业务错误 HTTP 200 + success:false（J3），IDOR/不存在一律 404 且不区分原因，
// 显式角色不足 403。

// 云书包 V1 限值（单文件上限固定 50MiB，与社区附件同形；其余来自配置）。
const (
	cloudBagBlobMax        = 50 << 20
	cloudBagBlobBodyMax    = cloudBagBlobMax + 256<<10
	cloudBagSlugMax        = 64
	cloudBagTitleMaxRunes  = 128
	cloudBagDescMaxRunes   = 500
	cloudBagMessageMax     = 600
	cloudBagPathMaxRunes   = 200
	cloudBagFilesMax       = 5000
	cloudBagRepoTypeMax    = 16
	cloudBagVersionListMax = 100
	cloudBagTreePageMax    = 500
	cloudBagSessionTTL     = 24 * 60 * 60
	cloudBagImageMax       = 2 << 20
	cloudBagTextMax        = 512 << 10
	cloudBagScanBudget     = 8 << 20
	cloudBagScanFileMax    = 1 << 20
	// sync_ops 每 (repo,user) 保留窗口（H2：写端点 + 日志行数双重有界）。
	cloudBagSyncOpsKeep = 50
)

// 云书包业务错误码全集（契约 §3.3，与桌面契约 §8 一一对应）。
const (
	cloudBagCodeVersionConflict      = "version_conflict"
	cloudBagCodeQuotaExceeded        = "quota_exceeded"
	cloudBagCodeFileTooLarge         = "file_too_large"
	cloudBagCodeUnsupportedExtension = "unsupported_extension"
	cloudBagCodeInvalidPath          = "invalid_path"
	cloudBagCodeManifestParseFailed  = "manifest_parse_failed"
	cloudBagCodeObjectHashMismatch   = "object_hash_mismatch"
	cloudBagCodeNotFound             = "not_found"
	cloudBagCodeForbidden            = "forbidden"
)

// errCloudBagPath / errCloudBagExtension 用于把校验失败映射到稳定错误码。
var (
	errCloudBagPath      = errors.New("文件路径不合法")
	errCloudBagExtension = errors.New("该文件类型不在模组资产白名单内")
	cloudBagDeviceNameRE = regexp.MustCompile(`^(?i)(con|prn|aux|nul|com[1-9]|lpt[1-9])(\.|$)`)
	// 1~64 位：单字符（尾组可选）与 2~64 位（尾组 = 中间 {0,62} + 收尾字母数字）。
	// 旧写法中间段 {1,62} 会拒绝 2 字符 slug（'ab' 无法匹配「≥2 字符」的尾组），
	// 与 :478 文案「1~64 位」及桌面 SLUG_RE 不一致。
	cloudBagSlugRE              = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$`)
	cloudBagIniRefRE            = regexp.MustCompile(`(?m)^\s*(?:image|thumbnail)\s*:\s*([^\r\n#]+)`)
	cloudBagTmxSourceRE         = regexp.MustCompile(`<tileset[^>]*\ssource="([^"]+)"`)
	cloudBagClientOpIDRE        = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	cloudBagShareTokenCharsetRE = regexp.MustCompile(`^[A-Za-z0-9]{32,128}$`)
	// 路径段级非法字符：Win32/NTFS 保留字符（控制字符已由 rune 循环按 <0x20 / 0x7f 拒绝）
	// 与尾点/尾空格。`:` 出现在中段时远端能入库、桌面端 resolveInside 也仍在根内，
	// 但在 NTFS 上写的是 `foo` 的备用数据流（ADS）：文件不可见、目录枚举看不到，
	// 直接击穿「本地树等价远端树」的判定与备份计数。口径与桌面 electron/fsIpc.ts
	// 的 assertValidName 校验规则一致。
	cloudBagPathSegmentBadRE = regexp.MustCompile("[<>:\"|?*]")
)

// cloudBagExtensionRules 树内扩展名白名单与允许的内容嗅探结果。
// 来源：桌面契约 §1.5（modPack.ts:159、modReport.ts:63-64、tmx.ts:423-427）。
var cloudBagExtensionRules = map[string]map[string]struct{}{
	".ini":      {"text/plain": {}},
	".template": {"text/plain": {}},
	".txt":      {"text/plain": {}},
	".tmx":      {"text/xml": {}, "application/xml": {}},
	".tsx":      {"text/xml": {}, "application/xml": {}},
	".png":      {"image/png": {}},
	".jpg":      {"image/jpeg": {}},
	".jpeg":     {"image/jpeg": {}},
	".gif":      {"image/gif": {}},
	".webp":     {"image/webp": {}},
	".bmp":      {"image/bmp": {}},
	".ogg":      {"application/ogg": {}, "audio/ogg": {}},
	".wav":      {"audio/wave": {}, "audio/x-wav": {}, "audio/wav": {}},
	".mp3":      {"audio/mpeg": {}},
	".flac":     {"audio/flac": {}, "audio/x-flac": {}},
}

// cloudBagLooksLikeMarkup 判断前缀是否为以标记起始字符 '<' 开头的文本（跳过大写 UTF-8 BOM
// 与前导空白）。仅用于 http.DetectContentType 无法按 `<?xml` 声明识别 XML 的 TMX/TSX。
func cloudBagLooksLikeMarkup(data []byte) bool {
	index := 0
	if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		index = 3
	}
	for ; index < len(data); index++ {
		switch data[index] {
		case ' ', '\t', '\r', '\n':
			continue
		}
		return data[index] == '<'
	}
	return false
}

// cloudBagSniffAllowed 判定前 512 字节的内容嗅探结果是否与扩展名白名单相符（契约 §3.2
// blob 上传：内容嗅探与扩展名不符必须拒绝）。http.DetectContentType 对白名单内的部分格式
// 没有签名：原生 FLAC 流（"fLaC"）与无 ID3 标签的裸 MPEG 帧都落 application/octet-stream；
// Tiled 的 TMX/TSX 若无 `<?xml` 声明则落 text/plain（Go 嗅探表无 Tiled 结构）。
// 只比对 DetectContentType 会把这四类合法文件永久拒之门外，属契约白名单与实现的真实背离。
// 这里对它们做显式魔数/结构判定，强度不低于内容嗅探本身：FLAC 要求真实 fLaC 魔数，
// MPEG 要求帧同步位，XML 要求 Go 已判为 text/plain 且以标记字符起始（text/html 之流仍拒）。
func cloudBagSniffAllowed(ext string, rule map[string]struct{}, sniff []byte) bool {
	contentType := strings.Split(http.DetectContentType(sniff), ";")[0]
	if _, ok := rule[contentType]; ok {
		return true
	}
	switch ext {
	case ".flac":
		return len(sniff) >= 4 && string(sniff[:4]) == "fLaC"
	case ".mp3":
		// 裸 MPEG 音频帧同步：0xFF 后高 3 位为 1（0xE0 掩码）
		return len(sniff) >= 2 && sniff[0] == 0xFF && sniff[1]&0xE0 == 0xE0
	case ".tmx", ".tsx":
		return contentType == "text/plain" && cloudBagLooksLikeMarkup(sniff)
	}
	return false
}

// cloudBagImageExtensions 图片扩展名白名单（预览上限与「封面必须是图片」共用一份）。
var cloudBagImageExtensions = map[string]struct{}{
	".png": {}, ".jpg": {}, ".jpeg": {}, ".gif": {}, ".webp": {}, ".bmp": {},
}

// cloudBagIsImagePath 封面等「必须指向图片」的路径校验（契约 §1.1）。
func cloudBagIsImagePath(path string) bool {
	_, ok := cloudBagImageExtensions[strings.ToLower(filepath.Ext(path))]
	return ok
}

// cloudBagPreviewLimit 单文件预览的大小上限：图片 ≤2MiB，文本类 ≤512KiB。
func cloudBagPreviewLimit(ext string) (int64, bool) {
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp":
		return cloudBagImageMax, true
	case ".ini", ".template", ".txt", ".tmx", ".tsx":
		return cloudBagTextMax, true
	}
	return 0, false
}

// checkCloudBagText 云书包用户可见文本的统一敏感词判定（复用社区同一词表与口径，
// 与 community_base.go 的 validateCommunityText / normalizeCommunityTags 同形）。
// 仓库标题/简介会进公开广场，发布名称/说明与版本说明会进公开版本列表——都是公开文本
// 通道，必须与帖子走同一张过滤表；命中即拒，回应文案也与帖子一致。
func (s *Server) checkCloudBagText(values ...string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			continue
		}
		if s.checkSensitiveText(value) {
			return true
		}
	}
	return false
}

// cloudBagContentTypeFor 返回扩展名对应的静态 Content-Type。
func cloudBagContentTypeFor(ext string) string {
	switch ext {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".bmp":
		return "image/bmp"
	case ".ogg":
		return "audio/ogg"
	case ".wav":
		return "audio/wav"
	case ".mp3":
		return "audio/mpeg"
	case ".flac":
		return "audio/flac"
	case ".tmx", ".tsx":
		// 预览分支（GetCloudBagVersionFile）历史上按 text/xml 内联下发：树内 XML
		// 可携带 <?xml-stylesheet?> 处理指令（XSLT），而该路由无 script-src/sandbox
		// CSP 兜底 → 存储型脚本执行面（分享链接可直接投递该 URL）。降级为纯文本：
		// 字节不变、文本预览不受影响，浏览器不再把内容当 XML/XSLT 解析。
		return "text/plain; charset=utf-8"
	}
	return "text/plain; charset=utf-8"
}

// validateCloudBagPath 校验树内相对路径：posix 相对路径，拒 `..`、反斜杠、
// 盘符、Windows 保留设备名、空段、NUL/控制字符、超 200 rune；`.ohmytx/`
// 锚点目录不入库（桌面契约 §10.7）。扩展名必须在白名单内。
func validateCloudBagPath(path string) (string, error) {
	if path == "" || !utf8.ValidString(path) || utf8.RuneCountInString(path) > cloudBagPathMaxRunes {
		return "", errCloudBagPath
	}
	if strings.ContainsAny(path, "\\\x00") || strings.HasPrefix(path, "/") {
		return "", errCloudBagPath
	}
	if len(path) >= 2 && path[1] == ':' {
		return "", errCloudBagPath
	}
	for _, r := range path {
		if r < 0x20 || r == 0x7f {
			return "", errCloudBagPath
		}
	}
	if strings.HasPrefix(strings.ToLower(path), ".ohmytx/") {
		return "", errCloudBagPath
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", errCloudBagPath
		}
		if cloudBagDeviceNameRE.MatchString(segment) {
			return "", errCloudBagPath
		}
		// 段级非法字符与尾点/尾空格：NTFS 上的 ADS 与 Win32 尾点裁剪别名面
		if cloudBagPathSegmentBadRE.MatchString(segment) {
			return "", errCloudBagPath
		}
		if strings.HasSuffix(segment, ".") || strings.HasSuffix(segment, " ") {
			return "", errCloudBagPath
		}
	}
	extIndex := strings.LastIndexByte(path, '.')
	if extIndex < 0 {
		return "", errCloudBagExtension
	}
	ext := strings.ToLower(path[extIndex:])
	if _, ok := cloudBagExtensionRules[ext]; !ok {
		return "", errCloudBagExtension
	}
	return path, nil
}

// cloudBagLimits 返回生效的云书包配额限值；配置为 0（未显式设置，含旧测试
// 环境）时回落到 V1 默认值，避免「0 配额」把整个域锁死。
func (s *Server) cloudBagLimits() (user, repo, global, export int64) {
	user = s.deps.Config.CloudBagUserQuota
	if user <= 0 {
		user = 2 << 30
	}
	repo = s.deps.Config.CloudBagRepoQuota
	if repo <= 0 {
		repo = 512 << 20
	}
	global = s.deps.Config.CloudBagGlobalQuota
	if global <= 0 {
		global = 5 << 30
	}
	export = s.deps.Config.CloudBagExportLimit
	if export <= 0 {
		export = 512 << 20
	}
	return
}

// cloudBagFail 输出业务错误信封（code 为 data 平级字段）。（code 为 data 平级字段）。
func cloudBagFail(c *gin.Context, httpStatus int, code, message string) {
	body := gin.H{"success": false, "message": message}
	if code != "" {
		body["code"] = code
	}
	c.JSON(httpStatus, body)
}

// cloudBagNotFound IDOR 防线：不区分「不存在/无权」，一律 404 + not_found。
func cloudBagNotFound(c *gin.Context) {
	cloudBagFail(c, http.StatusNotFound, cloudBagCodeNotFound, "仓库或版本不存在")
}

// cloudBagForbidden 已确认仓库可见但角色不足时的 403。
func cloudBagForbidden(c *gin.Context) {
	cloudBagFail(c, http.StatusForbidden, cloudBagCodeForbidden, "你在该仓库没有执行此操作的权限")
}

// cloudBagOK 输出成功信封 {success, message, data}。
func cloudBagOK(c *gin.Context, data gin.H) {
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": data})
}

// cloudBagETag 设置 ETag 并处理 If-None-Match 命中 → 304。
func cloudBagETag(c *gin.Context, etag string) bool {
	c.Writer.Header().Set("ETag", etag)
	if cloudBagETagMatches(c.GetHeader("If-None-Match"), etag, true) {
		c.Status(http.StatusNotModified)
		return true
	}
	return false
}

func cloudBagETagMatches(raw, etag string, weak bool) bool {
	for _, candidate := range strings.Split(raw, ",") {
		candidate = strings.TrimSpace(candidate)
		if weak {
			candidate = strings.TrimPrefix(candidate, "W/")
		}
		if candidate == "*" || candidate == etag {
			return true
		}
	}
	return false
}

// cloudBagEncodeCursor 把游标键（如 created_at|id）编码为 URL 安全 base64。
func cloudBagEncodeCursor(values ...int64) string {
	parts := make([]string, len(values))
	for i, value := range values {
		parts[i] = strconv.FormatInt(value, 10)
	}
	return base64.RawURLEncoding.EncodeToString([]byte(strings.Join(parts, "|")))
}

// cloudBagDecodeCursor 解码并强校验游标：只接受十进制整数段，段数必须一致。
func cloudBagDecodeCursor(raw string, want int) ([]int64, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return nil, errors.New("游标无效")
	}
	parts := strings.Split(string(decoded), "|")
	if len(parts) != want {
		return nil, errors.New("游标无效")
	}
	values := make([]int64, want)
	for i, part := range parts {
		value, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return nil, errors.New("游标无效")
		}
		values[i] = value
	}
	return values, nil
}

// cloudBagShareTokenHash 分享明文 token 的 HMAC 摘要（库里不存明文）。
func cloudBagShareTokenHash(secret, token string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("ohmytx/cloudbag/share/v1\x00"))
	mac.Write([]byte(token))
	return hex.EncodeToString(mac.Sum(nil))
}

// cloudBagSessionSignature 同步会话令牌的 HMAC 签名（无状态会话）。
// 绑定仓库、用户与过期时间；blob 上传不带文件清单，清单不参与签名。
func cloudBagSessionSignature(secret string, repoID, userID, exp int64) string {
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "ohmytx/cloudbag/session/v1\x00%d\x00%d\x00%d", repoID, userID, exp)
	return hex.EncodeToString(mac.Sum(nil))
}

// cloudBagSessionToken 签发形如 cbs-<exp>-<hmac> 的会话令牌。
func cloudBagSessionToken(secret string, repoID, userID, exp int64) string {
	return "cbs-" + strconv.FormatInt(exp, 10) + "-" + cloudBagSessionSignature(secret, repoID, userID, exp)
}

// verifyCloudBagSessionToken 校验会话令牌：归属仓库与用户、未过期。
func verifyCloudBagSessionToken(secret, token string, repoID, userID int) bool {
	rest, ok := strings.CutPrefix(token, "cbs-")
	if !ok {
		return false
	}
	expPart, sig, found := strings.Cut(rest, "-")
	if !found {
		return false
	}
	exp, err := strconv.ParseInt(expPart, 10, 64)
	if err != nil || exp < time.Now().Unix() {
		return false
	}
	expected := cloudBagSessionSignature(secret, int64(repoID), int64(userID), exp)
	return hmac.Equal([]byte(sig), []byte(expected))
}

// cloudBagModuleManifest 是集合仓库内一个完整模组的服务端摘要。Path 是
// 版本树内的模块目录；导出单个模块时会校验它并剥掉该外层目录。
type cloudBagModuleManifest struct {
	Path                string   `json:"path"`
	Title               string   `json:"title"`
	Description         string   `json:"description"`
	Thumbnail           string   `json:"thumbnail"`
	Version             string   `json:"version"`
	Author              string   `json:"author"`
	Update              string   `json:"update"`
	MinVersion          string   `json:"minVersion"`
	FileCount           int      `json:"fileCount"`
	TotalSize           int64    `json:"totalSize"`
	BrokenRefs          []string `json:"brokenRefs"`
	BrokenRefsTruncated bool     `json:"brokenRefsTruncated,omitempty"`
}

// cloudBagManifest 对应桌面契约 §7.1 的 CloudBagManifest。服务端从树内
// mod-info.txt 的 [mod] 节解析生成；brokenRefs 是警告列表，不阻断。旧
// 单模组版本仍保持原字段形状，集合/素材只增加可选的类型化字段。
type cloudBagManifest struct {
	RepoType            string                 `json:"repoType,omitempty"`
	Title               string                 `json:"title"`
	Description         string                 `json:"description"`
	Thumbnail           string                 `json:"thumbnail"`
	Version             string                 `json:"version"`
	Author              string                 `json:"author"`
	Update              string                 `json:"update"`
	MinVersion          string                 `json:"minVersion"`
	AssetKinds          []string               `json:"assetKinds,omitempty"`
	Modules             []cloudBagModuleManifest `json:"modules,omitempty"`
	BrokenRefs          []string               `json:"brokenRefs"`
	BrokenRefsTruncated bool                   `json:"brokenRefsTruncated,omitempty"`
}

// parseCloudBagManifest 以桌面 parseIniSections 相同的词法解析 mod-info.txt：
// `#` 起注释、`[section]`、`key: value`；键大小写不敏感。缺少 [mod] 节或
// title 为空视为解析失败（防坏包发布）。
func parseCloudBagManifest(content string) (*cloudBagManifest, bool) {
	if !utf8.ValidString(content) || len(content) > cloudBagScanFileMax {
		return nil, false
	}
	manifest := &cloudBagManifest{BrokenRefs: []string{}}
	inMod := false
	sawMod := false
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(stripIniComment(strings.TrimRight(rawLine, "\r")))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inMod = strings.EqualFold(line[1:len(line)-1], "mod")
			if inMod {
				sawMod = true
			}
			continue
		}
		if !inMod {
			continue
		}
		key, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(value)
		switch key {
		case "title":
			manifest.Title = value
		case "description":
			manifest.Description = value
		case "thumbnail":
			manifest.Thumbnail = value
		case "version":
			manifest.Version = value
		case "author":
			manifest.Author = value
		case "update":
			manifest.Update = value
		case "minversion":
			manifest.MinVersion = value
		}
	}
	for _, field := range []string{manifest.Title, manifest.Version, manifest.Author, manifest.Update, manifest.MinVersion} {
		if utf8.RuneCountInString(field) > 128 {
			return nil, false
		}
	}
	if utf8.RuneCountInString(manifest.Description) > 10000 || utf8.RuneCountInString(manifest.Thumbnail) > cloudBagPathMaxRunes {
		return nil, false
	}
	if !sawMod || strings.TrimSpace(manifest.Title) == "" {
		return nil, false
	}
	return manifest, true
}

// stripIniComment 与桌面 parseIniSections 一致：去掉 `#` 起的行内注释。
func stripIniComment(line string) string {
	if index := strings.IndexByte(line, '#'); index >= 0 {
		return line[:index]
	}
	return line
}

// cloudBagFileRef 是推版本时「树内一个文件」的中间表示。
type cloudBagFileRef struct {
	Path      string
	SHA256    string
	Size      int64
	ObjectId  int
	Extension string
}

// cloudBagGenerateSlug 服务端生成 slug：优先采用调用方建议，否则随机。
// 全局唯一由 uniqueIndex 兜底，冲突时加随机后缀重试。
func (s *Server) cloudBagGenerateSlug(suggestion string) (string, error) {
	candidate := strings.ToLower(strings.TrimSpace(suggestion))
	if candidate != "" && !cloudBagSlugRE.MatchString(candidate) {
		// cloudBagSlugRE = ^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$：1~64 位（单字符放行），
		// 文案必须与正则一致，不得写「3~64 位」误导用户。
		return "", errors.New("仓库标识无效：仅小写字母、数字与连字符，1~64 位")
	}
	for attempt := 0; attempt < 5; attempt++ {
		if candidate == "" {
			random, err := platform.GenerateRandomString(10, "abcdefghijklmnopqrstuvwxyz0123456789")
			if err != nil {
				return "", err
			}
			candidate = "cb-" + random
		}
		var count int64
		// Unscoped：slug 的唯一约束（uniqueIndex）覆盖软删行，唯一性检查必须与约束同范围，
		// 否则软删仓库的 slug 看起来空闲、真正 INSERT 才撞唯一键 → 落到通用 500。
		if err := s.deps.DB.Unscoped().Model(&store.CloudBagRepository{}).Where("slug = ?", candidate).Count(&count).Error; err != nil {
			return "", err
		}
		if count == 0 {
			return candidate, nil
		}
		if suggestion != "" {
			return "", errors.New("仓库标识已被占用")
		}
		candidate = ""
	}
	return "", errors.New("仓库标识生成失败，请稍后重试")
}

// cloudBagDuplicateKeyError 判断建仓是否撞了 slug 唯一键（L3 重试判定）。
// gorm 不开 TranslateError 时驱动返回原生的 Duplicate entry 1062 / SQLite
// UNIQUE constraint 文案，这里按稳定子串识别，不做任何拼接。
func cloudBagDuplicateKeyError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "duplicate entry") ||
		strings.Contains(message, "unique constraint") ||
		strings.Contains(message, "1062")
}

// normalizeCloudBagRepoType 保持旧单模组仓兼容：历史行/旧客户端没有 repo_type
// 时一律按 mod 处理；新建仓库只接受本轮确认的三种类型。
func normalizeCloudBagRepoType(value string) (string, bool) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		value = store.CloudBagRepoTypeMod
	}
	switch value {
	case store.CloudBagRepoTypeMod, store.CloudBagRepoTypeCollection, store.CloudBagRepoTypeAsset:
		return value, true
	default:
		return "", false
	}
}

// effectiveCloudBagRepoType 将存量空值归一为旧单模组仓。
func effectiveCloudBagRepoType(repo *store.CloudBagRepository) string {
	if value, ok := normalizeCloudBagRepoType(repo.RepoType); ok {
		return value
	}
	return store.CloudBagRepoTypeMod
}

// cloudBagRepoResponse 仓库详情形状（桌面契约 §7.1 CloudBagRepo，camelCase）。
func cloudBagRepoResponse(repo *store.CloudBagRepository, myRole string, usedBytes, limitBytes int64, tags []string, head *store.CloudBagVersion) gin.H {
	if tags == nil {
		tags = []string{}
	}
	role := interface{}(nil)
	if myRole != "" {
		role = myRole
	}
	postId := interface{}(nil)
	if repo.PostId != nil {
		postId = *repo.PostId
	}
	headVersion := interface{}(nil)
	if head != nil {
		headVersion = cloudBagVersionResponse(head)
	}
	return gin.H{
		"id":            repo.Id,
		"slug":          repo.Slug,
		"title":         repo.Title,
		"description":   repo.Description,
		"visibility":    repo.Visibility,
		"repoType":      effectiveCloudBagRepoType(repo),
		"tags":          tags,
		"headVersionNo": repo.HeadVersionNo,
		"fileCount":     repo.FileCount,
		"versionCount":  repo.VersionCount,
		"totalSize":     repo.TotalSize,
		"postId":        postId,
		"coverPath":     repo.CoverPath,
		"status":        repo.Status,
		"featured":      repo.Featured,
		"pinned":        repo.Pinned,
		"createdAt":     repo.CreatedAt,
		"updatedAt":     repo.UpdatedAt,
		"quota":         gin.H{"usedBytes": usedBytes, "limitBytes": limitBytes},
		"myRole":        role,
		"head":          headVersion,
	}
}

// cloudBagVersionResponse 版本形状（CloudBagVersion，manifest 内嵌）。
func cloudBagVersionResponse(version *store.CloudBagVersion) gin.H {
	manifest := parseCloudBagManifestOrEmpty(version.ManifestJSON)
	parent := interface{}(nil)
	if version.ParentVersionNo != nil {
		parent = *version.ParentVersionNo
	}
	return gin.H{
		"id":              version.Id,
		"versionNo":       version.VersionNo,
		"parentVersionNo": parent,
		"message":         version.Message,
		"manifest":        manifest,
		"fileCount":       version.FileCount,
		"totalSize":       version.TotalSize,
		"createdByUserId": version.CreatedByUserId,
		"createdAt":       version.CreatedAt,
	}
}

// parseCloudBagManifestOrEmpty 从入库 JSON 还原 manifest；坏数据回退空结构。
// 入库的是 marshal 后的 CloudBagManifest（契约 §1.4），不是 ini 原文。
func parseCloudBagManifestOrEmpty(raw string) *cloudBagManifest {
	manifest := &cloudBagManifest{BrokenRefs: []string{}}
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), manifest); err != nil {
			return &cloudBagManifest{BrokenRefs: []string{}}
		}
	}
	if manifest.BrokenRefs == nil {
		manifest.BrokenRefs = []string{}
	}
	return manifest
}
