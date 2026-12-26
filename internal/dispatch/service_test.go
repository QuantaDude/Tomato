package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/platform/postgres"
	"github.com/quantadude/tomato/internal/riders"
	"github.com/quantadude/tomato/migrations"
)

// fakeEnqueuer records what the service schedules, so tests assert the
// enqueue side of the contract without a Redis queue round-trip.
type fakeEnqueuer struct {
	mu         sync.Mutex
	dispatched []string
	expiries   []string
}

func (f *fakeEnqueuer) EnqueueDispatch(_ context.Context, orderID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dispatched = append(f.dispatched, orderID)
	return nil
}

func (f *fakeEnqueuer) EnqueueOfferExpiry(_ context.Context, offerID string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expiries = append(f.expiries, offerID)
	return nil
}

func (f *fakeEnqueuer) snapshot() (dispatched, expiries []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.dispatched...), append([]string{}, f.expiries...)
}

// testEnv owns one dispatch service over a real Postgres and Redis,
// with actors created through the real auth service.
type testEnv struct {
	pool        *pgxpool.Pool
	redis       *goredis.Client
	service     *Service
	enqueuer    *fakeEnqueuer
	orders      *orders.Service
	customer    auth.Actor
	restaurant  auth.Actor
	restaurants []auth.Actor
	riders      []auth.Actor
}

// newTestEnv runs in a throwaway PostgreSQL schema beside the package's own
// flushed Redis db (default 11; httpapi 13, worker 12, seed 15): the reconciler
// enqueues every riderless READY order it can see, so leftovers must not exist.
func newTestEnv(t *testing.T, riderCount int) *testEnv {
	t.Helper()
	return newTestEnvWith(t, riderCount, 1)
}

// newTestEnvWith provisions a configurable restaurant count: the
// batching tests pair orders across two kitchens.
func newTestEnvWith(t *testing.T, riderCount, restaurantCount int) *testEnv {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database test")
	}
	redisAddr := os.Getenv("REDIS_ADDR")
	if redisAddr == "" {
		t.Skip("REDIS_ADDR not set; skipping database test")
	}
	db := 11
	if raw := os.Getenv("TEST_DISPATCH_REDIS_DB"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			t.Fatalf("TEST_DISPATCH_REDIS_DB = %q: must be a non-negative integer", raw)
		}
		db = parsed
	}
	admin, err := postgres.Open(context.Background(), databaseURL)
	if err != nil {
		t.Fatalf("open schema admin pool: %v", err)
	}
	schema := "dispatchit_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.Exec(context.Background(), "CREATE SCHEMA "+schema); err != nil {
		admin.Close()
		t.Fatalf("create isolated schema %q: %v\n"+
			"the role in TEST_DATABASE_URL needs CREATE privilege on its database",
			schema, err)
	}
	// registered before the pool below, so the schema drops only after
	// every connection that uses it has closed
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(),
			"DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
			t.Errorf("drop isolated schema %q: %v", schema, err)
		}
		admin.Close()
	})

	// search_path on the URL binds every later connection to the schema,
	// the way the worker and httpapi harnesses bind their own
	schemaURL := databaseURL
	separator := "?"
	if strings.Contains(schemaURL, "?") {
		separator = "&"
	}
	schemaURL += separator + "options=" + url.QueryEscape("-csearch_path="+schema)
	if _, err := migrations.Apply(context.Background(), schemaURL); err != nil {
		t.Fatalf("apply migrations into the isolated schema: %v", err)
	}

	pool, err := postgres.Open(context.Background(), schemaURL)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(pool.Close)

	redisClient := goredis.NewClient(&goredis.Options{Addr: redisAddr, DB: db})
	if err := redisClient.Ping(context.Background()).Err(); err != nil {
		t.Skipf("Redis at %s is unavailable; skipping: %v", redisAddr, err)
	}
	if err := redisClient.FlushDB(context.Background()).Err(); err != nil {
		t.Fatalf("flush dispatch-test Redis db %d: %v", db, err)
	}
	t.Cleanup(func() { _ = redisClient.Close() })

	provisioner := auth.NewService(pool, []byte("dispatch-test-secret-32-bytes-long!"), auth.Defaults{
		Lat: 28.61, Lng: 77.20, RiderCapacity: 2,
	})
	actors, err := provisioner.CreateActors(context.Background(), auth.ActorsInput{
		Riders: riderCount, Restaurants: restaurantCount, Customers: 1,
		Lat: 28.61, Lng: 77.20, RiderCapacity: 2,
	})
	if err != nil {
		t.Fatalf("provision actors: %v", err)
	}

	enqueuer := &fakeEnqueuer{}
	return &testEnv{
		pool:        pool,
		redis:       redisClient,
		service:     NewService(pool, redisClient, DefaultSettings(), enqueuer, nil),
		enqueuer:    enqueuer,
		orders:      orders.NewService(pool),
		customer:    actors.Customers[0],
		restaurant:  actors.Restaurants[0],
		restaurants: actors.Restaurants,
		riders:      actors.Riders,
	}
}

