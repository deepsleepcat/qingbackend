package httpapi

import (
	"path"
	"strings"

	"ohmytx/community/internal/store"
)

// collection 使用同一版本树的一级目录承载完整模组，不允许根级散文件、
// 嵌套模组或共享外目录。这样单模组导出不会遗漏其树内组成文件。
func validateCloudBagRepoTree(repoType string, files []cloudBagFileRef) bool {
	if repoType != store.CloudBagRepoTypeCollection {
		return true
	}
	roots := map[string]struct{}{}
	// Directory spelling must be unambiguous at every depth. Export preserves paths
	// and uses exact module prefixes; NTFS would merge differently cased directories.
	directories := map[string]string{}
	for _, file := range files {
		directory := path.Dir(file.Path)
		for directory != "." {
			key := string(store.CloudBagPathKey(directory))
			if previous, exists := directories[key]; exists && previous != directory {
				return false
			}
			directories[key] = directory
			parent := path.Dir(directory)
			if parent == directory {
				return false
			}
			directory = parent
		}
	}
	for _, file := range files {
		if strings.EqualFold(path.Base(file.Path), "mod-info.txt") {
			root := path.Dir(file.Path)
			if root == "." || strings.Contains(root, "/") {
				return false
			}
			roots[string(store.CloudBagPathKey(root))] = struct{}{}
		}
	}
	if len(roots) == 0 || len(roots) > 100 {
		return false
	}
	for _, file := range files {
		root, _, found := strings.Cut(file.Path, "/")
		if !found {
			return false
		}
		if _, exists := roots[string(store.CloudBagPathKey(root))]; !exists {
			return false
		}
	}
	return true
}
