package httpapi

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"ohmytx/community/internal/store"
	"strings"
	"testing"
)

func collectionReviewRepo(t *testing.T, env *testEnv, token string) string {
	t.Helper()
	w := cloudBagDo(t, env.router, "POST", "/api/community/cloudbag/repos", `{"title":"Collection integrity","repo_type":"collection"}`, token)
	var response struct {
		Success bool `json:"success"`
		Data    struct {
			Repo struct {
				Slug string `json:"slug"`
			} `json:"repo"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || !response.Success || response.Data.Repo.Slug == "" {
		t.Fatalf("create collection: %s", w.Body.String())
	}
	return response.Data.Repo.Slug
}

func TestCloudBagCollectionReviewDirectoryCase(t *testing.T) {
	for _, files := range [][]cloudBagFileRef{
		{{Path: "Alpha/mod-info.txt"}, {Path: "alpha/unit.ini"}},
		{{Path: "alpha/mod-info.txt"}, {Path: "alpha/Units/a.ini"}, {Path: "alpha/units/b.ini"}},
		{{Path: "Alpha/mod-info.txt"}, {Path: "alpha/MOD-INFO.TXT"}},
	} {
		if validateCloudBagRepoTree(store.CloudBagRepoTypeCollection, files) {
			t.Errorf("ambiguous collection accepted: %+v", files)
		}
		if !validateCloudBagRepoTree(store.CloudBagRepoTypeMod, files) {
			t.Error("legacy mod validation changed")
		}
	}
	if !validateCloudBagRepoTree(store.CloudBagRepoTypeCollection, []cloudBagFileRef{{Path: "Alpha/mod-info.txt"}, {Path: "Alpha/Units/a.ini"}, {Path: "Alpha/Units/b.ini"}}) {
		t.Error("consistent directory spelling rejected")
	}
}

func TestCloudBagCollectionReviewRejectsMissingDependenciesHTTP(t *testing.T) {
	for _, tc := range []struct{ name, entry, content string }{
		{"image", "alpha/units/unit.ini", "[graphics]\nimage: missing.png\n"},
		{"turret-image", "alpha/units/unit.ini", "[graphics]\nimage_turret: missing.png\n"},
		{"tsx-image", "alpha/terrain.tsx", `<tileset><image source="missing.png"/></tileset>`},
		{"root-image", "alpha/units/unit.ini", "[graphics]\nimage_shadow: ROOT:missing.png\n"},
		{"copyFrom-ini", "alpha/units/unit.ini", "[core]\ncopyFrom: missing.ini\n"},
		{"copyFrom-list", "alpha/units/unit.ini", "[core]\ncopyFrom: SHARED:base.ini, missing.template\n"},
		{"cross-module-image", "alpha/unit.ini", "[graphics]\nimage: ../beta/neighbour.png\n"},
		{"cross-module-copyFrom", "alpha/unit.ini", "[core]\ncopyFrom: ../beta/base.ini\n"},
		{"tmx-tileset", "alpha/map.tmx", `<map version="1.0"><tileset source="missing.tsx"/></map>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			owner := cloudBagVerifiedUser(t, env)
			slug := collectionReviewRepo(t, env, owner.Token)
			files := map[string][]byte{"alpha/mod-info.txt": []byte(cloudBagTestModInfo), "beta/mod-info.txt": []byte(cloudBagTestModInfo), "beta/neighbour.png": tinyPNG(t), "beta/base.ini": []byte("[core]\nname: neighbour\n"), tc.entry: []byte(tc.content)}
			w := cloudBagPushFiles(t, env.router, owner.Token, slug, 0, "dependency regression", "collection-integrity", files)
			if !strings.Contains(w.Body.String(), `"code":"manifest_parse_failed"`) {
				t.Errorf("incomplete collection must be rejected: %s", w.Body.String())
			}
			var repo store.CloudBagRepository
			if err := env.db.Where("slug = ?", slug).First(&repo).Error; err != nil {
				t.Fatal(err)
			}
			var count int64
			env.db.Model(&store.CloudBagVersion{}).Where("repo_id = ?", repo.Id).Count(&count)
			if repo.HeadVersionNo != 0 || count != 0 {
				t.Errorf("rejection must leave no version: head=%d count=%d", repo.HeadVersionNo, count)
			}
		})
	}
}

