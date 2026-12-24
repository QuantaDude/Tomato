package seed

import (
	"context"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// PingRiders must refresh the online fleet's presence without touching
// offline riders: a stale seen score becomes fresh, the geo positions stay
// at the seeded coordinates, and the offline set stays empty.
func TestPingRidersRefreshesPresence(t *testing.T) {
	h := newHarness(t)
	if h.redis == nil {
		t.Skip("no Redis address configured; presence ping not asserted")
	}
	ctx := context.Background()

	if err := Run(ctx, Deps{DB: h.pool, Redis: h.redis}); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	// age one online rider's freshness out of the 60 s window
	stale := riders[0]
	staleScore := float64(time.Now().Add(-5 * time.Minute).Unix())
	if err := h.redis.ZAdd(ctx, ridersSeenKey, goredis.Z{
		Member: stale.id.String(), Score: staleScore}).Err(); err != nil {
		t.Fatalf("age seen score: %v", err)
	}

	if err := PingRiders(ctx, h.redis); err != nil {
		t.Fatalf("PingRiders() error = %v", err)
	}

	score, err := h.redis.ZScore(ctx, ridersSeenKey, stale.id.String()).Result()
	if err != nil {
		t.Fatalf("read seen score: %v", err)
	}
	if age := time.Now().Unix() - int64(score); age < 0 || age > 5 {
		t.Fatalf("seen score for %s is %ds old after the ping, want fresh", stale.id, age)
	}

	// offline riders are still absent from both keys
	for _, r := range riders {
		if r.online {
			continue
		}
		if err := h.redis.ZScore(ctx, ridersSeenKey, r.id.String()).Err(); err != goredis.Nil {
			t.Fatalf("riders:seen unexpectedly contains offline rider %s: %v", r.id, err)
		}
		pos, err := h.redis.GeoPos(ctx, ridersGeoKey, r.id.String()).Result()
		if err != nil || len(pos) != 1 || pos[0] != nil {
			t.Fatalf("riders:geo unexpectedly contains offline rider %s: %v", r.id, err)
		}
	}

	// the whole documented state still holds after the ping
	assertSeededState(t, h.pool, h.redis)
}
