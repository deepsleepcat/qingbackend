package store

import (
	"testing"

	"gorm.io/gorm/clause"
)

// TestInsertCloudBagObjectIfAbsentTx SQLite 口径：仅真实 INSERT 返回 (id,true)，
// 重复同 sha 返回 (0,false)，不覆盖既有行 owner，id 必属于本次新行。
func TestInsertCloudBagObjectIfAbsentTx(t *testing.T) {
	db := openTestSQLite(t)
	sha := cloudbagSHA("a0")
	inserted, err := InsertCloudBagObjectIfAbsentTx(db, CloudBagObject{
		SHA256: sha, Size: 7, ContentType: "text/plain", OwnerUserId: 7,
	})
	if err != nil || !inserted {
		t.Fatalf("首次插入应成功: inserted=%v err=%v", inserted, err)
	}
	id, err := CloudBagObjectIDBySHA(db, sha)
	if err != nil || id <= 0 {
		t.Fatalf("首次插入必须能回读真实主键: id=%d err=%v", id, err)
	}
	var stored CloudBagObject
	if err := db.First(&stored, id).Error; err != nil {
		t.Fatalf("返回主键必须可定位本行: %v", err)
	}
	if stored.SHA256 != sha || stored.OwnerUserId != 7 || stored.CreatedAt <= 0 {
		t.Fatalf("新行内容错误: %+v", stored)
	}
	if stored.RefCount != 0 || stored.TouchSeq != 0 || stored.TouchedAt != 0 {
		t.Fatalf("默认列应为 0: %+v", stored)
	}
	// 同 sha 不同 owner：重复必须 inserted=false 且不返回任何既有行主键。
	dupInserted, err := InsertCloudBagObjectIfAbsentTx(db, CloudBagObject{
		SHA256: sha, Size: 7, ContentType: "text/plain", OwnerUserId: 8,
	})
	if err != nil || dupInserted {
		t.Fatalf("重复插入必须 (false,nil)，实际 inserted=%v err=%v", dupInserted, err)
	}
	var count int64
	if err := db.Model(&CloudBagObject{}).Where("sha256 = ?", sha).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("对象行必须唯一，实际 %d", count)
	}
	if err := db.First(&stored, id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.OwnerUserId != 7 {
		t.Fatalf("既有行 owner 不得被重复插入覆盖，实际 %d", stored.OwnerUserId)
	}
	// GORM OnConflict DoNothing 在同一引擎的口径（跨引擎一致性锚点）。
	gormDup := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&CloudBagObject{
		SHA256: sha, Size: 7, ContentType: "text/plain", OwnerUserId: 9,
	})
	if gormDup.Error != nil || gormDup.RowsAffected != 0 {
		t.Fatalf("SQLite 重复 OnConflict DoNothing 应 RowsAffected=0，实际 rows=%d err=%v", gormDup.RowsAffected, gormDup.Error)
	}
}
