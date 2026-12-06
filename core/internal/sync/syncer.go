package sync

import (
	"context"
	"fmt"
	"omsu_mirror/internal/cache"
	"omsu_mirror/internal/config"
	"omsu_mirror/internal/notifications"
	"omsu_mirror/internal/storage"
	"omsu_mirror/internal/upstream"
	"omsu_mirror/internal/webhook"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"
)

type UpstreamStatus struct {
	IsHealthy           bool      `json:"healthy"`
	LastSuccessSync     time.Time `json:"last_success,omitempty"`
	LastFailTime        time.Time `json:"last_fail,omitempty"`
	lastErrAtomic       atomic.Value
	LastError           string `json:"last_error,omitempty"`
	ConsecutiveFailures int    `json:"consecutive_failures"`
	TotalFailures       int    `json:"total_failures"`
	mu                  sync.RWMutex
}

func (u *UpstreamStatus) getLastError() string {
	if v := u.lastErrAtomic.Load(); v != nil {
		return v.(string)
	}
	return ""
}

func (u *UpstreamStatus) setLastError(err string) {
	u.lastErrAtomic.Store(err)
}

type Deps struct {
	Client            *upstream.Client
	DictRepo          *storage.DictRepo
	ScheduleRepo      *storage.ScheduleRepo
	MemoryCache       *cache.MemoryCache
	SearchIndex       *cache.SearchIndex
	IncidentRepo      *storage.IncidentRepo
	ChangeRepo        *storage.ChangeRepo
	SubscriptionRepo  *storage.SubscriptionRepo
	RoomOccupancyRepo *storage.RoomOccupancyRepo
	OutboxRepo        *storage.OutboxRepo
	WebhookRepo       *storage.WebhookRepo
	WebhookNotifier   *webhook.Notifier
	FCM               *notifications.FCMClient
}

type Syncer struct {
	cfg               *config.Config
	client            *upstream.Client
	dictRepo          *storage.DictRepo
	scheduleRepo      *storage.ScheduleRepo
	incidentRepo      *storage.IncidentRepo
	changeRepo        *storage.ChangeRepo
	subscriptionRepo  *storage.SubscriptionRepo
	roomOccupancyRepo *storage.RoomOccupancyRepo
	outboxRepo        *storage.OutboxRepo
	webhookRepo       *storage.WebhookRepo
	webhookNotifier   *webhook.Notifier
	fcm               *notifications.FCMClient
	memoryCache       *cache.MemoryCache
	searchIndex       *cache.SearchIndex
	mu                sync.Mutex
	status            *UpstreamStatus
	dictSema          chan struct{}
	schedSema         chan struct{}
	mapSema           chan struct{}
	wg                sync.WaitGroup
}

func (s *Syncer) Wait() {
	s.wg.Wait()
}

func NewSyncer(cfg *config.Config, deps *Deps) *Syncer {
	s := &Syncer{
		cfg:               cfg,
		client:            deps.Client,
		dictRepo:          deps.DictRepo,
		scheduleRepo:      deps.ScheduleRepo,
		incidentRepo:      deps.IncidentRepo,
		changeRepo:        deps.ChangeRepo,
		subscriptionRepo:  deps.SubscriptionRepo,
		roomOccupancyRepo: deps.RoomOccupancyRepo,
		outboxRepo:        deps.OutboxRepo,
		webhookRepo:       deps.WebhookRepo,
		webhookNotifier:   deps.WebhookNotifier,
		fcm:               deps.FCM,
		memoryCache:       deps.MemoryCache,
		searchIndex:       deps.SearchIndex,
		status: &UpstreamStatus{
			IsHealthy: true,
		},
		dictSema:  make(chan struct{}, 1),
		schedSema: make(chan struct{}, 1),
		mapSema:   make(chan struct{}, 1),
	}
	s.status.lastErrAtomic.Store("")
	return s
}

func (s *Syncer) GetUpstreamStatus() UpstreamStatus {
	s.status.mu.RLock()
	defer s.status.mu.RUnlock()
	return UpstreamStatus{
		IsHealthy:           s.status.IsHealthy,
		LastSuccessSync:     s.status.LastSuccessSync,
		LastFailTime:        s.status.LastFailTime,
		LastError:           s.status.getLastError(),
		ConsecutiveFailures: s.status.ConsecutiveFailures,
		TotalFailures:       s.status.TotalFailures,
	}
}

