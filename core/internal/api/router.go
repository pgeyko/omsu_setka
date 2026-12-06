package api

import (
	_ "omsu_mirror/docs"
	"omsu_mirror/internal/cache"
	"omsu_mirror/internal/config"
	"omsu_mirror/internal/notifications"
	"omsu_mirror/internal/service"
	"omsu_mirror/internal/storage"
	"omsu_mirror/internal/sync"
	"omsu_mirror/internal/upstream"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/cors"
	"github.com/gofiber/fiber/v2/middleware/etag"
	"github.com/gofiber/fiber/v2/middleware/recover"
	"github.com/gofiber/swagger"
)

type Server struct {
	App                *fiber.App
	Cfg                *config.Config
	Client             *upstream.Client
	DictRepo           *storage.DictRepo
	ScheduleRepo       *storage.ScheduleRepo
	ChangeRepo         *storage.ChangeRepo
	SubscriptionRepo   *storage.SubscriptionRepo
	RoomOccupancyRepo  *storage.RoomOccupancyRepo
	WebhookRepo        *storage.WebhookRepo
	FailedDeliveryRepo *storage.FailedDeliveryRepo
	FCM                *notifications.FCMClient
	MemoryCache        *cache.MemoryCache
	SearchIndex        *cache.SearchIndex
	Syncer             *sync.Syncer
	IncidentRepo       *storage.IncidentRepo
	ScheduleService    *service.ScheduleService
}

type ServerDeps struct {
	Client             *upstream.Client
	DictRepo           *storage.DictRepo
	ScheduleRepo       *storage.ScheduleRepo
	MemoryCache        *cache.MemoryCache
	SearchIndex        *cache.SearchIndex
	Syncer             *sync.Syncer
	IncidentRepo       *storage.IncidentRepo
	ChangeRepo         *storage.ChangeRepo
	SubscriptionRepo   *storage.SubscriptionRepo
	RoomOccupancyRepo  *storage.RoomOccupancyRepo
	WebhookRepo        *storage.WebhookRepo
	FailedDeliveryRepo *storage.FailedDeliveryRepo
	FCM                *notifications.FCMClient
}

func NewServer(cfg *config.Config, deps *ServerDeps) *Server {
	app := fiber.New(fiber.Config{
		Prefork:        cfg.ServerPrefork,
		ReadTimeout:    cfg.ServerReadTimeout,
		WriteTimeout:   cfg.ServerWriteTimeout,
		AppName:        "omsu_mirror v1.0",
		CaseSensitive:  true,
		BodyLimit:      1024, // 1 KB — API doesn't accept large bodies
		ReadBufferSize: 4096,
		ProxyHeader:    fiber.HeaderXForwardedFor, // Correctly detect client IP behind Nginx
		// 19.3 Enable trusted proxies (Docker bridge subnet by default)
		TrustedProxies: []string{"172.17.0.0/16"},
	})

	// Global Middleware
	app.Use(RequestIDMiddleware())
	app.Use(recover.New())
	app.Use(SecurityHeadersMiddleware())
	app.Use(cors.New(cors.Config{
		AllowOrigins: cfg.CORSAllowedOrigins,
	}))
	app.Use(etag.New())
	app.Use(LoggerMiddleware())

	schedService := service.NewScheduleService(cfg, deps.MemoryCache, deps.ScheduleRepo, deps.Client, deps.Syncer)

	s := &Server{
		App:                app,
		Cfg:                cfg,
		Client:             deps.Client,
		DictRepo:           deps.DictRepo,
		ScheduleRepo:       deps.ScheduleRepo,
		ChangeRepo:         deps.ChangeRepo,
		SubscriptionRepo:   deps.SubscriptionRepo,
		RoomOccupancyRepo:  deps.RoomOccupancyRepo,
		WebhookRepo:        deps.WebhookRepo,
		FailedDeliveryRepo: deps.FailedDeliveryRepo,
		FCM:                deps.FCM,
		MemoryCache:        deps.MemoryCache,
		SearchIndex:        deps.SearchIndex,
		Syncer:             deps.Syncer,
		IncidentRepo:       deps.IncidentRepo,
		ScheduleService:    schedService,
	}

	s.setupRoutes()

	return s
}

