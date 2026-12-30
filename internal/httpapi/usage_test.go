package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"ohmytx/community/internal/store"
)

// 用量上报（/api/usage）契约回归。移植自 new-api/controller/biz_usage_test.go。

// registerAndGetToken 注册随机用户并返回令牌与用户 id（用户名测试内生成，保证 -count=N 幂等）
func registerAndGetToken(t *testing.T, env *testEnv) (string, int) {
	t.Helper()
	pwd := newTestPwd()
	reg := env.loginNewAccount(t, newTestUser(), pwd)
	return reg.Data.Token, reg.Data.User.Id
}

func countBizUsage(t *testing.T, db *gorm.DB, userId int) int64 {
	t.Helper()
	var count int64
	if err := db.Model(&store.BizUsageRecord{}).Where("user_id = ?", userId).Count(&count).Error; err != nil {
		t.Fatalf("统计用量记录失败: %v", err)
	}
	return count
}

func TestReportUsageSingle(t *testing.T) {
	env := newLegacyTestEnv(t)
	token, userId := registerAndGetToken(t, env)

	at := time.Now().UnixMilli()
	body := fmt.Sprintf(`{"at":%d,"provider":"deepseek","model":"deepseek-v4-flash","inputTokens":100,"outputTokens":50}`, at)
	w := doJSON(t, env.router, "POST", "/api/usage", body, token)
	var resp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("usage parse: %v", err)
	}
	if !resp.Success {
		t.Fatalf("usage report failed: %s", resp.Message)
	}
	if countBizUsage(t, env.db, userId) != 1 {
		t.Fatalf("usage count = %d, want 1", countBizUsage(t, env.db, userId))
	}
	var rec store.BizUsageRecord
	env.db.Where("user_id = ?", userId).First(&rec)
	if rec.Provider != "deepseek" || rec.Model != "deepseek-v4-flash" {
		t.Fatalf("record content wrong: %+v", rec)
	}
	if rec.InputTokens != 100 || rec.OutputTokens != 50 {
		t.Fatalf("record tokens wrong: %+v", rec)
	}
	if rec.At != at {
		t.Fatalf("record at = %d, want %d", rec.At, at)
	}
	if rec.UserId != userId {
		t.Fatalf("record user_id = %d, want %d", rec.UserId, userId)
	}

	// 伪造 user_id 载荷：归属一律以令牌为准，客户端上报的 user_id 被覆盖
	spoofed := fmt.Sprintf(`{"user_id":99999,"at":%d,"provider":"deepseek","model":"m","inputTokens":1,"outputTokens":1}`, at)
	w = doJSON(t, env.router, "POST", "/api/usage", spoofed, token)
	var spoofResp struct {
		Success bool `json:"success"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &spoofResp)
	if !spoofResp.Success {
		t.Fatalf("usage with spoofed user_id should still succeed, body = %s", w.Body.String())
	}
	var spoofRec store.BizUsageRecord
	env.db.Where("user_id = ? AND provider = ?", userId, "deepseek").Order("id desc").First(&spoofRec)
	if spoofRec.UserId != userId {
		t.Fatalf("spoofed user_id should be overridden, got user_id = %d", spoofRec.UserId)
	}
}

func TestReportUsageBatchAndSanitize(t *testing.T) {
	env := newLegacyTestEnv(t)
	token, userId := registerAndGetToken(t, env)

	now := time.Now().UnixMilli()
	body := fmt.Sprintf(`[{"at":%d,"provider":"kimi","model":"kimi-k2","inputTokens":10,"outputTokens":20},`+
		`{"at":%d,"provider":"qwen","model":"qwen3","inputTokens":-5,"outputTokens":0},`+
		`{"provider":"glm","model":"glm-4","inputTokens":1,"outputTokens":1}]`, now-1000, now)
	w := doJSON(t, env.router, "POST", "/api/usage", body, token)
	var resp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("usage parse: %v", err)
	}
	if !resp.Success {
		t.Fatalf("batch usage failed: %s", resp.Message)
	}
	if countBizUsage(t, env.db, userId) != 3 {
		t.Fatalf("usage count = %d, want 3", countBizUsage(t, env.db, userId))
	}

	// 负值 token 归一为 0、at=0 自动补当前时间
	var negRec store.BizUsageRecord
	env.db.Where("user_id = ? AND provider = ?", userId, "qwen").First(&negRec)
	if negRec.InputTokens != 0 {
		t.Fatalf("negative input_tokens should be 0, got %d", negRec.InputTokens)
	}
	var noAtRec store.BizUsageRecord
	env.db.Where("user_id = ? AND provider = ?", userId, "glm").First(&noAtRec)
	if noAtRec.At == 0 {
		t.Fatal("missing at should be auto-filled")
	}
}

func TestReportUsageRejects(t *testing.T) {
	env := newLegacyTestEnv(t)
	token, _ := registerAndGetToken(t, env)

	// 无令牌 → 401
	w := doJSON(t, env.router, "POST", "/api/usage", `{"provider":"deepseek","model":"m","inputTokens":1,"outputTokens":1}`, "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("usage without token status = %d, want 401", w.Code)
	}

	// 空 body
	w = doJSON(t, env.router, "POST", "/api/usage", "", token)
	var resp struct {
		Success bool `json:"success"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Success {
		t.Fatal("empty body should fail")
	}

	// 无效 JSON
	w = doJSON(t, env.router, "POST", "/api/usage", `{not json`, token)
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Success {
		t.Fatal("invalid json should fail")
	}

	// 缺 provider/model 的记录（数组中被过滤，全空则报错）
	w = doJSON(t, env.router, "POST", "/api/usage", `[{"inputTokens":1,"outputTokens":1}]`, token)
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Success {
		t.Fatal("record without provider/model should fail")
	}

	// 超长 provider/model（>64/128 字符）视为无效记录
	longProvider := strings.Repeat("p", 65)
	body := fmt.Sprintf(`[{"provider":"%s","model":"m","inputTokens":1,"outputTokens":1}]`, longProvider)
	w = doJSON(t, env.router, "POST", "/api/usage", body, token)
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Success {
		t.Fatal("record with oversized provider should fail")
	}

	// 超 1000 条拒绝
	items := make([]string, 1001)
	for i := range items {
		items[i] = `{"provider":"p","model":"m","inputTokens":1,"outputTokens":1}`
	}
	w = doJSON(t, env.router, "POST", "/api/usage", "["+strings.Join(items, ",")+"]", token)
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Success {
		t.Fatal("oversized batch should fail")
	}

	// 请求体超 1MB（MaxBytesReader 截断）→ 明确大小文案而非静默截断
	huge := `[{"provider":"p","model":"m","inputTokens":1,"outputTokens":1}` + strings.Repeat(",{\"provider\":\"p\",\"model\":\"m\",\"inputTokens\":1,\"outputTokens\":1}", 20000) + `]`
	w = doJSON(t, env.router, "POST", "/api/usage", huge, token)
	var hugeResp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &hugeResp)
	if hugeResp.Success {
		t.Fatal("oversized body should fail")
	}
	if !strings.Contains(hugeResp.Message, "1MB") {
		t.Fatalf("oversized body message wrong: %q", hugeResp.Message)
	}
}

func TestReportUsageRateLimit(t *testing.T) {
	env := newLegacyTestEnv(t)
	token, _ := registerAndGetToken(t, env)

	// 每用户 60 次/分钟：前 60 次成功，第 61 次被限流
	body := `{"provider":"deepseek","model":"m","inputTokens":1,"outputTokens":1}`
	for i := 0; i < 60; i++ {
		w := doJSON(t, env.router, "POST", "/api/usage", body, token)
		var resp struct {
			Success bool `json:"success"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		if !resp.Success {
			t.Fatalf("usage %d should succeed, body = %s", i+1, w.Body.String())
		}
	}
	w := doJSON(t, env.router, "POST", "/api/usage", body, token)
	var resp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Success {
		t.Fatal("61st usage report should be rate limited")
	}
	if !strings.Contains(resp.Message, "频繁") {
		t.Fatalf("rate limit message wrong: %s", resp.Message)
	}
}
