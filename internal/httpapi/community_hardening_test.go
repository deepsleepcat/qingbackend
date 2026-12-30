package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
)

// ---------------------------------------------------------------------------
// 移植自 fork controller/community_hardening_test.go 的安全回归部分。
// fork 中该文件的邮箱验证码模型用例（单次消费/尝试上限/并发绑定/规范化）
// 由 identity 包的 email_test.go 在新模块继续守护，此处不再重复。
// ---------------------------------------------------------------------------

// 移植 TestCommunitySearchTreatsLikeWildcardsAsLiterals 并补齐反斜杠分支：
// %、_、\ 都必须按字面量参与 LIKE 匹配，不得放大命中范围。
func TestCommunitySearchTreatsLikeWildcardsAsLiterals(t *testing.T) {
	server := newCommunityTestServer(t)
	user := server.createUser(platform.RoleCommonUser, true)
	marker := "literal-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	titles := []string{
		marker + "%percent",
		marker + "_underscore",
		marker + `\backslash`,
	}
	for _, title := range titles {
		server.createPost(user, "discussion", title, "通配符字面量正文")
	}

	for _, keyword := range []string{marker + "%", marker + "_", marker + `\`} {
		w := server.do(http.MethodGet, "/api/community/posts?keyword="+url.QueryEscape(keyword), "", nil)
		var response struct {
			Success bool `json:"success"`
			Data    struct {
				Total int64 `json:"total"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || !response.Success || response.Data.Total != 1 {
			t.Fatalf("字面量关键词 %q 必须只命中 1 条: body=%s err=%v", keyword, w.Body.String(), err)
		}
	}
}

