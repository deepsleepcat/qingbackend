package store

import (
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"testing"
)

func TestDashboardLayoutIsolationAndFailure(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	defer sqlDB.Close()
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(DashboardModels()...); err != nil {
		t.Fatal(err)
	}
	if db.Migrator().HasTable("users") || db.Migrator().HasTable("logs") || db.Migrator().HasTable("dashboard_usage_events") {
		t.Fatal("community migration owns gateway tables")
	}
	if err := PutDashboardLayout(db, 17, 1, []string{"tokens", "balance"}); err != nil {
		t.Fatal(err)
	}
	_, slots, found, err := GetDashboardLayout(db, 91)
	if err != nil || found || slots[0] != "balance" {
		t.Fatalf("other account inherited layout: %v %v %v", slots, found, err)
	}
	_, slots, found, err = GetDashboardLayout(db, 17)
	if err != nil || !found || slots[0] != "tokens" {
		t.Fatal("saved layout missing")
	}
	if PutDashboardLayout(db, 17, 1, []string{"foreign", "tokens"}) == nil {
		t.Fatal("accepted foreign slot")
	}
	if err := db.Migrator().DropTable(&CommunityDashboardLayout{}); err != nil {
		t.Fatal(err)
	}
	if PutDashboardLayout(db, 17, 1, []string{"balance", "tokens"}) == nil {
		t.Fatal("write failure swallowed")
	}
	if _, _, _, err := GetDashboardLayout(db, 17); err == nil {
		t.Fatal("read failure swallowed")
	}
}
