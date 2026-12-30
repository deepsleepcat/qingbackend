package httpapi

import (
	"fmt"
	"strings"
	"testing"

	"ohmytx/community/internal/store"
)

func TestCommunityRenovationRegistrationAndPrivacy(t *testing.T) {
	env := newLegacyTestEnv(t)
	if err := env.db.AutoMigrate(store.RenovationCommunityModels()...); err != nil {
		t.Fatal(err)
	}
	owner := cloudBagVerifiedUser(t, env)
	post := store.CommunityPost{AuthorUserId: owner.ID, AuthorName: owner.Username, Board: "discussion", Title: "favorite regression", Body: "real isolated post", Status: store.CommunityPostStatusVisible}
	if err := env.db.Create(&post).Error; err != nil {
		t.Fatal(err)
	}
	endpoint := fmt.Sprintf("/api/community/posts/%d/favorite", post.Id)
	for _, method := range []string{"POST", "POST", "DELETE", "DELETE", "POST"} {
		w := cloudBagDo(t, env.router, method, endpoint, "", owner.Token)
		if !strings.Contains(w.Body.String(), `"success":true`) {
			t.Fatal(w.Body.String())
		}
	}
	var favorites, likes, follows int64
	env.db.Model(&store.CommunityPostFavorite{}).Count(&favorites)
	env.db.Model(&store.CommunityPostLike{}).Count(&likes)
	env.db.Model(&store.CommunityUserFollow{}).Count(&follows)
	if favorites != 1 || likes != 0 || follows != 0 {
		t.Fatalf("independence: favorites=%d likes=%d follows=%d", favorites, likes, follows)
	}
	public := fmt.Sprintf("/api/community/authors/%d/growth", owner.ID)
	w := cloudBagDo(t, env.router, "GET", public, "", "")
	if w.Code != 404 {
		t.Fatalf("private growth leaked: %d %s", w.Code, w.Body.String())
	}
	w = cloudBagDo(t, env.router, "PUT", "/api/community/profile/growth", `{"growth_public":true}`, owner.Token)
	if !strings.Contains(w.Body.String(), `"success":true`) || !strings.Contains(w.Body.String(), `"points":null`) {
		t.Fatal(w.Body.String())
	}
	w = cloudBagDo(t, env.router, "GET", public, "", "")
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatal(w.Body.String())
	}
	w = cloudBagDo(t, env.router, "PUT", "/api/community/profile/growth", `{"growth_public":false,"points":999}`, owner.Token)
	if !strings.Contains(w.Body.String(), `"success":false`) {
		t.Fatal("editable growth points", w.Body.String())
	}
}
