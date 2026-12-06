package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"omsu_mirror/internal/cache"
	"omsu_mirror/internal/config"
	"omsu_mirror/internal/models"
	"omsu_mirror/internal/storage"
	"omsu_mirror/internal/upstream"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type staticHealth bool

func (h staticHealth) IsUpstreamHealthy() bool { return bool(h) }

func newTestService(t *testing.T, upstreamURL string, healthy bool) (*ScheduleService, *storage.ScheduleRepo, *config.Config) {
	t.Helper()

	cfg := &config.Config{
		SQLitePath:        ":memory:",
		SQLiteWALMode:     false,
		SQLiteBusyTimeout: 1000,
		UpstreamBaseURL:   upstreamURL,
		UpstreamTimeout:   200 * time.Millisecond,
		UpstreamRateLimit: 1000,
		CacheScheduleTTL:  time.Hour,
	}
	db, err := storage.NewSQLite(cfg)
	if err != nil {
		t.Fatalf("failed to create test db: %v", err)
	}
	db.DB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	repo := storage.NewScheduleRepo(db, make(chan struct{}))
	client := upstream.NewClient(cfg)
	svc := NewScheduleService(cfg, cache.NewMemoryCache(), repo, client, staticHealth(healthy))
	return svc, repo, cfg
}

func cachedSchedule(t *testing.T, subject string) []byte {
	t.Helper()
	payload, err := json.Marshal(models.BFFResponse{
		Success:  true,
		Data:     []models.Day{{Day: "07.12.2026", Date: "2026-12-07", Lessons: []models.Lesson{{ID: 1, Time: 1, Lesson: subject}}}},
		CachedAt: time.Now(),
		Source:   "cache",
	})
	if err != nil {
		t.Fatalf("failed to marshal cached payload: %v", err)
	}
	return payload
}

func upstreamSchedule(t *testing.T, subject string) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, _ *http.Request) {
		data, err := json.Marshal([]models.Day{{Day: "07.12.2026", Date: "2026-12-07", Lessons: []models.Lesson{{ID: 2, Time: 1, Lesson: subject}}}})
		if err != nil {
			t.Errorf("failed to marshal upstream data: %v", err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(models.UpstreamResponse{Success: true, Data: data})
	}
}

func TestGetScheduleServesStaleAndRefreshesInBackground(t *testing.T) {
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		upstreamSchedule(t, "Обновлённая физика")(w, r)
	}))
	defer ts.Close()

	svc, repo, _ := newTestService(t, ts.URL, true)
	ctx := context.Background()
	if err := repo.PutSchedule(ctx, "group:15103", "group", 15103, cachedSchedule(t, "Старая физика"), "", -time.Minute); err != nil {
		t.Fatalf("PutSchedule failed: %v", err)
	}

	result, err := svc.GetSchedule(ctx, "group", 15103)
	if err != nil {
		t.Fatalf("GetSchedule failed: %v", err)
	}
	if result.Source != SourceStale {
		t.Fatalf("expected %s, got %s", SourceStale, result.Source)
	}
	if result.CachedAt.IsZero() {
		t.Error("expected non-zero CachedAt for a stale response")
	}
	if result.UpstreamDown {
		t.Error("did not expect UpstreamDown while the upstream is healthy")
	}
	if !strings.Contains(string(result.Data), "Старая физика") {
		t.Error("expected the stale payload to be returned immediately")
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		data, _, err := repo.GetSchedule(ctx, "group:15103")
		if err == nil && strings.Contains(string(data), "Обновлённая физика") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	data, _, err := repo.GetSchedule(ctx, "group:15103")
	if err != nil {
		t.Fatalf("GetSchedule after refresh failed: %v", err)
	}
	if !strings.Contains(string(data), "Обновлённая физика") {
		t.Error("expected the background refresh to update the cache")
	}
	if hits.Load() == 0 {
		t.Error("expected at least one upstream request")
	}
}

func TestGetScheduleUsesFreshCacheWithoutUpstream(t *testing.T) {
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		upstreamSchedule(t, "Свежая физика")(w, r)
	}))
	defer ts.Close()

	svc, repo, _ := newTestService(t, ts.URL, true)
	ctx := context.Background()
	if err := repo.PutSchedule(ctx, "group:15103", "group", 15103, cachedSchedule(t, "Свежая физика"), "", time.Hour); err != nil {
		t.Fatalf("PutSchedule failed: %v", err)
	}

	result, err := svc.GetSchedule(ctx, "group", 15103)
	if err != nil {
		t.Fatalf("GetSchedule failed: %v", err)
	}
	if result.Source != SourceHITL2 {
		t.Fatalf("expected %s, got %s", SourceHITL2, result.Source)
	}
	if hits.Load() != 0 {
		t.Errorf("expected no upstream requests, got %d", hits.Load())
	}
}

func TestGetScheduleMarksStaleResponseWhenUpstreamIsDown(t *testing.T) {
	svc, repo, _ := newTestService(t, "http://127.0.0.1:1", false)
	ctx := context.Background()
	if err := repo.PutSchedule(ctx, "group:15103", "group", 15103, cachedSchedule(t, "Старая физика"), "", -time.Minute); err != nil {
		t.Fatalf("PutSchedule failed: %v", err)
	}

	result, err := svc.GetSchedule(ctx, "group", 15103)
	if err != nil {
		t.Fatalf("GetSchedule failed: %v", err)
	}
	if result.Source != SourceStale {
		t.Fatalf("expected %s, got %s", SourceStale, result.Source)
	}
	if !result.UpstreamDown {
		t.Error("expected UpstreamDown for a stale response during an outage")
	}
}

func TestGetScheduleSkipsUpstreamWhenUnhealthy(t *testing.T) {
	svc, _, _ := newTestService(t, "http://127.0.0.1:1", false)

	start := time.Now()
	_, err := svc.GetSchedule(context.Background(), "group", 15103)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected an error without cache and with an unhealthy upstream")
	}
	if elapsed > time.Second {
		t.Errorf("expected a fast failure, took %s", elapsed)
	}
}
