package store

import (
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"os"
	"path/filepath"
	"testing"
)

func TestDashboardIndependentSQLiteReadOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "isolated usage.sqlite")
	base, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if err := base.Exec("CREATE TABLE isolated_probe (id INTEGER PRIMARY KEY)").Error; err != nil {
		t.Fatal(err)
	}
	t.Setenv("COMMUNITY_DASHBOARD_LOG_SQL_DSN", "")
	t.Setenv("COMMUNITY_DASHBOARD_LOG_SQLITE_PATH", path)
	source, err := OpenDashboardLogSource(base)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	if !source.Independent {
		t.Fatal("not independent")
	}
	var count int64
	if err := source.DB.Table("isolated_probe").Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if err := source.DB.Exec("INSERT INTO isolated_probe(id) VALUES (?)", 1).Error; err == nil {
		t.Fatal("write accepted")
	}
	missing := filepath.Join(t.TempDir(), "missing.sqlite")
	t.Setenv("COMMUNITY_DASHBOARD_LOG_SQLITE_PATH", missing)
	if source, err := OpenDashboardLogSource(base); err == nil {
		source.Close()
		t.Fatal("missing source accepted")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("read-only source created a database", err)
	}
}
