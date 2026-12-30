package httpapi

import "github.com/gin-gonic/gin"

// RegisterRenovationCommunityRoutes 供公共 router 显式挂载一次。
// 与既有社区写端点使用相同登录与邮箱验证，不降低互动门槛。
func (s *Server) RegisterRenovationCommunityRoutes(router *gin.Engine) {
	community := router.Group("/api/community")
	community.Use(NoStore())
	community.GET("/authors/:id/growth", s.TryCommunityAuth(), s.GetCommunityAuthorGrowth)
	profile := community.Group("")
	profile.Use(s.CommunityAuth())
	profile.GET("/account/profile", s.GetCommunityProfile)
	profile.PUT("/account/profile", s.SetCommunityProfile)
	profile.GET("/account/growth", s.GetCommunityGrowth)
	profile.PUT("/account/growth", s.SetCommunityGrowth)
	profile.GET("/profile/growth", s.GetCommunityGrowth)
	profile.PUT("/profile/growth", s.SetCommunityGrowth)
	write := community.Group("")
	write.Use(s.CommunityAuth(), s.VerifiedCommunityUser())
	write.POST("/posts/:id/favorite", s.FavoriteCommunityPost)
	write.DELETE("/posts/:id/favorite", s.UnfavoriteCommunityPost)
}
