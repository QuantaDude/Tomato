package dispatch

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/surge"
)

// surgeEnv is a testEnv whose service carries surge settings and a
// logger writing into a buffer, so the start and stop lines are
// assertable.
func newSurgeEnv(t *testing.T, riderCount int, surgeOn bool) (*testEnv, *bytes.Buffer) {
	t.Helper()
	env := newTestEnv(t, riderCount)
	logs := &bytes.Buffer{}
	settings := DefaultSettings()
	settings.Surge.Enabled = surgeOn
	env.service = NewService(env.pool, env.redis, settings, env.enqueuer,
		slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
	return env, logs
}

// TestSurgeWidensTheSearchRingToReachRidersBeyondTheNormalOne: five
// waiting orders with two free slots surge, and the widened ring reaches
// a rider 6.5 km out that the normal 5 km ring would never see.
func TestSurgeWidensTheSearchRingToReachRidersBeyondTheNormalOne(t *testing.T) {
	env, _ := newSurgeEnv(t, 1, true)
	rider := env.riders[0]
	// 6.5 km east: outside the 5 km ring, inside the 8 km measurement
	// ring and inside the widened 10 km search ring
	env.pingRider(t, rider, 6500)

	var target uuid.UUID
	for i := 0; i < 5; i++ {
		order := env.readyOrder(t, "surge-widen-"+uuid.NewString())
		target = order.ID
	}

	if err := env.service.DispatchReady(context.Background(), target.String()); err != nil {
		t.Fatalf("dispatch under surge: %v", err)
	}
	offers := env.offersForOrder(t, target)
	if len(offers) != 1 || offers[0].Rider != rider.ID {
		t.Fatalf("offers = %+v, want exactly one offer to the 6.5 km rider", offers)
	}
}

// TestSurgeOffDispatchesOnTheNormalRingsOnly: the same geometry with the
// switch off gives today's behaviour — the 6.5 km rider is invisible.
func TestSurgeOffDispatchesOnTheNormalRingsOnly(t *testing.T) {
	env, _ := newSurgeEnv(t, 1, false)
	env.pingRider(t, env.riders[0], 6500)

	var target uuid.UUID
	for i := 0; i < 5; i++ {
		order := env.readyOrder(t, "surge-off-"+uuid.NewString())
		target = order.ID
	}

	if err := env.service.DispatchReady(context.Background(), target.String()); err != nil {
		t.Fatalf("dispatch with surge off: %v", err)
	}
	if offers := env.offersForOrder(t, target); len(offers) != 0 {
		t.Fatalf("offers = %+v, want none: the normal ring must not reach the rider", offers)
	}
}

// TestSurgeNeedsWaitingBeyondTheFreeSlots: demand inside the minimum but
// under the reachable supply does not surge; supply counts only riders
// the normal ring can reach, so a free rider at 7 km is not supply (88).
func TestSurgeNeedsWaitingBeyondTheFreeSlots(t *testing.T) {
	env, _ := newSurgeEnv(t, 4, true)
	// three riders of capacity 2 nearby: six free slots inside the
	// normal 5 km ring, so five waiting orders do not exceed supply;
	// the fourth rider at 7 km is unreachable today and not counted
	env.pingRider(t, env.riders[0], 100)
	env.pingRider(t, env.riders[1], 300)
	env.pingRider(t, env.riders[2], 400)
	env.pingRider(t, env.riders[3], 7000)

	var target uuid.UUID
	for i := 0; i < 5; i++ {
		order := env.readyOrder(t, "surge-balance-"+uuid.NewString())
		target = order.ID
	}

	state, err := env.service.SurgeAt(context.Background(), 28.61, 77.20)
	if err != nil {
		t.Fatalf("measure: %v", err)
	}
	if state.Surge || state.Waiting != 5 || state.FreeSlots != 6 {
		t.Fatalf("state = %+v, want waiting 5 against 6 free slots and no surge", state)
	}
	if state.RadiusKm != 5 {
		t.Fatalf("radius_km = %v, want the normal 5 km ring while not surging", state.RadiusKm)
	}

	if err := env.service.DispatchReady(context.Background(), target.String()); err != nil {
		t.Fatalf("dispatch without surge: %v", err)
	}
	offers := env.offersForOrder(t, target)
	if len(offers) != 1 || offers[0].Rider != env.riders[0].ID {
		t.Fatalf("offers = %+v, want the nearest (100 m) rider, not a wider search", offers)
	}
}

// TestSurgeRadiusIsCappedAtMaxRadius: with no free slots at all, the
// ratio would push the ring past the cap; a rider inside the cap is
// still reached and one beyond it never is.
func TestSurgeRadiusIsCappedAtMaxRadius(t *testing.T) {
	env, _ := newSurgeEnv(t, 1, true)
	// no rider inside the 8 km measurement ring: free slots 0
	env.pingRider(t, env.riders[0], 9500)

	var target uuid.UUID
	for i := 0; i < 5; i++ {
		order := env.readyOrder(t, "surge-cap-"+uuid.NewString())
		target = order.ID
	}
	state, err := env.service.SurgeAt(context.Background(), 28.61, 77.20)
	if err != nil {
		t.Fatalf("measure: %v", err)
	}
	if !state.Surge || state.RadiusKm != 10 {
		t.Fatalf("state = %+v, want surge with the radius capped at 10 km", state)
	}

	if err := env.service.DispatchReady(context.Background(), target.String()); err != nil {
		t.Fatalf("dispatch at the cap: %v", err)
	}
	if offers := env.offersForOrder(t, target); len(offers) != 1 || offers[0].Rider != env.riders[0].ID {
		t.Fatalf("offers = %+v, want the 9.5 km rider reached by the capped ring", offers)
	}
}

// TestSurgeIgnoresOrdersPastTheMaxWait: a stuck order past the cutoff is
// not dispatchable demand and must not keep the restaurant surging.
func TestSurgeIgnoresOrdersPastTheMaxWait(t *testing.T) {
	env, _ := newSurgeEnv(t, 1, true)
	// one fresh order is dispatched and assigned; four stale ones are
	// past DISPATCH_MAX_WAIT and do not count as waiting demand
	for i := 0; i < 5; i++ {
		order := env.readyOrder(t, "surge-stale-"+uuid.NewString())
		if i > 0 {
			if _, err := env.pool.Exec(context.Background(),
				`UPDATE orders SET ready_at = now() - interval '2 hours' WHERE id = $1`,
				order.ID); err != nil {
				t.Fatalf("age the order out of dispatch: %v", err)
			}
		}
	}
	state, err := env.service.SurgeAt(context.Background(), 28.61, 77.20)
	if err != nil {
		t.Fatalf("measure: %v", err)
	}
	if state.Waiting != 1 || state.Surge {
		t.Fatalf("state = %+v, want the stale four not counted and no surge", state)
	}
}

// TestSurgeStartAndStopAreLoggedOncePerTransition: the cache folds the
// reconciler cadence, and only a state change writes a line.
func TestSurgeStartAndStopAreLoggedOncePerTransition(t *testing.T) {
	env, logs := newSurgeEnv(t, 1, true)
	restID := env.restaurant.ID

	for i := 0; i < 5; i++ {
		env.readyOrder(t, "surge-log-"+uuid.NewString())
	}

	// first measurement: demand 5 against 0 free slots, logged as started
	if _, err := env.service.surgeState(context.Background(), restID, 28.61, 77.20); err != nil {
		t.Fatalf("measure: %v", err)
	}
	if got := logs.String(); !strings.Contains(got, "surge started") {
		t.Fatalf("logs = %q, want a surge started line", got)
	}

	// the cached window answers without a second line
	logs.Reset()
	if _, err := env.service.surgeState(context.Background(), restID, 28.61, 77.20); err != nil {
		t.Fatalf("cached measure: %v", err)
	}
	if got := logs.String(); got != "" {
		t.Fatalf("cached logs = %q, want silence inside the cache window", got)
	}

	// an expired entry re-measures: same state again stays silent
	env.service.surgeMu.Lock()
	entry := env.service.surgeCache[restID]
	entry.at = time.Now().Add(-surgeCacheTTL - time.Second)
	env.service.surgeCache[restID] = entry
	env.service.surgeMu.Unlock()
	logs.Reset()
	if _, err := env.service.surgeState(context.Background(), restID, 28.61, 77.20); err != nil {
		t.Fatalf("re-measure: %v", err)
	}
	if got := logs.String(); got != "" {
		t.Fatalf("re-measured same state logs = %q, want no repeat line", got)
	}

	// demand drops below the minimum: the stop is logged
	env.service.surgeMu.Lock()
	entry = env.service.surgeCache[restID]
	entry.at = time.Now().Add(-surgeCacheTTL - time.Second)
	env.service.surgeCache[restID] = entry
	env.service.surgeMu.Unlock()
	if _, err := env.pool.Exec(context.Background(),
		`UPDATE orders SET status = 'CANCELLED' WHERE status = 'READY'`); err != nil {
		t.Fatalf("cancel the waiting orders: %v", err)
	}
	logs.Reset()
	if _, err := env.service.surgeState(context.Background(), restID, 28.61, 77.20); err != nil {
		t.Fatalf("measure after the drop: %v", err)
	}
	if got := logs.String(); !strings.Contains(got, "surge stopped") {
		t.Fatalf("logs after the drop = %q, want a surge stopped line", got)
	}
}

// TestSurgeMeasureFailedNeverFailsTheMandatoryDispatch: a broken
// measurement only warns — the normal rings still offer to the nearest
// rider, exactly as today.
func TestSurgeMeasureFailedNeverFailsTheMandatoryDispatch(t *testing.T) {
	env, logs := newSurgeEnv(t, 1, true)
	env.pingRider(t, env.riders[0], 100)

	broken := func(context.Context, *pgxpool.Pool, *goredis.Client, surge.MeasureInput, surge.Settings) (surge.State, error) {
		return surge.State{}, errors.New("store unreachable")
	}
	measureSurge = broken
	t.Cleanup(func() { measureSurge = surge.Measure })

	order := env.readyOrder(t, "surge-broken-"+uuid.NewString())
	if err := env.service.DispatchReady(context.Background(), order.ID.String()); err != nil {
		t.Fatalf("dispatch with a failed measurement: %v", err)
	}
	offers := env.offersForOrder(t, order.ID)
	if len(offers) != 1 || offers[0].Rider != env.riders[0].ID {
		t.Fatalf("offers = %+v, want the offer to go out on the normal rings", offers)
	}
	if got := logs.String(); !strings.Contains(got, "surge measurement failed") {
		t.Fatalf("logs = %q, want the degradation warning", got)
	}
}

// The surge measurement runs on the worker's dispatch goroutines: the
// cache map must be safe under concurrent access.
func TestSurgeStateIsSafeUnderConcurrency(t *testing.T) {
	env, _ := newSurgeEnv(t, 1, true)
	restID := env.restaurant.ID
	for i := 0; i < 5; i++ {
		env.readyOrder(t, "surge-race-"+uuid.NewString())
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := env.service.surgeState(context.Background(), restID, 28.61, 77.20); err != nil {
				t.Errorf("concurrent measure: %v", err)
			}
		}()
	}
	wg.Wait()
}

