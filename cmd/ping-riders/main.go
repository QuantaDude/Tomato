// Command ping-riders refreshes the seeded riders' Redis presence every
// five seconds: the seed writes seen scores 10 to 50 s old and the freshness
// window is 60 s, so without pings the fleet goes dark within a minute.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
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

	// guard 3: the Redis host must be local — the dev passwords are
	// published, so the pings may never reach a remote server
	if err := checkRedisHost(cfg.RedisAddr); err != nil {
		logger.Error("refusing to ping: " + err.Error())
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

// checkRedisHost refuses a REDIS_ADDR pointing anywhere but a local Redis,
// mirroring the seed's database guard: the dev passwords are published, so
// the pings must stay on a local instance.
func checkRedisHost(addr string) error {
	host := hostOnly(addr)
	if !allowedRedisHost(host) {
		return fmt.Errorf("REDIS_ADDR targets host %q; only localhost, a"+
			" loopback address, a Unix socket or the compose service name"+
			" (redis) are allowed", host)
	}
	return nil
}

// hostOnly splits the host off a host:port address; anything without a
// port (a socket path or bare hostname) is the host itself.
func hostOnly(addr string) string {
	if strings.HasPrefix(addr, "/") {
		return addr // a Unix socket path
	}
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

// allowedRedisHost accepts local targets only: localhost, loopback IPs,
// Unix socket paths, an empty host, and the compose redis service.
func allowedRedisHost(host string) bool {
	switch host {
	case "", "localhost", "redis":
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
