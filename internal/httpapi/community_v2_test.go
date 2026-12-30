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
// 移植自 fork controller/community_v2_test.go：四类账号联调矩阵、
// V2 帖子元数据与互动、非法元数据拒绝。
// ---------------------------------------------------------------------------

// 移植 TestCommunityFourAccountLocalIntegrationMatrix：
// 未验证只读；已验证走完整内容流；管理员可审核不可精选；官方可精选置顶且必须给原因。
func TestCommunityFourAccountLocalIntegrationMatrix(t *testing.T) {
	server := newCommunityTestServer(t)
	unverified := server.createUser(platform.RoleCommonUser, false)
	verified := server.createUser(platform.RoleCommonUser, true)
	admin := server.createUser(platform.RoleAdminUser, true)
	root := server.createUser(platform.RoleRootUser, true)

	// 匿名可读公开列表；未验证账号的写路径全部拒绝。
	if w := server.do(http.MethodGet, "/api/community/posts", "", nil); w.Code != http.StatusOK {
		t.Fatalf("匿名公开读 status=%d", w.Code)
	}
	for _, path := range []string{"/api/community/posts", "/api/community/posts/1/comments", "/api/community/posts/1/like", "/api/community/authors/1/follow"} {
		w := server.do(http.MethodPost, path, `{"body":"blocked"}`, unverified)
		if w.Code != http.StatusForbidden && w.Code != http.StatusNotFound {
			t.Fatalf("未验证写 path=%s status=%d body=%s", path, w.Code, w.Body.String())
		}
	}

	// 已验证用户走完整内容流：发帖、回答、采纳、点赞、关注、资源。
	created := server.do(http.MethodPost, "/api/community/posts",
		`{"board":"help","title":"四类账号联调问答","body":"联调正文","content_type":"question","tags":["联调"]}`, verified)
	var post struct {
		Data struct {
			ID int `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &post); err != nil || post.Data.ID < 1 {
		t.Fatalf("已验证发帖失败: %s", created.Body.String())
	}
	postId := post.Data.ID
	commentId := server.createComment(verified, postId, "联调答案")

	if w := server.do(http.MethodPut, "/api/community/posts/"+strconv.Itoa(postId)+"/comments/"+strconv.Itoa(commentId)+"/accept", "", verified); !strings.Contains(w.Body.String(), `"accepted":true`) {
		t.Fatalf("作者采纳失败: %s", w.Body.String())
	}
	if w := server.do(http.MethodPost, "/api/community/posts/"+strconv.Itoa(postId)+"/like", "", verified); !strings.Contains(w.Body.String(), `"liked":true`) {
		t.Fatalf("已验证点赞失败: %s", w.Body.String())
	}
	if w := server.do(http.MethodPost, "/api/community/authors/"+strconv.Itoa(root.Id)+"/follow", "", verified); !strings.Contains(w.Body.String(), `"following":true`) {
		t.Fatalf("已验证关注失败: %s", w.Body.String())
	}
	resourceResponse := server.uploadResource(verified, postId, "integration.txt", []byte("four-account-resource"))
	var resource struct {
		Data struct {
			ID int `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(resourceResponse.Body.Bytes(), &resource); err != nil || resource.Data.ID < 1 {
		t.Fatalf("已验证上传资源失败: %s", resourceResponse.Body.String())
	}
	resourceId := resource.Data.ID

	// 管理员可隐藏/恢复帖子、评论、资源，但不能精选。
	if w := server.do(http.MethodPut, "/api/community/moderation/posts/"+strconv.Itoa(postId), `{"status":"hidden","reason":"本地联调审核"}`, admin); !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("管理员隐藏帖子失败: %s", w.Body.String())
	}
	if w := server.do(http.MethodPut, "/api/community/moderation/posts/"+strconv.Itoa(postId), `{"status":"visible","reason":"本地联调恢复"}`, admin); !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("管理员恢复帖子失败: %s", w.Body.String())
	}
	if w := server.do(http.MethodPut, "/api/community/moderation/comments/"+strconv.Itoa(commentId), `{"status":"hidden","reason":"本地联调评论审核"}`, admin); !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("管理员隐藏评论失败: %s", w.Body.String())
	}
	if w := server.do(http.MethodPut, "/api/community/moderation/resources/"+strconv.Itoa(resourceId), `{"status":"hidden","reason":"本地联调资源审核"}`, admin); !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("管理员隐藏资源失败: %s", w.Body.String())
	}
	if w := server.do(http.MethodPut, "/api/community/moderation/posts/"+strconv.Itoa(postId)+"/curation", `{"featured":true,"reason":"不应允许"}`, admin); w.Code != http.StatusForbidden {
		t.Fatalf("管理员精选 status=%d body=%s", w.Code, w.Body.String())
	}

	// 官方可以精选/置顶（必须给原因），缺原因被拒。
	if w := server.do(http.MethodPut, "/api/community/moderation/posts/"+strconv.Itoa(postId)+"/curation", `{"featured":true,"reason":"本地联调精选"}`, root); !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("官方精选失败: %s", w.Body.String())
	}
	if w := server.do(http.MethodPut, "/api/community/moderation/posts/"+strconv.Itoa(postId)+"/curation", `{"pinned":true,"reason":"本地联调置顶"}`, root); !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("官方置顶失败: %s", w.Body.String())
	}
	if w := server.do(http.MethodPut, "/api/community/moderation/posts/"+strconv.Itoa(postId)+"/curation", `{"featured":false}`, root); !strings.Contains(w.Body.String(), "原因") {
		t.Fatalf("缺少精选原因必须被拒: %s", w.Body.String())
	}

	// 负向角色校验：管理员虽可采纳，但不能改他人帖子。
	if w := server.do(http.MethodPut, "/api/community/posts/"+strconv.Itoa(postId), `{"title":"越权修改","body":"越权"}`, admin); w.Code != http.StatusNotFound {
		t.Fatalf("管理员改他人帖子 status=%d body=%s", w.Code, w.Body.String())
	}
}

