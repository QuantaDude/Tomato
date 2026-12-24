package riders

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/platform/redis"
)

// openTestRedis connects to a dedicated logical database (default 14) so
// the riders tests never touch db 0 or the seed tests' db 15. The database
// is flushed on open, so tests must not run in parallel here.
func openTestRedis(t *testing.T) *goredis.Client {
	t.Helper()
	addr := firstEnv("TEST_RIDERS_REDIS_ADDR", "TEST_REDIS_ADDR", "REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set; skipping Redis test")
	}
	db := 14
	if raw := os.Getenv("TEST_RIDERS_REDIS_DB"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			t.Fatalf("TEST_RIDERS_REDIS_DB = %q: must be a non-negative integer", raw)
		}
		db = parsed
	}
	ctx := context.Background()
	client, err := redis.Open(ctx, addr, "", db)
	if err != nil {
		t.Fatalf("open riders-test Redis db %d at %s: %v", db, addr, err)
	}
	// a fresh database for every test, and leftovers from a crashed run
	// cannot leak into this one
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("flush riders-test Redis db %d: %v", db, err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func firstEnv(names ...string) string {
	for _, name := range names {
		if v := os.Getenv(name); v != "" {
			return v
		}
	}
	return ""
}

// Ping must write the position, refresh the score and publish the event:
// all three, because dispatch reads geo and seen while tracking reads
// the channel.
func TestPingRecordsPresenceAndPublishes(t *testing.T) {
	client := openTestRedis(t)
	ctx := context.Background()
	rider := uuid.NewString()

	sub := client.Subscribe(ctx, ChannelPrefix+rider)
	t.Cleanup(func() { _ = sub.Close() })
	if _, err := sub.Receive(ctx); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	before := time.Now().Unix()
	if err := Ping(ctx, client, rider, 28.6119, 77.2091); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}

	positions, err := client.GeoPos(ctx, GeoKey, rider).Result()
	if err != nil || len(positions) != 1 || positions[0] == nil {
		t.Fatalf("GEOPOS after ping: %v %v", positions, err)
	}
	if math.Abs(positions[0].Latitude-28.6119) > 1e-4 || math.Abs(positions[0].Longitude-77.2091) > 1e-4 {
		t.Fatalf("GEOPOS = (%v, %v), want the pinged coordinates", positions[0].Latitude, positions[0].Longitude)
	}

	score, err := client.ZScore(ctx, SeenKey, rider).Result()
	if err != nil {
		t.Fatalf("freshness score missing: %v", err)
	}
	if score < float64(before) || score > float64(time.Now().Unix()) {
		t.Fatalf("freshness score = %v, want the ping's unix time", score)
	}

	event, err := sub.ReceiveTimeout(ctx, 2*time.Second)
	if err != nil {
		t.Fatalf("receive published event: %v", err)
	}
	message, ok := event.(*goredis.Message)
	if !ok {
		t.Fatalf("pub/sub delivered %T, want *redis.Message", event)
	}
	var got PingEvent
	if err := json.Unmarshal([]byte(message.Payload), &got); err != nil {
		t.Fatalf("decode event payload %q: %v", message.Payload, err)
	}
	if got.Lat != 28.6119 || got.Lng != 77.2091 || got.Ts < before {
		t.Fatalf("event = %+v, want the pinged location and timestamp", got)
	}
}