func TestCloudBagCollectionReviewLegacyModWarningsHTTP(t *testing.T) {
	env := newTestEnv(t)
	owner := cloudBagVerifiedUser(t, env)
	slug := cloudBagCreateRepo(t, env.router, owner.Token, "Legacy warning compatibility")
	w := cloudBagPushFiles(t, env.router, owner.Token, slug, 0, "legacy warning", "collection-legacy-mod", map[string][]byte{"mod-info.txt": []byte(cloudBagTestModInfo), "unit.ini": []byte("[graphics]\nimage: missing.png\n")})
	if !strings.Contains(w.Body.String(), `"success":true`) || !strings.Contains(w.Body.String(), "missing.png") {
		t.Fatalf("legacy mod warnings changed: %s", w.Body.String())
	}
}

func TestCloudBagCollectionReviewValidReferencesExportRestoreHTTP(t *testing.T) {
	env := newTestEnv(t)
	owner := cloudBagVerifiedUser(t, env)
	slug := collectionReviewRepo(t, env, owner.Token)
	files := map[string][]byte{
		"alpha/mod-info.txt":            []byte(cloudBagTestModInfo + "thumbnail: optional-missing.png\n"),
		"alpha/units/unit.ini":          []byte("[core]\nname: unit\ncopyFrom: ../base.ini, ROOT:templates/base.template, SHARED:base.ini\n@copyFromSection: unrelatedSection\n[graphics]\nimage: ../art/sprite.png\nimage_shadow: AUTO\nimage_turret: NONE\nimage_wreak: SHARED:wreck.png\n[effect_smoke]\nimage: ROOT:art/sprite.png\n[effect_dynamic]\nimage: ${spriteName}\n"),
		"alpha/base.ini":                []byte("[core]\nname: base\n"),
		"alpha/templates/base.template": []byte("[graphics]\nimage: ../art/sprite.png\n"),
		"alpha/art/sprite.png":          tinyPNG(t),
		"alpha/maps/map.tmx":            []byte(`<map version="1.0"><tileset source="../tiles/terrain.tsx"/></map>`),
		"alpha/tiles/terrain.tsx":       []byte(`<tileset><image source="../art/sprite.png"/></tileset>`),
		"beta/mod-info.txt":             []byte(cloudBagTestModInfo),
		"beta/neighbour.png":            tinyPNG(t),
	}
	w := cloudBagPushFiles(t, env.router, owner.Token, slug, 0, "valid relative references", "collection-valid", files)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("valid collection rejected: %s", w.Body.String())
	}
	// Compare every exported byte with this version's module, not just a file count.
	w = cloudBagDo(t, env.router, "GET", "/api/community/cloudbag/repos/"+slug+"/versions/1/export.rwmod?module=alpha", "", owner.Token)
	archive, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatalf("export: %v %s", err, w.Body.String())
	}
	if len(archive.File) != len(files)-2 {
		t.Fatalf("module file count: %d", len(archive.File))
	}
	for _, file := range archive.File {
		want, ok := files["alpha/"+file.Name]
		if !ok {
			t.Fatalf("neighbour leaked into module: %s", file.Name)
		}
		reader, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(reader)
		reader.Close()
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("module bytes differ: %s", file.Name)
		}
	}
	var repo store.CloudBagRepository
	if err := env.db.Where("slug = ?", slug).First(&repo).Error; err != nil {
		t.Fatal(err)
	}
	var source store.CloudBagVersion
	if err := env.db.Where("repo_id = ? AND version_no = 1", repo.Id).First(&source).Error; err != nil {
		t.Fatal(err)
	}
	w = cloudBagDo(t, env.router, "POST", "/api/community/cloudbag/repos/"+slug+"/versions", `{"base_version_no":1,"restore_from":1,"client_op_id":"collection-restore-valid"}`, owner.Token)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("valid restore rejected: %s", w.Body.String())
	}
	var after store.CloudBagVersion
	if err := env.db.First(&after, source.Id).Error; err != nil {
		t.Fatal(err)
	}
	parsed := parseCloudBagManifestOrEmpty(source.ManifestJSON)
	if len(parsed.Modules) != 2 || len(parsed.Modules[0].BrokenRefs) != 1 || parsed.Modules[0].BrokenRefs[0] != "optional-missing.png" || !parsed.Modules[0].BrokenRefsTruncated {
		t.Fatalf("warnings must distinguish optional metadata and unknown expressions: %+v", parsed.Modules)
	}
	if after.ManifestJSON != source.ManifestJSON || after.ManifestHash != source.ManifestHash {
		t.Fatal("restore rewrote historical manifest")
	}
	// Seed a legacy incomplete version in the isolated fixture DB, as accepted before this fix.
	var entries []store.CloudBagVersionFile
	if err := env.db.Where("version_id = ?", source.Id).Find(&entries).Error; err != nil {
		t.Fatal(err)
	}
	legacy := source
	legacy.Id = 0
	legacy.VersionNo = 99
	if err := env.db.Create(&legacy).Error; err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Path == "alpha/art/sprite.png" {
			continue
		}
		entry.Id = 0
		entry.VersionId = legacy.Id
		if err := env.db.Create(&entry).Error; err != nil {
			t.Fatal(err)
		}
	}
	w = cloudBagDo(t, env.router, "POST", "/api/community/cloudbag/repos/"+slug+"/versions", `{"base_version_no":2,"restore_from":99,"client_op_id":"collection-restore-missing"}`, owner.Token)
	if !strings.Contains(w.Body.String(), `"code":"manifest_parse_failed"`) {
		t.Fatalf("incomplete legacy restore accepted: %s", w.Body.String())
	}
	if err := env.db.First(&repo, repo.Id).Error; err != nil {
		t.Fatal(err)
	}
	if repo.HeadVersionNo != 2 {
		t.Fatalf("rejected restore advanced head: %d", repo.HeadVersionNo)
	}
}