// IsUpstreamHealthy reports whether the most recent upstream probe succeeded.
// It implements service.UpstreamHealth.
func (s *Syncer) IsUpstreamHealthy() bool {
	s.status.mu.RLock()
	defer s.status.mu.RUnlock()
	return s.status.IsHealthy
}

// protectedScheduleKeys returns keys that must survive cache retention:
// schedules with an active subscription or referenced by an enabled webhook.
func (s *Syncer) protectedScheduleKeys(ctx context.Context) []string {
	set := make(map[string]struct{})

	if s.subscriptionRepo != nil {
		if keys, err := s.subscriptionRepo.GetScheduleKeys(ctx); err == nil {
			for _, key := range keys {
				set[key] = struct{}{}
			}
		} else {
			log.Warn().Err(err).Msg("Failed to load subscribed schedule keys for retention")
		}
	}

	if s.webhookRepo != nil {
		if subscribers, err := s.webhookRepo.GetEnabled(ctx); err == nil {
			for _, sub := range subscribers {
				for _, groupID := range sub.GroupIDs {
					if groupID > 0 {
						set[fmt.Sprintf("group:%d", groupID)] = struct{}{}
					}
				}
			}
		} else {
			log.Warn().Err(err).Msg("Failed to load webhook schedule keys for retention")
		}
	}

	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	return keys
}

func (s *Syncer) recordSuccess(ctx context.Context, contextMsg string) {
	s.status.mu.Lock()
	defer s.status.mu.Unlock()

	if !s.status.IsHealthy {
		log.Info().Msg("Upstream has recovered")
		_ = s.incidentRepo.LogIncident(ctx, "up", "Upstream is back online context: "+contextMsg, "")
	}

	s.status.IsHealthy = true
	s.status.LastSuccessSync = time.Now()
	s.status.ConsecutiveFailures = 0
	s.status.setLastError("")
}

func (s *Syncer) recordFailure(ctx context.Context, contextMsg string, err error) {
	s.status.mu.Lock()
	defer s.status.mu.Unlock()

	wasHealthy := s.status.IsHealthy
	s.status.IsHealthy = false
	s.status.LastFailTime = time.Now()
	s.status.setLastError(err.Error())
	s.status.ConsecutiveFailures++
	s.status.TotalFailures++

	if wasHealthy {
		log.Warn().Err(err).Msgf("Upstream has gone down %s", contextMsg)
		_ = s.incidentRepo.LogIncident(ctx, "down", "Upstream is unavailable during: "+contextMsg, err.Error())
	} else if s.status.ConsecutiveFailures%10 == 0 {
		log.Info().Msgf("Upstream still down (%d consecutive failures) %s", s.status.ConsecutiveFailures, contextMsg)
	}
}

