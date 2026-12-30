package httpapi

import (
	"encoding/json"
	"fmt"
	"ohmytx/community/internal/store"
	"testing"
	"time"
)

func TestCommunityRankingWindowExcludesFutureAndOrdinaryZip(t *testing.T) {
	env := newLegacyTestEnv(t)
	owner := cloudBagVerifiedUser(t, env)
	posts := []store.CommunityPost{
		{AuthorUserId: owner.ID, Board: "discussion", Title: "window real", Body: "isolated", Status: store.CommunityPostStatusVisible},
		{AuthorUserId: owner.ID, Board: "discussion", Title: "future only", Body: "isolated", Status: store.CommunityPostStatusVisible},
	}
	for i := range posts {
		if err := env.db.Create(&posts[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().Unix()
	for i, post := range posts {
		timestamp := now - 60
		if i == 1 {
			timestamp = now + 3600
		}
		like := store.CommunityPostLike{PostId: post.Id, UserId: owner.ID, CreatedAt: timestamp, UpdatedAt: timestamp}
		if err := env.db.Create(&like).Error; err != nil {
			t.Fatal(err)
		}
	}
	w := cloudBagDo(t, env.router, "GET", "/api/community/rankings?type=posts&range=7d", "", "")
	var response struct {
		Success bool `json:"success"`
		Data    struct {
			Total int `json:"total"`
			Items []struct {
				ID int `json:"id"`
			} `json:"items"`
			Metric   string `json:"metric"`
			Coverage string `json:"coverage"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if !response.Success || response.Data.Total != 1 || len(response.Data.Items) != 1 || response.Data.Items[0].ID != posts[0].Id || response.Data.Metric != "likes" {
		t.Fatal(w.Body.String())
	}
	resource := store.CommunityResource{PostId: posts[1].Id, DisplayName: "ordinary.zip", Status: store.CommunityResourceStatusVisible}
	if err := env.db.Create(&resource).Error; err != nil {
		t.Fatal(err)
	}
	w = cloudBagDo(t, env.router, "GET", "/api/community/rankings?type=mods&range=all", "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Data.Total != 0 || len(response.Data.Items) != 0 {
		t.Fatal("zip classified as mod", w.Body.String())
	}
	w = cloudBagDo(t, env.router, "GET", fmt.Sprintf("/api/community/posts?mods_only=true&keyword=%s", "future"), "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Data.Total != 0 {
		t.Fatal("zip included by mod filter", w.Body.String())
	}
}
