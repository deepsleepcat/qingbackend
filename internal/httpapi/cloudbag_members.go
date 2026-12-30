package httpapi

import (
	"errors"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"net/http"
	"ohmytx/community/internal/store"
	"strconv"
	"strings"
)

// ListCloudBagMembers GET /repos/:slug/members（owner 专属）。
// 契约 §3.2/§4 把成员管理归为 owner；成员清单含协作者 userId/username/displayName，
// viewer 与持 link 分享 token 的匿名者都不得枚举（越权信息泄露）。
func (s *Server) ListCloudBagMembers(c *gin.Context) {
	access, ok := s.cloudBagResolveRepo(c, c.Param("slug"), store.CloudBagRoleRank(store.CloudBagRoleOwner), false)
	if !ok {
		return
	}
	var members []store.CloudBagRepoMember
	if err := s.deps.DB.Where("repo_id = ? AND deleted_at IS NULL", access.repo.Id).Order("created_at ASC, id ASC").Find(&members).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "成员读取失败"})
		return
	}
	ids := make([]int, 0, len(members))
	for _, member := range members {
		ids = append(ids, member.UserId)
	}
	users, _ := s.deps.Users.GetByIDs(ids)
	items := make([]gin.H, 0, len(members))
	for _, member := range members {
		name := ""
		display := ""
		if user := users[member.UserId]; user != nil {
			name = user.Username
			display = user.DisplayName
		}
		items = append(items, gin.H{
			"userId": member.UserId, "username": name, "displayName": display,
			"role": member.Role, "createdAt": member.CreatedAt,
		})
	}
	cloudBagOK(c, gin.H{"items": items})
}

type cloudBagMemberRequest struct {
	Uid  int    `json:"uid"`
	Role string `json:"role"`
}

// errCloudBagOwnerImmutable：owner 成员行不可经 API 变更（契约 §1.2）。
var errCloudBagOwnerImmutable = errors.New("不能变更仓库所有者")

// cloudBagNormalizeMemberRole 校验可授予的角色（owner 不能通过 API 授予）。
func cloudBagNormalizeMemberRole(role string) (string, bool) {
	role = strings.ToLower(strings.TrimSpace(role))
	if role == store.CloudBagRoleEditor || role == store.CloudBagRoleViewer {
		return role, true
	}
	return "", false
}

// CreateCloudBagMember POST /repos/:slug/members（owner；body uid+role）。
func (s *Server) CreateCloudBagMember(c *gin.Context) {
	access, ok := s.cloudBagResolveRepo(c, c.Param("slug"), store.CloudBagRoleRank(store.CloudBagRoleOwner), false)
	if !ok {
		return
	}
	var body cloudBagMemberRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		cloudBagFail(c, http.StatusOK, "", "请求体无效")
		return
	}
	role, ok := cloudBagNormalizeMemberRole(body.Role)
	if !ok {
		cloudBagFail(c, http.StatusOK, "", "角色无效：仅 editor/viewer")
		return
	}
	target, err := s.deps.Users.GetByID(body.Uid)
	if err != nil || target == nil {
		cloudBagFail(c, http.StatusOK, "", "目标用户不存在")
		return
	}
	verified, err := s.deps.Emails.IsVerified(target.Id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "目标用户验证状态读取失败"})
		return
	}
	if !verified {
		cloudBagFail(c, http.StatusOK, "", "目标用户尚未完成邮箱验证")
		return
	}
	err = s.deps.DB.Transaction(func(tx *gorm.DB) error {
		var existing store.CloudBagRepoMember
		result := tx.Unscoped().Where("repo_id = ? AND user_id = ?", access.repo.Id, target.Id).First(&existing)
		if result.Error == nil {
			// owner 行不可经 API 变更（契约 §1.2）：Update/Delete 都有 role <> 'owner'
			// 守卫，POST 是唯一缺口——命中即回业务错误，否则 owner 传自己 uid + viewer
			// 会把自己降级，仓库进入无 owner 状态且无法经 API 重授。
			if existing.Role == store.CloudBagRoleOwner {
				return errCloudBagOwnerImmutable
			}
			// 已有身份（含软删）：恢复并把角色改成请求值。
			return tx.Model(&store.CloudBagRepoMember{}).Unscoped().Where("id = ?", existing.Id).
				Updates(map[string]any{"role": role, "deleted_at": nil}).Error
		}
		if !errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return result.Error
		}
		return tx.Create(&store.CloudBagRepoMember{RepoId: access.repo.Id, UserId: target.Id, Role: role}).Error
	})
	if errors.Is(err, errCloudBagOwnerImmutable) {
		cloudBagFail(c, http.StatusOK, "", "不能变更仓库所有者")
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "成员添加失败"})
		return
	}
	cloudBagOK(c, gin.H{"member": gin.H{"userId": target.Id, "username": target.Username, "role": role}})
}

