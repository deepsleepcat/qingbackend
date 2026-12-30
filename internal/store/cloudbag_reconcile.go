package store

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 云书包启动对账与孤儿回收。元数据与文件系统无法组成单一事务
// （docs/DATA-MODEL.md:125-126），这里把坏数据从「永久占费」降级为
// 「待清理空间」：实占按元数据重建、遗留预扣按恢复阈值回收、无引用且过宽限期的对象删除。

// cloudBagReservationStaleAfter 是预扣可被启动对账判定为「遗留」的最短时长。正常上传的
// 预扣只存活于「预留事务提交 → 登记事务提交/清退」之间（毫秒级），因此超过该阈值的
// 预扣只可能来自进程崩溃等异常路径；低于该阈值的在途预扣一律保留。
const cloudBagReservationStaleAfter = 10 * time.Minute

// cloudBagReconcileProbe 仅回归测试注入：账户行已全部加锁、聚合已计算、写回之前。
// 生产恒为 nil；MariaDB 用例用它把「对账中并发 Reserve/Commit」放进确定性重放。
var cloudBagReconcileProbe func()

// ReconcileCloudBag 重建云书包三级配额账户并回收遗留预扣。幂等，且不依赖「主节点」
// 身份即可多实例并发安全（不能仅凭配置值宣称跨实例安全）：
//   - 阶段 0 先为「有元数据但账户行缺失」的主体补建零值账户（独立短事务，只 INSERT
//     缺行；与修复事务分离，避免其 COUNT 读提前建立快照）；
//   - 阶段 1 事务内先锁定**全部**配额账户行（固定顺序 global → repo → user、id 升序），
//     之后才做聚合读：所有配额变更（Reserve/Commit/Release/RepoQuota）都必须更新
//     账户行，账户锁与它们串行化——锁后快照不会漏掉已提交实占，写回也不会覆盖
//     「等待账户锁的并发增量」（它们在本事务提交后追加）；
//   - reserved 只在「有预扣且 reserved_at 已超恢复阈值（0 值存量行视为遗留）」时清零，
//     在途预扣绝不丢，清零补一笔 release 账本留痕。
//
// SQLite 无行锁（驱动静默丢弃 FOR UPDATE）：靠单写者/快照冲突让整笔事务保守失败，
// 由 RetryCloudBagLockConflict 有界重放；MariaDB 由 InnoDB 行锁串行化。失败不阻断
// 启动（调用方只记日志）。
func ReconcileCloudBag(db *gorm.DB) error {
	if err := ensureReconcileCloudBagAccounts(db); err != nil {
		return err
	}
	return RetryCloudBagLockConflict(4, func() error {
		return db.Transaction(reconcileCloudBagTx)
	})
}

// ensureReconcileCloudBagAccounts 为「cloudbag_objects 有 owner / 版本清单有 repo 引用」
// 但配额账户缺失的主体补建零值账户。仅创建缺行，不改任何既有值；真正的实占修复在
// 阶段 1 的账户锁内完成。
func ensureReconcileCloudBagAccounts(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := ensureCloudBagAccount(tx, CloudBagQuotaScopeGlobal, 0); err != nil {
			return err
		}
		var ownerIDs []int
		if err := tx.Model(&CloudBagObject{}).Distinct("owner_user_id").Pluck("owner_user_id", &ownerIDs).Error; err != nil {
			return err
		}
		for _, ownerID := range ownerIDs {
			if err := ensureCloudBagAccount(tx, CloudBagQuotaScopeUser, ownerID); err != nil {
				return err
			}
		}
		var repoIDs []int
		if err := tx.Table(CloudBagVersion{}.TableName() + " AS v").
			Select("DISTINCT v.repo_id").
			Joins("JOIN " + CloudBagVersionFile{}.TableName() + " AS vf ON vf.version_id = v.id").
			Scan(&repoIDs).Error; err != nil {
			return err
		}
		for _, repoID := range repoIDs {
			if err := ensureCloudBagAccount(tx, CloudBagQuotaScopeRepo, repoID); err != nil {
				return err
			}
		}
		return nil
	})
}

