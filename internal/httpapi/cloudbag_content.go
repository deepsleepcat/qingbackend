package httpapi

import (
	"errors"
	"io"
	"os"

	"ohmytx/community/internal/store"
)

// 云书包提交期内容复核（P-3）。
//
// blob 上传端点（cloudbag_object.go）已按客户端**上传文件名**做内容嗅探，但对象存储
// 按内容寻址（sha256）：同一个 sha 可以在上传时以 `cover.png` 通过（PNG 字节），随后在
// 提交版本时被挂到任意路径 `a.ini`——上传期检查与**最终路径**类型完全解耦。这里在版本
// 提交时按最终路径扩展名复核对象实际内容，拒绝 PNG 字节挂 `a.ini` 这类类型错配；同一
// sha 被重复利用（同版本多路径、跨版本、API 直连提交）时逐路径判定，复用方不豁免。

var (
	// errCloudBagContentMismatch 表示对象实际内容与最终路径的扩展名白名单不符。
	errCloudBagContentMismatch = errors.New("对象内容与最终路径类型不匹配")
	// errCloudBagObjectUnreadable 表示对象行存在但盘上内容读不到（缺失/空）。
	errCloudBagObjectUnreadable = errors.New("对象内容不可读")
)

// cloudBagVerifyObjectContents 对每个文件按**最终路径**扩展名复核对象实际内容。
//
// 明确边界：本函数只做**格式嗅探**（魔数/结构与上传端 cloudBagSniffAllowed 完全同一
// 判定），不做**语法解析**、不校验模组清单语义、更不承诺该模组在游戏内可运行。因此一个
// 语法上不合法但格式正确的文件（例如内容为乱文本的 `.ini`、不以 `<?xml` 声明起始的
// `.tmx`）只要通过格式嗅探即放行——语法级校验属于 mod-info.txt 解析与桌面 generateModReport
// 管线的职责，不在此处越权。
//
// 合法模组资源兼容性完全由 cloudBagSniffAllowed 的既有分支保证（文本 ini/template/txt、
// Tiled XML、图片、音频，含 DetectContentType 无签名的 mp3/flac 与无声明 TMX/TSX）。
// 同 sha 只读一次内容，按路径逐一判定，避免大仓库重复 I/O。
func (s *Server) cloudBagVerifyObjectContents(files []cloudBagFileRef) error {
	prefixes := make(map[string][]byte, len(files)) // sha -> 前 512 字节
	for i := range files {
		ext := files[i].Extension
		rule, ok := cloudBagExtensionRules[ext]
		if !ok {
			// validateCloudBagPath 已保证扩展名在白名单内；此处为纵深防御。
			return errCloudBagContentMismatch
		}
		sniff, cached := prefixes[files[i].SHA256]
		if !cached {
			var err error
			sniff, err = s.cloudBagObjectSniffPrefix(files[i].SHA256, 512)
			if err != nil {
				return errCloudBagObjectUnreadable
			}
			prefixes[files[i].SHA256] = sniff
		}
		if !cloudBagSniffAllowed(ext, rule, sniff) {
			return errCloudBagContentMismatch
		}
	}
	return nil
}

// cloudBagObjectSniffPrefix 读取对象前 max 字节用于提交期格式嗅探。
// 内容寻址路径仅由服务端 sha256 推导，不解析任何客户端路径。
func (s *Server) cloudBagObjectSniffPrefix(sha string, max int) ([]byte, error) {
	path, err := store.CloudBagObjectPath(s.deps.Config.CloudbagDir, sha)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	buf := make([]byte, max)
	n, err := io.ReadFull(file, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if n == 0 {
		return nil, errCloudBagObjectUnreadable
	}
	return buf[:n], nil
}