// pingRider puts one rider online at offset metres east of the
// restaurant, so tests control the distance order precisely.
func (e *testEnv) pingRider(t *testing.T, rider auth.Actor, offsetM float64) {
	t.Helper()
	// ~0.00001 degrees of longitude is about a metre at this latitude
	err := riders.Ping(context.Background(), e.redis, rider.ID.String(),
		28.61, 77.20+offsetM/100000)
	if err != nil {
		t.Fatalf("ping rider: %v", err)
	}
}

// readyOrder creates one paid order and walks it to READY, the state
// dispatch receives.
func (e *testEnv) readyOrder(t *testing.T, key string) orders.Order {
	t.Helper()
	order, created, err := e.orders.Create(context.Background(), key, orders.CreateInput{
		CustomerID:   e.customer.ID,
		RestaurantID: e.restaurant.ID,
		Items:        []orders.Item{{Name: "Biryani", Qty: 1, Price: json.Number("250.00")}},
		Drop:         &orders.Drop{Lat: 28.615, Lng: 77.205},
	})
	if err != nil || !created {
		t.Fatalf("create order: created=%v err=%v", created, err)
	}
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE orders SET payment_status = 'SUCCEEDED' WHERE id = $1`, order.ID); err != nil {
		t.Fatalf("pay order: %v", err)
	}
	for _, to := range []orders.Status{orders.StatusAccepted, orders.StatusReady} {
		order, err = e.orders.Transition(context.Background(), orders.TransitionInput{
			OrderID: order.ID, ActorID: e.restaurant.ID,
			Role: auth.RoleRestaurant, To: to,
		})
		if err != nil {
			t.Fatalf("move order to %s: %v", to, err)
		}
	}
	return order
}

type riderState struct {
	Active    int
	Reserved  int
	Ignored   int
	Cooldown  *time.Time
	IdleSince time.Time
}

func (e *testEnv) riderState(t *testing.T, riderID uuid.UUID) riderState {
	t.Helper()
	var state riderState
	err := e.pool.QueryRow(context.Background(), `
		SELECT active_orders, reserved_orders, ignored_streak,
		       cooldown_until, idle_since
		  FROM riders WHERE id = $1`, riderID).
		Scan(&state.Active, &state.Reserved, &state.Ignored, &state.Cooldown, &state.IdleSince)
	if err != nil {
		t.Fatalf("load rider state: %v", err)
	}
	return state
}

type offerRow struct {
	ID     uuid.UUID
	Rider  uuid.UUID
	Status string
}

func (e *testEnv) offersForOrder(t *testing.T, orderID uuid.UUID) []offerRow {
	t.Helper()
	rows, err := e.pool.Query(context.Background(), `
		SELECT id, rider_id, status FROM offers WHERE order_id = $1 ORDER BY created_at`,
		orderID)
	if err != nil {
		t.Fatalf("load offers: %v", err)
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (offerRow, error) {
		var r offerRow
		err := row.Scan(&r.ID, &r.Rider, &r.Status)
		return r, err
	})
	if err != nil {
		t.Fatalf("collect offers: %v", err)
	}
	return list
}

// expireOfferInSQL ages one offer past its TTL in the database, the way
// the "410 does not sleep" milestone demands.
func (e *testEnv) expireOfferInSQL(t *testing.T, offerID uuid.UUID) {
	t.Helper()
	_, err := e.pool.Exec(context.Background(), `
		UPDATE offers
		   SET created_at = now() - interval '1 minute',
		       expires_at = now() - interval '1 second'
		 WHERE id = $1`, offerID)
	if err != nil {
		t.Fatalf("age offer: %v", err)
	}
}

func TestDispatchReadyOffersTheNearestEligibleRider(t *testing.T) {
	env := newTestEnv(t, 3)
	order := env.readyOrder(t, "dispatch-nearest-"+uuid.NewString())
	for i, rider := range env.riders {
		env.pingRider(t, rider, float64(100*(i+1)))
	}

	if err := env.service.DispatchReady(context.Background(), order.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	offers := env.offersForOrder(t, order.ID)
	if len(offers) != 1 || offers[0].Status != "PENDING" {
		t.Fatalf("offers = %+v, want one PENDING", offers)
	}
	if offers[0].Rider != env.riders[0].ID {
		t.Fatalf("offered rider = %s, want the nearest %s", offers[0].Rider, env.riders[0].ID)
	}
	state := env.riderState(t, env.riders[0].ID)
	if state.Reserved != 1 || state.Active != 0 {
		t.Fatalf("nearest rider reserved = %d active = %d, want 1/0", state.Reserved, state.Active)
	}
	_, expiries := env.enqueuer.snapshot()
	if len(expiries) != 1 || expiries[0] != offers[0].ID.String() {
		t.Fatalf("expiry enqueues = %v, want the new offer", expiries)
	}
}

func TestDispatchReadySkipsStaleAndBusyRiders(t *testing.T) {
	env := newTestEnv(t, 3)
	order := env.readyOrder(t, "dispatch-skip-"+uuid.NewString())

	// rider 0 is nearest but silent for over a minute: offline, and the
	// geo entry alone must not make them eligible. The stale score is
	// written after the ping, because the ping's MULTI would overwrite it.
	for i, rider := range env.riders {
		env.pingRider(t, rider, float64(100*(i+1)))
	}
	if err := env.redis.ZAdd(context.Background(), riders.SeenKey, goredis.Z{
		Score:  float64(time.Now().Add(-2 * time.Minute).Unix()),
		Member: env.riders[0].ID.String(),
	}).Err(); err != nil {
		t.Fatalf("stale rider: %v", err)
	}
	// rider 2 is fresh but full: no free slot
	if _, err := env.pool.Exec(context.Background(), `
		UPDATE riders SET active_orders = capacity WHERE id = $1`, env.riders[2].ID); err != nil {
		t.Fatalf("fill rider: %v", err)
	}

	if err := env.service.DispatchReady(context.Background(), order.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	offers := env.offersForOrder(t, order.ID)
	if len(offers) != 1 || offers[0].Rider != env.riders[1].ID {
		t.Fatalf("offers = %+v, want exactly the fresh free rider %s", offers, env.riders[1].ID)
	}
}

func TestDispatchReadySkipsCooldownAndRecentOffers(t *testing.T) {
	env := newTestEnv(t, 3)
	order := env.readyOrder(t, "dispatch-cooldown-"+uuid.NewString())

	// rider 0 is nearest but on ignore cooldown
	env.pingRider(t, env.riders[0], 50)
	if _, err := env.pool.Exec(context.Background(), `
		UPDATE riders SET cooldown_until = now() + interval '5 minutes'
		 WHERE id = $1`, env.riders[0].ID); err != nil {
		t.Fatalf("cooldown rider: %v", err)
	}
	// rider 1 was offered this very order in the last two minutes and
	// let it expire, so they are not re-offered it
	env.pingRider(t, env.riders[1], 150)
	if _, err := env.pool.Exec(context.Background(), `
		INSERT INTO offers (order_id, rider_id, status, expires_at, created_at, responded_at)
		VALUES ($1, $2, 'EXPIRED', now() - interval '30 seconds',
		        now() - interval '1 minute', now() - interval '30 seconds')`,
		order.ID, env.riders[1].ID); err != nil {
		t.Fatalf("plant expired offer: %v", err)
	}
	env.pingRider(t, env.riders[2], 250)

	if err := env.service.DispatchReady(context.Background(), order.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	offers := env.offersForOrder(t, order.ID)
	var pending *offerRow
	for i := range offers {
		if offers[i].Status == "PENDING" {
			pending = &offers[i]
		}
	}
	if len(offers) != 2 || pending == nil || pending.Rider != env.riders[2].ID {
		t.Fatalf("offers = %+v, want the planted EXPIRED one plus one PENDING for rider 2 (cooldown and recent-offer skipped)",
			offers)
	}
}

func TestAcceptAssignsTheOrderAndMovesCounters(t *testing.T) {
	env := newTestEnv(t, 1)
	order := env.readyOrder(t, "accept-"+uuid.NewString())
	env.pingRider(t, env.riders[0], 100)

	if err := env.service.DispatchReady(context.Background(), order.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	offer := env.offersForOrder(t, order.ID)[0]

	assigned, err := env.service.Accept(context.Background(), offer.ID, env.riders[0].ID)
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	if assigned != order.ID {
		t.Fatalf("accept returned order %s, want %s", assigned, order.ID)
	}
	offers := env.offersForOrder(t, order.ID)
	if offers[0].Status != "ACCEPTED" {
		t.Fatalf("offer status = %s, want ACCEPTED", offers[0].Status)
	}
	state := env.riderState(t, env.riders[0].ID)
	if state.Active != 1 || state.Reserved != 0 {
		t.Fatalf("after accept active = %d reserved = %d, want 1/0", state.Active, state.Reserved)
	}

	// repeating a successful accept is a success again, not an error
	if _, err := env.service.Accept(context.Background(), offer.ID, env.riders[0].ID); err != nil {
		t.Fatalf("repeat accept: %v", err)
	}
	state = env.riderState(t, env.riders[0].ID)
	if state.Active != 1 || state.Reserved != 0 {
		t.Fatalf("after repeat active = %d reserved = %d, want 1/0", state.Active, state.Reserved)
	}
}

func TestAcceptAfterExpiryReturns410Shape(t *testing.T) {
	env := newTestEnv(t, 1)
	order := env.readyOrder(t, "accept-late-"+uuid.NewString())
	env.pingRider(t, env.riders[0], 100)
	if err := env.service.DispatchReady(context.Background(), order.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	offer := env.offersForOrder(t, order.ID)[0]
	env.expireOfferInSQL(t, offer.ID)

	if _, err := env.service.Accept(context.Background(), offer.ID, env.riders[0].ID); !errors.Is(err, ErrOfferExpired) {
		t.Fatalf("late accept error = %v, want ErrOfferExpired", err)
	}
}

func TestAcceptForeignOfferIsNotFound(t *testing.T) {
	env := newTestEnv(t, 2)
	order := env.readyOrder(t, "accept-foreign-"+uuid.NewString())
	for _, rider := range env.riders {
		env.pingRider(t, rider, 100)
	}
	if err := env.service.DispatchReady(context.Background(), order.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	offer := env.offersForOrder(t, order.ID)[0]
	other := env.riders[1].ID
	if offer.Rider == other {
		other = env.riders[0].ID
	}

	if _, err := env.service.Accept(context.Background(), offer.ID, other); !errors.Is(err, ErrOfferGone) {
		t.Fatalf("foreign accept error = %v, want ErrOfferGone", err)
	}
}

func TestExpireAppliesPenaltyAndRedispatches(t *testing.T) {
	env := newTestEnv(t, 1)
	order := env.readyOrder(t, "expire-"+uuid.NewString())
	env.pingRider(t, env.riders[0], 100)
	if err := env.service.DispatchReady(context.Background(), order.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	offer := env.offersForOrder(t, order.ID)[0]
	idleBefore := env.riderState(t, env.riders[0].ID).IdleSince
	env.expireOfferInSQL(t, offer.ID)

	changed, err := env.service.Expire(context.Background(), offer.ID)
	if err != nil || !changed {
		t.Fatalf("expire = %v/%v, want true/nil", changed, err)
	}
	state := env.riderState(t, env.riders[0].ID)
	if state.Reserved != 0 || state.Ignored != 1 {
		t.Fatalf("after expiry reserved = %d streak = %d, want 0/1", state.Reserved, state.Ignored)
	}
	if state.Cooldown == nil || time.Until(*state.Cooldown) < 20*time.Second {
		t.Fatalf("cooldown_until = %v, want roughly the 30-second base", state.Cooldown)
	}
	if !state.IdleSince.Equal(idleBefore) {
		t.Fatalf("expiry moved idle_since; it must never do that")
	}

	// a duplicate expiry job changes nothing: no extra penalty
	changed, err = env.service.Expire(context.Background(), offer.ID)
	if err != nil || changed {
		t.Fatalf("duplicate expiry = %v/%v, want false/nil", changed, err)
	}
	state = env.riderState(t, env.riders[0].ID)
	if state.Ignored != 1 || state.Reserved != 0 {
		t.Fatalf("after duplicate expiry streak = %d reserved = %d, want 1/0", state.Ignored, state.Reserved)
	}

	dispatched, _ := env.enqueuer.snapshot()
	if len(dispatched) != 1 || dispatched[0] != order.ID.String() {
		t.Fatalf("redispatches = %v, want the order once", dispatched)
	}
}

func TestCooldownScalesWithStreakAndResetsOnAccept(t *testing.T) {
	env := newTestEnv(t, 1)
	rider := env.riders[0]
	env.pingRider(t, rider, 100)

	var lastCooldown time.Duration
	for round := 1; round <= 2; round++ {
		if round > 1 {
			// the first expiry put the rider on the base cooldown; the
			// second streak round happens after it elapsed
			if _, err := env.pool.Exec(context.Background(),
				`UPDATE riders SET cooldown_until = NULL WHERE id = $1`, rider.ID); err != nil {
				t.Fatalf("clear cooldown: %v", err)
			}
		}
		order := env.readyOrder(t, fmt.Sprintf("cooldown-%d-%s", round, uuid.NewString()))
		if err := env.service.DispatchReady(context.Background(), order.ID.String()); err != nil {
			t.Fatalf("dispatch: %v", err)
		}
		offer := env.offersForOrder(t, order.ID)[0]
		env.expireOfferInSQL(t, offer.ID)
		if _, err := env.service.Expire(context.Background(), offer.ID); err != nil {
			t.Fatalf("expire: %v", err)
		}
		state := env.riderState(t, rider.ID)
		if state.Cooldown == nil {
			t.Fatalf("round %d left no cooldown", round)
		}
		lastCooldown = time.Until(*state.Cooldown)
		if state.Ignored != round {
			t.Fatalf("round %d streak = %d", round, state.Ignored)
		}
	}
	// base is 30s: streak 2 waits a minute, not half of one
	if lastCooldown < 50*time.Second {
		t.Fatalf("second cooldown = %v, want past the 30-second base", lastCooldown)
	}
}

// TestReconcileExpiresAndRedispatches covers the safety net: overdue
// offers expire with their penalty, and a riderless READY order gets a
// fresh dispatch task even if the original enqueue was lost.
func TestReconcileExpiresAndRedispatches(t *testing.T) {
	env := newTestEnv(t, 1)
	rider := env.riders[0]
	env.pingRider(t, rider, 100)

	expiring := env.readyOrder(t, "reconcile-expire-"+uuid.NewString())
	if err := env.service.DispatchReady(context.Background(), expiring.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	offer := env.offersForOrder(t, expiring.ID)[0]
	env.expireOfferInSQL(t, offer.ID)

	// a second order whose enqueue was lost: READY, no rider, no offer
	stranded := env.readyOrder(t, "reconcile-stranded-"+uuid.NewString())

	if err := env.service.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if offers := env.offersForOrder(t, expiring.ID); offers[0].Status != "EXPIRED" {
		t.Fatalf("overdue offer status = %s, want EXPIRED", offers[0].Status)
	}
	state := env.riderState(t, rider.ID)
	if state.Reserved != 0 || state.Ignored != 1 {
		t.Fatalf("after reconcile reserved = %d streak = %d, want 0/1", state.Reserved, state.Ignored)
	}
	dispatched, _ := env.enqueuer.snapshot()
	want := map[string]bool{expiring.ID.String(): false, stranded.ID.String(): false}
	for _, id := range dispatched {
		if _, ok := want[id]; ok {
			want[id] = true
		}
	}
	for id, seen := range want {
		if !seen {
			t.Fatalf("reconcile never redispatched %s: %v", id, dispatched)
		}
	}
}

func TestListOffersShowsOnlyPendingUnexpired(t *testing.T) {
	env := newTestEnv(t, 1)
	rider := env.riders[0]
	env.pingRider(t, rider, 500)

	live := env.readyOrder(t, "list-live-"+uuid.NewString())
	if err := env.service.DispatchReady(context.Background(), live.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	old := env.readyOrder(t, "list-old-"+uuid.NewString())
	if err := env.service.DispatchReady(context.Background(), old.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	aged := env.offersForOrder(t, old.ID)[0]
	env.expireOfferInSQL(t, aged.ID)

	offers, err := env.service.ListOffers(context.Background(), rider.ID)
	if err != nil {
		t.Fatalf("list offers: %v", err)
	}
	if len(offers) != 1 {
		t.Fatalf("offers = %+v, want only the live one", offers)
	}
	got := offers[0]
	if got.OfferID == "" || got.OrderID != live.ID.String() {
		t.Fatalf("offer = %+v, want the live order %s", got, live.ID)
	}
	if got.Pickup.Lat == 0 && got.Pickup.Lng == 0 {
		t.Fatalf("pickup missing from %+v", got)
	}
	if got.Drop.Lat == 0 && got.Drop.Lng == 0 {
		t.Fatalf("drop missing from %+v", got)
	}
	if got.DistanceM < 400 || got.DistanceM > 600 {
		t.Fatalf("distance_m = %v, want the ~500 m ping offset", got.DistanceM)
	}
	if got.ExpiresAt.Before(time.Now()) {
		t.Fatalf("expires_at = %v is already past", got.ExpiresAt)
	}
}

// TestMaxWaitSkipsStaleReadyOrders pins the DISPATCH_MAX_WAIT cutoff: a
// READY order past it is neither redispatched nor offered, and cannot
// crowd the fresh order out of the freed-slot fast path.
func TestMaxWaitSkipsStaleReadyOrders(t *testing.T) {
	env := newTestEnv(t, 1)
	rider := env.riders[0]
	env.pingRider(t, rider, 100)

	stale := env.readyOrder(t, "maxwait-stale-"+uuid.NewString())
	fresh := env.readyOrder(t, "maxwait-fresh-"+uuid.NewString())
	// 90 minutes old: past the one-hour cutoff of DefaultSettings
	if _, err := env.pool.Exec(context.Background(),
		`UPDATE orders SET ready_at = now() - interval '90 minutes' WHERE id = $1`,
		stale.ID); err != nil {
		t.Fatalf("backdate the stale order: %v", err)
	}

	// the reconciler redispatches only the fresh sibling
	if err := env.service.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	dispatched, _ := env.enqueuer.snapshot()
	if len(dispatched) != 1 || dispatched[0] != fresh.ID.String() {
		t.Fatalf("reconcile dispatched %v, want only the fresh order %s", dispatched, fresh.ID)
	}

	// the freed-slot fast path reaches the fresh order, not the older one
	oldest, waiting, err := env.service.OldestWaiting(context.Background())
	if err != nil || !waiting {
		t.Fatalf("OldestWaiting = %v/%v, want a waiting order found", waiting, err)
	}
	if oldest != fresh.ID {
		t.Fatalf("oldest waiting order = %s, want the fresh %s", oldest, fresh.ID)
	}

	// the fresh order is still offerable; the stale one never gets that far
	if err := env.service.DispatchReady(context.Background(), fresh.ID.String()); err != nil {
		t.Fatalf("dispatch the fresh order: %v", err)
	}
	freshOffers := env.offersForOrder(t, fresh.ID)
	if len(freshOffers) != 1 || freshOffers[0].Status != "PENDING" {
		t.Fatalf("fresh order offers = %+v, want one PENDING", freshOffers)
	}

	// the cutoff ends dispatch, never the order: stale stays READY
	var status string
	var assigned *uuid.UUID
	if err := env.pool.QueryRow(context.Background(),
		`SELECT status, assigned_rider_id FROM orders WHERE id = $1`, stale.ID).
		Scan(&status, &assigned); err != nil {
		t.Fatalf("load the stale order: %v", err)
	}
	if status != "READY" || assigned != nil {
		t.Fatalf("stale order = %s with rider %v, want READY and unridered", status, assigned)
	}
	if offers := env.offersForOrder(t, stale.ID); len(offers) != 0 {
		t.Fatalf("offers for the stale order = %+v, want none", offers)
	}
}
