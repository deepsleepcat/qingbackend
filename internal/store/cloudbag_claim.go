package store

import (
	"errors"
	"time"

	"gorm.io/gorm"
)

// 云书包对象「复用加注」协议：用同一行上的原子条件写作为跨进程仲裁者。
//
// 背景（GC-CLOSURE.md 原 §6 P-4，已由 §10 关闭）：上传是「先登记行、后 rename 发布」。若 A 的发布
// 失败走补偿删行退额，而 B 的 dedup 预检已读到 A 的行、但尚未 rename 发布
// canonical，则 A 的补偿会把行删掉并退额，B 随后仍发布并应答 deduplicated:true →
// 「应答成功但对象行已亡」。任何「读（COUNT/Lstat）再动作」都只能缩小窗口，读与
// 动作之间永远可插入并发写。
//
// 协议把双方串行化在同一行的原子写序列上：
//   - dedup 复用方在**发布与应答之前**先 ClaimCloudBagObject：单条 UPDATE
//     touch_seq+1、touched_at=now；RowsAffected=1 表示行存在且已加注；
//   - 发布失败补偿只删 touch_seq=0（从未被复用方加注）的行
//     （CompensateCloudBagObjectTx 的单条条件 DELETE，删行与退额同 RowsAffected 门控）；
//   - GC 受害者初选要求 touched_at 已过宽限期，事务内复查要求 touch_seq 与初选一致
//     （cloudbag_reconcile.go collectCloudBagGarbage）。
//
// 两个方向的交错都有确定结果：补偿先删行 → claim 影响 0 行 → 复用方回到登记路径
// 重建行（绝不未加注就应答成功）；claim 先加注 → 补偿 DELETE 影响 0 行 → 保留行与
// 计费（对象仍被复用方依赖，宽限后由 GC 归还）。SQLite 无行锁，由单写者/快照冲突
// 使交错事务保守失败（glebarez/sqlite 静默丢弃 FOR UPDATE）；MariaDB 由 InnoDB 行锁。