// reconcileCloudBagTx 是阶段 1：账户锁 → 聚合 → 写回。首次一致读必须发生在账户锁之后。
func reconcileCloudBagTx(tx *gorm.DB) error {
	var accounts []CloudBagQuotaAccount
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Order("CASE scope WHEN 'global' THEN 0 WHEN 'repo' THEN 1 ELSE 2 END, id").
		Find(&accounts).Error; err != nil {
		return err
	}
	// global：实占 = 所有对象字节之和。
	var globalUsed int64
	if err := tx.Model(&CloudBagObject{}).Select("COALESCE(SUM(size), 0)").Scan(&globalUsed).Error; err != nil {
		return err
	}
	// user：实占 = 该用户作为首个上传者的对象字节之和。
	type ownerSum struct {
		OwnerUserId int
		Total       int64
	}
	var ownerSums []ownerSum
	if err := tx.Model(&CloudBagObject{}).
		Select("owner_user_id, COALESCE(SUM(size), 0) AS total").
		Group("owner_user_id").Scan(&ownerSums).Error; err != nil {
		return err
	}
	userUsed := make(map[int]int64, len(ownerSums))
	for _, row := range ownerSums {
		userUsed[row.OwnerUserId] = row.Total
	}
	// repo：实占 = 该仓库全部版本引用的去重对象字节之和。
	type repoRef struct {
		RepoId   int `gorm:"column:repo_id"`
		ObjectId int `gorm:"column:object_id"`
	}
	var refs []repoRef
	if err := tx.Table(CloudBagVersion{}.TableName() + " AS v").
		Select("DISTINCT v.repo_id, vf.object_id").
		Joins("JOIN " + CloudBagVersionFile{}.TableName() + " AS vf ON vf.version_id = v.id").
		Scan(&refs).Error; err != nil {
		return err
	}
	repoUsed := make(map[int]int64)
	if len(refs) > 0 {
		objectIDs := make([]int, 0, len(refs))
		for _, ref := range refs {
			objectIDs = append(objectIDs, ref.ObjectId)
		}
		var objects []CloudBagObject
		if err := tx.Where("id IN ?", objectIDs).Find(&objects).Error; err != nil {
			return err
		}
		sizes := make(map[int]int64, len(objects))
		for _, object := range objects {
			sizes[object.Id] = object.Size
		}
		for _, ref := range refs {
			repoUsed[ref.RepoId] += sizes[ref.ObjectId]
		}
	}
	// 仅测试注入：账户锁与聚合已完成、写回之前（并发变更此时会被账户锁挡住）。
	if cloudBagReconcileProbe != nil {
		cloudBagReconcileProbe()
	}
	cutoff := time.Now().Add(-cloudBagReservationStaleAfter).Unix()
	for _, account := range accounts {
		var used int64
		switch account.Scope {
		case CloudBagQuotaScopeGlobal:
			used = globalUsed
		case CloudBagQuotaScopeUser:
			used = userUsed[account.UserId]
		case CloudBagQuotaScopeRepo:
			used = repoUsed[account.UserId]
		default:
			continue
		}
		cleared, err := clearStaleCloudBagReservationTx(tx, account, cutoff)
		if err != nil {
			return err
		}
		if !cleared && used == account.UsedBytes {
			continue
		}
		updates := map[string]any{"used_bytes": used}
		if cleared {
			updates["reserved_bytes"] = 0
		}
		if err := tx.Model(&CloudBagQuotaAccount{}).Where("id = ?", account.Id).Updates(updates).Error; err != nil {
			return err
		}
	}
	return nil
}

// clearStaleCloudBagReservationTx 判定并登记单账户遗留预扣的清理：仅当有预扣且
// reserved_at 为 0（加列前存量行）或已超过恢复阈值时返回 true，并在同事务补一笔
// release 账本。调用方必须已持有该账户行锁，并在 true 时把 reserved_bytes 写回 0。
func clearStaleCloudBagReservationTx(tx *gorm.DB, account CloudBagQuotaAccount, cutoff int64) (bool, error) {
	if account.ReservedBytes <= 0 || (account.ReservedAt != 0 && account.ReservedAt >= cutoff) {
		return false, nil
	}
	repoID := 0
	if account.Scope == CloudBagQuotaScopeRepo {
		repoID = account.UserId
	}
	if err := cloudBagAppendLedger(tx, account.Scope, account.UserId, repoID, -account.ReservedBytes, CloudBagLedgerRelease, "cloudbag_reconcile", 0); err != nil {
		return false, err
	}
	return true, nil
}