// UpdateCloudBagMember PUT /repos/:slug/members/:uid（owner；owner 行不可改）。
func (s *Server) UpdateCloudBagMember(c *gin.Context) {
	access, ok := s.cloudBagResolveRepo(c, c.Param("slug"), store.CloudBagRoleRank(store.CloudBagRoleOwner), false)
	if !ok {
		return
	}
	uid, err := strconv.Atoi(c.Param("uid"))
	if err != nil || uid < 1 {
		cloudBagNotFound(c)
		return
	}
	var body cloudBagMemberRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		cloudBagFail(c, http.StatusOK, "", "请求体无效")
		return
	}
	role, ok := cloudBagNormalizeMemberRole(body.Role)
	if !ok {
		cloudBagFail(c, http.StatusOK, "", "角色无效：仅 editor/viewer")
		return
	}
	// 先判存在性再更新，不用 RowsAffected 判「行是否存在」：MariaDB 的 affected-rows 是
	// 「实际改变行数」（go-sql-driver 默认不启用 CLIENT_FOUND_ROWS，SET 里 updated_at 为
	// 秒粒度），同一秒内重复设同一角色会得 0 → 误判 404；SQLite 的 changes() 计匹配行数。
	// 两引擎一致性要求这里改用显式存在性查询。
	var member store.CloudBagRepoMember
	if err := s.deps.DB.Where("repo_id = ? AND user_id = ? AND deleted_at IS NULL", access.repo.Id, uid).First(&member).Error; err != nil {
		cloudBagNotFound(c)
		return
	}
	if member.Role == store.CloudBagRoleOwner {
		cloudBagNotFound(c)
		return
	}
	if err := s.deps.DB.Model(&store.CloudBagRepoMember{}).Where("id = ?", member.Id).Update("role", role).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "成员更新失败"})
		return
	}
	cloudBagOK(c, gin.H{"member": gin.H{"userId": uid, "role": role}})
}

// DeleteCloudBagMember DELETE /repos/:slug/members/:uid（owner；owner 行不可移除）。
func (s *Server) DeleteCloudBagMember(c *gin.Context) {
	access, ok := s.cloudBagResolveRepo(c, c.Param("slug"), store.CloudBagRoleRank(store.CloudBagRoleOwner), false)
	if !ok {
		return
	}
	uid, err := strconv.Atoi(c.Param("uid"))
	if err != nil || uid < 1 {
		cloudBagNotFound(c)
		return
	}
	result := s.deps.DB.Where("repo_id = ? AND user_id = ? AND role <> ? AND deleted_at IS NULL",
		access.repo.Id, uid, store.CloudBagRoleOwner).Delete(&store.CloudBagRepoMember{})
	if result.Error != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "成员移除失败"})
		return
	}
	if result.RowsAffected != 1 {
		cloudBagNotFound(c)
		return
	}
	cloudBagOK(c, gin.H{"removed": true})
}
