package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"ohmytx/community/internal/config"
	"ohmytx/community/internal/store"
)

type feedBenchmarkLogger struct {
	logger.Interface
	statements int
}

func (l *feedBenchmarkLogger) Trace(context.Context, time.Time, func() (string, int64), error) {
	l.statements++
}

func BenchmarkCommunityFeed(b *testing.B) {
	for _, size := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("posts=%d", size), func(b *testing.B) {
			db, err := store.Open(config.Config{SQLitePath: filepath.Join(b.TempDir(), "feed.db")})
			if err != nil {
				b.Fatal(err)
			}
			sqlDB, err := db.DB()
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = sqlDB.Close() })
			if err := store.Migrate(db); err != nil {
				b.Fatal(err)
			}
			posts := make([]store.CommunityPost, size)
			for i := range posts {
				createdAt := int64(1700000000 + i)
				posts[i] = store.CommunityPost{
					Board: "general", Title: "Fixture post", Body: "Fixture body", AuthorUserId: 1,
					AuthorName: "fixture", CreatedAt: createdAt, UpdatedAt: createdAt,
				}
			}
			if err := db.CreateInBatches(&posts, 200).Error; err != nil {
				b.Fatal(err)
			}
			meta := make([]store.CommunityPostMeta, size)
			for i := range meta {
				meta[i] = store.CommunityPostMeta{PostId: posts[i].Id, LikeCount: i % 23}
			}
			if err := db.CreateInBatches(&meta, 200).Error; err != nil {
				b.Fatal(err)
			}
			statements := &feedBenchmarkLogger{Interface: logger.Discard}
			s := newServer(Deps{DB: db.Session(&gorm.Session{Logger: statements})})
			router := gin.New()
			router.GET("/api/community/posts", s.ListCommunityPosts)
			for _, page := range []int{1, size / 20} {
				b.Run(fmt.Sprintf("page=%d", page), func(b *testing.B) {
					path := fmt.Sprintf("/api/community/posts?page=%d&page_size=20", page)
					req := httptest.NewRequest(http.MethodGet, path, nil)
					probe := httptest.NewRecorder()
					router.ServeHTTP(probe, req)
					var payload struct {
						Success bool
						Data    struct {
							Items []json.RawMessage
							Total int
							Page  int
						}
					}
					if err := json.Unmarshal(probe.Body.Bytes(), &payload); err != nil {
						b.Fatal(err)
					}
					if !payload.Success || payload.Data.Total != size || payload.Data.Page != page || len(payload.Data.Items) != 20 {
						b.Fatalf("unexpected fixture response: %s", probe.Body)
					}
					statements.statements = 0
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						w := httptest.NewRecorder()
						router.ServeHTTP(w, req)
						if w.Code != http.StatusOK {
							b.Fatalf("status %d: %s", w.Code, w.Body)
						}
					}
					b.StopTimer()
					b.ReportMetric(float64(statements.statements)/float64(b.N), "sql/op")
				})
			}
		})
	}
}
