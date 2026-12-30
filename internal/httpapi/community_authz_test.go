package httpapi

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
)

// ---------------------------------------------------------------------------
// 移植自 fork controller/community_auth_test.go，并补齐角色边界与 IDOR 用例。
// fork 里的「产品令牌（tokens 表 scope=community）」在新协议下由
// community_sessions 的 sk- 会话令牌承担，验签路径见 CommunityAuth。
// ---------------------------------------------------------------------------

// 移植 TestCommunityBearerTokenCanPassVerifiedAdminGate +
// TestCommunityBearerTokenAndCurrentAccountStatus：
// sk- 会话令牌能过 CommunityAuth/VerifiedCommunityUser 门禁；
// 账号被网关封禁后立即失效（403）。
func TestCommunitySessionTokenPassesGatesAndFollowsAccountStatus(t *testing.T) {
	server := newCommunityTestServer(t)
	user := server.createUser(platform.RoleCommonUser, true)

	body := `{"board":"discussion","title":"会话令牌帖子","body":"来自会话令牌"}`
	w := server.do(http.MethodPost, "/api/community/posts", body, user)
	if !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("已验证用户持会话令牌应可发布: status=%d body=%s", w.Code, w.Body.String())
	}

	// 网关侧封禁后，同一枚令牌必须立即被拒。
	server.disableUser(user)
	w = server.do(http.MethodPost, "/api/community/posts", body, user)
	if w.Code != http.StatusForbidden {
		t.Fatalf("封禁用户 status=%d, want 403; body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "封禁或不存在") {
		t.Fatalf("封禁文案契约不符: %s", w.Body.String())
	}
}

// 新增边界 1：匿名读放行、匿名写 401。
func TestCommunityAnonymousReadIsAllowedAndWriteIsUnauthorized(t *testing.T) {
	server := newCommunityTestServer(t)
	for _, path := range []string{"/api/community/boards", "/api/community/tags", "/api/community/rankings", "/api/community/posts"} {
		if w := server.do(http.MethodGet, path, "", nil); w.Code != http.StatusOK {
			t.Fatalf("匿名公开读 %s status=%d body=%s", path, w.Code, w.Body.String())
		}
	}
	for _, item := range []struct {
		method, path, body string
	}{
		{http.MethodPost, "/api/community/posts", `{"board":"help","title":"匿名","body":"匿名"}`},
		{http.MethodPost, "/api/community/posts/1/like", ""},
		{http.MethodDelete, "/api/community/posts/1/like", ""},
		{http.MethodPost, "/api/community/authors/1/follow", ""},
		{http.MethodPost, "/api/community/posts/1/comments", `{"body":"匿名评论"}`},
		{http.MethodDelete, "/api/community/resources/1", ""},
	} {
		w := server.do(item.method, item.path, item.body, nil)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("匿名写 %s %s status=%d, want 401 body=%s", item.method, item.path, w.Code, w.Body.String())
		}
	}
	if w := server.do(http.MethodGet, "/api/community/posts/mine", "", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("匿名 mine status=%d, want 401", w.Code)
	}
}

// 新增边界 1：社区管理员 role=10 与普通用户 role=1 的审核权限差；
// 精选/置顶仅 role=100 可用（role=10 一律 403）。
func TestCommunityModerationRoleBoundaries(t *testing.T) {
	server := newCommunityTestServer(t)
	owner := server.createUser(platform.RoleCommonUser, true)
	commonUser := server.createUser(platform.RoleCommonUser, true)
	admin := server.createUser(platform.RoleAdminUser, true)
	root := server.createUser(platform.RoleRootUser, true)
	postId := server.createPost(owner, "discussion", "审核边界帖", "审核边界正文")
	commentId := server.createComment(owner, postId, "待审核评论")

	// role=1：审核队列与审核动作一律 403。
	if w := server.do(http.MethodGet, "/api/community/moderation/posts", "", commonUser); w.Code != http.StatusForbidden {
		t.Fatalf("普通用户审核队列 status=%d, want 403 body=%s", w.Code, w.Body.String())
	}
	w := server.do(http.MethodPut, "/api/community/moderation/posts/"+strconv.Itoa(postId), `{"status":"hidden","reason":"普通用户不应成功"}`, commonUser)
	if w.Code != http.StatusForbidden {
		t.Fatalf("普通用户审核动作 status=%d, want 403 body=%s", w.Code, w.Body.String())
	}

	// role=10：可隐藏/恢复帖子与评论，但精选/置顶 403。
	w = server.do(http.MethodPut, "/api/community/moderation/posts/"+strconv.Itoa(postId), `{"status":"hidden","reason":"管理员隐藏"}`, admin)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("管理员隐藏帖子失败: status=%d body=%s", w.Code, w.Body.String())
	}
	w = server.do(http.MethodPut, "/api/community/moderation/comments/"+strconv.Itoa(commentId), `{"status":"hidden","reason":"管理员隐藏评论"}`, admin)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("管理员隐藏评论失败: status=%d body=%s", w.Code, w.Body.String())
	}
	w = server.do(http.MethodPut, "/api/community/moderation/posts/"+strconv.Itoa(postId), `{"status":"visible","reason":"管理员恢复"}`, admin)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("管理员恢复帖子失败: status=%d body=%s", w.Code, w.Body.String())
	}
	w = server.do(http.MethodPut, "/api/community/moderation/posts/"+strconv.Itoa(postId)+"/curation", `{"featured":true,"reason":"管理员不应成功"}`, admin)
	if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("role=10 精选必须 403: status=%d body=%s", w.Code, w.Body.String())
	}

	// role=100：精选/置顶可用。
	w = server.do(http.MethodPut, "/api/community/moderation/posts/"+strconv.Itoa(postId)+"/curation", `{"featured":true,"pinned":true,"reason":"官方精选"}`, root)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("role=100 精选失败: status=%d body=%s", w.Code, w.Body.String())
	}
	var meta struct {
		Featured bool `json:"featured"`
		Pinned   bool `json:"pinned"`
	}
	if err := server.db.Table("community_post_metas").Where("post_id = ?", postId).
		Scan(&meta).Error; err != nil || !meta.Featured || !meta.Pinned {
		t.Fatalf("精选未落库: %+v err=%v", meta, err)
	}
}

