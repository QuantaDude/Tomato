package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/quantadude/tomato/internal/config"
	"github.com/quantadude/tomato/internal/worker"
	"github.com/quantadude/tomato/migrations"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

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

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// the worker brings its own schema up before it consumes, so a
	// worker-only deployment cannot boot against a missing users table
	startupCtx, cancelStartup := context.WithTimeout(ctx, 30*time.Second)
	defer cancelStartup()
	if _, err := bootSchema(startupCtx, cfg.DatabaseURL, logger); err != nil {
		logger.Error("apply database migrations", "error", err)
		os.Exit(1)
	}
	cancelStartup()

	if err := worker.Run(ctx, cfg.RedisAddr, cfg.RedisPassword, cfg.RedisDB, logger); err != nil {
		logger.Error("worker exited", "error", err)
		os.Exit(1)
	}
}

// bootSchema applies the embedded migrations under the shared advisory
// lock, so the worker may boot before, alongside or after the API.
func bootSchema(ctx context.Context, databaseURL string, logger *slog.Logger) (int, error) {
	applied, err := migrations.Apply(ctx, databaseURL)
	if err != nil {
		return applied, err
	}
	if applied > 0 {
		logger.Info("database migrations applied", "count", applied)
	}
	return applied, nil
}