func (s *Syncer) Run(ctx context.Context) {
	if s.cfg.SyncOnStartup {
		log.Info().Msg("Starting startup synchronization...")
		if err := s.SyncDictionaries(ctx); err != nil {
			log.Error().Err(err).Msg("Startup dictionary sync failed")
		}
		if err := s.SyncActiveSchedules(ctx); err != nil {
			log.Error().Err(err).Msg("Startup active schedules sync failed")
		}
	}

	if s.cfg.SyncOnStartup {
		s.EnsureAuditoryMaps(ctx)
	}

	log.Info().Msg("Warming up L1 cache from L2 storage...")
	if keys, err := s.scheduleRepo.GetActiveScheduleKeys(ctx, 2*time.Hour); err == nil {
		for _, key := range keys {
			if data, _, err := s.scheduleRepo.GetSchedule(ctx, key); err == nil && data != nil {
				s.memoryCache.Set(key, data)
			}
		}
		log.Info().Msgf("Pre-loaded %d schedule items into memory cache", len(keys))
	} else {
		log.Error().Err(err).Msg("Failed to warm up cache")
	}

	dictTicker := time.NewTicker(s.cfg.SyncDictInterval)
	schedTicker := time.NewTicker(s.cfg.SyncScheduleInterval)
	mapTicker := time.NewTicker(s.cfg.SyncMapInterval)
	notifyTicker := time.NewTicker(1 * time.Minute)
	cleanTicker := time.NewTicker(1 * time.Hour) // Cleanup old cache and incidents periodically

	defer dictTicker.Stop()
	defer schedTicker.Stop()
	defer mapTicker.Stop()
	defer notifyTicker.Stop()
	defer cleanTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Info().Msg("Syncer stopping...")
			return
		case <-dictTicker.C:
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				select {
				case <-ctx.Done():
					return
				case s.dictSema <- struct{}{}:
					defer func() { <-s.dictSema }()
				default:
					log.Warn().Msg("Dictionary sync skipped: already in progress")
					return
				}
				log.Info().Msg("Starting periodic dictionary synchronization...")
				if err := s.SyncDictionaries(ctx); err != nil {
					log.Error().Err(err).Msg("Periodic dictionary sync failed")
				}
			}()
		case <-schedTicker.C:
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				select {
				case <-ctx.Done():
					return
				case s.schedSema <- struct{}{}:
					defer func() { <-s.schedSema }()
				default:
					log.Warn().Msg("Active schedules sync skipped: already in progress")
					return
				}
				log.Info().Msg("Starting periodic active schedules synchronization...")
				if err := s.SyncActiveSchedules(ctx); err != nil {
					log.Error().Err(err).Msg("Periodic active schedules sync failed")
				}
			}()
		case <-mapTicker.C:
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				select {
				case <-ctx.Done():
					return
				case s.mapSema <- struct{}{}:
					defer func() { <-s.mapSema }()
				default:
					log.Warn().Msg("Auditory map sync skipped: already in progress")
					return
				}
				log.Info().Msg("Starting periodic auditory map synchronization...")
				if err := s.SyncAuditoryMaps(ctx); err != nil {
					log.Error().Err(err).Msg("Periodic auditory map sync failed")
				}
			}()
		case <-notifyTicker.C:
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				select {
				case <-ctx.Done():
					return
				default:
				}
				if err := s.SyncScheduledNotifications(ctx); err != nil {
					log.Error().Err(err).Msg("Scheduled notification processing failed")
				}
				if err := s.ProcessNotificationOutbox(ctx); err != nil {
					log.Error().Err(err).Msg("Notification outbox processing failed")
				}
			}()
		case <-cleanTicker.C:
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				select {
				case <-ctx.Done():
					return
				default:
				}
				log.Info().Msg("Running periodic cleanup tasks...")
				retention := s.cfg.CacheScheduleRetention
				if retention <= 0 {
					retention = 720 * time.Hour
				}
				cutoff := time.Now().Add(-retention)
				if n, err := s.scheduleRepo.CleanOlderThan(ctx, cutoff, s.protectedScheduleKeys(ctx)); err != nil {
					log.Error().Err(err).Msg("Failed to clean old schedules")
				} else if n > 0 {
					log.Info().Msgf("Cleaned %d schedule entries older than %s", n, retention)
				}

				if n, err := s.incidentRepo.CleanOld(ctx, 500); err != nil {
					log.Error().Err(err).Msg("Failed to clean old incidents")
				} else if n > 0 {
					log.Info().Msgf("Cleaned %d old incident entries", n)
				}

				retentionDays := s.cfg.ChangeRetentionDays
				if retentionDays <= 0 {
					retentionDays = 90
				}
				if n, err := s.changeRepo.CleanOld(ctx, time.Now().AddDate(0, 0, -retentionDays)); err != nil {
					log.Error().Err(err).Msg("Failed to clean old schedule changes")
				} else if n > 0 {
					log.Info().Msgf("Cleaned %d old schedule changes", n)
				}

				if s.outboxRepo != nil {
					retention := s.cfg.OutboxRetentionDays
					if retention <= 0 {
						retention = 30
					}
					if n, err := s.outboxRepo.CleanOld(ctx, time.Now().AddDate(0, 0, -retention)); err != nil {
						log.Error().Err(err).Msg("Failed to clean notification outbox")
					} else if n > 0 {
						log.Info().Msgf("Cleaned %d old notification outbox entries", n)
					}
				}

				if s.webhookNotifier != nil {
					log.Info().Msg("Replaying failed webhook deliveries...")
					s.webhookNotifier.ReplayFailed(ctx, 50)
				}
			}()
		}
	}
}
