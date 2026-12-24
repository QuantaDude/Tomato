package riders

import (
	"context"
	"fmt"

	goredis "github.com/redis/go-redis/v9"
)

// sweepBatch caps one script call, so one sweep over a huge fleet cannot
// hold the Redis lock for long stretches.
const sweepBatch = 500

// sweepScript removes riders whose freshness reached the cutoff from
// riders:seen and riders:geo (geo keys are zsets, so ZREM drops the
// position). It is atomic: a ping landing mid-sweep keeps its fresh score.
var sweepScript = goredis.NewScript(`
local stale = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', ARGV[1], 'LIMIT', 0, ARGV[2])
for _, member in ipairs(stale) do
	redis.call('ZREM', KEYS[1], member)
	redis.call('ZREM', KEYS[2], member)
end
return #stale
`)

// Sweep removes riders silent for OnlineWindow or more from the location
// store and returns how many went. It only reclaims: Nearest filters on
// riders:seen, so nothing correctness-relevant depends on it.
func Sweep(ctx context.Context, client *goredis.Client) (int, error) {
	if client == nil {
		return 0, fmt.Errorf("sweep rider presence: no Redis client")
	}
	cutoff := onlineCutoff()
	removed := 0
	for {
		n, err := sweepScript.Run(ctx, client, []string{SeenKey, GeoKey}, cutoff, sweepBatch).Int()
		if err != nil {
			return removed, fmt.Errorf("sweep rider presence: %w", err)
		}
		removed += n
		if n < sweepBatch {
			return removed, nil
		}
	}
}
