package httpapi

import (
	"fmt"
	"ohmytx/community/internal/store"
	"strings"
	"testing"
)

func TestCommunityProfilePublicRouterIsolation(t *testing.T) {
	env := newLegacyTestEnv(t)
	owner := cloudBagVerifiedUser(t, env)
	other := cloudBagVerifiedUser(t, env)
	var before string
	if err := env.db.Table("users").Select("display_name").Where("id = ?", owner.ID).Scan(&before).Error; err != nil {
		t.Fatal(err)
	}
	endpoint := "/api/community/account/profile"
	if w := cloudBagDo(t, env.router, "GET", endpoint, "", ""); w.Code != 401 {
		t.Fatalf("anonymous profile: %d", w.Code)
	}
	w := cloudBagDo(t, env.router, "PUT", endpoint, `{"nickname":"隔离验收昵称"}`, owner.Token)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"source":"community_profile"`) {
		t.Fatal(w.Code, w.Body.String())
	}
	w = cloudBagDo(t, env.router, "GET", endpoint, "", owner.Token)
	if !strings.Contains(w.Body.String(), "隔离验收昵称") {
		t.Fatal(w.Body.String())
	}
	w = cloudBagDo(t, env.router, "GET", endpoint, "", other.Token)
	if strings.Contains(w.Body.String(), "隔离验收昵称") {
		t.Fatal("cross-account nickname")
	}
	for _, body := range []string{`{"nickname":"x","role":100}`, `{"nickname":"x"} {}`, `{"nickname":"\u0000"}`} {
		if w := cloudBagDo(t, env.router, "PUT", endpoint, body, owner.Token); w.Code != 400 {
			t.Fatal("invalid nickname accepted", w.Code, w.Body.String())
		}
	}
	var after string
	if err := env.db.Table("users").Select("display_name").Where("id = ?", owner.ID).Scan(&after).Error; err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatal("gateway profile was modified")
	}
	post := store.CommunityPost{AuthorUserId: owner.ID, AuthorName: "original snapshot", Board: "discussion", Title: "profile source", Body: "isolated", Status: store.CommunityPostStatusVisible}
	if err := env.db.Create(&post).Error; err != nil {
		t.Fatal(err)
	}
	w = cloudBagDo(t, env.router, "GET", fmt.Sprintf("/api/community/posts/%d", post.Id), "", owner.Token)
	if !strings.Contains(w.Body.String(), "隔离验收昵称") {
		t.Fatal("nickname not projected", w.Body.String())
	}
	var saved store.CommunityPost
	if err := env.db.First(&saved, post.Id).Error; err != nil {
		t.Fatal(err)
	}
	if saved.AuthorName != "original snapshot" {
		t.Fatal("historical author snapshot rewritten")
	}
	w = cloudBagDo(t, env.router, "PUT", "/api/community/account/growth", `{"public":true}`, owner.Token)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"public":true`) || !strings.Contains(w.Body.String(), `"total":null`) {
		t.Fatal(w.Code, w.Body.String())
	}
}
