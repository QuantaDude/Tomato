// Command seed runs the development dataset (internal/seed) behind an
// explicit opt-in, so seeding can never fire during normal API or worker
// startup. It is development and test only: `make seed-dev`.
package main

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/quantadude/tomato/internal/config"
	"github.com/quantadude/tomato/internal/platform/postgres"
	redisplatform "github.com/quantadude/tomato/internal/platform/redis"
	"github.com/quantadude/tomato/internal/seed"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if os.Getenv("SEED_DEVELOPMENT") != "true" {
		logger.Error("refusing to seed: SEED_DEVELOPMENT=true is required " +
			"(development and test databases only, see README)")
		os.Exit(1)
	}

	cfg, err := config.Load()
	if err != nil {
		logger.Error("load configuration", "error", err)
		os.Exit(1)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	db, err := postgres.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		logger.Error("connect database", "error", err)
		os.Exit(1)
	}
	defer db.Close()

	redisClient, err := redisplatform.Open(ctx, cfg.RedisAddr, cfg.RedisPassword, cfg.RedisDB)
	if err != nil {
		logger.Error("connect Redis", "error", err)
		os.Exit(1)
	}
	defer redisClient.Close()

	if err := seed.Run(ctx, seed.Deps{DB: db, Redis: redisClient, Log: logger}); err != nil {
		logger.Error("seed failed", "error", err)
		os.Exit(1)
	}
}
