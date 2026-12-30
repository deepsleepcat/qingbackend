package httpapi

import (
	"encoding/json"
	"errors"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"ohmytx/community/internal/store"
	"sort"
)

// cloudBagCommitVersion 推版本主事务（契约 §5.3 事务序）。返回 conflict=true
// 表示 base 失配且已写冲突日志（HTTP 层回应答）；conflictDetail 是该次冲突记录的
// detail JSON（应答直接用它，不必再写第二次）；replayed=true 表示本次提交并未真正
// 生效（并发同 client_op_id 撞幂等唯一键，由先提交者生效），HTTP 层必须按幂等重放
// 上报 replay=true；默认首次执行 replayed=false（不得谎报 replay）；error 为系统级失败。
func (s *Server) cloudBagCommitVersion(repo *store.CloudBagRepository, userID, baseVersionNo int, files []cloudBagFileRef, message string, manifest *cloudBagManifest, manifestHash string, totalSize int64, opType string, clientOpID string, restoreFrom int) (bool, bool, string, error) {
	manifestJSON, err := json.Marshal(manifest)
	if err != nil || len(manifestJSON) > 256<<10 {
		return false, false, "", errors.New("manifest exceeds storage bound")
	}
	// 冲突判定时锁内读到的最新 head：应答载荷必须用它。用请求开始时的 repo 快照会
	// 在并发 push 场景下回旧值（极端情形为 0），客户端按旧 head 重提交会再次冲突。
	observedHeadNo, observedFileCount, observedTotalSize := repo.HeadVersionNo, repo.FileCount, repo.TotalSize
	// 整笔可重放：锁冲突/死锁/快照过期（1213/1205/1020/SQLITE_BUSY）整笔回滚后有界重试；
	// 冲突/幂等竞态等业务错误不可重试，原样返回。
	err = store.RetryCloudBagLockConflict(4, func() error {
		return s.deps.DB.Transaction(func(tx *gorm.DB) error {
			// 1. 锁仓库行。
			var locked store.CloudBagRepository
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&locked, repo.Id).Error; err != nil {
				return err
			}
			observedHeadNo, observedFileCount, observedTotalSize = locked.HeadVersionNo, locked.FileCount, locked.TotalSize
			// 2. 乐观锁校验：base 失配走冲突分支。冲突日志在事务回滚后单独落库
			// （错误会把本事务全部回滚，日志必须放在独立事务里才能留存）。
			if locked.HeadVersionNo != baseVersionNo {
				return errCloudBagConflict
			}
			versionNo := locked.HeadVersionNo + 1
			var parent *int
			if locked.HeadVersionNo > 0 {
				parent = &locked.HeadVersionNo
			}
			version := store.CloudBagVersion{
				RepoId: locked.Id, VersionNo: versionNo, ParentVersionNo: parent,
				ManifestHash: manifestHash, ManifestJSON: string(manifestJSON),
				Message: message, FileCount: len(files), TotalSize: totalSize,
				CreatedByUserId: userID,
			}
			if restoreFrom > 0 {
				version.ParentVersionNo = &locked.HeadVersionNo
			}
			if err := tx.Create(&version).Error; err != nil {
				return err
			}
			// 3. 批量插清单。
			rows := make([]store.CloudBagVersionFile, 0, len(files))
			for _, file := range files {
				rows = append(rows, store.CloudBagVersionFile{VersionId: version.Id, Path: file.Path, ObjectId: file.ObjectId, Size: file.Size, SHA256: file.SHA256})
			}
			if err := tx.CreateInBatches(rows, 200).Error; err != nil {
				return err
			}
			// 4. 引用计数：按对象 id 升序条件自增（行锁天然防 GC 竞争与死锁）。
			occurrences := make(map[int]int, len(files))
			for _, file := range files {
				occurrences[file.ObjectId]++
			}
			ids := make([]int, 0, len(occurrences))
			for id := range occurrences {
				ids = append(ids, id)
			}
			sort.Ints(ids)
			for _, id := range ids {
				result := tx.Model(&store.CloudBagObject{}).
					Where("id = ?", id).
					UpdateColumn("ref_count", gorm.Expr("ref_count + ?", occurrences[id]))
				if result.Error != nil {
					return result.Error
				}
				if result.RowsAffected != 1 {
					return errors.New("对象引用登记失败（对象已不存在）")
				}
			}
			// 5. 仓库级配额：只为本仓库「首次引用」的字节结算。
			// 必须限定为**历史版本**（v.id < 本版本 id）：步骤 3 已把本版本清单插库，
			// 不限定的话本次新增对象全部落进 existing → delta 恒为 0 → 仓库配额从第 2 个
			// 版本起完全失效（只有首版会计费）。version.Id 为自增主键，v.id < version.Id
			// 等价于「本版本之前的所有版本」。
			_, repoLimit, _, _ := s.cloudBagLimits()
			existing := make(map[int]struct{})
			if locked.HeadVersionNo > 0 {
				var refs []int
				if err := tx.Table(store.CloudBagVersionFile{}.TableName()+" AS vf").
					Joins("JOIN cloudbag_versions v ON v.id = vf.version_id").
					Where("v.repo_id = ? AND v.id < ?", locked.Id, version.Id).
					Distinct("vf.object_id").Pluck("vf.object_id", &refs).Error; err != nil {
					return err
				}
				for _, id := range refs {
					existing[id] = struct{}{}
				}
			}
			delta := int64(0)
			sizes := make(map[int]int64)
			for _, file := range files {
				sizes[file.ObjectId] = file.Size
			}
			for id := range occurrences {
				if _, seen := existing[id]; !seen {
					delta += sizes[id]
				}
			}
			if err := store.ReserveCloudBagRepoQuotaTx(tx, locked.Id, delta, repoLimit); err != nil {
				return err
			}
			// 6. 更新 head 与计数列。
			if err := tx.Model(&store.CloudBagRepository{}).Where("id = ?", locked.Id).Updates(map[string]any{
				"head_version_no": versionNo,
				"file_count":      len(files),
				"total_size":      totalSize,
				"version_count":   gorm.Expr("version_count + 1"),
			}).Error; err != nil {
				return err
			}
			// 7. 同步日志（applied）。
			resultVersionNo := versionNo
			op := store.CloudBagSyncOp{
				RepoId: locked.Id, UserId: userID, ClientOpId: clientOpID,
				OpType: opType, BaseVersionNo: baseVersionNo,
				ResultVersionNo: &resultVersionNo, Status: store.CloudBagSyncOpApplied,
			}
			result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&op)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 0 {
				return errCloudBagIdempotentRace
			}
			// sync_ops 有界（H2）：同事务内清理超出保留窗口的旧日志行。
			return store.PruneCloudBagSyncOpsTx(tx, locked.Id, userID, cloudBagSyncOpsKeep)
		})
	})
	if errors.Is(err, errCloudBagConflict) {
		// 冲突日志独立事务落库；失败只影响留痕，不影响应答（调用方按无 data 回应答）。
		// 摘要用锁内读到的最新 head（observedHeadNo），并且只写这一次——HTTP 层直接
		// 消费这里返回的 detail，不再重复写 + 重复 prune。
		detail, _ := s.cloudBagRecordConflict(repo.Id, observedHeadNo, observedFileCount, observedTotalSize, userID, clientOpID, opType, baseVersionNo)
		return true, false, detail, nil
	}
	if errors.Is(err, errCloudBagIdempotentRace) {
		// 并发同 client_op_id：本次提交未生效，以先提交者的结果为准（HTTP 层按重放回报）。
		return false, true, "", nil
	}
	return false, false, "", err
}