// TestSurgeCountsFreeSlotsInsideTheNormalRingOnly (DECISIONS 88): no
// rider inside the 5 km ring, free riders at 7 km, five waiting orders
// — supply is zero, the restaurant surges, and the offer reaches them.
func TestSurgeCountsFreeSlotsInsideTheNormalRingOnly(t *testing.T) {
	env, _ := newSurgeEnv(t, 3, true)
	// three riders of capacity 2, all 7 km east: six free slots that
	// the old 8 km measurement ring would have counted as supply
	env.pingRider(t, env.riders[0], 7000)
	env.pingRider(t, env.riders[1], 7100)
	env.pingRider(t, env.riders[2], 7200)

	var target uuid.UUID
	for i := 0; i < 5; i++ {
		order := env.readyOrder(t, "surge-normal-ring-"+uuid.NewString())
		target = order.ID
	}

	state, err := env.service.SurgeAt(context.Background(), 28.61, 77.20)
	if err != nil {
		t.Fatalf("measure: %v", err)
	}
	if !state.Surge || state.Waiting != 5 || state.FreeSlots != 0 {
		t.Fatalf("state = %+v, want surge with 5 waiting against 0 reachable slots", state)
	}

	if err := env.service.DispatchReady(context.Background(), target.String()); err != nil {
		t.Fatalf("dispatch under surge: %v", err)
	}
	offers := env.offersForOrder(t, target)
	if len(offers) != 1 {
		t.Fatalf("offers = %+v, want one: the widened ring must reach the 7 km supply", offers)
	}
}