// RecoverStaleCloudBagReservations 周期回收崩溃遗留预扣：不重建实占、绝不动在途预扣。
// 与启动对账同一协议——先锁 `reserved_bytes > 0` 的账户行（与 Reserve/Commit/Release/
// RepoQuota 全部配额变更串行化），仅当「预扣已超过 cloudBagReservationStaleAfter 恢复
// 阈值（或 reserved_at=0 的加列前存量行）」这一**可核实谓词**成立才清零并补 release 账本。
//
// 运行默认不依赖任何「维护模式/env/主节点」开关：在途预扣生命期只有毫秒级（预留提交 →
// 登记提交/清退），超过阈值的预扣只可能是崩溃遗留；清理与所有配额写入在账户行锁上
// 互斥，不会破坏并发 Reserve/Commit。返回清零的账户数，幂等，多实例并发安全。
// 崩溃遗留因此有两处可执行回收途径：启动对账（runStartupMaintenance）与本函数
// （runCloudBagCleanup 启动 + 每小时），不会永久占用配额。
func RecoverStaleCloudBagReservations(db *gorm.DB) (int, error) {
	cleared := 0
	err := RetryCloudBagLockConflict(4, func() error {
		cleared = 0
		return db.Transaction(func(tx *gorm.DB) error {
			var accounts []CloudBagQuotaAccount
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("reserved_bytes > 0").Order("id").Find(&accounts).Error; err != nil {
				return err
			}
			cutoff := time.Now().Add(-cloudBagReservationStaleAfter).Unix()
			for _, account := range accounts {
				ok, err := clearStaleCloudBagReservationTx(tx, account, cutoff)
				if err != nil {
					return err
				}
				if !ok {
					continue
				}
				if err := tx.Model(&CloudBagQuotaAccount{}).Where("id = ?", account.Id).
					UpdateColumn("reserved_bytes", 0).Error; err != nil {
					return err
				}
				cleared++
			}
			return nil
		})
	})
	if err != nil {
		return 0, err
	}
	return cleared, nil
}

// CollectCloudBagGarbage 删除无引用且超过宽限期的对象（行 + 磁盘文件）。
// 行删除与退额在同一事务；文件删除采用「原子隔离」两阶段协议：只把 canonical
// 原子 move 到 <dir>/.gc/<sha>，move 之后复查对象行，仍在册则还原、确无行才删隔离副本。
// 因此 canonical 永不被直接 Remove，消除「复查 → 并发上传 rename+登记 → Remove 删掉
// 在册文件」的 TOCTOU（对象按内容寻址、路径固定）。与上传「登记先于发布」共同维持
// 不变式 I1：行存在 ⇒ 文件最终存在。
//
// 宽限期内 ref_count=0 的对象是「已上传但尚未成版本」的正常状态，不能回收；
// 事务内复查 version_files 无引用后才删除。
//
// 受害者判据同时尊重复用加注（cloudbag_claim.go）：初选要求 touched_at 已过宽限期
// （dedup 复用方 ClaimCloudBagObject 会刷新 touched_at，保证其「已应答成功」的
// 对象在宽限期内不被回收）；事务内复查除 ref_count=0 外还要求 touch_seq 与初选值
// 一致——初选之后发生的加注会改变 touch_seq，本轮必须放弃该受害者。否则
// 「dedup 读到行 → GC 删行 → dedup 发布并应答」仍会留下「应答成功但行已亡」。
func CollectCloudBagGarbage(db *gorm.DB, objectDir string, grace time.Duration) (int, error) {
	return collectCloudBagGarbage(db, objectDir, grace, nil, nil)
}

