package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestCloudBagPublicationListsPersistAndHideTokens(t *testing.T) {
	env := newTestEnv(t)
	owner := cloudBagVerifiedUser(t, env)
	viewer := cloudBagVerifiedUser(t, env)
	outsider := cloudBagVerifiedUser(t, env)
	slug := cloudBagCreateRepo(t, env.router, owner.Token, "publication history")
	base := "/api/community/cloudbag/repos/" + slug
	w := cloudBagPushFiles(t, env.router, owner.Token, slug, 0, "first", "publication-list-1", map[string][]byte{"mod-info.txt": []byte(cloudBagTestModInfo)})
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("push: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodPost, base+"/members", fmt.Sprintf(`{"uid":%d,"role":"viewer"}`, viewer.ID), owner.Token)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("member: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodPost, base+"/releases", `{"version_no":1,"name":"release","notes":"first"}`, owner.Token)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("release: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodPost, base+"/shares", `{"version_no":1,"expires_in_days":1,"max_downloads":2}`, owner.Token)
	var envelope cloudBagEnvelope
	var created struct {
		Share struct {
			ID    int    `json:"id"`
			Token string `json:"token"`
		} `json:"share"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil || !envelope.Success {
		t.Fatalf("share: %s", w.Body.String())
	}
	if err := json.Unmarshal(envelope.Data, &created); err != nil || created.Share.ID == 0 || created.Share.Token == "" {
		t.Fatal("missing creation metadata")
	}
	for i := 0; i < 2; i++ {
		w = cloudBagDo(t, env.router, http.MethodGet, base+"/shares", "", owner.Token)
		if !strings.Contains(w.Body.String(), `"versionNo":1`) || !strings.Contains(w.Body.String(), `"maxDownloads":2`) {
			t.Fatalf("list: %s", w.Body.String())
		}
		if strings.Contains(w.Body.String(), "token") || strings.Contains(w.Body.String(), created.Share.Token) {
			t.Fatal("share list leaks token material")
		}
		w = cloudBagDo(t, env.router, http.MethodGet, base+"/releases", "", viewer.Token)
		if !strings.Contains(w.Body.String(), `"name":"release"`) {
			t.Fatalf("release history: %s", w.Body.String())
		}
	}
	for _, token := range []string{"", viewer.Token, outsider.Token} {
		w = cloudBagDo(t, env.router, http.MethodGet, base+"/shares", "", token)
		expected := http.StatusNotFound
		if token == viewer.Token {
			expected = http.StatusForbidden // repository is already visible to a viewer
		}
		if w.Code != expected {
			t.Fatalf("share management must reject this role: %d", w.Code)
		}
	}
	w = cloudBagDo(t, env.router, http.MethodDelete, "/api/community/cloudbag/shares/"+fmt.Sprint(created.Share.ID), "", owner.Token)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("revoke: %s", w.Body.String())
	}
	w = cloudBagDo(t, env.router, http.MethodGet, base+"/shares", "", owner.Token)
	if strings.Contains(w.Body.String(), `"revokedAt":0`) || !strings.Contains(w.Body.String(), `"downloadCount":0`) {
		t.Fatalf("revoked history: %s", w.Body.String())
	}
}
