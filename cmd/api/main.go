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

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/config"
	"github.com/quantadude/tomato/internal/httpapi"
	"github.com/quantadude/tomato/internal/platform/postgres"
	redisplatform "github.com/quantadude/tomato/internal/platform/redis"
	"github.com/quantadude/tomato/internal/worker"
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

	level := slog.LevelInfo
	switch cfg.LogLevel {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	logger = slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))

	// migrations and the admin seed can contend with a second replica booting
	// at the same time, so give the startup phase room to wait
	startupCtx, cancelStartup := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelStartup()

	db, err := postgres.Open(startupCtx, cfg.DatabaseURL)
	if err != nil {
		logger.Error("connect database", "error", err)
		os.Exit(1)
	}
	defer db.Close()

	// a fresh deployment brings its own schema up: the embedded
	// migrations/*.up.sql run under the migration advisory lock, with the
	// same schema_migrations bookkeeping as scripts/migrate.sh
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
	if cfg.AdminPassword == config.DefaultAdminPassword {
		logger.Warn("ADMIN_PASSWORD is the default; change it before deploying")
	}

	redisClient, err := redisplatform.Open(startupCtx, cfg.RedisAddr, cfg.RedisPassword, cfg.RedisDB)
	if err != nil {
		logger.Error("connect Redis", "error", err)
		os.Exit(1)
	}
	defer redisClient.Close()
	cancelStartup()

	api := httpapi.NewServer(httpapi.Dependencies{
		DB:          db,
		Redis:       redisClient,
		EvalEnabled: cfg.EvalEnabled,
		JWTSecret:   []byte(cfg.JWTSecret),
		Defaults: auth.Defaults{
			Lat:           cfg.DefaultLat,
			Lng:           cfg.DefaultLng,
			RiderCapacity: cfg.DefaultRiderCapacity,
		},
		Logger: logger,
	})
	server := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           api.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// RUN_WORKER runs dispatch in the same process, so a single-service
	// deployment still dispatches and sweeps (decision 12)
	var workerDone <-chan error
	if cfg.RunWorker {
		workerDone = startWorker(ctx, cfg, logger)
	}

	serverErr := make(chan error, 1)
	go func() {
		logger.Info("API listening", "addr", cfg.HTTPAddr)
		serverErr <- server.ListenAndServe()
	}()

	select {
	case err := <-serverErr:
		if !errors.Is(err, http.ErrServerClosed) {
			logger.Error("HTTP server failed", "error", err)
			os.Exit(1)
		}
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			logger.Error("HTTP server shutdown failed", "error", err)
		}
	}
	if workerDone != nil {
		// shutdown waits for the in-process worker: a worker failure
		// must fail the process, not leave a half-running service
		if err := <-workerDone; err != nil {
			logger.Error("in-process worker failed", "error", err)
			os.Exit(1)
		}
	}
}

// startWorker runs the dispatch worker in-process when RUN_WORKER is on.
// The result channel yields worker.Run's error once ctx is cancelled or
// the worker fails on its own, so the caller's shutdown can wait for it.
func startWorker(ctx context.Context, cfg config.Config, logger *slog.Logger) <-chan error {
	done := make(chan error, 1)
	go func() {
		logger.Info("RUN_WORKER is on: dispatch worker running in-process")
		done <- worker.Run(ctx, cfg.RedisAddr, cfg.RedisPassword, cfg.RedisDB, logger)
	}()
	return done
}
