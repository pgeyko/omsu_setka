package storage

import (
	"context"
	"strconv"
	"testing"
	"time"
)

func TestScheduleRepo_PutAndGet(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()
	repo := NewScheduleRepo(db, make(chan struct{}))
	ctx := context.Background()

	err := repo.PutSchedule(ctx, "group:1", "group", 1, []byte("schedule_data"), "etag1", 5*time.Minute)
	if err != nil {
		t.Fatalf("PutSchedule failed: %v", err)
	}

	data, meta, err := repo.GetSchedule(ctx, "group:1")
	if err != nil {
		t.Fatalf("GetSchedule failed: %v", err)
	}
	if data == nil {
		t.Fatal("Expected schedule data, got nil")
	}
	if string(data) != "schedule_data" {
		t.Errorf("Expected schedule_data, got %s", string(data))
	}
	if meta.ETag != "etag1" {
		t.Errorf("Expected etag1, got %s", meta.ETag)
	}

	schedules, err := repo.GetSchedulesByType(ctx, "group")
	if err != nil {
		t.Fatalf("GetSchedulesByType failed: %v", err)
	}
	if len(schedules) != 1 {
		t.Errorf("Expected 1 schedule, got %d", len(schedules))
	}

	// Give async hit processing a moment
	time.Sleep(10 * time.Millisecond)

	err = repo.PutSyncMeta(ctx, "last_sync", "2026")
	if err != nil {
		t.Fatalf("PutSyncMeta failed: %v", err)
	}

	val, err := repo.GetSyncMeta(ctx, "last_sync")
	if err != nil {
		t.Fatalf("GetSyncMeta failed: %v", err)
	}
	if val != "2026" {
		t.Errorf("Expected 2026, got %s", val)
	}

}

func TestScheduleRepo_CleanOlderThanKeepsFreshRows(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()
	repo := NewScheduleRepo(db, make(chan struct{}))
	ctx := context.Background()

	if err := repo.PutSchedule(ctx, "group:old", "group", 2, []byte("old"), "", time.Hour); err != nil {
		t.Fatalf("PutSchedule old failed: %v", err)
	}
	if err := repo.PutSchedule(ctx, "group:new", "group", 3, []byte("new"), "", time.Hour); err != nil {
		t.Fatalf("PutSchedule new failed: %v", err)
	}
	if _, err := db.DB.ExecContext(ctx, "UPDATE schedule_cache SET fetched_at = ? WHERE cache_key = ?", time.Now().Add(-48*time.Hour), "group:old"); err != nil {
		t.Fatalf("failed to age old row: %v", err)
	}

	deleted, err := repo.CleanOlderThan(ctx, time.Now().Add(-24*time.Hour), nil)
	if err != nil {
		t.Fatalf("CleanOlderThan failed: %v", err)
	}
	if deleted != 1 {
		t.Errorf("Expected 1 deleted, got %d", deleted)
	}
	if data, _, _ := repo.GetSchedule(ctx, "group:old"); data != nil {
		t.Error("Expected aged row to be deleted")
	}
	if data, _, _ := repo.GetSchedule(ctx, "group:new"); data == nil {
		t.Error("Expected fresh row to be kept")
	}
}

func TestScheduleRepo_CleanOlderThanKeepsProtectedRows(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()
	repo := NewScheduleRepo(db, make(chan struct{}))
	subs := NewSubscriptionRepo(db)
	ctx := context.Background()

	for _, id := range []int{100, 200, 300} {
		key := "group:" + strconv.Itoa(id)
		if err := repo.PutSchedule(ctx, key, "group", id, []byte(key), "", time.Hour); err != nil {
			t.Fatalf("PutSchedule %s failed: %v", key, err)
		}
	}
	if _, err := db.DB.ExecContext(ctx, "UPDATE schedule_cache SET fetched_at = ?", time.Now().Add(-48*time.Hour)); err != nil {
		t.Fatalf("failed to age rows: %v", err)
	}
	if err := subs.Subscribe(ctx, Subscription{FCMToken: "token", EntityType: "group", EntityID: 100}); err != nil {
		t.Fatalf("Subscribe failed: %v", err)
	}

	deleted, err := repo.CleanOlderThan(ctx, time.Now(), []string{"group:200"})
	if err != nil {
		t.Fatalf("CleanOlderThan failed: %v", err)
	}
	if deleted != 1 {
		t.Errorf("Expected 1 deleted, got %d", deleted)
	}
	for _, id := range []int{100, 200} {
		if data, _, _ := repo.GetSchedule(ctx, "group:"+strconv.Itoa(id)); data == nil {
			t.Errorf("Expected protected group:%d to be kept", id)
		}
	}
	if data, _, _ := repo.GetSchedule(ctx, "group:300"); data != nil {
		t.Error("Expected unprotected group:300 to be deleted")
	}
}
