// Command ping-riders refreshes the seeded riders' Redis presence in a loop
// so dispatch testing works against a live fleet: the seed writes seen
// scores 10 to 50 seconds in the past, and the freshness window is 60
// seconds, so without pings the fleet goes dark within a minute.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/quantadude/tomato/internal/config"
	redisplatform "github.com/quantadude/tomato/internal/platform/redis"
	"github.com/quantadude/tomato/internal/seed"
)

// PingInterval matches the 5 s the README documents for make ping-riders.
const PingInterval = 5 * time.Second

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	// .env read in-process, literally; the real environment wins
	if err := config.ApplyDotEnv(".env"); err != nil {
		logger.Error("load .env", "error", err)
		os.Exit(1)
	}

	// the same opt-in as the seed: this writes presence, so never by default
	if os.Getenv("SEED_DEVELOPMENT") != "true" {
		logger.Error("refusing to ping: SEED_DEVELOPMENT=true is required " +
			"(development and test Redis only, see README)")
		os.Exit(1)
	}
	if env := os.Getenv("APP_ENV"); env != "" && !config.IsDevelopmentEnv(env) {
		logger.Error("refusing to ping: APP_ENV is " + env +
			"; this command may only run with APP_ENV=development or test")
		os.Exit(1)
	}

	cfg, err := config.Load()
	if err != nil {
		logger.Error("load configuration", "error", err)
		os.Exit(1)
	}

	client, err := redisplatform.Open(context.Background(), cfg.RedisAddr, cfg.RedisPassword, cfg.RedisDB)
	if err != nil {
		logger.Error("connect Redis", "error", err)
		os.Exit(1)
	}
	defer client.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	ticker := time.NewTicker(PingInterval)
	defer ticker.Stop()
	logger.Info("pinging seeded rider presence", "redis", cfg.RedisAddr, "interval", PingInterval.String())
	for {
		if err := seed.PingRiders(ctx, client); err != nil {
			if ctx.Err() != nil {
				break
			}
			logger.Error("ping riders", "error", err)
		}
		select {
		case <-ctx.Done():
			logger.Info("ping loop stopped")
			return
		case <-ticker.C:
		}
	}
}