// 移植 TestCommunityModerationKeepsCountersConsistent：重复审核不改计数，
// 每次动作都留痕（事件数 = 动作数）。
func TestCommunityModerationKeepsCountersConsistent(t *testing.T) {
	server := newCommunityTestServer(t)
	owner := server.createUser(platform.RoleCommonUser, true)
	admin := server.createUser(platform.RoleAdminUser, true)
	postId := server.createPost(owner, "discussion", "审核计数帖子", "审核计数正文")
	commentId := server.createComment(owner, postId, "待审核评论")

	upload := server.uploadResource(owner, postId, "moderation.txt", []byte("moderation payload"))
	var resource struct {
		Success bool `json:"success"`
		Data    struct {
			Id int `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(upload.Body.Bytes(), &resource); err != nil || !resource.Success {
		t.Fatalf("上传资源失败: %s", upload.Body.String())
	}

	// 隐藏两次（第二次是重复动作）再恢复：计数只在真实变化时重算。
	for _, action := range []string{"hidden", "hidden", "visible"} {
		if w := server.do(http.MethodPut, "/api/community/moderation/comments/"+strconv.Itoa(commentId),
			`{"status":"`+action+`","reason":"审核动作"}`, admin); !strings.Contains(w.Body.String(), `"success":true`) {
			t.Fatalf("评论审核动作 %s 失败: %s", action, w.Body.String())
		}
		if w := server.do(http.MethodPut, "/api/community/moderation/resources/"+strconv.Itoa(resource.Data.Id),
			`{"status":"`+action+`","reason":"审核动作"}`, admin); !strings.Contains(w.Body.String(), `"success":true`) {
			t.Fatalf("资源审核动作 %s 失败: %s", action, w.Body.String())
		}
	}
	var post store.CommunityPost
	if err := server.db.First(&post, postId).Error; err != nil {
		t.Fatalf("回读帖子失败: %v", err)
	}
	if post.CommentCount != 1 || post.ResourceCount != 1 {
		t.Fatalf("恢复后计数不符: comments=%d resources=%d", post.CommentCount, post.ResourceCount)
	}
	var events int64
	if err := server.db.Model(&store.CommunityModerationEvent{}).
		Where("target_id IN ?", []int{commentId, resource.Data.Id}).
		Count(&events).Error; err != nil || events != 6 {
		t.Fatalf("审核事件=%d err=%v, want 6", events, err)
	}
}

// 移植 TestCommunityModerationQueuesRecoverChildrenOfHiddenPosts：
// 隐藏父帖的子内容不出公开口，但仍在管理员审核队列可见。
func TestCommunityModerationQueuesRecoverChildrenOfHiddenPosts(t *testing.T) {
	server := newCommunityTestServer(t)
	owner := server.createUser(platform.RoleCommonUser, true)
	admin := server.createUser(platform.RoleAdminUser, true)

	// 直接落库一条隐藏父帖（其子内容的队列可见性才是被测对象）。
	post := store.CommunityPost{Board: "discussion", Title: "隐藏父帖队列恢复", Body: "父帖上下文", AuthorUserId: owner.Id, AuthorName: owner.DisplayName, Status: store.CommunityPostStatusHidden}
	if err := server.db.Create(&post).Error; err != nil {
		t.Fatalf("创建隐藏父帖失败: %v", err)
	}
	comment := store.CommunityComment{PostId: post.Id, AuthorUserId: owner.Id, AuthorName: owner.DisplayName, Body: "隐藏父帖评论", Status: store.CommunityCommentStatusVisible}
	resource := store.CommunityResource{PostId: post.Id, AuthorUserId: owner.Id, ObjectKey: "queue-" + strconv.FormatInt(time.Now().UnixNano(), 10) + ".txt", DisplayName: "queue.txt", ContentType: "text/plain", Size: 1, SHA256: strings.Repeat("0", 64), Status: store.CommunityResourceStatusHidden}
	if err := server.db.Create(&comment).Error; err != nil {
		t.Fatalf("创建隐藏父帖评论失败: %v", err)
	}
	if err := server.db.Create(&resource).Error; err != nil {
		t.Fatalf("创建隐藏父帖资源失败: %v", err)
	}

	if w := server.do(http.MethodGet, "/api/community/posts/"+strconv.Itoa(post.Id)+"/comments", "", nil); w.Code != http.StatusNotFound {
		t.Fatalf("隐藏父帖的评论不得公开泄露: status=%d body=%s", w.Code, w.Body.String())
	}
	w := server.do(http.MethodGet, "/api/community/moderation/comments?status=visible", "", admin)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "隐藏父帖评论") || !strings.Contains(w.Body.String(), "隐藏父帖队列恢复") {
		t.Fatalf("可见评论队列漏掉隐藏父帖子内容: status=%d body=%s", w.Code, w.Body.String())
	}
	w = server.do(http.MethodGet, "/api/community/moderation/resources?status=hidden", "", admin)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "queue.txt") || !strings.Contains(w.Body.String(), "隐藏父帖队列恢复") {
		t.Fatalf("隐藏资源队列漏掉隐藏父帖子内容: status=%d body=%s", w.Code, w.Body.String())
	}
	if w := server.do(http.MethodGet, "/api/community/moderation/comments", "", owner); w.Code != http.StatusForbidden {
		t.Fatalf("普通用户的审核队列 status=%d body=%s, want 403", w.Code, w.Body.String())
	}
}

// 移植 TestAcceptedCommunityCommentCleanupOnModerationAndDelete：
// 采纳的评论被隐藏/删除时，元数据的 accepted_comment_id 必须被清理。
func TestAcceptedCommunityCommentCleanupOnModerationAndDelete(t *testing.T) {
	server := newCommunityTestServer(t)
	owner := server.createUser(platform.RoleCommonUser, true)
	admin := server.createUser(platform.RoleAdminUser, true)

	post := store.CommunityPost{Board: "help", Title: "采纳评论清理", Body: "需要恢复计数", AuthorUserId: owner.Id, AuthorName: owner.DisplayName, Status: store.CommunityPostStatusVisible}
	if err := server.db.Create(&post).Error; err != nil {
		t.Fatalf("创建帖子失败: %v", err)
	}
	comment := store.CommunityComment{PostId: post.Id, AuthorUserId: owner.Id, AuthorName: owner.DisplayName, Body: "已采纳评论", Status: store.CommunityCommentStatusVisible}
	if err := server.db.Create(&comment).Error; err != nil {
		t.Fatalf("创建评论失败: %v", err)
	}
	if err := server.db.Model(&store.CommunityPost{}).Where("id = ?", post.Id).
		UpdateColumn("comment_count", 1).Error; err != nil {
		t.Fatalf("初始化评论计数失败: %v", err)
	}
	if err := server.db.Create(&store.CommunityPostMeta{
		PostId: post.Id, ContentType: store.CommunityPostContentTypeQuestion, AcceptedCommentId: &comment.Id,
	}).Error; err != nil {
		t.Fatalf("创建采纳元数据失败: %v", err)
	}

	// 管理员隐藏已采纳评论：采纳指针清空、评论计数归零。
	if w := server.do(http.MethodPut, "/api/community/moderation/comments/"+strconv.Itoa(comment.Id),
		`{"status":"hidden","reason":"隐藏违规评论"}`, admin); !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("隐藏已采纳评论失败: %s", w.Body.String())
	}
	var meta store.CommunityPostMeta
	if err := server.db.Where("post_id = ?", post.Id).First(&meta).Error; err != nil {
		t.Fatalf("读取元数据失败: %v", err)
	}
	if meta.AcceptedCommentId != nil {
		t.Fatalf("隐藏后采纳指针残留: %v", *meta.AcceptedCommentId)
	}
	var postRow store.CommunityPost
	if err := server.db.First(&postRow, post.Id).Error; err != nil || postRow.CommentCount != 0 {
		t.Fatalf("隐藏后评论计数=%d err=%v, want 0", postRow.CommentCount, err)
	}

	// 恢复评论后作者重新采纳（HTTP 采纳口），随后作者删除评论：指针再次清空。
	if w := server.do(http.MethodPut, "/api/community/moderation/comments/"+strconv.Itoa(comment.Id),
		`{"status":"visible","reason":"恢复评论"}`, admin); !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("恢复评论失败: %s", w.Body.String())
	}
	if w := server.do(http.MethodPut, "/api/community/posts/"+strconv.Itoa(post.Id)+"/comments/"+strconv.Itoa(comment.Id)+"/accept", "", owner); !strings.Contains(w.Body.String(), `"accepted":true`) {
		t.Fatalf("重新采纳失败: %s", w.Body.String())
	}
	if w := server.do(http.MethodDelete, "/api/community/comments/"+strconv.Itoa(comment.Id), "", owner); w.Code != http.StatusOK {
		t.Fatalf("删除已采纳评论失败: status=%d body=%s", w.Code, w.Body.String())
	}
	if err := server.db.Where("post_id = ?", post.Id).First(&meta).Error; err != nil {
		t.Fatalf("删除后读取元数据失败: %v", err)
	}
	if meta.AcceptedCommentId != nil {
		t.Fatalf("删除后采纳指针残留: %v", *meta.AcceptedCommentId)
	}
}

// 移植 TestCommunityMinePostsAreIsolatedAndIncludeHidden：
// mine 只返回本人帖子（含隐藏），并拒绝 user_id 覆盖。
func TestCommunityMinePostsAreIsolatedAndIncludeHidden(t *testing.T) {
	server := newCommunityTestServer(t)
	owner := server.createUser(platform.RoleCommonUser, true)
	other := server.createUser(platform.RoleCommonUser, true)
	marker := "mine-" + strconv.FormatInt(time.Now().UnixNano(), 10)

	visible := store.CommunityPost{Board: "discussion", Title: marker + " visible", Body: "owner visible", AuthorUserId: owner.Id, AuthorName: owner.DisplayName, Status: store.CommunityPostStatusVisible}
	hidden := store.CommunityPost{Board: "discussion", Title: marker + " hidden", Body: "owner hidden", AuthorUserId: owner.Id, AuthorName: owner.DisplayName, Status: store.CommunityPostStatusHidden}
	otherPost := store.CommunityPost{Board: "discussion", Title: marker + " other", Body: "other visible", AuthorUserId: other.Id, AuthorName: other.DisplayName, Status: store.CommunityPostStatusVisible}
	if err := server.db.Create(&[]store.CommunityPost{visible, hidden, otherPost}).Error; err != nil {
		t.Fatalf("创建 mine 测试帖子失败: %v", err)
	}

	if w := server.do(http.MethodGet, "/api/community/posts/mine?user_id="+strconv.Itoa(other.Id)+"&page_size=50", "", owner); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "不支持 user_id 参数") {
		t.Fatalf("mine 必须拒绝 user_id 覆盖: status=%d body=%s", w.Code, w.Body.String())
	}
	w := server.do(http.MethodGet, "/api/community/posts/mine?page_size=50", "", owner)
	var result struct {
		Success bool `json:"success"`
		Data    struct {
			Items []struct {
				ID           int    `json:"id"`
				AuthorUserID int    `json:"author_user_id"`
				Status       string `json:"status"`
			} `json:"items"`
			Total int64 `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || !result.Success {
		t.Fatalf("mine 请求失败: status=%d body=%s err=%v", w.Code, w.Body.String(), err)
	}
	if result.Data.Total != 2 || len(result.Data.Items) != 2 {
		t.Fatalf("mine 必须只返回作者本人的两条帖子: total=%d items=%d body=%s", result.Data.Total, len(result.Data.Items), w.Body.String())
	}
	seenVisible, seenHidden := false, false
	for _, item := range result.Data.Items {
		if item.AuthorUserID != owner.Id {
			t.Fatalf("mine 泄露了他人帖子: %+v", item)
		}
		switch item.Status {
		case store.CommunityPostStatusVisible:
			seenVisible = true
		case store.CommunityPostStatusHidden:
			seenHidden = true
		}
	}
	if !seenVisible || !seenHidden {
		t.Fatalf("mine 必须同时包含可见与隐藏帖子: %+v", result.Data.Items)
	}
}

// 移植 TestCommunityMinePostsRequireVerifiedEmail。
func TestCommunityMinePostsRequireVerifiedEmail(t *testing.T) {
	server := newCommunityTestServer(t)
	unverified := server.createUser(platform.RoleCommonUser, false)
	if w := server.do(http.MethodGet, "/api/community/posts/mine", "", unverified); w.Code != http.StatusForbidden {
		t.Fatalf("未验证用户 mine status=%d body=%s, want 403", w.Code, w.Body.String())
	}
}

// 移植 TestHiddenCommunityPostDetailRequiresOwnershipOrVerifiedAdmin：
// 隐藏帖详情只对已验证的作者本人与管理员可见，其余 404。
func TestHiddenCommunityPostDetailRequiresOwnershipOrVerifiedAdmin(t *testing.T) {
	server := newCommunityTestServer(t)
	owner := server.createUser(platform.RoleCommonUser, true)
	visitor := server.createUser(platform.RoleCommonUser, true)
	admin := server.createUser(platform.RoleAdminUser, true)
	post := store.CommunityPost{Board: "discussion", Title: "隐藏详情", Body: "仅作者可见", AuthorUserId: owner.Id, AuthorName: owner.DisplayName, Status: store.CommunityPostStatusHidden}
	if err := server.db.Create(&post).Error; err != nil {
		t.Fatalf("创建隐藏帖失败: %v", err)
	}

	if w := server.do(http.MethodGet, "/api/community/posts/"+strconv.Itoa(post.Id), "", visitor); w.Code != http.StatusNotFound {
		t.Fatalf("访客看隐藏详情 status=%d body=%s, want 404", w.Code, w.Body.String())
	}
	if w := server.do(http.MethodGet, "/api/community/posts/"+strconv.Itoa(post.Id), "", owner); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "仅作者可见") {
		t.Fatalf("作者看隐藏详情失败: status=%d body=%s", w.Code, w.Body.String())
	}
	if w := server.do(http.MethodGet, "/api/community/posts/"+strconv.Itoa(post.Id), "", admin); w.Code != http.StatusOK {
		t.Fatalf("管理员看隐藏详情失败: status=%d body=%s", w.Code, w.Body.String())
	}
}

// 移植 TestCommunityModerationQueueRequiresVerifiedAdminAndReason：
// 未验证的管理员进不了队列；空原因（含纯空白）必须被拒。
func TestCommunityModerationQueueRequiresVerifiedAdminAndReason(t *testing.T) {
	server := newCommunityTestServer(t)
	owner := server.createUser(platform.RoleCommonUser, true)
	admin := server.createUser(platform.RoleAdminUser, true)
	unverifiedAdmin := server.createUser(platform.RoleAdminUser, false)
	postId := server.createPost(owner, "discussion", "审核队列帖子", "审核正文")

	if w := server.do(http.MethodGet, "/api/community/moderation/posts?status=all", "", admin); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "审核队列帖子") {
		t.Fatalf("已验证管理员应能读审核队列: status=%d body=%s", w.Code, w.Body.String())
	}
	w := server.do(http.MethodPut, "/api/community/moderation/posts/"+strconv.Itoa(postId), `{"status":"hidden","reason":"   "}`, admin)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "审核原因不能为空") {
		t.Fatalf("空白原因必须被拒: status=%d body=%s", w.Code, w.Body.String())
	}
	if w := server.do(http.MethodGet, "/api/community/moderation/posts", "", unverifiedAdmin); w.Code != http.StatusForbidden {
		t.Fatalf("未验证管理员读队列 status=%d body=%s, want 403", w.Code, w.Body.String())
	}
}

