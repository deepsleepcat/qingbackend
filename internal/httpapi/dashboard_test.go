package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"ohmytx/community/internal/store"
)

func TestDashboardSessionMappingAndUnauthorized(t *testing.T) {
	env := newTestEnv(t)
	env.seedUser(newTestUser(), newTestPwd(), 0, 0)
	registered := env.loginNewAccount(t, newTestUser(), newTestPwd())
	session, err := env.sessions.Validate(registered.Data.Token)
	if err != nil {
		t.Fatal(err)
	}
	if session.Id == registered.Data.User.Id {
		t.Fatal("fixture must distinguish session/business record ID and platform account ID")
	}
	if err := env.db.AutoMigrate(store.DashboardModels()...); err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	env.server.RegisterDashboardRoutes(router)
	if w := doJSON(t, router, http.MethodGet, "/api/community/dashboard/layout", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous accepted: %d", w.Code)
	}
	w := doJSON(t, router, http.MethodPut, "/api/community/dashboard/layout", `{"version":1,"slots":["tokens","balance"]}`, registered.Data.Token)
	if w.Code != http.StatusOK {
		t.Fatalf("save failed: %d %s", w.Code, w.Body.String())
	}
	_, slots, found, err := store.GetDashboardLayout(env.db, registered.Data.User.Id)
	if err != nil || !found || slots[0] != "tokens" {
		t.Fatal("layout not keyed by resolved platform account")
	}
	_, _, found, err = store.GetDashboardLayout(env.db, session.Id)
	if err != nil || found {
		t.Fatal("session/business record ID used as platform account")
	}
}

func TestDashboardNullZeroAndEstimate(t *testing.T) {
	zero := int64(0)
	estimated := int64(99)
	rows := []store.DashboardUsageEvent{{InputTokens: &zero, InputSource: "upstream", OutputTokens: &zero, OutputSource: "upstream"}, {InputTokens: &estimated, InputSource: "gateway_estimate"}, {}}
	result, err := dashboardAggregate(rows)
	if err != nil {
		t.Fatal(err)
	}
	if result.InputTokens == nil || *result.InputTokens != 0 || result.CacheReadTokens != nil || result.ExactRequestCount != 1 || result.FieldCoverage["inputTokens"].Coverage != "partial" {
		t.Fatalf("incorrect coverage: %+v", result)
	}
	if dashboardExactValue(&estimated, "gateway_estimate") != nil {
		t.Fatal("estimate leaked")
	}
	if rows[2].ReasoningEffort != nil {
		t.Fatal("history invented reasoning")
	}
}

func TestDashboardLayoutRejectsInvalidAndRetainsOrder(t *testing.T) {
	layout, err := dashboardDecodeLayout(strings.NewReader(`{"slots":["tokens","balance"],"version":1}`))
	if err != nil || layout.Slots[0] != "tokens" {
		t.Fatalf("%+v %v", layout, err)
	}
	for _, body := range []string{`{"version":1,"slots":["balance","balance"]}`, `{"version":1,"version":1,"slots":["balance","tokens"]}`, `{"version":1,"slots":["balance","tokens"],"userId":7}`} {
		if _, err := dashboardDecodeLayout(strings.NewReader(body)); err == nil {
			t.Fatal("accepted invalid layout")
		}
	}
}

