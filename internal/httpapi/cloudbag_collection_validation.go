package httpapi

import (
	"encoding/xml"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"unicode/utf8"

	"ohmytx/community/internal/store"
)

// Collection validation is intentionally separate from legacy mod warnings.
// It checks statically resolvable runtime file references, not engine semantics,
// inheritance cycles, expression evaluation or whether a module is playable.
// A shared 8MiB budget and 1MiB/file cap bound work for the entire collection.
// Unknown syntax and unscanned content set BrokenRefsTruncated rather than being
// treated as a proven missing file or a complete integrity check.
func (s *Server) cloudBagCollectionReferences(manifest *cloudBagManifest, files []cloudBagFileRef, budget *int) ([]string, bool) {
	paths := make(map[string]struct{}, len(files))
	for _, file := range files {
		paths[string(store.CloudBagPathKey(file.Path))] = struct{}{}
	}
	exists := func(ref string) bool { _, ok := paths[string(store.CloudBagPathKey(ref))]; return ok }
	warnings := []string{}
	// Missing presentation metadata is a warning, not a missing runtime dependency.
	if manifest.Thumbnail != "" {
		resolved, known, safe := cloudBagCollectionReference("mod-info.txt", manifest.Thumbnail)
		if known && (!safe || resolved != "" && !exists(resolved)) {
			warnings = append(warnings, manifest.Thumbnail)
		}
	}
	check := func(from, ref string) bool {
		resolved, known, safe := cloudBagCollectionReference(from, ref)
		if !known {
			manifest.BrokenRefsTruncated = true
			return true
		}
		return safe && (resolved == "" || exists(resolved))
	}
	for _, file := range files {
		switch file.Extension {
		case ".ini", ".template", ".tmx", ".tsx":
		default:
			continue
		}
		if *budget <= 0 || file.Size > cloudBagScanFileMax || file.Size > int64(*budget) {
			manifest.BrokenRefsTruncated = true
			continue
		}
		objectPath, err := store.CloudBagObjectPath(s.deps.Config.CloudbagDir, file.SHA256)
		if err != nil {
			return nil, false
		}
		object, err := os.Open(objectPath)
		if err != nil {
			return nil, false
		}
		limit := min(cloudBagScanFileMax, *budget)
		content, err := io.ReadAll(io.LimitReader(object, int64(limit)+1))
		object.Close()
		*budget -= len(content)
		if err != nil {
			return nil, false
		}
		if len(content) > limit || !utf8.Valid(content) {
			manifest.BrokenRefsTruncated = true
			continue
		}
		if file.Extension == ".tmx" || file.Extension == ".tsx" {
			decoder := xml.NewDecoder(strings.NewReader(string(content)))
			for {
				token, err := decoder.Token()
				if err == io.EOF {
					break
				}
				if err != nil {
					manifest.BrokenRefsTruncated = true
					break
				}
				element, ok := token.(xml.StartElement)
				if !ok || (element.Name.Local != "tileset" && element.Name.Local != "image") {
					continue
				}
				for _, attr := range element.Attr {
					if attr.Name.Local == "source" && !check(file.Path, attr.Value) {
						return nil, false
					}
				}
			}
			continue
		}
		section := ""
		// Normalize only the parsing copy; object bytes remain unchanged.
		text := strings.TrimPrefix(string(content), "\ufeff")
		text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
		for _, raw := range strings.Split(text, "\n") {
			line := strings.TrimSpace(stripIniComment(raw))
			if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
				section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
				continue
			}
			// The engine INI reader accepts the first ':' or '=' as separator.
			separator := strings.IndexAny(line, ":=")
			if separator < 0 {
				continue
			}
			key, value := line[:separator], line[separator+1:]
			key = strings.ToLower(strings.TrimSpace(key))
			if key == "copyfrom" && section == "core" {
				for _, ref := range strings.Split(value, ",") {
					if !check(file.Path, ref) {
						return nil, false
					}
				}
			} else if cloudBagCollectionImageKey(key) {
				if !check(file.Path, value) {
					return nil, false
				}
			}
		}
	}
	sort.Strings(warnings)
	return warnings, true
}

func cloudBagCollectionImageKey(key string) bool {
	switch key {
	case "image", "image_wreak", "image_turret", "image_shadow", "image_foot", "image_foot_shadow", "image_end", "image_end_shadow", "iconimage", "beamimage", "beamimageend", "beamimagestart":
		return true
	}
	return false
}

// Resolve relative to the referencing file, or ROOT: relative to this module.
// Parent traversal within the module is legal; crossing its root is not.
// known=false means dynamic/unknown syntax; resolved="" means an engine builtin.
func cloudBagCollectionReference(from, raw string) (resolved string, known, safe bool) {
	ref := strings.TrimSpace(raw)
	upper := strings.ToUpper(ref)
	switch upper {
	case "", "NONE", "AUTO", "AUTO_ANIMATED", "SHARED":
		return "", true, true
	}
	// These namespaces belong to the engine, not neighbouring collection modules.
	if strings.HasPrefix(upper, "SHARED:") || strings.HasPrefix(upper, "CORE:") {
		return "", true, true
	}
	if strings.Contains(ref, "${") || strings.Contains(ref, "%{") {
		return "", false, true
	}
	base := path.Dir(from)
	if strings.HasPrefix(upper, "ROOT:") {
		base = "."
		ref = strings.TrimSpace(ref[len("ROOT:"):])
	}
	// Do not pretend to understand modifiers, custom namespaces or expressions.
	if strings.ContainsAny(ref, ":,\"'()") {
		return "", false, true
	}
	ref = strings.ReplaceAll(ref, "\\", "/")
	if strings.HasPrefix(ref, "/") || strings.ContainsRune(ref, 0) {
		return "", true, false
	}
	// Resolve segment by segment: a/../../x must not be hidden by path.Clean.
	depth := 0
	if base != "." {
		depth = len(strings.Split(base, "/"))
	}
	for _, segment := range strings.Split(ref, "/") {
		switch segment {
		case "", ".":
		case "..":
			depth--
			if depth < 0 {
				return "", true, false
			}
		default:
			depth++
		}
	}
	if path.Ext(ref) == "" {
		return "", false, true
	}
	return path.Clean(path.Join(base, ref)), true, true
}
