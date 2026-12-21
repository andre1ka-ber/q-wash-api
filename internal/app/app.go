// Package app builds the fully-wired HTTP handler for the API: every
// feature's repositories/services/handlers, constructed and mounted onto
// one router. It's kept separate from cmd/api so integration tests can
// build the exact same server (via httptest.NewServer(app.New(...))) without
// duplicating this wiring — cmd/api is package main and can't be imported.
package app

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"

	"q-wash-api/internal/admin"
	"q-wash-api/internal/auth"
	"q-wash-api/internal/bookingphoto"
	"q-wash-api/internal/box"
	"q-wash-api/internal/car"
	"q-wash-api/internal/config"
	"q-wash-api/internal/connectionrequest"
	"q-wash-api/internal/device"
	"q-wash-api/internal/notification"
	"q-wash-api/internal/owner"
	"q-wash-api/internal/photo"
	"q-wash-api/internal/platform/eventbus"
	"q-wash-api/internal/platform/httpserver"
	"q-wash-api/internal/platform/jwt"
	"q-wash-api/internal/platform/push"
	"q-wash-api/internal/platform/ratelimit"
	"q-wash-api/internal/platform/sms"
	"q-wash-api/internal/platform/storage"
	"q-wash-api/internal/platform/webpush"
	"q-wash-api/internal/platformsettings"
	"q-wash-api/internal/qrcode"
	"q-wash-api/internal/queue"
	"q-wash-api/internal/schedule"
	"q-wash-api/internal/service"
	"q-wash-api/internal/staffnotify"
	"q-wash-api/internal/user"
	"q-wash-api/internal/washingpoint"
)

// New constructs every feature's repositories/services/handlers and mounts
// their routes onto a fresh router, returning the top-level http.Handler.
// Kept in one function so the wiring order and dependency graph between
// features is easy to see as more phases land.
//
// smsSender (free-text notifications), otpSender (login codes) and fileStorage are injected (rather than constructed
// internally) so tests can pass a spy sender / a temp-dir-backed storage
// instead of the stdout stub / uploads dir cmd/api uses in dev.
// Jobs are the background tasks that share the handler's wiring (same event
// bus, same settings) and so are built together with it; cmd/api runs them,
// tests call Tick directly.
type Jobs struct {
	// NoShow marks customer bookings that never arrived as no-show when the
	// platform setting no_show_auto_cancel_min is on.
	NoShow *queue.NoShowSweeper
}