// 移植 TestCommunityV2PostMetadataAndInteractions：类型/标签去重、
// 点赞幂等、采纳、关注、viewer 状态、following 信息流与计数器落库。
func TestCommunityV2PostMetadataAndInteractions(t *testing.T) {
	server := newCommunityTestServer(t)
	owner := server.createUser(platform.RoleCommonUser, true)
	visitor := server.createUser(platform.RoleCommonUser, true)

	response := server.do(http.MethodPost, "/api/community/posts",
		`{"board":"help","title":"V2 问答","body":"请帮助","content_type":"question","tags":["地图","教程","地图"]}`, owner)
	var created struct {
		Success bool `json:"success"`
		Data    struct {
			ID          int      `json:"id"`
			ContentType string   `json:"content_type"`
			Tags        []string `json:"tags"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil || !created.Success {
		t.Fatalf("创建 V2 帖子失败: %s", response.Body.String())
	}
	if created.Data.ContentType != "question" || len(created.Data.Tags) != 2 {
		t.Fatalf("V2 元数据不符: %+v", created.Data)
	}
	postId := created.Data.ID

	// 重复点赞幂等（changed=false），取消点赞回到未赞。
	if w := server.do(http.MethodPost, "/api/community/posts/"+strconv.Itoa(postId)+"/like", "", visitor); !strings.Contains(w.Body.String(), `"liked":true`) {
		t.Fatalf("点赞失败: %s", w.Body.String())
	}
	if w := server.do(http.MethodPost, "/api/community/posts/"+strconv.Itoa(postId)+"/like", "", visitor); !strings.Contains(w.Body.String(), `"changed":false`) {
		t.Fatalf("重复点赞必须幂等: %s", w.Body.String())
	}
	if w := server.do(http.MethodDelete, "/api/community/posts/"+strconv.Itoa(postId)+"/like", "", visitor); !strings.Contains(w.Body.String(), `"liked":false`) {
		t.Fatalf("取消点赞失败: %s", w.Body.String())
	}

	commentId := server.createComment(visitor, postId, "可采纳的答案")
	if w := server.do(http.MethodPut, "/api/community/posts/"+strconv.Itoa(postId)+"/comments/"+strconv.Itoa(commentId)+"/accept", "", owner); !strings.Contains(w.Body.String(), `"accepted":true`) {
		t.Fatalf("采纳答案失败: %s", w.Body.String())
	}

	if w := server.do(http.MethodPost, "/api/community/authors/"+strconv.Itoa(owner.Id)+"/follow", "", visitor); !strings.Contains(w.Body.String(), `"following":true`) {
		t.Fatalf("关注失败: %s", w.Body.String())
	}
	if w := server.do(http.MethodPost, "/api/community/posts/"+strconv.Itoa(postId)+"/like", "", visitor); !strings.Contains(w.Body.String(), `"liked":true`) {
		t.Fatalf("再次点赞失败: %s", w.Body.String())
	}

	// 登录 viewer 的详情带 liked/following 状态；匿名详情不带。
	w := server.do(http.MethodGet, "/api/community/posts/"+strconv.Itoa(postId), "", visitor)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"liked":true`) || !strings.Contains(w.Body.String(), `"following":true`) {
		t.Fatalf("登录详情缺 viewer 状态: status=%d body=%s", w.Code, w.Body.String())
	}
	w = server.do(http.MethodGet, "/api/community/posts/"+strconv.Itoa(postId), "", nil)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"liked":true`) || strings.Contains(w.Body.String(), `"following":true`) {
		t.Fatalf("匿名详情不得泄露 viewer 状态: status=%d body=%s", w.Code, w.Body.String())
	}
	if w := server.do(http.MethodGet, "/api/community/posts/following", "", visitor); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "V2 问答") {
		t.Fatalf("关注信息流失败: status=%d body=%s", w.Code, w.Body.String())
	}
	if w := server.do(http.MethodGet, "/api/community/posts/"+strconv.Itoa(postId), "", owner); w.Code != http.StatusOK {
		t.Fatalf("作者详情失败: status=%d body=%s", w.Code, w.Body.String())
	}

	// 落库复核：like_count=1、view_count=3（visitor/匿名/作者 三次详情）、采纳评论已记录。
	var meta store.CommunityPostMeta
	if err := server.db.Where("post_id = ?", postId).First(&meta).Error; err != nil {
		t.Fatalf("读取帖子元数据失败: %v", err)
	}
	if meta.LikeCount != 1 || meta.ViewCount != 3 || meta.AcceptedCommentId == nil || *meta.AcceptedCommentId != commentId {
		t.Fatalf("元数据计数或采纳不符: %+v", meta)
	}
}

// 移植 TestCommunityV2RejectsInvalidMetadata：未知类型与超量标签被拒。
func TestCommunityV2RejectsInvalidMetadata(t *testing.T) {
	server := newCommunityTestServer(t)
	user := server.createUser(platform.RoleCommonUser, true)

	w := server.do(http.MethodPost, "/api/community/posts", `{"board":"discussion","title":"bad","body":"bad","content_type":"unknown"}`, user)
	if strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("未知内容类型必须被拒: %s", w.Body.String())
	}
	w = server.do(http.MethodPost, "/api/community/posts", `{"board":"discussion","title":"bad","body":"bad","tags":["a","b","c","d","e","f","g","h","i"]}`, user)
	if strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("超过 8 个标签必须被拒: %s", w.Body.String())
	}
}