// Nearest keeps geo order, drops riders outside the radius and excludes a
// silent rider even though his position is still in the geo key — the
// exclusion must not wait for the sweeper.
func TestNearestOrdersAndExcludesSilentRiders(t *testing.T) {
	client := openTestRedis(t)
	ctx := context.Background()

	// ~111 km per degree of latitude: these offsets are ~0.1/0.2/0.3/2 km
	const anchorLat, anchorLng = 28.6100, 77.2000
	silent := uuid.NewString() // 100 m away, last ping two minutes ago
	fresh200 := uuid.NewString()
	fresh300 := uuid.NewString()
	fresh2000 := uuid.NewString()

	if err := Ping(ctx, client, silent, anchorLat+0.0009, anchorLng); err != nil {
		t.Fatalf("ping silent rider: %v", err)
	}
	if _, err := client.ZAdd(ctx, SeenKey, goredis.Z{
		Member: silent, Score: float64(time.Now().Add(-2 * time.Minute).Unix())}).Result(); err != nil {
		t.Fatalf("backdate silent rider: %v", err)
	}
	for _, r := range []struct {
		id  string
		lat float64
	}{{fresh200, anchorLat + 0.0018}, {fresh300, anchorLat + 0.0027}, {fresh2000, anchorLat + 0.018}} {
		if err := Ping(ctx, client, r.id, r.lat, anchorLng); err != nil {
			t.Fatalf("ping %s: %v", r.id, err)
		}
	}

	got, err := Nearest(ctx, client, anchorLat, anchorLng, 1, 0)
	if err != nil {
		t.Fatalf("Nearest() error = %v", err)
	}
	if len(got) != 2 || got[0].ID != fresh200 || got[1].ID != fresh300 {
		t.Fatalf("Nearest(1 km) = %+v, want %s then %s, silent %s excluded",
			got, fresh200, fresh300, silent)
	}
	if got[0].DistanceM >= got[1].DistanceM {
		t.Fatalf("Nearest(1 km) = %+v, want ascending distance", got)
	}
	if math.Abs(got[0].DistanceM-200) > 25 || math.Abs(got[1].DistanceM-300) > 25 {
		t.Fatalf("Nearest(1 km) distances = %+v, want ~200 m and ~300 m", got)
	}

	got, err = Nearest(ctx, client, anchorLat, anchorLng, 5, 0)
	if err != nil {
		t.Fatalf("Nearest(5 km) error = %v", err)
	}
	if len(got) != 3 || got[2].ID != fresh2000 {
		t.Fatalf("Nearest(5 km) = %+v, want the 2 km rider last", got)
	}

	// the count is only the starting cap for the geo scan: stale riders
	// no longer consume slots, because the scan doubles until a live
	// rider fits - here the silent rider at 100 m cannot starve the one
	// at 200 m out of a single-slot query
	got, err = Nearest(ctx, client, anchorLat, anchorLng, 5, 1)
	if err != nil {
		t.Fatalf("Nearest(count 1) error = %v", err)
	}
	if len(got) != 1 || got[0].ID != fresh200 {
		t.Fatalf("Nearest(count 1) = %+v, want %s behind the silent rider", got, fresh200)
	}

	got, err = Nearest(ctx, client, anchorLat, anchorLng, 5, 2)
	if err != nil {
		t.Fatalf("Nearest(count 2) error = %v", err)
	}
	if len(got) != 2 || got[0].ID != fresh200 || got[1].ID != fresh300 {
		t.Fatalf("Nearest(count 2) = %+v, want %s then %s after the filter",
			got, fresh200, fresh300)
	}
}

// 300 stale riders sit closer to the anchor than one live rider: the
// first 200-candidate geo scan returns only stale riders, so Nearest
// must double the count and still find the live one.
func TestNearestFindsLiveRidersBehindAStaleCrowd(t *testing.T) {
	client := openTestRedis(t)
	ctx := context.Background()

	const anchorLat, anchorLng = 28.6100, 77.2000
	live := uuid.NewString()
	stale := time.Now().Add(-2 * time.Minute).Unix()

	pipe := client.Pipeline()
	for i := range 300 {
		// ~111 km per degree: offsets 0.0009..0.0036 are ~100..400 m out
		id := uuid.NewString()
		pipe.GeoAdd(ctx, GeoKey, &goredis.GeoLocation{
			Name: id, Longitude: anchorLng,
			Latitude: anchorLat + 0.0009 + float64(i)*0.00001})
		pipe.ZAdd(ctx, SeenKey, goredis.Z{Member: id, Score: float64(stale)})
	}
	if _, err := pipe.Exec(ctx); err != nil {
		t.Fatalf("seed the stale crowd: %v", err)
	}
	// the live rider is beyond every stale one, ~500 m out
	if err := Ping(ctx, client, live, anchorLat+0.0045, anchorLng); err != nil {
		t.Fatalf("ping the live rider: %v", err)
	}

	got, err := Nearest(ctx, client, anchorLat, anchorLng, 1, 0)
	if err != nil {
		t.Fatalf("Nearest() error = %v", err)
	}
	if len(got) != 1 || got[0].ID != live {
		t.Fatalf("Nearest() = %+v, want only %s: 300 stale riders at "+
			"100-400 m must not crowd the live rider at ~500 m out", got, live)
	}
}

