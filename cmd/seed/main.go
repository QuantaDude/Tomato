// Command seed runs the development dataset (internal/seed) behind explicit
// opt-in, so seeding can never fire during normal API or worker startup;
// `make seed-dev` upserts, `make reset-seed-dev` (--reset) restores.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quantadude/tomato/internal/config"
	"github.com/quantadude/tomato/internal/platform/postgres"
	redisplatform "github.com/quantadude/tomato/internal/platform/redis"
	"github.com/quantadude/tomato/internal/seed"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	reset := flag.Bool("reset", false,
		"restore the seed-owned records to their documented scenarios (make reset-seed-dev)")
	flag.Parse()

	// .env is read in-process and literally (no shell expansion), so values
	// with spaces or $ survive; the real environment always wins
	if err := config.ApplyDotEnv(".env"); err != nil {
		logger.Error("load .env", "error", err)
		os.Exit(1)
	}

	// guard 1: explicit opt-in, never set by the application itself
	if os.Getenv("SEED_DEVELOPMENT") != "true" {
		logger.Error("refusing to seed: SEED_DEVELOPMENT=true is required " +
			"(development and test databases only, see README)")
		os.Exit(1)
	}
	// guard 2: a declared application environment must be development or test
	if env := os.Getenv("APP_ENV"); env != "" && !config.IsDevelopmentEnv(env) {
		logger.Error("refusing to seed: APP_ENV is " + env +
			"; this command may only run with APP_ENV=development or test")
		os.Exit(1)
	}

	cfg, err := config.Load()
	if err != nil {
		logger.Error("load configuration", "error", err)
		os.Exit(1)
	}

	// guard 3: the database host must be local — the dev passwords are
	// published, so the seed must never reach a remote server
	if err := checkSeedHost(cfg.DatabaseURL); err != nil {
		logger.Error("refusing to seed: " + err.Error())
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

	// guard 4: the operator must name the exact database, and the connection
	// must agree, so a stray DATABASE_URL cannot silently target production
	if err := confirmDatabase(ctx, db); err != nil {
		logger.Error("refusing to seed: " + err.Error())
		os.Exit(1)
	}

	redisClient, err := redisplatform.Open(ctx, cfg.RedisAddr, cfg.RedisPassword, cfg.RedisDB)
	if err != nil {
		logger.Error("connect Redis", "error", err)
		os.Exit(1)
	}
	defer redisClient.Close()

	deps := seed.Deps{DB: db, Redis: redisClient, Log: logger}
	if *reset {
		if err := seed.Reset(ctx, deps); err != nil {
			logger.Error("seed reset failed", "error", err)
			os.Exit(1)
		}
		return
	}
	if err := seed.Run(ctx, deps); err != nil {
		logger.Error("seed failed", "error", err)
		os.Exit(1)
	}
}

// checkSeedHost refuses a DATABASE_URL that points anywhere but a local
// database: the development passwords are published, so no remote server
// may ever receive them. pgx resolves the host exactly like the real
// connection will (URL or DSN, including PGHOST).
func checkSeedHost(databaseURL string) error {
	cfg, err := pgx.ParseConfig(databaseURL)
	if err != nil {
		return fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	if !allowedSeedHost(cfg.Host) {
		return fmt.Errorf("DATABASE_URL targets host %q; only localhost, a"+
			" loopback address, a Unix socket or the compose service name"+
			" (postgres) are allowed", cfg.Host)
	}
	return nil
}

// allowedSeedHost accepts local targets only: localhost, loopback IPs, Unix
// socket paths, an unset host, and the compose postgres service.
func allowedSeedHost(host string) bool {
	switch host {
	case "", "localhost", "postgres":
		return true
	}
	if strings.HasPrefix(host, "/") {
		return true // a Unix socket path
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

// confirmDatabase verifies the connection really points at the database the
// operator named in SEED_ALLOWED_DATABASE. A missing variable, a name
// mismatch, or a database that cannot be queried all refuse the run.
func confirmDatabase(ctx context.Context, db *pgxpool.Pool) error {
	allowed := os.Getenv("SEED_ALLOWED_DATABASE")
	if allowed == "" {
		return errors.New("SEED_ALLOWED_DATABASE is not set; name the exact database " +
			"this seed may touch (tomato in .env.example) before running the seed")
	}
	var current string
	if err := db.QueryRow(ctx, "SELECT current_database()").Scan(&current); err != nil {
		return fmt.Errorf("cannot verify the database target: %w", err)
	}
	if current != allowed {
		return fmt.Errorf("connected database is %q but SEED_ALLOWED_DATABASE says %q; "+
			"refusing to touch an unexpected database", current, allowed)
	}
	return nil
}
