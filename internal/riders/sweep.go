package riders

import (
	"context"
	"fmt"

	goredis "github.com/redis/go-redis/v9"
)

// sweepBatch caps one script call, so one sweep over a huge fleet cannot
// hold the Redis lock for long stretches.
const sweepBatch = 500

// sweepScript removes riders whose freshness score reached the cutoff from
// riders:seen and riders:geo. Geo keys are zsets underneath, so ZREM drops
// the position; the script is atomic, so a ping that lands mid-sweep is
// judged by its own fresh score, never wiped.
var sweepScript = goredis.NewScript(`
local stale = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', ARGV[1], 'LIMIT', 0, ARGV[2])
for _, member in ipairs(stale) do
	redis.call('ZREM', KEYS[1], member)
	redis.call('ZREM', KEYS[2], member)
end
return #stale
`)

// Sweep removes riders silent for OnlineWindow or more from the location
// store and returns how many went. Nothing depends on it for correctness:
// Nearest filters on riders:seen anyway, so the sweep only reclaims the
// geo entries and memory.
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