// The sweeper removes only riders whose freshness expired, keeps everyone
// who just pinged, and is idempotent when nothing is stale.
func TestSweepRemovesOnlySilentRiders(t *testing.T) {
	client := openTestRedis(t)
	ctx := context.Background()

	stale := uuid.NewString()
	fresh := uuid.NewString()
	for _, id := range []string{stale, fresh} {
		if err := Ping(ctx, client, id, 28.61, 77.20); err != nil {
			t.Fatalf("ping %s: %v", id, err)
		}
	}
	if _, err := client.ZAdd(ctx, SeenKey, goredis.Z{
		Member: stale, Score: float64(time.Now().Add(-90 * time.Second).Unix())}).Result(); err != nil {
		t.Fatalf("backdate stale rider: %v", err)
	}

	removed, err := Sweep(ctx, client)
	if err != nil {
		t.Fatalf("Sweep() error = %v", err)
	}
	if removed != 1 {
		t.Fatalf("Sweep() removed = %d, want 1", removed)
	}
	for _, key := range []string{SeenKey, GeoKey} {
		if n, err := client.ZRem(ctx, key, stale).Result(); err != nil || n != 0 {
			t.Fatalf("%s still holds the stale rider (removal = %d, err = %v)", key, n, err)
		}
		if _, err := client.ZScore(ctx, key, fresh).Result(); err != nil {
			t.Fatalf("%s lost the freshly pinged rider: %v", key, err)
		}
	}

	if removed, err := Sweep(ctx, client); err != nil || removed != 0 {
		t.Fatalf("second Sweep() = (%d, %v), want (0, nil)", removed, err)
	}
}

// Sweeping while riders ping must never drop a rider who just pinged: the
// ping is one MULTI transaction and the sweep is one atomic script, so
// they serialize instead of interleaving (the step's race check).
func TestSweepingNeverRemovesRidersWhoJustPinged(t *testing.T) {
	client := openTestRedis(t)
	ctx := context.Background()

	riders := make([]string, 40)
	for i := range riders {
		riders[i] = uuid.NewString()
	}
	memberArgs := make([]interface{}, len(riders))
	for i, id := range riders {
		memberArgs[i] = id
	}

	var sweepers sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		sweepers.Add(1)
		go func() {
			defer sweepers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := Sweep(ctx, client); err != nil {
					t.Errorf("Sweep() during pinging: %v", err)
					return
				}
				time.Sleep(time.Millisecond)
			}
		}()
	}

	for round := 0; round < 2; round++ {
		for _, id := range riders {
			if err := Ping(ctx, client, id, 28.61, 77.20); err != nil {
				t.Errorf("Ping(%s) round %d: %v", id, round, err)
			}
		}
	}
	close(stop)
	sweepers.Wait()

	if removed, err := Sweep(ctx, client); err != nil || removed != 0 {
		t.Fatalf("final Sweep() = (%d, %v), want no freshly pinged rider removed", removed, err)
	}
	scores, err := client.ZMScore(ctx, SeenKey, riders...).Result()
	if err != nil {
		t.Fatalf("read freshness after the race: %v", err)
	}
	for i, score := range scores {
		if score <= onlineCutoff() {
			t.Fatalf("rider %s freshness = %v after pinging; a sweep wiped it", riders[i], score)
		}
	}
}