// ClaimCloudBagObject 对已存在的对象行做一次原子复用加注（id + sha 双重定位，走主键
// 访问路径）。返回 true 表示 RowsAffected=1：调用方（dedup 上传）必须在**发布文件与
// 应答成功之前**完成本调用；返回 false 表示该行已不存在（被并发补偿或 GC 删除），
// 调用方必须回落到新登记路径重建行，绝不能应答未加注的去重成功。
//
// 用主键而非 sha 唯一索引定位：补偿 DELETE、GC 复查/DELETE、推版本 ref_count 自增
// 全部按 id 取聚簇行锁；若 claim 走 sha 二级索引，InnoDB 先锁二级索引记录再锁聚簇行，
// 与「先锁聚簇行、再删二级索引记录」的 DELETE 形成相反锁序，并发时产生 1213 死锁
// （MariaDB 11.8 实测 4/40）。id 定位让所有对象行写入方的首锁统一为聚簇主键，从根上
// 消除该锁序环；残余锁竞争由调用方经 IsCloudBagRetryableError + 有界重试兜住。
func ClaimCloudBagObject(db *gorm.DB, id int, sha string) (bool, error) {
	if id <= 0 {
		return false, nil // 定位无效：按「行已不存在」处理，由调用方回落登记路径
	}
	result := db.Model(&CloudBagObject{}).
		Where("id = ? AND sha256 = ?", id, sha).
		UpdateColumns(map[string]any{
			"touch_seq":  gorm.Expr("touch_seq + 1"),
			"touched_at": time.Now().Unix(),
		})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

// CompensateCloudBagObjectTx 是上传「登记事务已提交、发布失败」的补偿判定：在单条
// 条件 DELETE 内原子完成「仍属本请求新建行」的判定与删除——主键精确、ref_count=0、
// touch_seq=0（未被任何 dedup 复用方加注）、且 cloudbag_version_files 无引用。
//
// 返回 true 表示确实删除了该行，调用方必须在同一事务内退实占；返回 false（行已
// 不存在/已被加注/已被版本清单引用/ref_count≠0）时既不删行也不退额。绝不使用
// 「先 COUNT/Lstat 再删除」：判定与删除是同一语句，并发 claim、版本引用与他处补偿
// 都无法插入两者之间（MariaDB 行锁；SQLite 单写者/快照冲突使事务保守失败）。
func CompensateCloudBagObjectTx(tx *gorm.DB, objectID int) (bool, error) {
	result := tx.Where(
		"id = ? AND ref_count = 0 AND touch_seq = 0 AND NOT EXISTS (SELECT 1 FROM "+CloudBagVersionFile{}.TableName()+" vf WHERE vf.object_id = cloudbag_objects.id)",
		objectID,
	).Delete(&CloudBagObject{})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

// InsertCloudBagObjectIfAbsentTx 原子插入对象行，返回 inserted：
// true 仅当本事务**真正插入了新行**；false 表示同 sha 已存在（并发去重），调用方不得
// 计费、不得补偿、不得绑定任何 objectID。
//
// SQL 固定、仅参数绑定（不拼接表名/列名/用户输入）。两个分支都返回标准 affected-rows：
//   - MariaDB/MySQL：`INSERT ... ON DUPLICATE KEY UPDATE id = id`——重复时不改任何列
//     （affected-rows=0），且**不使用 RETURNING**：MariaDB 的 `... RETURNING id` 会把
//     既有行主键回填给调用方，导致发布失败补偿错删他 owner 的行并退错账（E2E D-A）。
//   - SQLite：`INSERT ... ON CONFLICT(sha256) DO NOTHING`——重复时 changes()=0。
//
// 本函数只做 INSERT（写），不做任何一致读：调用方若还要在同一事务内更新配额账户，
// 必须先完成账户写，再用 CloudBagObjectIDBySHA 回读主键——否则先建立读视图会让随后
// 的账户 UPDATE 在 MariaDB 触发 1020（E2E D-B 的同类根因），重试预算内可能失败。
func InsertCloudBagObjectIfAbsentTx(tx *gorm.DB, object CloudBagObject) (bool, error) {
	const mysqlInsert = "INSERT INTO cloudbag_objects (sha256,size,content_type,owner_user_id,created_at) VALUES (?,?,?,?,?) ON DUPLICATE KEY UPDATE id = id"
	const sqliteInsert = "INSERT INTO cloudbag_objects (sha256,size,content_type,owner_user_id,created_at) VALUES (?,?,?,?,?) ON CONFLICT(sha256) DO NOTHING"
	statement := mysqlInsert
	if tx.Dialector.Name() == "sqlite" {
		statement = sqliteInsert
	}
	result := tx.Exec(statement, object.SHA256, object.Size, object.ContentType, object.OwnerUserId, time.Now().Unix())
	if result.Error != nil {
		return false, result.Error
	}
	if result.RowsAffected == 0 {
		return false, nil
	}
	if result.RowsAffected != 1 {
		return false, errors.New("云书包对象插入影响行数异常")
	}
	return true, nil
}

// CloudBagObjectIDBySHA 在同一事务内按 sha 自然键回读主键。必须在本事务所有配额写
// 完成之后调用：本事务刚插入该 sha 行，唯一索引保证无其他并发行，故此 id 必属于本次
// 真实 INSERT、owner 为本请求用户；同时避免在账户写之前建立一致读视图（MariaDB 1020）。
func CloudBagObjectIDBySHA(tx *gorm.DB, sha string) (int, error) {
	var id int
	if err := tx.Raw("SELECT id FROM cloudbag_objects WHERE sha256 = ?", sha).Scan(&id).Error; err != nil {
		return 0, err
	}
	if id <= 0 {
		return 0, errors.New("云书包对象插入后未能读取主键")
	}
	return id, nil
}