// TestSurgeRingReachesPastRidersGatedByHeldDrops (DECISIONS 89): the
// ring scan gates each ring by the hard drop rule, so a ring of gated
// riders counts as empty — the widened ring offers an idle rider at 7 km.
func TestSurgeRingReachesPastRidersGatedByHeldDrops(t *testing.T) {
	env, _ := newSurgeEnv(t, 3, true)
	kitchen := env.restaurant

	// two riders inside 5 km, each holding one order whose drop sits
	// far from the target's (77.205 and 77.255 against 77.2295)
	env.pingRider(t, env.riders[0], 100)
	heldWest := env.readyOrderAt(t, kitchen, orders.Drop{Lat: 28.615, Lng: 77.205})
	env.assignTo(t, heldWest, env.riders[0])
	env.pingRider(t, env.riders[1], 300)
	heldEast := env.readyOrderAt(t, kitchen, orders.Drop{Lat: 28.615, Lng: 77.255})
	env.assignTo(t, heldEast, env.riders[1])

	// the idle supply sits at 7 km, outside every normal ring
	env.pingRider(t, env.riders[2], 7000)

	var target uuid.UUID
	for i := 0; i < 5; i++ {
		order := env.readyOrderAt(t, kitchen, orders.Drop{Lat: 28.615, Lng: 77.2295})
		target = order.ID
	}

	state, err := env.service.SurgeAt(context.Background(), 28.61, 77.20)
	if err != nil {
		t.Fatalf("measure: %v", err)
	}
	// the two held riders' spare slots fail the hard rule for the waiting
	// drops, so they are not supply either (88): free is zero and the surge
	// the widened ring must trigger is priced against real supply
	if !state.Surge || state.Waiting != 5 || state.FreeSlots != 0 {
		t.Fatalf("state = %+v, want surge with 5 waiting against 0 usable slots", state)
	}

	// the cached quiet measurement from the setup must not mask the surge
	env.service.surgeMu.Lock()
	entry := env.service.surgeCache[env.restaurant.ID]
	entry.at = time.Now().Add(-surgeCacheTTL - time.Second)
	env.service.surgeCache[env.restaurant.ID] = entry
	env.service.surgeMu.Unlock()

	if err := env.service.DispatchReady(context.Background(), target.String()); err != nil {
		t.Fatalf("dispatch under surge: %v", err)
	}
	offers := env.offersForOrder(t, target)
	if len(offers) != 1 || offers[0].Rider != env.riders[2].ID {
		t.Fatalf("offers = %+v, want exactly one offer to the idle 7 km rider", offers)
	}
}