// 新增边界 2（IDOR）：A 不能改/删/采 B 的帖子与评论，不能删 B 的资源，
// 只能向自己的帖子传资源。
func TestCommunityIDOROwnerBoundaries(t *testing.T) {
	server := newCommunityTestServer(t)
	owner := server.createUser(platform.RoleCommonUser, true)
	attacker := server.createUser(platform.RoleCommonUser, true)
	postId := server.createPost(owner, "discussion", "作者帖子", "作者正文")
	commentId := server.createComment(owner, postId, "作者的评论")

	upload := server.uploadResource(owner, postId, "owner.txt", []byte("owner payload"))
	var resource struct {
		Success bool `json:"success"`
		Data    struct {
			Id int `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(upload.Body.Bytes(), &resource); err != nil || !resource.Success {
		t.Fatalf("作者上传资源失败: %s", upload.Body.String())
	}
	resourceId := resource.Data.Id

	// 改/删他人帖子 → 404。
	w := server.do(http.MethodPut, "/api/community/posts/"+strconv.Itoa(postId), `{"board":"discussion","title":"越权改","body":"越权"}`, attacker)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "无权修改") {
		t.Fatalf("越权改帖 status=%d body=%s", w.Code, w.Body.String())
	}
	w = server.do(http.MethodDelete, "/api/community/posts/"+strconv.Itoa(postId), "", attacker)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "无权删除") {
		t.Fatalf("越权删帖 status=%d body=%s", w.Code, w.Body.String())
	}

	// 改/删他人评论 → 404。
	w = server.do(http.MethodPut, "/api/community/comments/"+strconv.Itoa(commentId), `{"body":"越权改评论"}`, attacker)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "无权修改") {
		t.Fatalf("越权改评论 status=%d body=%s", w.Code, w.Body.String())
	}
	w = server.do(http.MethodDelete, "/api/community/comments/"+strconv.Itoa(commentId), "", attacker)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "无权删除") {
		t.Fatalf("越权删评论 status=%d body=%s", w.Code, w.Body.String())
	}

	// 删他人资源 → 404，且资源仍可下载。
	w = server.do(http.MethodDelete, "/api/community/resources/"+strconv.Itoa(resourceId), "", attacker)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "无权删除") {
		t.Fatalf("越权删资源 status=%d body=%s", w.Code, w.Body.String())
	}
	if w = server.do(http.MethodGet, "/api/community/resources/"+strconv.Itoa(resourceId)+"/download", "", nil); w.Code != http.StatusOK {
		t.Fatalf("越权删除不得破坏资源: status=%d", w.Code)
	}

	// 只能向自己的帖子传资源 → 404。
	w = server.uploadResource(attacker, postId, "steal.txt", []byte("should not land"))
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "只能向自己的可见帖子") {
		t.Fatalf("向他人帖子传资源 status=%d body=%s", w.Code, w.Body.String())
	}

	// 采纳他人提问下的答案：非作者非管理员 → 404。
	w = server.do(http.MethodPut, "/api/community/posts/"+strconv.Itoa(postId)+"/comments/"+strconv.Itoa(commentId)+"/accept", "", attacker)
	if w.Code != http.StatusNotFound {
		t.Fatalf("非作者采纳 status=%d, want 404 body=%s", w.Code, w.Body.String())
	}

	// 数据面复核：帖子、评论、资源都未被越权动作改动。
	var post store.CommunityPost
	if err := server.db.First(&post, postId).Error; err != nil || post.Title != "作者帖子" {
		t.Fatalf("帖子被越权改动: %+v err=%v", post, err)
	}
	var comment store.CommunityComment
	if err := server.db.First(&comment, commentId).Error; err != nil || comment.Body != "作者的评论" {
		t.Fatalf("评论被越权改动: %+v err=%v", comment, err)
	}
}