// collectCloudBagGarbage 是 CollectCloudBagGarbage 的实现。两个钩子仅为回归测试注入
// 并发交错，生产路径传 nil：
//   - afterVictims：受害者初选完成、行锁复查（FOR UPDATE）之前——并发 dedup 加注改变
//     touch_seq 后，事务内复查必须放弃该受害者；
//   - afterQuarantine：canonical 已移入隔离区、行复查之前（参数为该 sha）。
//
// 行删除事务整体包在 RetryCloudBagLockConflict 内：死锁/锁等待超时/SQLite 快照冲突
// 都会整笔回滚，可安全重放；真正错误原样返回。
func collectCloudBagGarbage(db *gorm.DB, objectDir string, grace time.Duration, afterQuarantine func(sha string), afterVictims func()) (int, error) {
	cutoff := time.Now().Add(-grace).Unix()
	type victim struct {
		Id          int
		SHA256      string
		Size        int64
		OwnerUserId int
		TouchSeq    int64
	}
	var victims []victim
	err := RetryCloudBagLockConflict(4, func() error {
		victims = nil
		return db.Transaction(func(tx *gorm.DB) error {
			// touched_at 为复用加注时间（0=从未加注，迁移前既有行保持旧语义）：
			// 只有「从未被 dedup 复用」或「上次复用已过宽限期」的对象才是受害者。
			if err := tx.Model(&CloudBagObject{}).
				Where("ref_count = 0 AND created_at < ? AND touched_at < ?", cutoff, cutoff).
				Find(&victims).Error; err != nil {
				return err
			}
			if len(victims) == 0 {
				return nil
			}
			ids := make([]int, 0, len(victims))
			selectedSeq := make(map[int]int64, len(victims))
			for _, v := range victims {
				ids = append(ids, v.Id)
				selectedSeq[v.Id] = v.TouchSeq
			}
			if afterVictims != nil {
				afterVictims()
			}
			// 事务内复查：并发推版本可能刚把 ref_count 提上去、并发 dedup 可能刚加注
			// （touch_seq+1），都以锁内读为准。加锁固定按 id 升序——推版本事务对
			// cloudbag_objects 的 ref_count 自增也是升序（cloudbag_version_commit.go），
			// 两边锁序一致，消除行级锁交叉死锁面（MariaDB 死锁检测可自愈，但确定性
			// 锁序让它不再发生）。
			var live []CloudBagObject
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("id IN ?", ids).Order("id").Find(&live).Error; err != nil {
				return err
			}
			stillVictims := make([]victim, 0, len(victims))
			for _, object := range live {
				if object.RefCount == 0 && object.TouchSeq == selectedSeq[object.Id] {
					stillVictims = append(stillVictims, victim{Id: object.Id, SHA256: object.SHA256, Size: object.Size, OwnerUserId: object.OwnerUserId, TouchSeq: object.TouchSeq})
				}
			}
			if len(stillVictims) == 0 {
				victims = nil
				return nil
			}
			victims = stillVictims
			finalIDs := make([]int, 0, len(victims))
			for _, v := range victims {
				finalIDs = append(finalIDs, v.Id)
			}
			// version_files 引用复查：ref_count 与引用清单不一致时以清单为准。
			var referenced int64
			if err := tx.Model(&CloudBagVersionFile{}).Where("object_id IN ?", finalIDs).Limit(1).Count(&referenced).Error; err != nil {
				return err
			}
			if referenced > 0 {
				victims = nil
				return nil
			}
			if err := tx.Where("id IN ?", finalIDs).Delete(&CloudBagObject{}).Error; err != nil {
				return err
			}
			for _, v := range victims {
				// 账本留痕 + 归还实占；失败即回滚整批（文件还未删除，无半删状态）。
				if err := ReleaseCloudBagQuotaTx(tx, v.OwnerUserId, v.Size); err != nil {
					return err
				}
			}
			return nil
		})
	})
	if err != nil {
		return 0, err
	}
	if len(victims) == 0 {
		return 0, nil
	}
	removed := 0
	for _, v := range victims {
		if !validCloudBagObjectSHA(v.SHA256) {
			continue
		}
		// 文件删除的原子提交点：只把 canonical 原子 move 到隔离区，绝不直接 Remove
		// canonical。move 失败（文件已不在/权限）即跳过、不触碰 canonical，留给孤儿
		// 回收与恢复扫描兜底。
		quarantine := cloudBagQuarantinePath(objectDir, v.SHA256)
		if err := quarantineCloudBagBlob(objectDir, v.SHA256); err != nil {
			continue
		}
		// 仅测试注入：canonical 已原子移入隔离区、行复查之前（此时 canonical 缺失、
		// 隔离副本存在）。生产 nil。
		if afterQuarantine != nil {
			afterQuarantine(v.SHA256)
		}
		// move 之后复查对象行：并发上传若已重新登记同 sha，则还原隔离文件；读失败同样
		// 保守还原。此后的判定均可回滚，canonical 不再被本函数直接删除。
		registered, checkErr := cloudBagObjectRegistered(db, v.SHA256)
		if checkErr != nil || registered {
			restoreCloudBagQuarantine(quarantine, cloudBagObjectPath(objectDir, v.SHA256))
			continue
		}
		if err := os.Remove(quarantine); err == nil {
			removed++
		}
	}
	return removed, nil
}

