package ratelimit

import (
	"context"
	"net"
	"os"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	redisplatform "github.com/quantadude/tomato/internal/platform/redis"
)

func testRedis(t *testing.T) *goredis.Client {
	t.Helper()
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set; skipping rate limiter test")
	}
	client := goredis.NewClient(&goredis.Options{Addr: addr, DB: 14})
	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Skipf("Redis at %s is unavailable; skipping: %v", addr, err)
	}
	if err := client.FlushDB(context.Background()).Err(); err != nil {
		t.Fatalf("flush rate-limit test Redis db 14: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestAllowCountsTheWindowAndBlocksPastTheLimit(t *testing.T) {
	client := testRedis(t)
	limiter := New(client, nil)

	for i := 1; i <= 3; i++ {
		ok, retryAfter := limiter.Allow(context.Background(), "rl:test:rider", 3, time.Minute)
		if !ok {
			t.Fatalf("request %d inside the limit was refused", i)
		}
		if retryAfter != 0 {
			t.Fatalf("request %d retryAfter = %v, want 0 while allowed", i, retryAfter)
		}
	}
	ok, retryAfter := limiter.Allow(context.Background(), "rl:test:rider", 3, time.Minute)
	if ok {
		t.Fatal("the fourth request inside a limit of three was allowed")
	}
	if retryAfter <= 0 || retryAfter > time.Minute {
		t.Fatalf("retryAfter = %v, want inside (0, 1m]", retryAfter)
	}

	// the window key is separate per scope: another key starts at zero
	ok, _ = limiter.Allow(context.Background(), "rl:test:other", 3, time.Minute)
	if !ok {
		t.Fatal("a different key counted against the first key's window")
	}
}

func TestAllowFailsOpenWhenRedisIsUnreachable(t *testing.T) {
	// port 1 is closed and refuses fast; the limiter must not turn the
	// outage into either a refusal or a long hang
	limiter := New(goredis.NewClient(&goredis.Options{Addr: "127.0.0.1:1"}), nil)
	start := time.Now()
	ok, retryAfter := limiter.Allow(context.Background(), "rl:test:down", 1, time.Minute)
	if !ok || retryAfter != 0 {
		t.Fatalf("unreachable Redis refused the request: ok=%v retryAfter=%v", ok, retryAfter)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("the unreachable check took %v; the fail-open must be fast", elapsed)
	}
}

func TestNilLimiterAllowsEverything(t *testing.T) {
	var limiter *Limiter
	ok, retryAfter := limiter.Allow(context.Background(), "rl:anything", 1, time.Minute)
	if !ok || retryAfter != 0 {
		t.Fatalf("nil limiter refused: ok=%v retryAfter=%v", ok, retryAfter)
	}
	limiter = New(nil, nil)
	ok, _ = limiter.Allow(context.Background(), "rl:anything", 1, time.Minute)
	if !ok {
		t.Fatal("limiter without a client refused the request")
	}
}

// TestAllowFailsOpenFastWhenTheStoreStalls: a store that accepts the
// connection but never replies is the outage the 200 ms window must bound
// (DECISIONS 80). The client is built the way the API and web mains build
// it, so the context deadline must reach the socket read.
func TestAllowFailsOpenFastWhenTheStoreStalls(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		var held []net.Conn
		for {
			conn, err := ln.Accept()
			if err != nil {
				for _, c := range held {
					_ = c.Close()
				}
				return
			}
			held = append(held, conn)
		}
	}()

	client := redisplatform.NewClient(ln.Addr().String(), "", 0)
	t.Cleanup(func() { _ = client.Close() })
	limiter := New(client, nil)

	started := time.Now()
	ok, retryAfter := limiter.Allow(context.Background(), "rl:stalled", 1, time.Minute)
	elapsed := time.Since(started)
	if !ok || retryAfter != 0 {
		t.Fatalf("a stalled store refused the request: ok=%v retryAfter=%v", ok, retryAfter)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Allow took %v against a stalled store; the 200 ms window must bound it", elapsed)
	}
}
