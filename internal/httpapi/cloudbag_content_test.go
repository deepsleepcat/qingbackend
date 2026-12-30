package httpapi

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"ohmytx/community/internal/store"
)

// TestCloudBagCommitContentTypeMismatch P-3 回归：版本提交时必须按**最终路径**的
// 扩展名复核对象实际内容。上传期嗅探（cloudbag_object.go）以客户端上传文件名为准，
// 而对象按内容寻址、提交时可被重命名/复用（同 sha 多路径、API 直连提交），故上传期
// 检查与最终路径类型解耦——PNG 字节可上传为 cover.png 通过，再挂到 a.ini 入树。
func TestCloudBagCommitContentTypeMismatch(t *testing.T) {
	env := newTestEnv(t)
	owner := cloudBagVerifiedUser(t, env)
	token := owner.Token
	slug := cloudBagCreateRepo(t, env.router, token, "内容复核")

	modInfo := []byte(cloudBagTestModInfo)
	png := tinyPNG(t)
	textIni := []byte("[core]\nname: tank\n")
	// 已知通过格式嗅探的无声明 TMX（同 cloudbag_base_sniff_test.go 的用例数据）。
	tmx := []byte("<map version=\"1.0\">\n</map>")
	// 非 ini 语法但仍是纯文本：用于证明此处只做格式嗅探、不做语法解析。
	rawNote := []byte("no ini syntax here ::: 123")

	// 上传：每个 blob 的上传文件名与内容一致 → 上传期全部通过。
	_, _ = cloudBagPrepareVersion(t, env.router, token, slug, map[string][]byte{
		"mod-info.txt": modInfo,
		"cover.png":    png,
		"a.ini":        textIni,
		"map.tmx":      tmx,
		"notes.txt":    rawNote,
	})

	filesJSON := func(pairs ...[2]string) string {
		items := make([]string, 0, len(pairs))
		for _, p := range pairs {
			items = append(items, fmt.Sprintf(`{"path":%q,"sha256":%q}`, p[0], p[1]))
		}
		return "[" + strings.Join(items, ",") + "]"
	}
	sha := cloudBagSHAOf

	// A. 错配拒绝：PNG 字节挂 a.ini（最终路径类型为文本）。
	w := cloudBagPush(t, env.router, token, slug, "0", "错配", "op-mismatch-1",
		filesJSON([2]string{"mod-info.txt", sha(modInfo)}, [2]string{"a.ini", sha(png)}))
	if !strings.Contains(w.Body.String(), `"code":"unsupported_extension"`) {
		t.Fatalf("PNG 字节挂 a.ini 应 unsupported_extension: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "文件内容与扩展名不匹配") {
		t.Fatalf("错配拒绝文案应明确指向内容/扩展名: %s", w.Body.String())
	}
	var repo store.CloudBagRepository
	env.db.Where("slug = ?", slug).First(&repo)
	if repo.HeadVersionNo != 0 || repo.VersionCount != 0 {
		t.Fatalf("错配提交不得落版本: head=%d versions=%d", repo.HeadVersionNo, repo.VersionCount)
	}

	// B. 同一 sha 重复利用：PNG 同时挂合法 art.png 与非法 b.txt → 仍必须拒绝（复用方不豁免）。
	w = cloudBagPush(t, env.router, token, slug, "0", "复用错配", "op-mismatch-2",
		filesJSON([2]string{"mod-info.txt", sha(modInfo)}, [2]string{"art.png", sha(png)}, [2]string{"b.txt", sha(png)}))
	if !strings.Contains(w.Body.String(), `"code":"unsupported_extension"`) {
		t.Fatalf("同 sha 混合挂载含非法路径应拒绝: %s", w.Body.String())
	}
	env.db.Where("slug = ?", slug).First(&repo)
	if repo.HeadVersionNo != 0 {
		t.Fatalf("复用错配提交不得落版本: head=%d", repo.HeadVersionNo)
	}

	// C. 合法模组资源通过：文本 ini + PNG + TMX + 非语法纯文本 txt。
	w = cloudBagPush(t, env.router, token, slug, "0", "合法资源", "op-mismatch-ok",
		filesJSON(
			[2]string{"mod-info.txt", sha(modInfo)},
			[2]string{"cover.png", sha(png)},
			[2]string{"a.ini", sha(textIni)},
			[2]string{"map.tmx", sha(tmx)},
			[2]string{"notes.txt", sha(rawNote)},
		))
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("合法模组资源应通过提交: %s", w.Body.String())
	}
	env.db.Where("slug = ?", slug).First(&repo)
	if repo.HeadVersionNo != 1 {
		t.Fatalf("合法提交应落 v1: head=%d", repo.HeadVersionNo)
	}

	// D. 同一合法 blob 在合法新路径复用（内容寻址去重）：PNG 再挂 assets/thumb.png 应通过。
	w = cloudBagPush(t, env.router, token, slug, "1", "复用合法", "op-mismatch-reuse",
		filesJSON(
			[2]string{"mod-info.txt", sha(modInfo)},
			[2]string{"cover.png", sha(png)},
			[2]string{"assets/thumb.png", sha(png)},
		))
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("合法 blob 在合法路径复用应通过: %s", w.Body.String())
	}

	// E. 预览 Content-Type 未被削弱：合法 PNG 仍按 image/png 下发，文本按文本下发。
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos/"+slug+"/versions/1/file?path=cover.png", "", token)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("合法 PNG 预览应为 image/png: %d %s", w.Code, w.Header().Get("Content-Type"))
	}
	w = cloudBagDo(t, env.router, http.MethodGet, "/api/community/cloudbag/repos/"+slug+"/versions/1/file?path=a.ini", "", token)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "name: tank") {
		t.Fatalf("合法文本 ini 预览应返回原文: %d %s", w.Code, w.Body.String())
	}
}

// TestCloudBagCommitContentTypeMismatchRestore 回归：restore 也走版本提交路径，
// 复制旧树时必须同样按最终路径复核内容（防止错配内容经回滚链路复用）。
func TestCloudBagCommitContentTypeMismatchRestore(t *testing.T) {
	env := newTestEnv(t)
	owner := cloudBagVerifiedUser(t, env)
	token := owner.Token
	slug := cloudBagCreateRepo(t, env.router, token, "回滚复核")

	modInfo := []byte(cloudBagTestModInfo)
	files := map[string][]byte{"mod-info.txt": modInfo, "unit.ini": []byte("[core]\nname: t\n")}
	w := cloudBagPushFiles(t, env.router, token, slug, 0, "v1", "op-restore-base", files)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("首版应成功: %s", w.Body.String())
	}
	// 回滚到 v1 复制旧树：合法内容，应通过（证明复核不误伤 restore 合法路径）。
	w = cloudBagDo(t, env.router, http.MethodPost, "/api/community/cloudbag/repos/"+slug+"/versions",
		`{"base_version_no":1,"message":"","client_op_id":"op-restore-ok","restore_from":1,"files":[]}`, token)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("合法 restore 应通过: %s", w.Body.String())
	}
}
