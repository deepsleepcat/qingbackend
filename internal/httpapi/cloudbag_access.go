package httpapi

import (
	"github.com/gin-gonic/gin"
	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
	"time"
)

// cloudBagAccess 是一次仓库访问解析的结果。
type cloudBagAccess struct {
	repo   *store.CloudBagRepository
	role   string // 仓库内角色；root 兜底为 owner 语义
	isRoot bool
	// shareVersionId > 0 表示本次访问经「钉住具体版本」的分享 token 放行
	// （契约 docs/CLOUD-BAG-API-DATA-CONTRACT.md §3.2：version_id 非空=钉住具体版本）。
	// 该 token 只授予这一棵版本树的读能力：版本详情/树/文件/diff/export/清单全部钉死，
	// 不得借同一 token 读整仓（IDOR）。
	shareVersionId int
	share          *store.CloudBagShareLink
}

// rank 返回有效角色等级（root 恒为最高）。
func (a *cloudBagAccess) rank() int {
	if a.isRoot {
		return store.CloudBagRoleRank(store.CloudBagRoleOwner)
	}
	return store.CloudBagRoleRank(a.role)
}

// cloudBagValidShareToken 校验并解析一枚分享 token，返回分享行。
// 撤销/过期/超次数一律返回 nil（调用方回 404，不区分原因）。
// 注意：本函数**不**校验仓库可见性——「token 即读能力」，创建端对任意可见性都签发 token，
// 可见性放行由 cloudBagResolveRepo 统一处理（不再要求 visibility=link），隐藏仓库仍按
// hidden 规则对非成员不可见。
func (s *Server) cloudBagValidShareToken(token string) *store.CloudBagShareLink {
	if !cloudBagShareTokenCharsetRE.MatchString(token) {
		return nil
	}
	var share store.CloudBagShareLink
	if err := s.deps.DB.Where("token_hash = ? AND deleted_at IS NULL", cloudBagShareTokenHash(s.deps.Config.SessionKeySecret, token)).First(&share).Error; err != nil {
		return nil
	}
	if share.RevokedAt != 0 || share.ExpiresAt <= timeNowSeconds() {
		return nil
	}
	if share.MaxDownloads > 0 && share.DownloadCount >= share.MaxDownloads {
		return nil
	}
	return &share
}

// timeNowSeconds 当前 Unix 秒。
func timeNowSeconds() int64 { return time.Now().Unix() }

// cloudBagResolveRepo 解析当前用户对 slug 仓库的访问。
// minRank：0=任意可见者；1=viewer；2=editor；3=owner。visibility=public 匿名
// 可读；visibility=link 需持有效 share token（query 参数 share）；hidden 仅
// 成员与 root。可见但角色不足 → 403；不可见/不存在 → 404（不区分防枚举）。
func (s *Server) cloudBagResolveRepo(c *gin.Context, slug string, minRank int, allowShare bool) (*cloudBagAccess, bool) {
	var repo store.CloudBagRepository
	if err := s.deps.DB.Where("slug = ?", slug).First(&repo).Error; err != nil {
		cloudBagNotFound(c)
		return nil, false
	}
	userID := c.GetInt("id")
	user := communityUserFromContext(c)
	isRoot := user != nil && user.IsRoot()
	access := &cloudBagAccess{repo: &repo, isRoot: isRoot}
	if userID > 0 {
		var member store.CloudBagRepoMember
		if err := s.deps.DB.Where("repo_id = ? AND user_id = ? AND deleted_at IS NULL", repo.Id, userID).First(&member).Error; err == nil {
			access.role = member.Role
		}
	}
	// 可见性与角色分开判：public/link+token 决定「看得到」，
	// minRank 决定「做得到」——看得到但做不到回 403，看不到回 404。
	canSee := access.rank() >= 1
	if !canSee && repo.Visibility == store.CloudBagVisibilityPublic {
		canSee = true
	}
	// 分享 token 即读能力：不再要求 visibility=link（创建端对任意可见性都签发 token，
	// 私有仓库的分享链接否则恒 404 = 刚创建的链接不可用）。撤销/过期/超次由
	// cloudBagValidShareToken 判空，隐藏仓库仍在下方的 hidden 规则里对非成员不可见。
	// 钉住版本的分享（VersionId 非空）只授予该版本：把钉子记在 access 上，
	// 由 cloudBagVersionOr404 / 版本与发布清单统一执行，防止借 token 读整仓版本。
	if !canSee && allowShare {
		if share := s.cloudBagValidShareToken(c.Query("share")); share != nil && share.RepoId == repo.Id {
			canSee = true
			access.share = share
			if share.VersionId != nil {
				access.shareVersionId = *share.VersionId
			}
		}
	}
	// hidden（审核隐藏）只对成员与 root 可见。
	if repo.Status == store.CloudBagRepoStatusHidden && access.rank() == 0 && !isRoot {
		canSee = false
	}
	if !canSee {
		cloudBagNotFound(c)
		return nil, false
	}
	if minRank > 0 && access.rank() < minRank {
		cloudBagForbidden(c)
		return nil, false
	}
	return access, true
}

// communityUserFromContext 取鉴权中间件放入的账号投影（匿名返回 nil）。
func communityUserFromContext(c *gin.Context) *platform.User {
	if value, ok := c.Get(contextKeyCommunityUser); ok {
		if typed, ok := value.(*platform.User); ok {
			return typed
		}
	}
	return nil
}
