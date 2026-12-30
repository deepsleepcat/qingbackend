package store

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	mysqlDriver "github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
)

func TestCloudBagPathKeyProductRules(t *testing.T) {
	for _, fixture := range []struct {
		a, b string
		same bool
	}{
		{"A.ini", "a.ini", true}, {"İ.ini", "i.ini", true}, {"É.ini", "é.ini", true},
		{"é.ini", "e.ini", false}, {"ß.ini", "ss.ini", false}, {"Σ.ini", "σ.ini", true},
		{"ς.ini", "σ.ini", false}, {"K.ini", "k.ini", true}, {"e\u0301.ini", "é.ini", false},
	} {
		if same := bytes.Equal(CloudBagPathKey(fixture.a), CloudBagPathKey(fixture.b)); same != fixture.same {
			t.Errorf("%q/%q: same=%v", fixture.a, fixture.b, same)
		}
	}
}

func assertCloudBagPathStorage(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, path := range []string{"é.ini", "e.ini", "ß.ini", "ss.ini", strings.Repeat("😀", 196) + ".ini", strings.Repeat("a", 192) + "1.ini", strings.Repeat("a", 192) + "2.ini"} {
		file := CloudBagVersionFile{VersionId: 1, Path: path, ObjectId: 1, SHA256: "x"}
		if err := db.Create(&file).Error; err != nil {
			t.Fatalf("legal distinct path %q: %v", path, err)
		}
	}
	if err := db.Create(&CloudBagVersionFile{VersionId: 1, Path: "É.ini", ObjectId: 1, SHA256: "x"}).Error; err == nil {
		t.Fatal("simple lowercase duplicate accepted")
	}
	var files []CloudBagVersionFile
	if err := db.Order("path").Find(&files).Error; err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if !bytes.Equal(file.PathKey, CloudBagPathKey(file.Path)) {
			t.Fatalf("unfilled key: %q", file.Path)
		}
	}
	raw := `{"description":"` + strings.Repeat("x", 70000) + `"}`
	version := CloudBagVersion{RepoId: 1, VersionNo: 1, ManifestHash: "x", ManifestJSON: raw, Message: "large bounded manifest"}
	if err := db.Create(&version).Error; err != nil {
		t.Fatal(err)
	}
	var loaded CloudBagVersion
	if err := db.First(&loaded, version.Id).Error; err != nil || loaded.ManifestJSON != raw {
		t.Fatal("manifest truncated or unreadable")
	}
}

func TestCloudBagBinaryPathStorageSQLite(t *testing.T) {
	assertCloudBagPathStorage(t, openTestSQLite(t))
}