func (s *Server) setupRoutes() {
	// Liveness and readiness probes — at app level, bypass all middleware
	s.App.Get("/live", s.handleLive)
	s.App.Get("/ready", s.handleReady)

	// Swagger is disabled by default and only enabled explicitly in non-production environments.
	if s.Cfg.SwaggerEnabled && s.Cfg.AppEnv != "production" {
		s.App.Get("/swagger/*", AdminAuth(s.Cfg), swagger.HandlerDefault)
	}

	v1 := s.App.Group("/api/v1")

	// General rate limit for all API endpoints
	v1.Use(RateLimitMiddleware(s.Cfg.RateLimitGeneral, s.Cfg.RateLimitWindow))

	// Dictionaries
	v1.Get("/groups", s.handleGetGroups)
	v1.Get("/groups/:id", s.handleGetGroupByID)
	v1.Get("/auditories", s.handleGetAuditories)
	v1.Get("/auditories/buildings", s.handleAuditoryBuildings)
	v1.Get("/auditories/map", s.handleAuditoryMap)
	v1.Get("/auditories/free", s.handleFreeAuditories)
	v1.Get("/auditories/:id", s.handleGetAuditoryByID)
	v1.Get("/tutors", s.handleGetTutors)
	v1.Get("/tutors/:id", s.handleGetTutorByID)

	// Schedules
	v1.Get("/schedule/group/:id", s.handleGetSchedule("group"))
	v1.Get("/schedule/tutor/:id", s.handleGetSchedule("tutor"))
	v1.Get("/schedule/auditory/:id", s.handleGetSchedule("auditory"))

	// Single-day schedule (1 request, no loop)
	v1.Get("/schedule/group/:id/day", s.handleGetScheduleDay("group"))
	v1.Get("/schedule/tutor/:id/day", s.handleGetScheduleDay("tutor"))
	v1.Get("/schedule/auditory/:id/day", s.handleGetScheduleDay("auditory"))

	// iCal Export
	v1.Get("/schedule/group/:id/subgroups", s.handleGroupSubgroups)
	v1.Get("/schedule/group/:id/ical", s.handleGetICal("group"))
	v1.Get("/schedule/tutor/:id/ical", s.handleGetICal("tutor"))
	v1.Get("/schedule/auditory/:id/ical", s.handleGetICal("auditory"))

	// Public share pages for Telegram/OpenGraph previews and short /g/:id links.
	v1.Get("/share/group/:id", s.handleShareGroup)

	// Changes
	v1.Get("/changes", s.handleGetChangesFeed)
	v1.Get("/changes/:type/:id", s.handleGetChanges)

	// Notifications
	v1.Post("/subscribe", s.handleSubscribe)
	v1.Post("/unsubscribe", s.handleUnsubscribe)
	v1.Patch("/notifications/settings", s.handleUpdateNotificationSettings)
	v1.Get("/notifications/settings/:type/:id", s.handleGetNotificationSettings)
	v1.Get("/subscriptions", s.handleListSubscriptions)

	// Search — use stricter rate limit directly
	v1.Get("/search", RateLimitMiddleware(s.Cfg.RateLimitSearch, s.Cfg.RateLimitWindow), s.handleSearch)

	// Meta
	v1.Get("/health", s.handleHealth)
	v1.Get("/incidents", s.handleGetIncidents)
	v1.Get("/sync/status", s.handleSyncStatus)
	v1.Post("/sync/trigger", AdminAuth(s.Cfg), s.handleSyncTrigger)

	// Admin webhook management
	admin := v1.Group("/admin", AdminAuth(s.Cfg))
	admin.Post("/webhooks", s.handleCreateWebhook)
	admin.Put("/webhooks/by-url", s.handleUpsertWebhook)
	admin.Get("/webhooks", s.handleListWebhooks)
	admin.Patch("/webhooks/:id", s.handleUpdateWebhook)
	admin.Delete("/webhooks/:id", s.handleDeleteWebhook)
	admin.Get("/webhooks/failed", s.handleListFailedDeliveries)
}

func (s *Server) Start() error {
	return s.App.Listen(":" + s.Cfg.ServerPort)
}

func (s *Server) Shutdown() error {
	return s.App.Shutdown()
}