// A valid session must not let a caller bypass the same check at commit time.
func TestCloudBagCollectionReviewCaseHTTP(t *testing.T) {
	env := newTestEnv(t)
	owner := cloudBagVerifiedUser(t, env)
	slug := collectionReviewRepo(t, env, owner.Token)
	info := []byte(cloudBagTestModInfo)
	unit := []byte("[core]\nname: unit\n")
	_, _ = cloudBagPrepareVersion(t, env.router, owner.Token, slug, map[string][]byte{"Alpha/mod-info.txt": info, "Alpha/unit.ini": unit})
	inputs := fmt.Sprintf(`[{"path":"Alpha/mod-info.txt","sha256":%q},{"path":"alpha/unit.ini","sha256":%q}]`, cloudBagSHAOf(info), cloudBagSHAOf(unit))
	for _, endpoint := range []string{"sessions", "versions"} {
		body := `{"files":` + inputs + `}`
		if endpoint == "versions" {
			body = `{"base_version_no":0,"message":"case regression","client_op_id":"collection-case","files":` + inputs + `}`
		}
		w := cloudBagDo(t, env.router, "POST", "/api/community/cloudbag/repos/"+slug+"/"+endpoint, body, owner.Token)
		if !strings.Contains(w.Body.String(), `"code":"manifest_parse_failed"`) {
			t.Fatalf("case ambiguity accepted at %s: %s", endpoint, w.Body.String())
		}
	}
}

func TestCloudBagCollectionReviewReferenceResolution(t *testing.T) {
	for _, tc := range []struct {
		from, ref, want string
		known, safe     bool
	}{
		{"units/tank.ini", "../art/tank.png", "art/tank.png", true, true},
		{"units/tank.ini", `..\art\tank.png`, "art/tank.png", true, true},
		{"units/tank.ini", "ROOT:art/tank.png", "art/tank.png", true, true},
		{"units/tank.ini", "../../beta/tank.png", "", true, false},
		{"unit.ini", "ROOT:../beta/tank.png", "", true, false},
		{"unit.ini", "NONE", "", true, true},
		{"unit.ini", "AUTO", "", true, true},
		{"unit.ini", "AUTO_ANIMATED", "", true, true},
		{"unit.ini", "SHARED:tank.png", "", true, true},
		{"unit.ini", "CORE:tank.png", "", true, true},
		{"unit.ini", "${sprite}.png", "", false, true},
		{"unit.ini", "CUSTOM:tank.png", "", false, true},
		{"unit.ini", "SHADOW:tank.png", "", false, true},
		{"unit.ini", "image(no-such-file.png)", "", false, true},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			got, known, safe := cloudBagCollectionReference(tc.from, tc.ref)
			if got != tc.want || known != tc.known || safe != tc.safe {
				t.Fatalf("got (%q,%v,%v) want (%q,%v,%v)", got, known, safe, tc.want, tc.known, tc.safe)
			}
		})
	}
}