func createLegacyCloudBagFiles(t *testing.T, db *gorm.DB, paths []string) {
	t.Helper()
	if err := db.Migrator().DropTable(&CloudBagVersionFile{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("CREATE TABLE cloudbag_version_files (id INTEGER PRIMARY KEY, version_id INTEGER NOT NULL, path VARCHAR(512) NOT NULL, object_id INTEGER NOT NULL, size BIGINT NOT NULL, sha256 VARCHAR(64) NOT NULL)").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("CREATE UNIQUE INDEX idx_cloudbag_vfile_version_path ON cloudbag_version_files (version_id,path)").Error; err != nil {
		t.Fatal(err)
	}
	for i, path := range paths {
		if err := db.Exec("INSERT INTO cloudbag_version_files (id,version_id,path,object_id,size,sha256) VALUES (?,1,?,1,1,'x')", i+1, path).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func TestCloudBagLegacyPathMigration(t *testing.T) {
	db := openTestSQLite(t)
	createLegacyCloudBagFiles(t, db, []string{"É.ini", "e.ini", strings.Repeat("😀", 196) + ".ini"})
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	var files []CloudBagVersionFile
	if err := db.Find(&files).Error; err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if !bytes.Equal(file.PathKey, CloudBagPathKey(file.Path)) {
			t.Fatalf("legacy row %d not backfilled", file.Id)
		}
	}
	if db.Migrator().HasIndex(&CloudBagVersionFile{}, "idx_cloudbag_vfile_version_path") {
		t.Fatal("old collation-dependent constraint remains")
	}
	if !db.Migrator().HasIndex(&CloudBagVersionFile{}, "idx_cloudbag_vfile_version_key") {
		t.Fatal("binary constraint missing")
	}
	if err := Migrate(db); err != nil {
		t.Fatal("non-idempotent migration:", err)
	}
	if err := db.Create(&CloudBagVersionFile{VersionId: 1, Path: "é.ini", ObjectId: 1, SHA256: "x"}).Error; err == nil {
		t.Fatal("legacy duplicate accepted after migration")
	}
}

func TestCloudBagLegacyPathMigrationConflictPreservesRows(t *testing.T) {
	db := openTestSQLite(t)
	createLegacyCloudBagFiles(t, db, []string{"İ.ini", "i.ini"})
	if err := Migrate(db); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("expected migration conflict: %v", err)
	}
	var count int64
	db.Table("cloudbag_version_files").Count(&count)
	if count != 2 || db.Migrator().HasColumn(&CloudBagVersionFile{}, "PathKey") || !db.Migrator().HasIndex(&CloudBagVersionFile{}, "idx_cloudbag_vfile_version_path") {
		t.Fatal("conflict changed legacy data/schema")
	}
}

func TestCloudBagPathMigrationInterruptedStages(t *testing.T) {
	for _, stage := range []string{"column_added", "partial_backfill", "index_created", "old_index_removed"} {
		t.Run(stage, func(t *testing.T) {
			db := openTestSQLite(t)
			createLegacyCloudBagFiles(t, db, []string{"É.ini", "beta.ini", "İ.ini"})
			if err := db.Exec("ALTER TABLE cloudbag_version_files ADD COLUMN path_key BLOB NULL").Error; err != nil {
				t.Fatal(err)
			}
			if stage != "column_added" {
				if err := db.Table("cloudbag_version_files").Where("id = 1").Update("path_key", CloudBagPathKey("É.ini")).Error; err != nil {
					t.Fatal(err)
				}
			}
			if stage == "index_created" || stage == "old_index_removed" {
				if err := prepareCloudBagPathKeys(db); err != nil {
					t.Fatal(err)
				}
				if err := db.AutoMigrate(&CloudBagVersionFile{}); err != nil {
					t.Fatal(err)
				}
			}
			if stage == "index_created" && !db.Migrator().HasIndex(&CloudBagVersionFile{}, "idx_cloudbag_vfile_version_path") {
				if err := db.Exec("CREATE UNIQUE INDEX idx_cloudbag_vfile_version_path ON cloudbag_version_files (version_id,path)").Error; err != nil {
					t.Fatal(err)
				}
			}
			if stage == "old_index_removed" && db.Migrator().HasIndex(&CloudBagVersionFile{}, "idx_cloudbag_vfile_version_path") {
				if err := db.Migrator().DropIndex(&CloudBagVersionFile{}, "idx_cloudbag_vfile_version_path"); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < 2; i++ {
				if err := Migrate(db); err != nil {
					t.Fatalf("resume %s pass%d: %v", stage, i, err)
				}
			}
			var files []CloudBagVersionFile
			if err := db.Find(&files).Error; err != nil || len(files) != 3 {
				t.Fatal("legacy rows lost", err)
			}
			for _, file := range files {
				if !bytes.Equal(file.PathKey, CloudBagPathKey(file.Path)) {
					t.Fatalf("unfinished key %d", file.Id)
				}
			}
			ready, err := cloudBagPathKeysReady(db)
			if err != nil || !ready {
				t.Fatalf("migration completion marker: %v %v", ready, err)
			}
		})
	}
}

func TestCloudBagCompletedPathMigrationSkipsHistoricalReads(t *testing.T) {
	db := openTestSQLite(t)
	if err := db.Create(&CloudBagVersionFile{VersionId: 1, Path: "A.ini", ObjectId: 1, SHA256: "x"}).Error; err != nil {
		t.Fatal(err)
	}
	reads := 0
	if err := db.Callback().Query().Before("gorm:query").Register("regression_no_history_read", func(tx *gorm.DB) {
		if tx.Statement.Table == "cloudbag_version_files" {
			reads++
			tx.AddError(fmt.Errorf("historical files must not be scanned"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	defer db.Callback().Query().Remove("regression_no_history_read")
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	if reads != 0 {
		t.Fatalf("completed migration scanned historical files %d times", reads)
	}
}

func TestCloudBagLegacyPathMigrationConflictAcrossBatches(t *testing.T) {
	db := openTestSQLite(t)
	paths := make([]string, 202)
	paths[0] = "İ.ini"
	for i := 1; i < 201; i++ {
		paths[i] = fmt.Sprintf("file%04d.ini", i)
	}
	paths[201] = "i.ini"
	createLegacyCloudBagFiles(t, db, paths)
	if err := Migrate(db); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("cross-batch duplicate missed: %v", err)
	}
	var count int64
	db.Table("cloudbag_version_files").Count(&count)
	if count != 202 || db.Migrator().HasColumn(&CloudBagVersionFile{}, "PathKey") {
		t.Fatal("conflict changed rows or schema")
	}
}

func TestCloudBagLegacyPathMigrationBatchBound(t *testing.T) {
	db := openTestSQLite(t)
	paths := make([]string, 451)
	for i := range paths {
		paths[i] = fmt.Sprintf("file%04d.ini", i)
	}
	createLegacyCloudBagFiles(t, db, paths)
	var largest int64
	if err := db.Callback().Query().After("gorm:query").Register("regression_batch_bound", func(tx *gorm.DB) {
		if tx.Statement.Table == "cloudbag_version_files" && tx.RowsAffected > largest {
			largest = tx.RowsAffected
		}
	}); err != nil {
		t.Fatal(err)
	}
	defer db.Callback().Query().Remove("regression_batch_bound")
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	if largest > 200 {
		t.Fatalf("unbounded migration query loaded %d rows", largest)
	}
}

// Opt-in: CLOUD_BAG_MARIADB_TEST_DSN points to a reachable MariaDB account with
// CREATE/DROP DATABASE privileges. Only a fresh cloudbag_test_<timestamp> schema
// is migrated and removed; no server installation or existing schema mutation.
func TestCloudBagMariaDBStorageAndMigration(t *testing.T) {
	dsn := os.Getenv("CLOUD_BAG_MARIADB_TEST_DSN")
	if dsn == "" {
		t.Skip("CLOUD_BAG_MARIADB_TEST_DSN unset; MariaDB untested")
	}
	cfg, err := mysqlDriver.ParseDSN(dsn)
	if err != nil {
		t.Fatal("invalid MariaDB test DSN")
	}
	cfg.ParseTime = true
	admin, err := openMySQL(cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	adminSQL, _ := admin.DB()
	defer adminSQL.Close()
	schema := fmt.Sprintf("cloudbag_test_%d", time.Now().UnixNano())
	if err := admin.Exec("CREATE DATABASE `" + schema + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci").Error; err != nil {
		t.Fatal(err)
	}
	defer admin.Exec("DROP DATABASE `" + schema + "`")
	cfg.DBName = schema
	db, err := openMySQL(cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	defer sqlDB.Close()
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	assertCloudBagPathStorage(t, db)
	var indexes []struct {
		ColumnName string
		SubPart    *int
		NonUnique  int
	}
	if err := db.Raw("SELECT COLUMN_NAME, SUB_PART, NON_UNIQUE FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = 'cloudbag_version_files' AND INDEX_NAME = 'idx_cloudbag_vfile_version_key' ORDER BY SEQ_IN_INDEX", schema).Scan(&indexes).Error; err != nil {
		t.Fatal(err)
	}
	if len(indexes) != 2 || indexes[0].ColumnName != "version_id" || indexes[1].ColumnName != "path_key" || indexes[1].SubPart != nil || indexes[1].NonUnique != 0 {
		t.Fatalf("incomplete binary unique index: %+v", indexes)
	}
	createLegacyCloudBagFiles(t, db, []string{"É.ini", "beta.ini", "ß.ini", "end.ini"})
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(db); err != nil {
		t.Fatal("non-idempotent MariaDB migration:", err)
	}
	var files []CloudBagVersionFile
	if err := db.Find(&files).Error; err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if !bytes.Equal(file.PathKey, CloudBagPathKey(file.Path)) {
			t.Fatalf("legacy key missing: %d", file.Id)
		}
	}
}
