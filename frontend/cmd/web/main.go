// Command web serves the Tomato Live frontend: customer screens at / and
// the admin dashboard at /admin, on port 8081, from one embedded bundle.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/quantadude/tomato/frontend/internal/demo"
	"github.com/quantadude/tomato/frontend/internal/webapp"
	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/config"
	"github.com/quantadude/tomato/internal/dispatch"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/payments"
	"github.com/quantadude/tomato/internal/platform/postgres"
	redisplatform "github.com/quantadude/tomato/internal/platform/redis"
	"github.com/quantadude/tomato/internal/queue"
	"github.com/quantadude/tomato/internal/support"
	"github.com/quantadude/tomato/internal/surge"
	"github.com/quantadude/tomato/internal/tracking"
	"github.com/quantadude/tomato/migrations"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	// .env read in-process, literally; the real environment wins
	if err := config.ApplyDotEnv(".env"); err != nil {
		logger.Error("load .env", "error", err)
		os.Exit(1)
	}

	cfg, err := config.Load()
	if err != nil {
		logger.Error("load configuration", "error", err)
		os.Exit(1)
	}

	webCfg, err := webapp.LoadWebConfig()
	if err != nil {
		logger.Error("load web configuration", "error", err)
		os.Exit(1)
	}

	// the web binary talks to the same services as the API: one pool,
	// one Redis, the embedded migrations, the seeded admin
	startupCtx, cancelStartup := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelStartup()

	db, err := postgres.Open(startupCtx, cfg.DatabaseURL)
	if err != nil {
		logger.Error("connect database", "error", err)
		os.Exit(1)
	}
	defer db.Close()

	applied, err := migrations.Apply(startupCtx, cfg.DatabaseURL)
	if err != nil {
		logger.Error("apply database migrations", "error", err)
		os.Exit(1)
	}
	if applied > 0 {
		logger.Info("database migrations applied", "count", applied)
	}

	if err := auth.EnsureAdmin(startupCtx, db, cfg.AdminEmail, cfg.AdminPassword); err != nil {
		logger.Error("seed admin account", "error", err)
		os.Exit(1)
	}

	redisClient, err := redisplatform.Open(startupCtx, cfg.RedisAddr, cfg.RedisPassword, cfg.RedisDB)
	if err != nil {
		logger.Error("connect Redis", "error", err)
		os.Exit(1)
	}
	defer redisClient.Close()

	// city centre: WEB_CITY_* wins, the shared defaults answer otherwise
	cityLat, cityLng := webCfg.CityLat, webCfg.CityLng
	if cityLat == 0 && cityLng == 0 {
		cityLat, cityLng = cfg.DefaultLat, cfg.DefaultLng
	}

	if webCfg.CatalogSeed {
		if err := webapp.SeedCatalog(startupCtx, db, cityLat, cityLng, webCfg.CatalogRestaurants); err != nil {
			logger.Error("seed web catalog", "error", err)
			os.Exit(1)
		}
	}
	cancelStartup()

	// the same service wiring cmd/api uses, so pages never hop HTTP
	enqueuer := queue.NewEnqueuer(cfg.RedisAddr, cfg.RedisPassword, cfg.RedisDB)
	defer func() { _ = enqueuer.Close() }()

	ordersService := orders.NewService(db)
	dispatchService := dispatch.NewService(db, redisClient, dispatch.Settings{
		Rings:        cfg.DispatchRingsKm,
		OfferTTL:     cfg.OfferTTL,
		CooldownBase: cfg.IgnoreCooldownBase,
		CooldownMax:  cfg.IgnoreCooldownMax,
		MaxWait:      cfg.DispatchMaxWait,
		Surge:        surgeSettings(cfg),
		Batching: dispatch.Batching{
			Enabled:     cfg.BatchingEnabled,
			RestaurantM: cfg.BatchRestaurantM,
			DropM:       cfg.BatchDropM,
			ETAMax:      cfg.BatchETAMax,
		},
	}, enqueuer, logger)
	trackingService := tracking.NewService(db, redisClient, logger)

	// the model is optional: without a key the support template answers
	supportSettings := support.Settings{ETA: trackingService.ETA, Location: cfg.Timezone}
	if cfg.LLMAPIKey != "" {
		model, err := support.NewGeminiModel(context.Background(), cfg.LLMAPIKey, cfg.LLMModel)
		if err != nil {
			logger.Error("create the Gemini client; answering with the template", "error", err)
		} else {
			supportSettings.Model = model
			logger.Info("AI support is on")
		}
	}
	supportService := support.NewService(db, redisClient, supportSettings)
	paymentsService := payments.NewService(db, []byte(cfg.WebhookSecret))

	app, err := webapp.New(webapp.Dependencies{
		DB:            db,
		Redis:         redisClient,
		JWTSecret:     []byte(cfg.JWTSecret),
		AuthDefaults:  auth.Defaults{Lat: cfg.DefaultLat, Lng: cfg.DefaultLng, RiderCapacity: cfg.DefaultRiderCapacity},
		Orders:        ordersService,
		Tracking:      trackingService,
		Support:       supportService,
		Payments:      paymentsService,
		Dispatch:      dispatchService,
		Enqueue:       enqueuer,
		CityLat:       cityLat,
		CityLng:       cityLng,
		SupportPerMin: cfg.RateSupportPerMin,
		MockPay:       webCfg.MockPay,
		DisplayZone:   cfg.Timezone,
	}, webapp.Config{
		Addr:           webCfg.Addr,
		CookieSecure:   webCfg.CookieSecure,
		LoginPerMin:    cfg.RateLoginPerMin,
		RegisterPerMin: cfg.RateRegisterPerMin,
		SupportPerMin:  cfg.RateSupportPerMin,
		MockPay:        webCfg.MockPay,
		CityLat:        cityLat,
		CityLng:        cityLng,
		DisplayZone:    cfg.Timezone,
		TrustedProxies: cfg.TrustedProxies,
		Logger:         logger,
	})
	if err != nil {
		logger.Error("build web app", "error", err)
		os.Exit(1)
	}

	// the demo autopilot is opt-in and loud: it must never share a server
	// with graders or the simulator
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if webCfg.DemoAutopilot {
		go func() {
			if err := demo.Run(ctx, demo.Deps{
				DB:        db,
				Redis:     redisClient,
				Auth:      auth.NewService(db, []byte(cfg.JWTSecret), auth.Defaults{Lat: cityLat, Lng: cityLng, RiderCapacity: cfg.DefaultRiderCapacity}),
				Orders:    ordersService,
				Dispatch:  dispatchService,
				Enqueue:   enqueuer,
				Log:       logger,
				PrepDelay: 25 * time.Second,
				CentreLat: cityLat,
				CentreLng: cityLng,
			}); err != nil && !errors.Is(err, context.Canceled) {
				logger.Error("demo autopilot stopped", "error", err)
			}
		}()
	}

	server := &http.Server{
		Addr:              webCfg.Addr,
		Handler:           app.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		// SSE streams run with no write timeout; page requests are
		// short-lived, but the stream routes need the freedom.
		IdleTimeout: 60 * time.Second,
	}
	// closing the SSE channels lets long streams end with the process
	server.RegisterOnShutdown(app.ShutdownSSE)

	serverErr := make(chan error, 1)
	go func() {
		logger.Info("web listening", "addr", webCfg.Addr)
		serverErr <- server.ListenAndServe()
	}()

	select {
	case err := <-serverErr:
		if !errors.Is(err, http.ErrServerClosed) {
			logger.Error("web server failed", "error", err)
			os.Exit(1)
		}
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			logger.Error("web server shutdown failed", "error", err)
		}
	}
}

// surgeSettings keeps the shared dispatch knobs in one small helper.
func surgeSettings(cfg config.Config) surge.Settings {
	return surge.Settings{
		Enabled:     cfg.SurgeEnabled,
		RingKm:      cfg.SurgeRingKm,
		MinWaiting:  cfg.SurgeMinWaiting,
		MaxRadiusKm: cfg.SurgeMaxRadiusKm,
	}
}