func TestCloudBagCollectionReviewScanBound(t *testing.T) {
	// A skipped file must not be presented as fully scanned. No disk access needed.
	for _, tc := range []struct {
		budget int
		size   int64
	}{{0, 1}, {cloudBagScanBudget, cloudBagScanFileMax + 1}} {
		budget := tc.budget
		manifest := &cloudBagManifest{}
		_, valid := (&Server{}).cloudBagCollectionReferences(manifest, []cloudBagFileRef{{Path: "unit.ini", Extension: ".ini", Size: tc.size}}, &budget)
		if !valid || !manifest.BrokenRefsTruncated {
			t.Fatal("scan limit silently reported complete or rejected unknown content")
		}
	}
}

// The engine accepts BOM and LF/CRLF/CR. Exercise actual upload and commit,
// and verify valid encoded input is exported byte-for-byte without normalization.
func TestCloudBagCollectionReviewINIFormatsHTTP(t *testing.T) {
	for _, format := range []struct{ name, newline, bom string }{
		{"LF", "\n", ""}, {"CRLF", "\r\n", ""}, {"CR", "\r", ""},
		{"BOM-LF", "\n", "\ufeff"}, {"BOM-CRLF", "\r\n", "\ufeff"}, {"BOM-CR", "\r", "\ufeff"},
	} {
		for _, separator := range []string{":", "="} {
			for _, dependency := range []string{"image", "copyFrom"} {
				t.Run(format.name+"/"+separator+"/"+dependency, func(t *testing.T) {
					env := newTestEnv(t)
					owner := cloudBagVerifiedUser(t, env)
					slug := collectionReviewRepo(t, env, owner.Token)
					section, target := "graphics", "missing.png"
					if dependency == "copyFrom" {
						section, target = "core", "missing.ini"
					}
					unit := []byte(format.bom + "[" + section + "]" + format.newline + dependency + separator + " " + target + format.newline)
					files := map[string][]byte{"alpha/mod-info.txt": []byte(cloudBagTestModInfo), "alpha/unit.ini": unit}
					w := cloudBagPushFiles(t, env.router, owner.Token, slug, 0, "encoded missing dependency", "collection-format-missing", files)
					if !strings.Contains(w.Body.String(), `"code":"manifest_parse_failed"`) {
						t.Errorf("encoded dependency bypassed validation: %s", w.Body.String())
						return
					}
					var repo store.CloudBagRepository
					if err := env.db.Where("slug = ?", slug).First(&repo).Error; err != nil {
						t.Fatal(err)
					}
					if repo.HeadVersionNo != 0 {
						t.Fatalf("rejected format advanced head: %d", repo.HeadVersionNo)
					}
					if dependency == "copyFrom" {
						files["alpha/"+target] = []byte("[core]\nname: base\n")
					} else {
						files["alpha/"+target] = tinyPNG(t)
					}
					w = cloudBagPushFiles(t, env.router, owner.Token, slug, 0, "encoded valid dependency", "collection-format-valid", files)
					if !strings.Contains(w.Body.String(), `"success":true`) {
						t.Fatalf("valid format rejected: %s", w.Body.String())
					}
					w = cloudBagDo(t, env.router, "GET", "/api/community/cloudbag/repos/"+slug+"/versions/1/export.rwmod?module=alpha", "", owner.Token)
					archive, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
					if err != nil {
						t.Fatal(err)
					}
					found := false
					for _, entry := range archive.File {
						if entry.Name != "unit.ini" {
							continue
						}
						found = true
						reader, err := entry.Open()
						if err != nil {
							t.Fatal(err)
						}
						got, err := io.ReadAll(reader)
						reader.Close()
						if err != nil || !bytes.Equal(got, unit) {
							t.Fatal("parser normalization changed stored/exported object bytes")
						}
					}
					if !found {
						t.Fatal("unit.ini missing from module export")
					}
				})
			}
		}
	}
}
