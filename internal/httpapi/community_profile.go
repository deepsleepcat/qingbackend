package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"ohmytx/community/internal/store"
)

func (s *Server) communityRankingNickname(userID int, fallback string) (string, error) {
	var profile store.CommunityProfile
	err := s.deps.DB.Where("user_id = ?", userID).First(&profile).Error
	if errors.Is(err, gorm.ErrRecordNotFound) { return fallback, nil }
	if err != nil { return "", err }
	return profile.Nickname, nil
}

func (s *Server) GetCommunityProfile(c *gin.Context) {
	id := c.GetInt("id")
	var profile store.CommunityProfile
	err := s.deps.DB.Where("user_id = ?", id).First(&profile).Error
	if err == nil {
		communityInteractionResponse(c, http.StatusOK, "", gin.H{"nickname": profile.Nickname, "source": "community_profile"})
		return
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		communityInteractionResponse(c, http.StatusInternalServerError, "社区昵称读取失败", nil)
		return
	}
	user, err := s.deps.Users.GetByID(id)
	if err != nil {
		communityInteractionResponse(c, http.StatusServiceUnavailable, "账号资料暂不可用", nil)
		return
	}
	nickname := user.DisplayName
	if nickname == "" {
		nickname = user.Username
	}
	communityInteractionResponse(c, http.StatusOK, "", gin.H{"nickname": nickname, "source": "gateway_display_name"})
}

func (s *Server) SetCommunityProfile(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 2048)
	var body struct {
		Nickname *string `json:"nickname"`
	}
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&body) != nil || body.Nickname == nil || decoder.Decode(new(any)) != io.EOF {
		communityInteractionResponse(c, http.StatusBadRequest, "只能修改社区昵称", nil)
		return
	}
	nickname := strings.TrimSpace(*body.Nickname)
	valid := utf8.ValidString(nickname) && utf8.RuneCountInString(nickname) >= 1 && utf8.RuneCountInString(nickname) <= 32
	for _, r := range nickname {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf) {
			valid = false
		}
	}
	if !valid || s.checkSensitiveText(nickname) {
		communityInteractionResponse(c, http.StatusBadRequest, "昵称应为1至32个字符且不能包含控制字符或敏感内容", nil)
		return
	}
	profile := store.CommunityProfile{UserId: c.GetInt("id"), Nickname: nickname}
	err := s.deps.DB.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "user_id"}}, DoUpdates: clause.AssignmentColumns([]string{"nickname", "updated_at"})}).Create(&profile).Error
	if err != nil {
		communityInteractionResponse(c, http.StatusInternalServerError, "社区昵称保存失败", nil)
		return
	}
	communityInteractionResponse(c, http.StatusOK, "", gin.H{"nickname": nickname, "source": "community_profile"})
}