// 移植 TestCommunityAdminCannotEditOrDeleteAnotherUsersPost：
// 管理员的审核权不含作者内容 CRUD。
func TestCommunityAdminCannotEditOrDeleteAnotherUsersPost(t *testing.T) {
	server := newCommunityTestServer(t)
	owner := server.createUser(platform.RoleCommonUser, true)
	admin := server.createUser(platform.RoleAdminUser, true)
	postId := server.createPost(owner, "discussion", "作者帖子", "作者正文")
	postPath := "/api/community/posts/" + strconv.Itoa(postId)

	w := server.do(http.MethodPut, postPath, `{"board":"discussion","title":"管理员改写","body":"不应成功"}`, admin)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "无权修改") {
		t.Fatalf("管理员不得改他人帖子: status=%d body=%s", w.Code, w.Body.String())
	}
	w = server.do(http.MethodDelete, postPath, "", admin)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "无权删除") {
		t.Fatalf("管理员不得删他人帖子: status=%d body=%s", w.Code, w.Body.String())
	}
	var stored store.CommunityPost
	if err := server.db.First(&stored, postId).Error; err != nil || stored.DeletedAt.Valid || stored.Title != "作者帖子" {
		t.Fatalf("管理员的 CRUD 尝试不得改动作者帖子: err=%v post=%+v", err, stored)
	}
}

