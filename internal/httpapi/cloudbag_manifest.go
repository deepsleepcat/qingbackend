package httpapi

import (
	"io"
	"ohmytx/community/internal/store"
	"os"
	"sort"
	"strings"
	"unicode/utf8"
)

// cloudBagManifestForObject 读取对象内容并解析 mod-info.txt。
func (s *Server) cloudBagManifestForObject(sha string) (*cloudBagManifest, bool) {
	objectPath, err := store.CloudBagObjectPath(s.deps.Config.CloudbagDir, sha)
	if err != nil {
		return nil, false
	}
	file, err := os.Open(objectPath)
	if err != nil {
		return nil, false
	}
	defer file.Close()
	content, err := io.ReadAll(io.LimitReader(file, cloudBagScanFileMax+1))
	if err != nil || len(content) == 0 || len(content) > cloudBagScanFileMax {
		return nil, false
	}
	return parseCloudBagManifest(string(content))
}

func cloudBagModuleRoot(path string) string {
	index := strings.LastIndexByte(path, '/')
	if index < 0 {
		return ""
	}
	return path[:index]
}

func cloudBagModuleFiles(files []cloudBagFileRef, root string) []cloudBagFileRef {
	prefix := root + "/"
	result := make([]cloudBagFileRef, 0, len(files))
	for _, file := range files {
		if root == "" {
			result = append(result, file)
			continue
		}
		if !strings.HasPrefix(file.Path, prefix) {
			continue
		}
		copyFile := file
		copyFile.Path = strings.TrimPrefix(file.Path, prefix)
		result = append(result, copyFile)
	}
	return result
}

// cloudBagManifestForRepo 依据仓库类型生成版本 manifest：旧 mod 仓要求根级
// mod-info.txt；collection 逐模块读取各目录下的 mod-info.txt；asset 不要求
// mod-info，但仍只接受前置路径/扩展名校验后的铁锈资源。
func (s *Server) cloudBagManifestForRepo(repoType string, files []cloudBagFileRef) (*cloudBagManifest, bool) {
	repoType, ok := normalizeCloudBagRepoType(repoType)
	if !ok || len(files) == 0 || !validateCloudBagRepoTree(repoType, files) {
		return nil, false
	}
	switch repoType {
	case store.CloudBagRepoTypeMod:
		var info *cloudBagFileRef
		for index := range files {
			if string(store.CloudBagPathKey(files[index].Path)) == "mod-info.txt" {
				info = &files[index]
				break
			}
		}
		if info == nil {
			return nil, false
		}
		manifest, parsed := s.cloudBagManifestForObject(info.SHA256)
		if !parsed {
			return nil, false
		}
		manifest.RepoType = repoType
		manifest.BrokenRefs = s.cloudBagBrokenRefs(manifest, files)
		return manifest, true
	case store.CloudBagRepoTypeCollection:
		infos := make(map[string]cloudBagFileRef)
		for _, file := range files {
			if strings.EqualFold(file.Path[strings.LastIndexByte(file.Path, '/')+1:], "mod-info.txt") {
				root := cloudBagModuleRoot(file.Path)
				if _, exists := infos[root]; exists {
					return nil, false
				}
				infos[root] = file
			}
		}
		if len(infos) == 0 {
			return nil, false
		}
		roots := make([]string, 0, len(infos))
		for root := range infos {
			roots = append(roots, root)
		}
		sort.Strings(roots)
		manifest := &cloudBagManifest{RepoType: repoType, Title: "模组集合", BrokenRefs: []string{}, Modules: []cloudBagModuleManifest{}}
		budget := cloudBagScanBudget
		for _, root := range roots {
			info := infos[root]
			module, parsed := s.cloudBagManifestForObject(info.SHA256)
			if !parsed {
				return nil, false
			}
			scoped := cloudBagModuleFiles(files, root)
			module.RepoType = repoType
			// Shared by normal commits and restores through cloudBagManifestForRepo.
			broken, valid := s.cloudBagCollectionReferences(module, scoped, &budget)
			if !valid {
				return nil, false
			}
			totalSize := int64(0)
			for _, file := range scoped {
				totalSize += file.Size
			}
			manifest.Modules = append(manifest.Modules, cloudBagModuleManifest{
				Path: root, Title: module.Title, Description: module.Description,
				Thumbnail: module.Thumbnail, Version: module.Version, Author: module.Author,
				Update: module.Update, MinVersion: module.MinVersion, FileCount: len(scoped),
				TotalSize: totalSize, BrokenRefs: broken, BrokenRefsTruncated: module.BrokenRefsTruncated,
			})
		}
		return manifest, true
	case store.CloudBagRepoTypeAsset:
		kinds := map[string]struct{}{}
		for _, file := range files {
			ext := file.Extension
			switch ext {
			case ".tmx", ".tsx":
				kinds["map"] = struct{}{}
			case ".template":
				kinds["template"] = struct{}{}
			default:
				kinds["asset"] = struct{}{}
			}
		}
		assetKinds := make([]string, 0, len(kinds))
		for kind := range kinds {
			assetKinds = append(assetKinds, kind)
		}
		sort.Strings(assetKinds)
		return &cloudBagManifest{RepoType: repoType, Title: "铁锈资源", AssetKinds: assetKinds, BrokenRefs: []string{}}, true
	}
	return nil, false
}

