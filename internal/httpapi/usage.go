package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"ohmytx/community/internal/store"
)

// ReportUsage POST /api/usage（需 Bearer 令牌）：承接产品端本地 AI 用量流水
// （{ at, provider, model, inputTokens, outputTokens }，at 为毫秒时间戳），
// 支持单条或数组；归属用户一律以令牌为准，不信任客户端上报的身份。
func (s *Server) ReportUsage(c *gin.Context) {
	userId := c.GetInt("id")
	// 按用户限流：防止单用户灌库拖慢统计（全局 IP 限流可被多 IP 摊薄）。
	if !s.rateLimitAllow("bizUsage:"+strconv.Itoa(userId), 60, 60) {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "上报过于频繁，请稍后再试"})
		return
	}
	// 请求体上限 1MB（MaxBytesReader 对 chunked 同样生效，超限给明确文案）。
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			c.JSON(http.StatusOK, gin.H{"success": false, "message": "请求体超过 1MB 限制"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "请求体读取失败"})
		return
	}
	if len(body) == 0 {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "请求体为空"})
		return
	}
	// 先尝试单条。
	var single store.BizUsageRecord
	if err := json.Unmarshal(body, &single); err == nil && validBizUsageRecord(&single) {
		fillBizUsageRecord(&single, userId)
		if err := s.deps.DB.Create(&single).Error; err != nil {
			c.JSON(http.StatusOK, gin.H{"success": false, "message": "用量记录保存失败"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"success": true, "message": ""})
		return
	}
	// 再尝试数组（批量上报，上限 1000 条防滥用）。
	var batch []store.BizUsageRecord
	if err := json.Unmarshal(body, &batch); err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "无效的用量上报格式（需单条或数组）"})
		return
	}
	if len(batch) == 0 || len(batch) > 1000 {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "上报条数需在 1~1000 之间"})
		return
	}
	valid := make([]store.BizUsageRecord, 0, len(batch))
	for i := range batch {
		if !validBizUsageRecord(&batch[i]) {
			continue
		}
		fillBizUsageRecord(&batch[i], userId)
		valid = append(valid, batch[i])
	}
	if len(valid) == 0 {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "没有有效的用量记录"})
		return
	}
	if err := s.deps.DB.Create(&valid).Error; err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "用量记录保存失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": ""})
}

// fillBizUsageRecord 服务端补全归属与默认值，负值 token 归一为 0。
func fillBizUsageRecord(r *store.BizUsageRecord, userId int) {
	r.UserId = userId
	if r.At <= 0 {
		r.At = time.Now().UnixMilli()
	}
	if r.InputTokens < 0 {
		r.InputTokens = 0
	}
	if r.OutputTokens < 0 {
		r.OutputTokens = 0
	}
	if r.CreatedTime == 0 {
		r.CreatedTime = time.Now().Unix()
	}
}

// validBizUsageRecord 字段合法性：provider/model 超长视为无效记录
// （严格模式下超长会导致整批插入失败，静默丢失合法记录）。
func validBizUsageRecord(r *store.BizUsageRecord) bool {
	if r.Provider == "" || r.Model == "" {
		return false
	}
	if len([]rune(r.Provider)) > 64 || len([]rune(r.Model)) > 128 {
		return false
	}
	return true
}