func New(database *gorm.DB, cfg config.Config, smsSender sms.Sender, otpSender sms.OTPSender, pushSender push.Sender, fileStorage storage.Storage, webPush webpush.Sender) (http.Handler, Jobs) {
	// Sentry is production-only: an empty DSN here (whether Monitoring.DSN was
	// never set, or this just isn't a production deploy) makes the middleware
	// a passthrough.
	sentryDSN := ""
	if cfg.IsProduction() {
		sentryDSN = cfg.Monitoring.DSN
	}
	router, v1 := httpserver.NewRouter(database, cfg.HTTP.CORSAllowedOrigins, sentryDSN, cfg.HTTP.TrustProxyHeaders, cfg.IsProduction())
	httpserver.MountStatic(router, cfg.Storage.BaseURL, cfg.Storage.Dir)

	jwtManager := jwt.NewManager(cfg.Auth.AccessTokenSecret, cfg.Auth.AccessTokenTTL).
		WithPrivilegedTTL(cfg.Auth.StaffAccessTokenTTL)

	userRepo := user.NewRepository(database)
	settingsRepo := platformsettings.NewRepository(database)
	userHandler := user.NewHandler(userRepo)

	authRepo := auth.NewRepository(database)
	authService := auth.NewService(authRepo, userRepo, otpSender, jwtManager, cfg.Auth)
	authService.SetLoginLockout(ratelimit.NewLockout(cfg.RateLimit.LoginMaxFailures, cfg.RateLimit.LoginLockout))
	// One budget for every endpoint that checks a signed-in user's password.
	passwordLockout := ratelimit.NewLockout(cfg.RateLimit.PasswordMaxFailures, cfg.RateLimit.PasswordLockout)
	authService.SetPasswordLockout(passwordLockout)
	authHandler := auth.NewHandler(authService, jwtManager)
	passkeyService, err := auth.NewPasskeyService(authService, authRepo, userRepo, cfg.Passkey)
	if err != nil {
		// config.Load validates the passkey settings, so this is a wiring bug.
		panic(err)
	}
	passkeyHandler := auth.NewPasskeyHandler(passkeyService, cfg.Passkey)

	wpRepo := washingpoint.NewRepository(database)

	scheduleRepo := schedule.NewRepository(database)
	scheduleManager := schedule.NewManager(scheduleRepo)
	scheduleHandler := schedule.NewHandler(scheduleRepo, scheduleManager, wpRepo)

	queueBus := eventbus.New()

	boxRepo := box.NewRepository(database)
	boxManager := box.NewManager(boxRepo)
	boxHandler := box.NewHandler(boxRepo, boxManager, queueBus)

	wpHandler := washingpoint.NewHandler(wpRepo, scheduleManager, boxManager, userRepo, authRepo)
	wpHandler.SetPasswordLockout(passwordLockout)

	serviceRepo := service.NewRepository(database)
	serviceManager := service.NewManager(serviceRepo)
	serviceHandler := service.NewHandler(serviceRepo, serviceManager, wpRepo)

	carRepo := car.NewRepository(database)
	carHandler := car.NewHandler(carRepo)

	queueRepo := queue.NewRepository(database)
	queueManager := queue.NewManager(database, queueRepo, carRepo, serviceRepo, wpRepo, scheduleRepo, boxRepo, queueBus)
	queueManager.SetSettings(settingsRepo)
	queueManager.SetBookingsPerHour(cfg.RateLimit.BookingsPerHour)
	queueHandler := queue.NewHandler(queueRepo, queueManager, wpRepo, serviceRepo, userRepo, carRepo, scheduleRepo, boxRepo, queueBus)

	staffNotifyRepo := staffnotify.NewRepository(database)
	queueManager.SetStaffNotifier(staffnotify.NewService(staffNotifyRepo, queueHandler, webPush))
	vapidPublicKey := ""
	if webPush != nil {
		vapidPublicKey = cfg.WebPush.PublicKey
	}
	staffNotifyHandler := staffnotify.NewHandler(staffNotifyRepo, queueRepo, queueHandler, vapidPublicKey)

	deviceRepo := device.NewRepository(database)
	deviceHandler := device.NewHandler(deviceRepo)

	notificationRepo := notification.NewRepository(database)
	notificationManager := notification.NewManager(notificationRepo, userRepo, queueRepo, deviceRepo, wpRepo, smsSender, pushSender)
	notificationHandler := notification.NewHandler(notificationRepo, notificationManager)
	notificationManager.SetSettings(settingsRepo)
	queueManager.SetStageNotifier(notificationManager)

	ownerRepo := owner.NewRepository(database)
	ownerHandler := owner.NewHandler(ownerRepo)

	connectionRequestRepo := connectionrequest.NewRepository(database)
	connectionRequestManager := connectionrequest.NewManager(connectionRequestRepo, ownerRepo, wpRepo, scheduleManager, boxManager)
	connectionRequestManager.SetSettings(settingsRepo)
	connectionRequestHandler := connectionrequest.NewHandler(connectionRequestRepo, connectionRequestManager)

	photoRepo := photo.NewRepository(database)
	photoManager := photo.NewManager(photoRepo, fileStorage)
	photoHandler := photo.NewHandler(photoRepo, photoManager, wpRepo)

	bookingPhotoRepo := bookingphoto.NewRepository(database)
	bookingPhotoManager := bookingphoto.NewManager(bookingPhotoRepo, fileStorage)
	bookingPhotoHandler := bookingphoto.NewHandler(bookingPhotoRepo, bookingPhotoManager, queueRepo)

	adminHandler := admin.NewHandler(wpRepo, ownerRepo, serviceRepo, queueRepo, photoRepo, userRepo, admin.NewAnalyticsRepository(database), platformsettings.NewHandler(settingsRepo))

	qrCodeRepo := qrcode.NewRepository(database)
	qrCodeManager := qrcode.NewManager(qrCodeRepo, wpRepo, queueRepo)
	qrCodeHandler := qrcode.NewHandler(qrCodeRepo, qrCodeManager, wpRepo)

	authenticate := authHandler.Middleware()
	// A display account is signed in on an unattended screen, so every
	// authenticated route refuses it unless it opts in (requireBoard, /me and
	// logout below).
	notDisplay := auth.ForbidRole(string(user.RoleDisplay))
	requireAuth := func(next http.Handler) http.Handler { return authenticate(notDisplay(next)) }
	requireBoard := []func(http.Handler) http.Handler{
		authenticate,
		auth.RequireRole(string(user.RoleStaff), string(user.RoleAdmin), string(user.RoleDisplay)),
	}
	requireStaff := []func(http.Handler) http.Handler{
		requireAuth,
		auth.RequireRole(string(user.RoleStaff), string(user.RoleAdmin)),
	}
	// requireQueueOps additionally admits worker (docs/PLAN_WEB_APPS.md
	// phase 7) — narrower than requireStaff on purpose: a shift technician
	// gets the live queue/box surface (board, status, pause/resume,
	// live-boxes) but not washingpoint/service/photo/schedule/box
	// management, which stays requireStaff (staff/admin only).
	requireQueueOps := []func(http.Handler) http.Handler{
		requireAuth,
		auth.RequireRole(string(user.RoleStaff), string(user.RoleWorker), string(user.RoleAdmin)),
	}
	// requireAdmin gates the network-wide admin app's own surface (owners,
	// connection requests) — staff are scoped to one point (see
	// user.User.WashingPointID) and have no business managing another
	// point's owner or the onboarding queue.
	requireAdmin := []func(http.Handler) http.Handler{
		requireAuth,
		auth.RequireRole(string(user.RoleAdmin)),
	}

	rl := cfg.RateLimit
	authHandler.RegisterPublicRoutes(v1, auth.PublicLimits{
		Login:      ratelimit.PerIP(rl.LoginPerMinute, time.Minute),
		OTPRequest: ratelimit.PerIP(rl.OTPRequestPerHour, time.Hour),
		OTPVerify:  ratelimit.PerIP(rl.OTPVerifyPerHour, time.Hour),
	})
	passkeyHandler.RegisterPublicRoutes(v1,
		ratelimit.PerIP(rl.PasskeyLoginPerMinute, time.Minute),
		ratelimit.PerIP(rl.PasskeyLoginPerMinute, time.Minute))
	passkeyHandler.RegisterWellKnownRoutes(router)
	wpHandler.RegisterRoutes(v1, requireStaff...)
	serviceHandler.RegisterRoutes(v1, requireStaff...)
	queueHandler.RegisterRoutes(v1, requireAuth, requireStaff, requireQueueOps, requireBoard, queue.Limits{
		Availability: ratelimit.PerIP(rl.AvailabilityPerMinute, time.Minute),
		// One limiter for both stream routes so they share a per-user budget.
		Streams: ratelimit.StreamsPerUser(rl.StreamsPerUser),
	})
	notificationHandler.RegisterRoutes(v1, requireAuth, requireStaff...)
	staffNotifyHandler.RegisterRoutes(v1, requireAuth, auth.RequireRole(string(user.RoleStaff), string(user.RoleWorker)))
	ownerHandler.RegisterRoutes(v1, requireAdmin...)
	// Public landing-page form: 10 submissions per IP per hour.
	connectionRequestHandler.RegisterRoutes(v1, ratelimit.New(10, time.Hour).Middleware, requireAdmin...)
	adminHandler.RegisterRoutes(v1, requireAdmin...)
	photoHandler.RegisterRoutes(v1, requireStaff...)
	bookingPhotoHandler.RegisterRoutes(v1, requireQueueOps...)
	scheduleHandler.RegisterRoutes(v1, requireStaff...)
	boxHandler.RegisterRoutes(v1, requireStaff...)
	// One limiter for both scan paths so they share a per-IP budget.
	scanLimit := ratelimit.PerIP(rl.QRScanPerMinute, time.Minute)
	qrCodeHandler.RegisterRoutes(v1, requireAdmin, requireStaff, scanLimit)
	qrCodeHandler.RegisterShortLinkRoutes(router, scanLimit)

	v1.Group(func(signedIn chi.Router) {
		signedIn.Use(authenticate)
		authHandler.RegisterAuthenticatedRoutes(signedIn, notDisplay)
		userHandler.RegisterRoutes(signedIn, notDisplay)
	})
	v1.Group(func(protected chi.Router) {
		protected.Use(requireAuth)
		carHandler.RegisterRoutes(protected)
		deviceHandler.RegisterRoutes(protected)
	})
	v1.Group(func(customers chi.Router) {
		customers.Use(requireAuth, auth.RequireRole(string(user.RoleCustomer)))
		passkeyHandler.RegisterCustomerRoutes(customers)
	})

	return router, Jobs{NoShow: queue.NewNoShowSweeper(queueManager, time.Minute)}
}

// NewNotificationScheduler builds the background job that sends the
// time-based booking notifications (1h reminder, 5-minute late nudge). It is
// separate from New because it runs alongside the HTTP server, not inside a
// request; cmd/api starts it, tests call Tick directly.
func NewNotificationScheduler(database *gorm.DB, smsSender sms.Sender, pushSender push.Sender, interval time.Duration) *notification.Scheduler {
	notificationRepo := notification.NewRepository(database)
	manager := notification.NewManager(
		notificationRepo,
		user.NewRepository(database),
		queue.NewRepository(database),
		device.NewRepository(database),
		washingpoint.NewRepository(database),
		smsSender,
		pushSender,
	)
	return notification.NewScheduler(notificationRepo, manager, interval)
}