// cloudBagBrokenRefs 引用完整性检查（警告不阻断）：mod-info thumbnail、
// ini image:/thumbnail:、tmx tileset source: 指向的路径不在树内即记警告。
// 扫描总量有预算上限，超预算的部分跳过（不放大服务器负载）。
func (s *Server) cloudBagBrokenRefs(manifest *cloudBagManifest, files []cloudBagFileRef) []string {
	paths := make(map[string]struct{}, len(files))
	for _, file := range files {
		paths[string(store.CloudBagPathKey(file.Path))] = struct{}{}
	}
	broken := make(map[string]struct{})
	missing := func(ref string) {
		ref = strings.TrimSpace(ref)
		ref = strings.TrimPrefix(ref, "./")
		if ref == "" {
			return
		}
		if _, ok := paths[string(store.CloudBagPathKey(ref))]; !ok {
			if _, exists := broken[ref]; exists {
				return
			}
			if len(broken) >= 128 || !utf8.ValidString(ref) || utf8.RuneCountInString(ref) > cloudBagPathMaxRunes {
				manifest.BrokenRefsTruncated = true
				return
			}
			broken[ref] = struct{}{}
		}
	}
	if manifest.Thumbnail != "" {
		missing(manifest.Thumbnail)
	}
	budget := cloudBagScanBudget
	for _, file := range files {
		if budget <= 0 {
			break
		}
		switch file.Extension {
		case ".ini", ".template":
			if content, okRead := s.cloudBagReadObjectPrefix(file.SHA256, cloudBagScanFileMax, &budget); okRead {
				matches := cloudBagIniRefRE.FindAllStringSubmatch(content, 129)
				if len(matches) > 128 {
					manifest.BrokenRefsTruncated = true
				}
				for _, match := range matches {
					missing(match[1])
				}
			}
		case ".tmx":
			if content, okRead := s.cloudBagReadObjectPrefix(file.SHA256, cloudBagScanFileMax, &budget); okRead {
				matches := cloudBagTmxSourceRE.FindAllStringSubmatch(content, 129)
				if len(matches) > 128 {
					manifest.BrokenRefsTruncated = true
				}
				for _, match := range matches {
					missing(match[1])
				}
			}
		}
	}
	result := make([]string, 0, len(broken))
	for ref := range broken {
		result = append(result, ref)
	}
	sort.Strings(result)
	return result
}

// cloudBagReadObjectPrefix 读取对象前 max 字节并扣减预算。
func (s *Server) cloudBagReadObjectPrefix(sha string, max int, budget *int) (string, bool) {
	if max > *budget {
		max = *budget
	}
	if max <= 0 {
		return "", false
	}
	path, err := store.CloudBagObjectPath(s.deps.Config.CloudbagDir, sha)
	if err != nil {
		return "", false
	}
	file, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer file.Close()
	buf := make([]byte, max)
	n, err := file.Read(buf)
	*budget -= n
	if err != nil && n == 0 {
		return "", false
	}
	return string(buf[:n]), true
}