// 移植 TestCommunityCurationRequiresVerifiedRoot：role=10 与未验证 root 都被拒，
// 已验证 root 缺原因被拒、给原因成功并落库。
func TestCommunityCurationRequiresVerifiedRoot(t *testing.T) {
	server := newCommunityTestServer(t)
	postOwner := server.createUser(platform.RoleCommonUser, true)
	postId := server.createPost(postOwner, "discussion", "精选权限帖子", "精选权限正文")
	curationPath := "/api/community/moderation/posts/" + strconv.Itoa(postId) + "/curation"

	admin := server.createUser(platform.RoleAdminUser, true)
	if w := server.do(http.MethodPut, curationPath, `{"featured":true,"pinned":true,"reason":"admin attempt"}`, admin); w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("role=10 不得精选: status=%d body=%s", w.Code, w.Body.String())
	}
	unverifiedRoot := server.createUser(platform.RoleRootUser, false)
	if w := server.do(http.MethodPut, curationPath, `{"featured":true,"pinned":true,"reason":"unverified root attempt"}`, unverifiedRoot); w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("未验证 root 不得精选: status=%d body=%s", w.Code, w.Body.String())
	}
	root := server.createUser(platform.RoleRootUser, true)
	if w := server.do(http.MethodPut, curationPath, `{"featured":true}`, root); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "原因不能为空") {
		t.Fatalf("缺精选原因必须被拒: status=%d body=%s", w.Code, w.Body.String())
	}
	if w := server.do(http.MethodPut, curationPath, `{"featured":true,"pinned":true,"reason":"root curation"}`, root); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("已验证 root 精选失败: status=%d body=%s", w.Code, w.Body.String())
	}
	var meta store.CommunityPostMeta
	if err := server.db.Where("post_id = ?", postId).First(&meta).Error; err != nil {
		t.Fatalf("读取精选元数据失败: %v", err)
	}
	if !meta.Featured || !meta.Pinned {
		t.Fatalf("精选未落库: %+v", meta)
	}
}