// errCloudBagIdempotentRace 表示并发重放撞了幂等唯一键。
var errCloudBagIdempotentRace = errors.New("并发幂等重放")

// cloudBagConflictDetailMaxFiles conflict_detail 内嵌 head 清单的最大条数：
// 防止大仓库（≤5000 文件）把整棵清单灌进无界增长的 sync_ops 表（H2 纪律）。
// 截断时置 truncated=true，完整清单客户端可按需再查 tree 端点。
const cloudBagConflictDetailMaxFiles = 200

// cloudBagRecordConflict 在 base 失配时写入冲突日志（head 清单摘要入 conflict_detail）。
// 返回落库的 detail JSON（首次冲突响应与重放同形）；独立于主事务：主事务因错误
// 回滚，留痕不能跟着消失。清单条数超限时截断并标记 truncated。
// headVersionNo/fileCount/totalSize 必须是**冲突判定时锁内读到的最新值**（并发 push 在
// 本请求快照之后提交时，用请求初始快照会回旧 head，客户端按旧值重提交会再次冲突）。
func (s *Server) cloudBagRecordConflict(repoID, headVersionNo, fileCount int, totalSize int64, userID int, clientOpID, opType string, baseVersionNo int) (string, error) {
	summary := gin.H{"versionNo": headVersionNo, "message": "", "fileCount": fileCount, "totalSize": totalSize, "files": []gin.H{}}
	if head, err := s.cloudBagVersionByNo(repoID, headVersionNo); err == nil {
		summary["versionNo"] = head.VersionNo
		summary["message"] = head.Message
		summary["fileCount"] = head.FileCount
		summary["totalSize"] = head.TotalSize
		entries, err := s.cloudBagVersionFiles(head.Id)
		if err != nil {
			return "", err
		}
		truncated := len(entries) > cloudBagConflictDetailMaxFiles
		if truncated {
			entries = entries[:cloudBagConflictDetailMaxFiles]
		}
		files := make([]gin.H, 0, len(entries))
		for _, entry := range entries {
			files = append(files, gin.H{"path": entry.Path, "sha256": entry.SHA256, "size": entry.Size})
		}
		summary["files"] = files
		summary["truncated"] = truncated
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", err
	}
	detail, _ := json.Marshal(gin.H{"headVersionNo": headVersionNo, "headSummary": summary})
	op := store.CloudBagSyncOp{
		RepoId: repoID, UserId: userID, ClientOpId: clientOpID,
		OpType: opType, BaseVersionNo: baseVersionNo,
		Status: store.CloudBagSyncOpConflict, ConflictDetail: string(detail),
	}
	// 插入与淘汰同一事务（与推版本主事务一致）：跨语句各自 autocommit 时
	// 两步的快照/当前读可能不同，旧写法会把并发 push 已提交的 applied 行一并删掉，
	// 破坏同 client_op_id 的幂等重放。淘汰失败仍只降级（不 rollback 冲突留痕）。
	err := s.deps.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&op).Error; err != nil {
			return err
		}
		// sync_ops 有界（H2）：每个 (repo,user) 只保留最近 N 条日志，插入后清理旧行。
		_ = store.PruneCloudBagSyncOpsTx(tx, repoID, userID, cloudBagSyncOpsKeep)
		return nil
	})
	if err != nil {
		return "", err
	}
	return string(detail), nil
}
