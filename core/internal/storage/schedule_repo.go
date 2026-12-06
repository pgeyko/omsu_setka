package storage

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
)

type ScheduleRepo struct {
	db      *SQLite
	hitChan chan string
	stopCh  <-chan struct{}
}

func NewScheduleRepo(db *SQLite, stopCh <-chan struct{}) *ScheduleRepo {
	repo := &ScheduleRepo{
		db:      db,
		hitChan: make(chan string, 1000), // Buffered channel for hits
		stopCh:  stopCh,
	}

	// 20.4 Start a single worker for hit count updates
	go repo.processHits()

	return repo
}

func (r *ScheduleRepo) GetDB() *sql.DB { return r.db.DB }

func (r *ScheduleRepo) processHits() {
	for {
		select {
		case <-r.stopCh:
			return
		case key, ok := <-r.hitChan:
			if !ok {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			if _, err := r.db.DB.ExecContext(ctx, "UPDATE schedule_cache SET hit_count = hit_count + 1, last_hit_at = CURRENT_TIMESTAMP WHERE cache_key = ?", key); err != nil {
				log.Error().Err(err).Str("key", key).Msg("Failed to increment hit count")
			}
			cancel()
		}
	}
}

type CacheMeta struct {
	ETag      string
	FetchedAt time.Time
	ExpiresAt time.Time
	HitCount  int
}

func (r *ScheduleRepo) PutSchedule(ctx context.Context, key string, entityType string, entityID int, data []byte, etag string, ttl time.Duration) error {
	fetchedAt := time.Now()
	expiresAt := fetchedAt.Add(ttl)

	_, err := r.db.DB.ExecContext(ctx, `
		INSERT INTO schedule_cache (cache_key, entity_type, entity_id, data, etag, fetched_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(cache_key) DO UPDATE SET
			data = excluded.data,
			etag = excluded.etag,
			fetched_at = excluded.fetched_at,
			expires_at = excluded.expires_at
	`, key, entityType, entityID, data, etag, fetchedAt, expiresAt)
	return err
}

func (r *ScheduleRepo) GetSchedule(ctx context.Context, key string) ([]byte, *CacheMeta, error) {
	var data []byte
	var meta CacheMeta

	err := r.db.DB.QueryRowContext(ctx, `
		SELECT data, etag, fetched_at, expires_at, hit_count 
		FROM schedule_cache 
		WHERE cache_key = ?
	`, key).Scan(&data, &meta.ETag, &meta.FetchedAt, &meta.ExpiresAt, &meta.HitCount)

	if err == sql.ErrNoRows {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}

	// 20.4 Async increment hit count via channel
	select {
	case r.hitChan <- key:
	default:
		// Drop hit if channel is full to prevent blocking
	}

	return data, &meta, nil
}

func (r *ScheduleRepo) GetSchedulesByType(ctx context.Context, entityType string) (map[int][]byte, error) {
	rows, err := r.db.DB.QueryContext(ctx, "SELECT entity_id, data FROM schedule_cache WHERE entity_type = ?", entityType)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	res := make(map[int][]byte)
	for rows.Next() {
		var id int
		var data []byte
		if err := rows.Scan(&id, &data); err != nil {
			return nil, err
		}
		res[id] = data
	}
	return res, nil
}

func (r *ScheduleRepo) GetActiveScheduleKeys(ctx context.Context, threshold time.Duration) ([]string, error) {
	since := time.Now().Add(-threshold)
	rows, err := r.db.DB.QueryContext(ctx, "SELECT cache_key FROM schedule_cache WHERE last_hit_at > ?", since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, nil
}

// CleanOlderThan evicts schedule entries fetched before cutoff.
//
// Retention is deliberately decoupled from freshness (expires_at): an expired
// entry is still the best data we have when the upstream is unavailable, so it
// must stay readable as a stale fallback. Keys protected by an active
// subscription or listed in keepKeys (for example, groups with enabled
// webhooks) are never evicted.
func (r *ScheduleRepo) CleanOlderThan(ctx context.Context, cutoff time.Time, keepKeys []string) (int64, error) {
	query := `DELETE FROM schedule_cache
		WHERE fetched_at < ?
		  AND NOT EXISTS (
			SELECT 1 FROM user_subscriptions us
			WHERE us.entity_type = schedule_cache.entity_type
			  AND us.entity_id = schedule_cache.entity_id
		  )`
	args := []interface{}{cutoff}

	if len(keepKeys) > 0 {
		placeholders := make([]string, len(keepKeys))
		for i, key := range keepKeys {
			placeholders[i] = "?"
			args = append(args, key)
		}
		query += " AND cache_key NOT IN (" + strings.Join(placeholders, ", ") + ")"
	}

	res, err := r.db.DB.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (r *ScheduleRepo) PutSyncMeta(ctx context.Context, key string, value string) error {
	_, err := r.db.DB.ExecContext(ctx, `
		INSERT INTO sync_metadata (key, value, updated_at)
		VALUES (?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at = excluded.updated_at
	`, key, value)
	return err
}

func (r *ScheduleRepo) GetSyncMeta(ctx context.Context, key string) (string, error) {
	var val string
	err := r.db.DB.QueryRowContext(ctx, "SELECT value FROM sync_metadata WHERE key = ?", key).Scan(&val)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return val, err
}
