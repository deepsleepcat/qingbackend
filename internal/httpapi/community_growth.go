package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ohmytx/community/internal/store"
)

// GetCommunityGrowth 只返回真实活动构成；尚无获批奖励规则或成长账本，
// points 必须为 null，不能把活动次数当作成长值。
func (s *Server) GetCommunityGrowth(c *gin.Context) {
	userID := c.GetInt("id")
	if userID < 1 {
		communityInteractionResponse(c, http.StatusUnauthorized, "请先登录", nil)
		return
	}
	s.communityGrowthResponse(c, userID)
}

func (s *Server) communityGrowthResponse(c *gin.Context, userID int) {
	var preference store.CommunityGrowthPreference
	err := s.deps.DB.Where("user_id = ?", userID).First(&preference).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		communityInteractionResponse(c, http.StatusInternalServerError, "成长偏好读取失败", nil)
		return
	}
	var posts, comments, receivedLikes int64
	if err := s.deps.DB.Model(&store.CommunityPost{}).Where("author_user_id = ? AND status = ?", userID, store.CommunityPostStatusVisible).Count(&posts).Error; err != nil {
		communityInteractionResponse(c, http.StatusInternalServerError, "成长来源读取失败", nil)
		return
	}
	if err := s.deps.DB.Model(&store.CommunityComment{}).Where("author_user_id = ? AND status = ?", userID, store.CommunityCommentStatusVisible).Count(&comments).Error; err != nil {
		communityInteractionResponse(c, http.StatusInternalServerError, "成长来源读取失败", nil)
		return
	}
	if err := s.deps.DB.Model(&store.CommunityPostLike{}).
		Joins("JOIN community_posts cp_growth ON cp_growth.id = community_post_likes.post_id AND cp_growth.deleted_at IS NULL AND cp_growth.status = ?", store.CommunityPostStatusVisible).
		Where("cp_growth.author_user_id = ?", userID).Count(&receivedLikes).Error; err != nil {
		communityInteractionResponse(c, http.StatusInternalServerError, "成长来源读取失败", nil)
		return
	}
	communityInteractionResponse(c, http.StatusOK, "", gin.H{
		"public": preference.GrowthPublic, "total": nil, "rules_source": nil,
		"coverage": "unavailable", "reason": "尚无已定义成长计分规则",
		"breakdown": []gin.H{
			{"source": "发帖", "event_count": posts, "points": nil},
			{"source": "评论", "event_count": comments, "points": nil},
			{"source": "被点赞", "event_count": receivedLikes, "points": nil},
		},
		"growth_public": preference.GrowthPublic, "points_available": false, "points": nil,
		"message": "尚无已确认的成长奖励规则与积分账本；以下为真实活动次数，不代表奖励积分。",
		"sources": []gin.H{
			{"source": "发帖", "count": posts, "points": nil},
			{"source": "评论", "count": comments, "points": nil},
			{"source": "被点赞", "count": receivedLikes, "points": nil},
		},
	})
}

func (s *Server) SetCommunityGrowth(c *gin.Context) {
	userID := c.GetInt("id")
	if userID < 1 {
		communityInteractionResponse(c, http.StatusUnauthorized, "请先登录", nil)
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1024)
	var body struct {
		GrowthPublic *bool `json:"growth_public"`
		Public       *bool `json:"public"`
	}
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil || (body.GrowthPublic == nil) == (body.Public == nil) || decoder.Decode(new(any)) != io.EOF {
		communityInteractionResponse(c, http.StatusOK, "只能修改成长公开显示开关", nil)
		return
	}
	public := body.Public
	if public == nil {
		public = body.GrowthPublic
	}
	preference := store.CommunityGrowthPreference{UserId: userID, GrowthPublic: *public}
	if err := s.deps.DB.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "user_id"}}, DoUpdates: clause.AssignmentColumns([]string{"growth_public", "updated_at"})}).Create(&preference).Error; err != nil {
		communityInteractionResponse(c, http.StatusInternalServerError, "成长偏好保存失败", nil)
		return
	}
	s.communityGrowthResponse(c, userID)
}

// GetCommunityAuthorGrowth 仅向本人或公开开关已开启的访问者展示明细。
func (s *Server) GetCommunityAuthorGrowth(c *gin.Context) {
	userID, ok := communityInteractionID(c, "id")
	if !ok {
		communityInteractionResponse(c, http.StatusNotFound, "成长明细未公开", nil)
		return
	}
	if userID != c.GetInt("id") {
		var preference store.CommunityGrowthPreference
		if err := s.deps.DB.Where("user_id = ? AND growth_public = ?", userID, true).First(&preference).Error; err != nil {
			communityInteractionResponse(c, http.StatusNotFound, "成长明细未公开", nil)
			return
		}
	}
	s.communityGrowthResponse(c, userID)
}