// 移植 TestCommunityGlobalResourceQuotaSerializesConcurrentUploads：
// fork 通过覆写包级配额上限复现并发竞争；新实现里上限是常量，
// 改为把账本预置到「只剩一个名额」，并发上传必须恰好成功一个。
func TestCommunityGlobalResourceQuotaSerializesConcurrentUploads(t *testing.T) {
	server := newCommunityTestServer(t)
	firstUser := server.createUser(platform.RoleCommonUser, true)
	secondUser := server.createUser(platform.RoleCommonUser, true)
	firstPost := server.createPost(firstUser, "resource", "并发资源帖子一", "第一条资源帖子")
	secondPost := server.createPost(secondUser, "resource", "并发资源帖子二", "第二条资源帖子")

	payload := []byte("safe resource")
	server.seedQuotaBytes(store.CommunityQuotaScopeGlobal, 0, communityGlobalResourceLimit-int64(len(payload)))

	firstUpload := server.uploadResource(firstUser, firstPost, "first.txt", payload)
	secondUpload := server.uploadResource(secondUser, secondPost, "second.txt", payload)

	successes := 0
	for _, response := range []*httptest.ResponseRecorder{firstUpload, secondUpload} {
		var body struct {
			Success bool `json:"success"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatalf("解析配额响应 %q 失败: %v", response.Body.String(), err)
		}
		if body.Success {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("并发上传必须恰好一个满足全站配额: got=%d, %q / %q", successes, firstUpload.Body.String(), secondUpload.Body.String())
	}
}

// 新增边界：敏感词表来自网关 options 的 SensitiveWords 键（逗号分隔），
// 词表为空即放行（其余用例即空表路径）。
func TestCommunitySensitiveWordFilterReadsGatewayOptions(t *testing.T) {
	server := newCommunityTestServer(t)
	user := server.createUser(platform.RoleCommonUser, true)
	postId := server.createPost(user, "discussion", "敏感词基线帖", "正常正文")

	server.setGatewayOption("SensitiveWords", "违禁词, 另一个词 ")

	// 命中词表的帖子被拒。
	w := server.do(http.MethodPost, "/api/community/posts", `{"board":"discussion","title":"含违禁词的标题","body":"正文"}`, user)
	if strings.Contains(w.Body.String(), `"success":true`) || !strings.Contains(w.Body.String(), "不允许发布的词语") {
		t.Fatalf("命中敏感词的帖子必须被拒: status=%d body=%s", w.Code, w.Body.String())
	}
	// 命中词表的评论被拒。
	w = server.do(http.MethodPost, "/api/community/posts/"+strconv.Itoa(postId)+"/comments", `{"body":"这里也有违禁词"}`, user)
	if strings.Contains(w.Body.String(), `"success":true`) || !strings.Contains(w.Body.String(), "不允许发布的词语") {
		t.Fatalf("命中敏感词的评论必须被拒: status=%d body=%s", w.Code, w.Body.String())
	}
	// 未命中词表的发帖照常放行。
	if w := server.do(http.MethodPost, "/api/community/posts", `{"board":"discussion","title":"干净标题","body":"干净正文"}`, user); !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("未命中敏感词的发帖不应被拒: %s", w.Body.String())
	}
}

// 并发冒烟：同一用户并发上传受用户级配额约束（SQLite 串行写保证恰好不超过）。
// 与全站配额并发用例互补，覆盖 lockResource 的用户维度。
func TestCommunityUserResourceQuotaSerializesConcurrentUploads(t *testing.T) {
	server := newCommunityTestServer(t)
	user := server.createUser(platform.RoleCommonUser, true)
	postId := server.createPost(user, "resource", "用户配额并发帖", "用户配额并发正文")

	payload := []byte("user quota payload")
	// 用户上限是常量（500MB）：把账本预置到只剩一个文件的名额。
	server.seedQuotaBytes(store.CommunityQuotaScopeUser, user.Id, communityUserResourceLimit-int64(len(payload)))

	const attempts = 4
	responses := make([]*httptest.ResponseRecorder, attempts)
	var wg sync.WaitGroup
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			responses[index] = server.uploadResource(user, postId, "concurrent-"+strconv.Itoa(index)+".txt", payload)
		}(i)
	}
	wg.Wait()

	successes := 0
	for _, response := range responses {
		var body struct {
			Success bool `json:"success"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatalf("解析用户配额响应失败: %q: %v", response.Body.String(), err)
		}
		if body.Success {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("并发上传必须恰好一个满足用户配额: got=%d", successes)
	}
	if got := server.quotaBytes(store.CommunityQuotaScopeUser, user.Id, "used_bytes"); got != communityUserResourceLimit {
		t.Fatalf("用户实占必须等于账本预置加一个文件: got=%d want=%d", got, int64(communityUserResourceLimit))
	}
}
