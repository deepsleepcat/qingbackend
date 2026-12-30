package httpapi

import (
	"strings"
	"testing"
)

// TestCloudBagSlugRegexBounds 锁定 slug 的 1~64 位边界（与 cloudBagGenerateSlug 的报错文案一致）。
// 旧正则中间段 {1,62} 会拒绝 2 字符 slug（'ab'），与「1~64 位」文案、桌面 SLUG_RE 背离。
func TestCloudBagSlugRegexBounds(t *testing.T) {
	valid := []string{"a", "ab", "abc", "a-b", strings.Repeat("a", 64)}
	for _, slug := range valid {
		if !cloudBagSlugRE.MatchString(slug) {
			t.Errorf("slug %q 应被接受", slug)
		}
	}
	invalid := []string{"", "A", "ab-", "-ab", "a_b", strings.Repeat("a", 65)}
	for _, slug := range invalid {
		if cloudBagSlugRE.MatchString(slug) {
			t.Errorf("slug %q 应被拒绝", slug)
		}
	}
}

// TestCloudBagSniffAllowed 锁定内容嗅探与扩展名的对应关系（契约 §3.2：嗅探与扩展名不符必须拒绝）。
// 重点覆盖 http.DetectContentType 无签名的白名单格式（FLAC / 无 ID3 的裸 MPEG 帧 /
// 无 `<?xml` 声明的 TMX/TSX）：这些合法文件此前被一并拒绝，属契约白名单与实现的背离。
func TestCloudBagSniffAllowed(t *testing.T) {
	png := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}
	flac := append([]byte("fLaC"), 0x00, 0x00, 0x00, 0x22)
	flacID3ish := []byte("fLa") // 魔数不完整
	mp3Frame := []byte{0xFF, 0xFB, 0x90, 0x00}
	mp3ID3 := []byte("ID3\x04\x00\x00")
	mp3Text := []byte("not an mp3 at all")
	tmx := []byte("<map version=\"1.0\">\n</map>")
	tmxDecl := []byte("<?xml version=\"1.0\"?><map></map>")
	tmxBom := append([]byte{0xEF, 0xBB, 0xBF}, []byte("<map></map>")...)
	tmxText := []byte("plain text, no markup")
	tmxHTML := []byte("<!DOCTYPE html><html></html>")

	cases := []struct {
		name string
		ext  string
		data []byte
		want bool
	}{
		{"flac 魔数放行", ".flac", flac, true},
		{"flac 魔数不完整拒绝", ".flac", flacID3ish, false},
		{"flac 文本拒绝", ".flac", []byte("hello"), false},
		{"裸 MPEG 帧同步放行", ".mp3", mp3Frame, true},
		{"ID3 头放行", ".mp3", mp3ID3, true},
		{"mp3 文本拒绝", ".mp3", mp3Text, false},
		{"无声明 TMX 放行", ".tmx", tmx, true},
		{"有声明 TMX 放行", ".tmx", tmxDecl, true},
		{"BOM+TMX 放行", ".tmx", tmxBom, true},
		{"TSX 同 TMX", ".tsx", tmx, true},
		{"纯文本 TMX 拒绝", ".tmx", tmxText, false},
		{"HTML 伪装 TMX 拒绝", ".tmx", tmxHTML, false},
		{"png 魔数放行", ".png", png, true},
		{"ini 二进制拒绝", ".ini", []byte{0x00, 0x01, 0x02, 0x03}, false},
		{"ini 文本放行", ".ini", []byte("[core]\nname: x\n"), true},
	}
	for _, tc := range cases {
		rule, ok := cloudBagExtensionRules[tc.ext]
		if !ok {
			t.Fatalf("扩展名 %s 不在白名单规则内", tc.ext)
		}
		if got := cloudBagSniffAllowed(tc.ext, rule, tc.data); got != tc.want {
			t.Errorf("%s: cloudBagSniffAllowed(%q) = %v, want %v", tc.name, tc.ext, got, tc.want)
		}
	}
}
