package worker

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"

	redisplatform "github.com/quantadude/tomato/internal/platform/redis"
	"github.com/quantadude/tomato/internal/riders"
)

// workerRedisDB reads the shared worker-test logical database. The
// integration tests need the number itself, because worker.Run takes it
// in the config.
func workerRedisDB(t *testing.T) int {
	t.Helper()
	db := 12
	if raw := os.Getenv("TEST_WORKER_REDIS_DB"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			t.Fatalf("TEST_WORKER_REDIS_DB = %q: must be a non-negative integer", raw)
		}
		db = parsed
	}
	return db
}

// openTestRedis connects to a dedicated logical database (default 12) so
// the worker tests never touch db 0, the seed tests' db 15 or the riders
// tests' db 14.
func openTestRedis(t *testing.T) *goredis.Client {
	t.Helper()
	addr := firstSet("TEST_WORKER_REDIS_ADDR", "TEST_REDIS_ADDR", "REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set; skipping Redis test")
	}
	db := workerRedisDB(t)
	ctx := context.Background()
	client, err := redisplatform.Open(ctx, addr, "", db)
	if err != nil {
		t.Fatalf("open worker-test Redis db %d at %s: %v", db, addr, err)
	}
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("flush worker-test Redis db %d: %v", db, err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func firstSet(names ...string) string {
	for _, name := range names {
		if v := os.Getenv(name); v != "" {
			return v
		}
	}
	return ""
}

// The sweeper the worker runs must reclaim a silent rider on its own
// ticker and must stop when the context is cancelled.
func TestSweepLoopSweepsOnItsTickerAndStopsOnCancel(t *testing.T) {
	client := openTestRedis(t)
	ctx := context.Background()

	stale := uuid.NewString()
	if err := riders.Ping(ctx, client, stale, 28.61, 77.20); err != nil {
		t.Fatalf("ping stale rider: %v", err)
	}
	if _, err := client.ZAdd(ctx, riders.SeenKey, goredis.Z{
		Member: stale, Score: float64(time.Now().Add(-2 * time.Minute).Unix())}).Result(); err != nil {
		t.Fatalf("backdate stale rider: %v", err)
	}

	loopCtx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	go func() {
		sweepLoop(loopCtx, client, 20*time.Millisecond, logger)
		close(stopped)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		exists, err := client.ZScore(ctx, riders.SeenKey, stale).Result()
		if err == goredis.Nil {
			break
		}
		if err != nil {
			t.Fatalf("read freshness during sweep: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("sweep loop never removed the stale rider; score = %v", exists)
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("sweep loop did not stop after cancel")
	}
}