// TestSurgeStopIsLoggedOnlyAfterASurge: a quiet restaurant's first
// measurement logs nothing at all — a stop only exists after a start.
func TestSurgeStopIsLoggedOnlyAfterASurge(t *testing.T) {
	env, logs := newSurgeEnv(t, 1, true)
	restID := env.restaurant.ID

	// no demand, no riders: the first measurement must stay silent
	if _, err := env.service.surgeState(context.Background(), restID, 28.61, 77.20); err != nil {
		t.Fatalf("quiet measure: %v", err)
	}
	if got := logs.String(); got != "" {
		t.Fatalf("quiet first logs = %q, want silence: no stop without a start", got)
	}

	// demand arrives past the minimum: the start is logged
	for i := 0; i < 5; i++ {
		env.readyOrder(t, "surge-quiet-"+uuid.NewString())
	}
	env.service.surgeMu.Lock()
	entry := env.service.surgeCache[restID]
	entry.at = time.Now().Add(-surgeCacheTTL - time.Second)
	env.service.surgeCache[restID] = entry
	env.service.surgeMu.Unlock()
	logs.Reset()
	if _, err := env.service.surgeState(context.Background(), restID, 28.61, 77.20); err != nil {
		t.Fatalf("surging measure: %v", err)
	}
	if got := logs.String(); !strings.Contains(got, "surge started") {
		t.Fatalf("surging logs = %q, want a surge started line", got)
	}
}

