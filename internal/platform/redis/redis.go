package redis

import (
	"context"
	"fmt"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// NewClient builds the shared client. ContextTimeoutEnabled is set so a
// context deadline bounds a stalled store too: without it go-redis only
// enforces the deadline on the dial, and a server that accepts connections
// but never replies blocks the 200 ms rate-limiter window for seconds.
func NewClient(addr, password string, db int) *goredis.Client {
	return goredis.NewClient(&goredis.Options{
		Addr:                  addr,
		Password:              password,
		DB:                    db,
		ContextTimeoutEnabled: true,
	})
}

func Open(ctx context.Context, addr, password string, db int) (*goredis.Client, error) {
	client := NewClient(addr, password, db)
	// bound the startup ping itself: a stalled store must fail the boot
	// in seconds, not hold it for the caller's whole startup context
	pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := client.Ping(pingCtx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("ping Redis: %w", err)
	}
	return client, nil
}
