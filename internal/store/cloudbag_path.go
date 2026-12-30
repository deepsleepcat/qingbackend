package store

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"gorm.io/gorm"
)

// CloudBagPathKey uses Unicode simple lowercase, then binary UTF-8 equality.
// No accent removal, normalization or multi-character folding (ß != ss).
func CloudBagPathKey(path string) []byte { return []byte(strings.ToLower(path)) }

func (file *CloudBagVersionFile) BeforeSave(_ *gorm.DB) error {
	if !validCloudBagStoredPath(file.Path) {
		return fmt.Errorf("invalid cloud bag path")
	}
	file.PathKey = CloudBagPathKey(file.Path)
	return nil
}

func validCloudBagStoredPath(path string) bool {
	return utf8.ValidString(path) && path != "" && utf8.RuneCountInString(path) <= 200
}

// A full NOT NULL binary index with no legacy index marks completed backfill.
// Completed databases never scan historical files again at startup.
func cloudBagPathKeysReady(db *gorm.DB) (bool, error) {
	m := db.Migrator()
	if !m.HasIndex(&CloudBagVersionFile{}, "idx_cloudbag_vfile_version_key") || m.HasIndex(&CloudBagVersionFile{}, "idx_cloudbag_vfile_version_path") {
		return false, nil
	}
	columns, err := m.ColumnTypes(&CloudBagVersionFile{})
	if err != nil {
		return false, err
	}
	for _, column := range columns {
		if column.Name() == "path_key" {
			nullable, known := column.Nullable()
			return known && !nullable, nil
		}
	}
	return false, nil
}

func prepareCloudBagPathKeys(db *gorm.DB) error {
	if !db.Migrator().HasTable(&CloudBagVersionFile{}) {
		return nil
	}
	ready, err := cloudBagPathKeysReady(db)
	if err != nil || ready {
		return err
	}
	if err := checkCloudBagLegacyPaths(db); err != nil {
		return err
	}
	if !db.Migrator().HasColumn(&CloudBagVersionFile{}, "PathKey") {
		columnType := "BLOB"
		if db.Dialector.Name() == "mysql" {
			columnType = "VARBINARY(800)"
		}
		if err := db.Exec("ALTER TABLE cloudbag_version_files ADD COLUMN path_key " + columnType + " NULL").Error; err != nil {
			return err
		}
	}
	return backfillCloudBagPathKeys(db)
}

// Keyset batches retain at most 200 rows plus one version's <=5000 keys.
// Validation precedes all mutations, including when resuming partial DDL.
func checkCloudBagLegacyPaths(db *gorm.DB) error {
	version, id, current := -1, 0, -1
	seen := make(map[string]int)
	for {
		var batch []CloudBagVersionFile
		if err := db.Select("id, version_id, path").Where("version_id > ? OR (version_id = ? AND id > ?)", version, version, id).Order("version_id, id").Limit(200).Find(&batch).Error; err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		for _, file := range batch {
			if file.VersionId != current {
				current = file.VersionId
				seen = make(map[string]int)
			}
			if !validCloudBagStoredPath(file.Path) {
				return fmt.Errorf("cloud bag path migration: invalid path in row %d", file.Id)
			}
			key := string(CloudBagPathKey(file.Path))
			if previous, exists := seen[key]; exists {
				return fmt.Errorf("cloud bag path migration conflict: version %d rows %d and %d", file.VersionId, previous, file.Id)
			}
			if len(seen) >= 5000 {
				return fmt.Errorf("cloud bag path migration: version %d exceeds 5000 files", file.VersionId)
			}
			seen[key] = file.Id
			version, id = file.VersionId, file.Id
		}
	}
}

func backfillCloudBagPathKeys(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		var files []CloudBagVersionFile
		return tx.Select("id, path").FindInBatches(&files, 200, func(batch *gorm.DB, _ int) error {
			for _, file := range files {
				if err := batch.Table("cloudbag_version_files").Where("id = ?", file.Id).Update("path_key", CloudBagPathKey(file.Path)).Error; err != nil {
					return err
				}
			}
			return nil
		}).Error
	})
}

// Remove the obsolete constraint only after the replacement exists.
func finishCloudBagPathKeys(db *gorm.DB) error {
	if db.Dialector.Name() == "mysql" {
		var column struct{ CollationName string }
		if err := db.Raw("SELECT COLLATION_NAME FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'cloudbag_version_files' AND COLUMN_NAME = 'path'").Scan(&column).Error; err != nil {
			return err
		}
		if column.CollationName != "utf8mb4_bin" {
			if err := db.Exec("ALTER TABLE cloudbag_version_files MODIFY path VARCHAR(512) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL").Error; err != nil {
				return err
			}
		}
	}
	if !db.Migrator().HasIndex(&CloudBagVersionFile{}, "idx_cloudbag_vfile_version_key") {
		return fmt.Errorf("cloud bag binary path index missing")
	}
	if db.Migrator().HasIndex(&CloudBagVersionFile{}, "idx_cloudbag_vfile_version_path") {
		return db.Migrator().DropIndex(&CloudBagVersionFile{}, "idx_cloudbag_vfile_version_path")
	}
	return nil
}