// TestSurgeIgnoresSlotsTheBatchingRuleRejects: five near riders each hold
// one order whose drop is far from the waiting drops, so their spare
// slots are unusable supply — five waiting against five phantom slots
// would read as served, no surge, and the idle rider past the normal
// ring is never offered anything.
func TestSurgeIgnoresSlotsTheBatchingRuleRejects(t *testing.T) {
	env, _ := newSurgeEnv(t, 6, true)
	kitchen := env.restaurant

	// five riders inside the normal ring, each holding one order; the
	// held drops sit pairwise 2.4 km apart and 2.7 km north of the waiting
	// drop, so the hard rule rejects every one of their spare slots
	emptyLat := 28.640
	for i := 0; i < 5; i++ {
		env.pingRider(t, env.riders[i], 100+50*float64(i))
		held := env.readyOrderAt(t, kitchen, orders.Drop{
			Lat: 28.615, Lng: 77.155 + 0.025*float64(i)})
		env.assignTo(t, held, env.riders[i])
	}
	// the only usable supply: an idle rider at 7 km, outside every normal ring
	env.pingRider(t, env.riders[5], 7000)

	var target uuid.UUID
	for i := 0; i < 5; i++ {
		order := env.readyOrderAt(t, kitchen, orders.Drop{Lat: emptyLat, Lng: 77.2295})
		target = order.ID
	}

	state, err := env.service.SurgeAt(context.Background(), 28.61, 77.20)
	if err != nil {
		t.Fatalf("measure: %v", err)
	}
	if !state.Surge || state.FreeSlots != 0 {
		t.Fatalf("state = %+v, want surge with 0 usable slots behind 5 waiting", state)
	}

	// the cached quiet measurement from the setup must not mask the surge
	env.service.surgeMu.Lock()
	entry := env.service.surgeCache[env.restaurant.ID]
	entry.at = time.Now().Add(-surgeCacheTTL - time.Second)
	env.service.surgeCache[env.restaurant.ID] = entry
	env.service.surgeMu.Unlock()

	if err := env.service.DispatchReady(context.Background(), target.String()); err != nil {
		t.Fatalf("dispatch under surge: %v", err)
	}
	offers := env.offersForOrder(t, target)
	if len(offers) != 1 || offers[0].Rider != env.riders[5].ID {
		t.Fatalf("offers = %+v, want one to the idle 7 km rider the widened ring reaches", offers)
	}
}

// TestSurgeStopLogsWhenDemandEndsWithoutAnotherDispatch: the stop of a
// started surge is observable from the reconciler alone — the restaurant
// does not have to dispatch again for the line to appear.
func TestSurgeStopLogsWhenDemandEndsWithoutAnotherDispatch(t *testing.T) {
	env, logs := newSurgeEnv(t, 1, true)
	restID := env.restaurant.ID

	// five waiting orders: the surge starts
	for i := 0; i < 5; i++ {
		env.readyOrder(t, "surge-stop-"+uuid.NewString())
	}
	if _, err := env.service.surgeState(context.Background(), restID, 28.61, 77.20); err != nil {
		t.Fatalf("measure: %v", err)
	}
	if got := logs.String(); !strings.Contains(got, "surge started") {
		t.Fatalf("logs = %q, want a surge started line", got)
	}

	// demand disappears without another dispatch for this restaurant
	if _, err := env.pool.Exec(context.Background(),
		`UPDATE orders SET status = 'CANCELLED' WHERE status = 'READY'`); err != nil {
		t.Fatalf("cancel the waiting orders: %v", err)
	}
	env.service.surgeMu.Lock()
	entry := env.service.surgeCache[restID]
	entry.at = time.Now().Add(-surgeCacheTTL - time.Second)
	env.service.surgeCache[restID] = entry
	env.service.surgeMu.Unlock()

	logs.Reset()
	if err := env.service.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got := logs.String(); !strings.Contains(got, "surge stopped") {
		t.Fatalf("logs after the reconciler = %q, want a surge stopped line", got)
	}
}
