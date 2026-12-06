package service

import (
	"context"
	"encoding/json"
	"fmt"
	"omsu_mirror/internal/cache"
	"omsu_mirror/internal/config"
	"omsu_mirror/internal/models"
	"omsu_mirror/internal/storage"
	"omsu_mirror/internal/upstream"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"golang.org/x/sync/singleflight"
)

const (
	// SourceHITL1 means the response came from the in-process memory cache.
	SourceHITL1 = "HIT-L1"
	// SourceHITL2 means the response came from the SQLite cache and is fresh.
	SourceHITL2 = "HIT-L2"
	// SourceStale means the upstream is unavailable and we served the last
	// known schedule. CachedAt points at the moment it was fetched.
	SourceStale = "STALE"
	// SourceMiss means the response was fetched from the upstream right now.
	SourceMiss = "MISS"
)

const (
	breakerThreshold = 3
	breakerCooldown  = 2 * time.Minute
)

// UpstreamHealth reports whether the last background upstream probe succeeded.
// It is implemented by the syncer; nil means "assume healthy".
type UpstreamHealth interface {
	IsUpstreamHealthy() bool
}

// circuitBreaker stops a burst of requests from each waiting out the full
// upstream retry chain while the university service is down. After the
// cooldown a single request is allowed through as a probe.
type circuitBreaker struct {
	mu        sync.Mutex
	failures  int
	openUntil time.Time
}

func (b *circuitBreaker) allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return time.Now().After(b.openUntil)
}

func (b *circuitBreaker) success() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures = 0
	b.openUntil = time.Time{}
}

func (b *circuitBreaker) failure() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures++
	if b.failures >= breakerThreshold {
		b.openUntil = time.Now().Add(breakerCooldown)
	}
}

type ScheduleResult struct {
	Data         []byte
	CachedAt     time.Time
	Source       string
	UpstreamDown bool
}

type ScheduleService struct {
	cfg          *config.Config
	memoryCache  *cache.MemoryCache
	scheduleRepo *storage.ScheduleRepo
	client       *upstream.Client
	health       UpstreamHealth
	breaker      circuitBreaker
	requestGroup singleflight.Group
	refreshing   sync.Map
}

func NewScheduleService(cfg *config.Config, mc *cache.MemoryCache, sr *storage.ScheduleRepo, client *upstream.Client, health UpstreamHealth) *ScheduleService {
	return &ScheduleService{
		cfg:          cfg,
		memoryCache:  mc,
		scheduleRepo: sr,
		client:       client,
		health:       health,
	}
}

// GetSchedule returns the schedule for an entity.
//
// Fresh cache hits are served as-is. An expired cache entry is still served
// immediately (Source=STALE) while a background refresh is started, so a slow
// or dead upstream never blocks a user request. Only when nothing is cached do
// we call the upstream synchronously, and even then a health check and a
// circuit breaker keep repeated failures from costing the full retry chain.
func (s *ScheduleService) GetSchedule(ctx context.Context, entityType string, entityID int) (*ScheduleResult, error) {
	key := fmt.Sprintf("%s:%d", entityType, entityID)

	if data, ok := s.memoryCache.Get(key); ok {
		return &ScheduleResult{Data: data, CachedAt: time.Now(), Source: SourceHITL1}, nil
	}

	data, meta, err := s.scheduleRepo.GetSchedule(ctx, key)
	if err != nil {
		log.Error().Err(err).Msgf("Failed to query L2 cache for %s", key)
	}
	if data != nil {
		if meta != nil && time.Now().Before(meta.ExpiresAt) {
			s.memoryCache.Set(key, data)
			return &ScheduleResult{Data: data, CachedAt: meta.FetchedAt, Source: SourceHITL2}, nil
		}

		// Expired does not mean useless: the mirror exists to keep serving the
		// last known schedule while the university service is down. Refresh it
		// in the background and return the stale copy right away.
		var cachedAt time.Time
		if meta != nil {
			cachedAt = meta.FetchedAt
		}
		s.refreshInBackground(key, entityType, entityID)
		return &ScheduleResult{
			Data:         data,
			CachedAt:     cachedAt,
			Source:       SourceStale,
			UpstreamDown: !s.upstreamHealthy(),
		}, nil
	}

	if !s.upstreamAllowed() {
		return nil, fmt.Errorf("upstream is unavailable and no cache found")
	}

	result, err, _ := s.requestGroup.Do(key, func() (interface{}, error) {
		return s.fetchFromUpstream(ctx, entityType, entityID, key)
	})
	if err != nil {
		s.breaker.failure()
		return nil, err
	}
	s.breaker.success()
	return result.(*ScheduleResult), nil
}

func (s *ScheduleService) upstreamHealthy() bool {
	return s.health == nil || s.health.IsUpstreamHealthy()
}

func (s *ScheduleService) upstreamAllowed() bool {
	if !s.upstreamHealthy() {
		return false
	}
	return s.breaker.allow()
}

func (s *ScheduleService) refreshTimeout() time.Duration {
	return s.cfg.UpstreamTimeout*4 + 5*time.Second
}

func (s *ScheduleService) refreshInBackground(key, entityType string, entityID int) {
	if !s.upstreamAllowed() {
		return
	}
	if _, inFlight := s.refreshing.LoadOrStore(key, struct{}{}); inFlight {
		return
	}

	go func() {
		defer s.refreshing.Delete(key)

		ctx, cancel := context.WithTimeout(context.Background(), s.refreshTimeout())
		defer cancel()

		if _, err := s.fetchFromUpstream(ctx, entityType, entityID, key); err != nil {
			s.breaker.failure()
			log.Debug().Err(err).Msgf("Background refresh failed for %s", key)
			return
		}
		s.breaker.success()
		log.Info().Msgf("Background refresh completed for %s", key)
	}()
}

func (s *ScheduleService) fetchFromUpstream(ctx context.Context, entityType string, entityID int, key string) (*ScheduleResult, error) {
	log.Info().Msgf("Fetching schedule for %s from upstream...", key)

	var schedule []models.Day
	var err error
	switch entityType {
	case "group":
		schedule, err = s.client.FetchGroupSchedule(ctx, entityID)
	case "tutor":
		schedule, err = s.client.FetchTutorSchedule(ctx, entityID)
	case "auditory":
		schedule, err = s.client.FetchAuditorySchedule(ctx, entityID)
	default:
		return nil, fmt.Errorf("unknown entity type: %s", entityType)
	}
	if err != nil {
		return nil, err
	}

	resp := models.BFFResponse{
		Success:  true,
		Data:     schedule,
		CachedAt: time.Now(),
		Source:   "upstream",
	}

	jsonData, err := json.Marshal(resp)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal schedule: %w", err)
	}

	if err := s.scheduleRepo.PutSchedule(ctx, key, entityType, entityID, jsonData, "", s.cfg.CacheScheduleTTL); err != nil {
		log.Error().Err(err).Msgf("Failed to update L2 cache for %s", key)
	}
	s.memoryCache.Set(key, jsonData)

	return &ScheduleResult{Data: jsonData, CachedAt: resp.CachedAt, Source: SourceMiss}, nil
}
