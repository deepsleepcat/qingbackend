package httpapi

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// 经过真实创建、对象上传、提交、授权导出，核验集合不会混入其他模组。
func TestCloudBagRenovationCollectionExport(t *testing.T) {
	env := newTestEnv(t)
	owner := cloudBagVerifiedUser(t, env)
	w := cloudBagDo(t, env.router, "POST", "/api/community/cloudbag/repos", `{"title":"Collection regression","repo_type":"collection"}`, owner.Token)
	var created struct {
		Data struct {
			Repo struct {
				Slug string `json:"slug"`
			} `json:"repo"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.Data.Repo.Slug == "" {
		t.Fatal(w.Body.String())
	}
	slug := created.Data.Repo.Slug
	files := map[string][]byte{"alpha/mod-info.txt": []byte(cloudBagTestModInfo), "beta/mod-info.txt": []byte(cloudBagTestModInfo)}
	w = cloudBagPushFiles(t, env.router, owner.Token, slug, 0, "collection", "collection-regression", files)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatal(w.Body.String())
	}
	base := "/api/community/cloudbag/repos/" + slug + "/versions/1/export.rwmod"
	for _, selection := range []struct {
		query string
		count int
	}{{"", 2}, {"?module=alpha", 1}} {
		w = cloudBagDo(t, env.router, "GET", base+selection.query, "", owner.Token)
		archive, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
		if err != nil {
			t.Fatalf("archive: %v %s", err, w.Body.String())
		}
		if len(archive.File) != selection.count {
			t.Fatalf("file count: %d", len(archive.File))
		}
		if selection.query != "" && archive.File[0].Name != "mod-info.txt" {
			t.Fatalf("outer directory was not stripped: %s", archive.File[0].Name)
		}
	}
	for _, query := range []string{"../beta", "alpha%2F..%2Fbeta", "alpha%5Cbeta", "missing", "%2Falpha", "alpha&module=beta", "alpha&module=alpha", "", "%20", "%ZZ"} {
		w = cloudBagDo(t, env.router, "GET", base+"?module="+query, "", owner.Token)
		if strings.Contains(w.Header().Get("Content-Type"), "zip") || !strings.Contains(w.Body.String(), `"success":false`) {
			t.Fatalf("unsafe module accepted: %s %s", query, w.Body.String())
		}
	}
	w = cloudBagDo(t, env.router, "GET", base+"?module=alpha", "", "")
	if strings.Contains(w.Header().Get("Content-Type"), "zip") {
		t.Fatal("private module export bypassed authorization")
	}
}
