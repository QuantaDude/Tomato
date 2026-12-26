// Package ratelimit counts requests per key in fixed Redis windows
// (ARCHITECTURE section 12): one atomic Lua INCR sets the expiry on the
// first hit. Redis failing allows the request (DECISIONS 80).
package ratelimit

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// limiterTimeout bounds one window check while Redis is unreachable: a
// down store must delay the request by milliseconds, not seconds.
const limiterTimeout = 200 * time.Millisecond

// errLogGap throttles the fail-open warning to one line per interval:
// the limiter runs on every request, and an outage would otherwise log
// one line per request.
const errLogGap = 30 * time.Second

// countScript increments the window key and reads its remaining TTL in
// one round trip, so the counter and its expiry move atomically.
var countScript = goredis.NewScript(`
local n = redis.call('INCR', KEYS[1])
if n == 1 then redis.call('PEXPIRE', KEYS[1], ARGV[1]) end
return {n, redis.call('PTTL', KEYS[1])}
`)

// Limiter is the shared Redis counter. It is safe for concurrent use;
// a nil client (or a nil Limiter) allows everything.
type Limiter struct {
	redis *goredis.Client
	log   *slog.Logger

	// lastErr tracks when the outage warning last fired
	lastErrLog atomic.Int64
}

// New builds the limiter over an existing client. A nil client means
// the deployment runs without Redis for limiting, and every call allows.
func New(client *goredis.Client, logger *slog.Logger) *Limiter {
	if logger == nil {
		logger = slog.Default()
	}
	return &Limiter{redis: client, log: logger}
}

// Allow counts one request for key inside the fixed window and reports
// whether it is inside the limit, plus how long to wait when not. The
// window's epoch is part of the key, so stale keys expire on their own.
func (l *Limiter) Allow(ctx context.Context, key string, limit int64, window time.Duration) (ok bool, retryAfter time.Duration) {
	if l == nil || l.redis == nil || limit <= 0 || window <= 0 {
		return true, 0
	}
	windowSec := int64(window / time.Second)
	if windowSec < 1 {
		windowSec = 1
	}
	windowMs := windowSec * 1000
	epoch := time.Now().Unix() / windowSec
	fullKey := fmt.Sprintf("%s:%d", key, epoch)

	checkCtx, cancel := context.WithTimeout(ctx, limiterTimeout)
	defer cancel()
	result, err := countScript.Run(checkCtx, l.redis, []string{fullKey}, windowMs+1000).Result()
	if err != nil {
		// Redis is disposable: the request passes, the warning is rare
		l.logOutage(err)
		return true, 0
	}
	values, okSlice := result.([]interface{})
	if !okSlice || len(values) != 2 {
		// an unexpected shape is not the request's fault: allow
		return true, 0
	}
	count, _ := values[0].(int64)
	if count <= limit {
		return true, 0
	}
	ttl, _ := values[1].(int64)
	if ttl <= 0 || ttl > windowMs {
		// the key carries one second of expiry grace past the window;
		// the caller never waits more than the window itself
		ttl = windowMs
	}
	return false, time.Duration(ttl) * time.Millisecond
}

// logOutage warns about an unreachable store at most once per gap.
func (l *Limiter) logOutage(err error) {
	now := time.Now().Unix()
	last := l.lastErrLog.Load()
	if now-last < int64(errLogGap/time.Second) {
		return
	}
	if l.lastErrLog.CompareAndSwap(last, now) {
		l.log.Warn("rate limiter store unreachable; allowing requests",
			"error", err)
	}
}