// cloudBagObjectRegistered 复查某 sha 当前是否仍有对象行（隔离文件后的并发复查）。
func cloudBagObjectRegistered(db *gorm.DB, sha string) (bool, error) {
	var count int64
	if err := db.Model(&CloudBagObject{}).Where("sha256 = ?", sha).Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

// cloudBagQuarantineDir 是对象隔离区目录名，与 <dir>/<sha[:2]>/<sha[2:]> 的对象桶结构隔离：
// 目录名长度 3、非 2 位小写十六进制，天然被 CollectCloudBagOrphanBlobs 的桶过滤跳过；
// CleanCloudBagTempFiles 只处理顶层 .upload-/.export- 前缀文件，也不会误清。
const cloudBagQuarantineDir = ".gc"

// cloudBagQuarantinePath 返回某 sha 的隔离区路径 <dir>/.gc/<sha>。
func cloudBagQuarantinePath(dir, sha string) string {
	return filepath.Join(dir, cloudBagQuarantineDir, sha)
}

// validCloudBagObjectSHA 判断 64 位小写十六进制摘要（路径切片前的强制校验）。
func validCloudBagObjectSHA(sha string) bool {
	return len(sha) == 64 && isLowerHexString(sha)
}

// quarantineCloudBagBlob 把 canonical 对象原子移入隔离区。canonical 不存在或同卷 rename
// 失败即返回错误，调用方据此跳过（绝不改写 canonical）。路径仅由服务端 sha 推导。
func quarantineCloudBagBlob(dir, sha string) error {
	quarantine := cloudBagQuarantinePath(dir, sha)
	if err := os.MkdirAll(filepath.Dir(quarantine), 0o700); err != nil {
		return err
	}
	return os.Rename(cloudBagObjectPath(dir, sha), quarantine)
}

// restoreCloudBagQuarantine 把隔离文件还原到 canonical。canonical 已被并发上传重建时，
// 删除隔离副本即可（同 sha 内容逐字节相同，保留任一）。
func restoreCloudBagQuarantine(quarantine, canonical string) {
	if _, err := os.Lstat(canonical); err == nil {
		_ = os.Remove(quarantine)
		return
	}
	if err := os.MkdirAll(filepath.Dir(canonical), 0o700); err != nil {
		return
	}
	_ = os.Rename(quarantine, canonical)
}

// CollectCloudBagOrphanBlobs 回收「磁盘上有文件、cloudbag_objects 表无对应行」的孤儿 blob。
// 触发路径真实存在：上传在 os.Rename 落盘之后、对象登记事务失败时
// （internal/httpapi/cloudbag_object.go 明确「不删除盘上文件」，避免误删并发同 sha 的文件），
// 该文件既不匹配 .upload-*/.export-* 前缀（CleanCloudBagTempFiles 只管顶层临时文件），
// 也不在任何表行里（CollectCloudBagGarbage 只按 cloudbag_objects 行遍历），会永久占盘。
// 对象路径为 <dir>/<sha[:2]>/<sha[2:]>（cloudBagObjectPath），因此这里按目录结构独立扫描。
//
// 在册 sha 先按行集合廉价前置过滤、直接跳过、不触碰文件：预览（cloudbag_object.go:390-398）、
// 导出（:483-494）、提交期 P-3（cloudbag_content.go:64-83）、manifest 读取
// （cloudbag_manifest.go:14-22）都直读 canonical，移动在册文件会制造瞬时「对象文件缺失」。
// 对未登记候选才走隔离协议：先 move 到 .gc、再后置复查对象行（复用同一
// cloudBagObjectRegistered），仍在册则还原——前置过滤消除常见路径扰动，后置复查消除
// Pluck 与删除之间的 TOCTOU。ModTime 宽限期过滤（跳过在途上传/刚落盘对象）保持不变。
func CollectCloudBagOrphanBlobs(db *gorm.DB, objectDir string, grace time.Duration) int {
	return collectCloudBagOrphanBlobs(db, objectDir, grace, nil)
}

// collectCloudBagOrphanBlobs 是 CollectCloudBagOrphanBlobs 的实现。afterQuarantine 仅为回归
// 测试注入「文件已移入隔离区、行复查之前」的并发交错而保留（参数为该 sha），生产传 nil。
func collectCloudBagOrphanBlobs(db *gorm.DB, objectDir string, grace time.Duration, afterQuarantine func(sha string)) int {
	var shas []string
	if err := db.Model(&CloudBagObject{}).Pluck("sha256", &shas).Error; err != nil {
		return 0
	}
	known := make(map[string]struct{}, len(shas))
	for _, sha := range shas {
		known[strings.ToLower(sha)] = struct{}{}
	}
	cutoff := time.Now().Add(-grace)
	buckets, err := os.ReadDir(objectDir)
	if err != nil {
		return 0
	}
	removed := 0
	for _, bucket := range buckets {
		bucketName := bucket.Name()
		if !bucket.IsDir() || len(bucketName) != 2 || !isLowerHexString(bucketName) {
			continue
		}
		files, err := os.ReadDir(filepath.Join(objectDir, bucketName))
		if err != nil {
			continue
		}
		for _, file := range files {
			if file.IsDir() {
				continue
			}
			sha := bucketName + file.Name()
			if !validCloudBagObjectSHA(sha) {
				continue
			}
			// 在册对象：廉价前置过滤，直接保留、不移动文件。
			if _, ok := known[sha]; ok {
				continue
			}
			info, err := file.Info()
			if err != nil || info.ModTime().After(cutoff) {
				continue
			}
			quarantine := cloudBagQuarantinePath(objectDir, sha)
			if err := quarantineCloudBagBlob(objectDir, sha); err != nil {
				continue
			}
			// 仅测试注入：文件已原子移入隔离区、行复查之前（canonical 缺失、隔离副本存在）。
			if afterQuarantine != nil {
				afterQuarantine(sha)
			}
			registered, checkErr := cloudBagObjectRegistered(db, sha)
			if checkErr != nil || registered {
				restoreCloudBagQuarantine(quarantine, cloudBagObjectPath(objectDir, sha))
				continue
			}
			if err := os.Remove(quarantine); err == nil {
				removed++
			}
		}
	}
	return removed
}

// isLowerHexString 判断是否全为小写十六进制字符（对象名由 sha256 派生，非此形态一律跳过）。
func isLowerHexString(value string) bool {
	for _, c := range value {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return value != ""
}

// RecoverCloudBagQuarantines 清理崩溃/异常遗留的隔离区文件，是隔离删除协议的收尾扫描：
//   - .gc 内条目名先强制校验 64 位小写十六进制——cloudBagObjectPath 直接 sha[:2]/sha[2:]
//     切片（无长度校验），非法短名会越界 panic；本函数跑在清理协程，panic 会终止整个进程；
//   - 有对象行 → 还原 canonical（canonical 已被并发上传重建则删隔离副本）；
//   - 无对象行 → 删除隔离副本。
//
// 返回处理（还原或删除）的条目数；非法条目跳过并记日志。幂等，多实例并发执行安全；
// 行读取失败时保留隔离副本、下次扫描重试，绝不误删。
func RecoverCloudBagQuarantines(db *gorm.DB, objectDir string) int {
	dir := filepath.Join(objectDir, cloudBagQuarantineDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	handled := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		sha := entry.Name()
		if !validCloudBagObjectSHA(sha) {
			slog.Warn("跳过非法云书包隔离条目", "name", sha)
			continue
		}
		quarantine := filepath.Join(dir, sha)
		registered, checkErr := cloudBagObjectRegistered(db, sha)
		if checkErr != nil {
			continue
		}
		if registered {
			restoreCloudBagQuarantine(quarantine, cloudBagObjectPath(objectDir, sha))
		} else if err := os.Remove(quarantine); err != nil {
			continue
		}
		handled++
	}
	return handled
}

// CleanCloudBagTempFiles 删除超过宽限期仍未落位的临时上传/导出文件。
func CleanCloudBagTempFiles(objectDir string, grace time.Duration) int {
	entries, err := os.ReadDir(objectDir)
	if err != nil {
		return 0
	}
	cutoff := time.Now().Add(-grace)
	removed := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || (!strings.HasPrefix(name, ".upload-") && !strings.HasPrefix(name, ".export-")) {
			continue
		}
		if info, err := entry.Info(); err != nil || info.ModTime().After(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(objectDir, name)); err == nil {
			removed++
		}
	}
	return removed
}

// cloudBagObjectPath 由 sha256 推导对象磁盘路径：<dir>/<sha[0:2]>/<sha[2:]>。
// 调用方必须先校验 sha 是 64 位十六进制——路径绝不从客户端输入推导。
func cloudBagObjectPath(dir, sha string) string {
	return filepath.Join(dir, sha[:2], sha[2:])
}

// cloudBagObjectDirFor 测试与对账共用的目录构造（导出供 httpapi 使用）。
func CloudBagObjectPath(dir, sha string) (string, error) {
	if len(sha) != 64 {
		return "", fmt.Errorf("对象摘要无效")
	}
	for _, c := range sha {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return "", fmt.Errorf("对象摘要无效")
		}
	}
	return cloudBagObjectPath(dir, strings.ToLower(sha)), nil
}