func TestDashboardPlatformIDIsolation(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	defer sqlDB.Close()
	sqlDB.SetMaxOpenConns(1)
	// Only an isolated test database creates the gateway projection table.
	if err := db.AutoMigrate(&store.DashboardUsageEvent{}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	for _, row := range []store.DashboardUsageEvent{{ID: "platform", RequestID: "platform-call", UserID: 17, CreatedAt: now.Unix(), ModelName: "provider"}, {ID: "biz", RequestID: "biz-call", UserID: 91, CreatedAt: now.Unix(), ModelName: "other"}} {
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	window := dashboardMakeWindow(dashboardRange7d, now.Add(time.Second))
	logs, err := dashboardLogsFromEvents(db, 17, dashboardRange7d, window, now.Add(-time.Hour), now.Add(time.Hour), 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if logs.Total != 1 || len(logs.Items) != 1 || logs.Items[0].ID != "platform" {
		t.Fatalf("cross-account logs: %+v", logs)
	}
}

func TestDashboardLogsPaginationAndSourceIdentity(t *testing.T) {
	env := newTestEnv(t)
	otherID := env.seedUser(newTestUser(), newTestPwd(), 0, 0)
	registered := env.loginNewAccount(t, newTestUser(), newTestPwd())
	userID := registered.Data.User.Id

	// Only the separate ledger fixture has usage events; the account DB has the identity marker.
	logDB, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "dashboard-usage.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := logDB.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := logDB.AutoMigrate(&store.DashboardUsageEvent{}, &store.DashboardIdentityDomainMirror{}); err != nil {
		t.Fatal(err)
	}
	if err := env.db.AutoMigrate(&store.DashboardIdentityDomainMirror{}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	domain := store.DashboardIdentityDomainMirror{
		ID: "gateway", DomainID: "test-gateway-domain", UsageStartedAt: now.AddDate(0, 0, -30).Unix(),
	}
	for _, db := range []*gorm.DB{env.db, logDB} {
		marker := domain
		if err := db.Create(&marker).Error; err != nil {
			t.Fatal(err)
		}
	}

	tied := now.Add(-time.Hour)
	rows := []store.DashboardUsageEvent{
		{ID: "m-tied", UserID: userID, CreatedAt: tied.Unix()},
		{ID: "z-older", UserID: userID, CreatedAt: tied.Add(-time.Second).Unix()},
		{ID: "b-tied", UserID: userID, CreatedAt: tied.Unix()},
		{ID: "a-newer", UserID: userID, CreatedAt: tied.Add(time.Second).Unix()},
		{ID: "y-tied", UserID: userID, CreatedAt: tied.Unix()},
		{ID: "other-user", UserID: otherID, CreatedAt: tied.Unix()},
		{ID: "outside-window", UserID: userID, CreatedAt: now.AddDate(0, 0, -8).Unix()},
	}
	for i := range rows {
		rows[i].RequestID = "request-" + rows[i].ID
		rows[i].ModelName = "fixture-model"
	}
	if err := logDB.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	deps := env.deps
	deps.DashboardLogSource = func() (*store.DashboardLogSource, error) {
		return &store.DashboardLogSource{DB: logDB, Independent: true}, nil
	}
	server := newServer(deps)
	router := buildRouter(server)
	server.RegisterDashboardRoutes(router)
	const dashboard = "/api/community/dashboard"
	const logs = dashboard + "/logs"

	t.Run("matching_source", func(t *testing.T) {
		w := doJSON(t, router, http.MethodGet, dashboard, "", registered.Data.Token)
		var resp struct {
			Success bool          `json:"success"`
			Data    dashboardJSON `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || w.Code != http.StatusOK || !resp.Success ||
			resp.Data.Logs.Total != 5 || resp.Data.Usage.RequestCount != 5 {
			t.Fatalf("expected records from the matching ledger: status=%d body=%s decode err=%v", w.Code, w.Body.String(), err)
		}
	})

	t.Run("tied_timestamps", func(t *testing.T) {
		wantPages := [][]string{{"a-newer", "y-tied"}, {"m-tied", "b-tied"}, {"z-older"}, {}}
		for i, want := range wantPages {
			page := i + 1
			w := doJSON(t, router, http.MethodGet, fmt.Sprintf("%s?range=7d&page=%d&pageSize=2", logs, page), "", registered.Data.Token)
			var resp struct {
				Success bool              `json:"success"`
				Data    dashboardLogsJSON `json:"data"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || w.Code != http.StatusOK || !resp.Success {
				t.Fatalf("page %d: status=%d body=%s decode err=%v", page, w.Code, w.Body.String(), err)
			}
			data := resp.Data
			if data.Page != page || data.PageSize != 2 || data.Range != "7d" || data.Total != 5 || data.Items == nil {
				t.Fatalf("page %d: incorrect pagination metadata or missing items array: %+v", page, data)
			}
			ids := make([]string, 0, len(data.Items))
			for _, item := range data.Items {
				ids = append(ids, item.ID)
			}
			if !slices.Equal(ids, want) {
				t.Fatalf("page %d: IDs %v, want %v", page, ids, want)
			}
		}
	})

	for _, tc := range []struct {
		name   string
		marker *store.DashboardIdentityDomainMirror
	}{
		{"wrong_domain", &store.DashboardIdentityDomainMirror{ID: domain.ID, DomainID: "other-gateway-domain", UsageStartedAt: domain.UsageStartedAt}},
		{"wrong_coverage_start", &store.DashboardIdentityDomainMirror{ID: domain.ID, DomainID: domain.DomainID, UsageStartedAt: domain.UsageStartedAt + 1}},
		{"missing_marker", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := logDB.Delete(&store.DashboardIdentityDomainMirror{}, "id = ?", domain.ID).Error; err != nil {
				t.Fatal(err)
			}
			if tc.marker != nil {
				if err := logDB.Create(tc.marker).Error; err != nil {
					t.Fatal(err)
				}
			}
			// The ledger still contains this platform ID's rows, but an unverified source must not expose them.
			for _, path := range []string{dashboard, logs} {
				w := doJSON(t, router, http.MethodGet, path, "", registered.Data.Token)
				var resp struct {
					Success bool            `json:"success"`
					Code    string          `json:"code"`
					Data    json.RawMessage `json:"data"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || w.Code != http.StatusServiceUnavailable ||
					resp.Success || resp.Code != "source_unavailable" || string(resp.Data) != "null" {
					t.Errorf("%s: want 503 source_unavailable with null data; status=%d body=%s decode err=%v", path, w.Code, w.Body.String(), err)
				}
			}
		})
	}
}
