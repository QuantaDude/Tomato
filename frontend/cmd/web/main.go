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

	"github.com/quantadude/tomato/frontend/internal/webapp"
	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/config"
	"github.com/quantadude/tomato/internal/platform/postgres"
	redisplatform "github.com/quantadude/tomato/internal/platform/redis"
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

	// the web binary talks to the same services as the API: one pool, one
	// Redis, the embedded migrations, the seeded admin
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
	cancelStartup()

	app, err := webapp.New(webapp.Dependencies{
		DB:        db,
		Redis:     redisClient,
		JWTSecret: []byte(cfg.JWTSecret),
		AuthDefaults: auth.Defaults{
			Lat:           cfg.DefaultLat,
			Lng:           cfg.DefaultLng,
			RiderCapacity: cfg.DefaultRiderCapacity,
		},
	}, webapp.Config{
		Addr:           webCfg.Addr,
		CookieSecure:   webCfg.CookieSecure,
		LoginPerMin:    cfg.RateLoginPerMin,
		RegisterPerMin: cfg.RateRegisterPerMin,
		TrustedProxies: cfg.TrustedProxies,
		Logger:         logger,
	})
	if err != nil {
		logger.Error("build web app", "error", err)
		os.Exit(1)
	}

	server := &http.Server{
		Addr:              webCfg.Addr,
		Handler:           app.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		// SSE streams in later phases run with no write timeout; phase 1
		// pages are short-lived, but the shape is set now.
		IdleTimeout: 60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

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
