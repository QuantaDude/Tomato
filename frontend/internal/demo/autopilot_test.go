package demo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/rand"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/dispatch"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/platform/postgres"
	"github.com/quantadude/tomato/migrations"
)

// fakeEnqueuer records the demo's dispatch side effects; failErr proves
// enqueue errors are tolerated instead of fatal.
type fakeEnqueuer struct {
	mu         sync.Mutex
	dispatched []string
	failErr    error
}

func (f *fakeEnqueuer) EnqueueDispatch(_ context.Context, orderID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failErr != nil {
		return f.failErr
	}
	f.dispatched = append(f.dispatched, orderID)
	return nil
}

func (f *fakeEnqueuer) EnqueueOfferExpiry(context.Context, string, time.Duration) error {
	return nil
}

func (f *fakeEnqueuer) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.dispatched...)
}

// testEnv owns the demo stack over an isolated schema beside a flushed
// Redis database (8: dispatch 11, httpapi 13, worker 12, seed 15, webapp 9).
type testEnv struct {
	pool     *pgxpool.Pool
	redis    *goredis.Client
	enqueuer *fakeEnqueuer
	deps     Deps
}

func testDatabaseURL(t *testing.T) string {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database test")
	}
	return databaseURL
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	databaseURL := testDatabaseURL(t)
	admin, err := postgres.Open(context.Background(), databaseURL)
	if err != nil {
		t.Fatalf("open schema admin pool: %v", err)
	}
	schema := "demoit_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.Exec(context.Background(), "CREATE SCHEMA "+schema); err != nil {
		admin.Close()
		t.Fatalf("create isolated schema %q: %v", schema, err)
	}
	// dropped after the pool closes, so nothing leaks between tests
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(),
			"DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
			t.Errorf("drop isolated schema %q: %v", schema, err)
		}
		admin.Close()
	})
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

	// web_catalog_restaurants is a sibling slice's migration; the demo
	// only reads restaurant ids, but the full shape keeps the stub and
	// the real table interchangeable when migrations ran first
	if _, err := pool.Exec(context.Background(), `
                CREATE TABLE IF NOT EXISTS web_catalog_restaurants (
                        restaurant_id UUID PRIMARY KEY REFERENCES restaurants(id) ON DELETE CASCADE,
                        cuisine TEXT NOT NULL,
                        rating NUMERIC(2,1) NOT NULL CHECK (rating BETWEEN 0 AND 5),
                        eta_minutes_min INT NOT NULL CHECK (eta_minutes_min > 0),
                        eta_minutes_max INT NOT NULL CHECK (eta_minutes_max >= eta_minutes_min),
                        price_band TEXT NOT NULL CHECK (price_band IN ('₹','₹₹','₹₹₹')),
                        sort INT NOT NULL
                )`); err != nil {
		t.Fatalf("create stub catalog table: %v", err)
	}

	var redisClient *goredis.Client
	if addr := firstSetEnv("TEST_WEBAPP_REDIS_ADDR", "REDIS_ADDR"); addr != "" {
		client := goredis.NewClient(&goredis.Options{Addr: addr, DB: 8})
		if err := client.Ping(context.Background()).Err(); err != nil {
			t.Skipf("Redis at %s is unavailable; skipping: %v", addr, err)
		}
		if err := client.FlushDB(context.Background()).Err(); err != nil {
			t.Fatalf("flush demo-test Redis: %v", err)
		}
		t.Cleanup(func() { _ = client.Close() })
		redisClient = client
	}

	enqueuer := &fakeEnqueuer{}
	deps := Deps{
		DB:    pool,
		Redis: redisClient,
		Auth: auth.NewService(pool, []byte("demo-test-secret-0123456789abcdef"),
			auth.Defaults{Lat: 28.61, Lng: 77.20, RiderCapacity: 2}),
		Orders:    orders.NewService(pool),
		Dispatch:  dispatch.NewService(pool, redisClient, dispatch.DefaultSettings(), enqueuer, nil),
		Enqueue:   enqueuer,
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Riders:    2,
		PrepDelay: 25 * time.Second,
		CentreLat: 28.61,
		CentreLng: 77.20,
	}
	return &testEnv{pool: pool, redis: redisClient, enqueuer: enqueuer, deps: deps}
}

func firstSetEnv(names ...string) string {
	for _, name := range names {
		if v := os.Getenv(name); v != "" {
			return v
		}
	}
	return ""
}

func (e *testEnv) register(t *testing.T, role auth.Role, email string, lat, lng float64) uuid.UUID {
	t.Helper()
	id, err := e.deps.Auth.Register(context.Background(), auth.RegisterInput{
		Email: email, Password: "password123456",
		Name: "Demo test " + string(role), Role: role, Lat: &lat, Lng: &lng,
	})
	if err != nil {
		t.Fatalf("register %s %s: %v", role, email, err)
	}
	return id
}

func (e *testEnv) createOrder(t *testing.T, customer, restaurant uuid.UUID, key string) uuid.UUID {
	t.Helper()
	order, created, err := e.deps.Orders.Create(context.Background(), key, orders.CreateInput{
		CustomerID:   customer,
		RestaurantID: restaurant,
		Items:        []orders.Item{{Name: "Thali", Qty: 1, Price: json.Number("250.00")}},
		Drop:         &orders.Drop{Lat: 28.615, Lng: 77.205},
	})
	if err != nil || !created {
		t.Fatalf("create order: created=%v err=%v", created, err)
	}
	return order.ID
}

func (e *testEnv) payOrder(t *testing.T, orderID uuid.UUID) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE orders SET payment_status = 'SUCCEEDED' WHERE id = $1`, orderID); err != nil {
		t.Fatalf("pay order: %v", err)
	}
}

func (e *testEnv) createPaidOrder(t *testing.T, customer, restaurant uuid.UUID, key string) uuid.UUID {
	t.Helper()
	id := e.createOrder(t, customer, restaurant, key)
	e.payOrder(t, id)
	return id
}

func (e *testEnv) transition(t *testing.T, orderID, actor uuid.UUID, role auth.Role, to orders.Status) {
	t.Helper()
	if _, err := e.deps.Orders.Transition(context.Background(), orders.TransitionInput{
		OrderID: orderID, ActorID: actor, Role: role, To: to,
	}); err != nil {
		t.Fatalf("move order %s to %s: %v", orderID, to, err)
	}
}

func (e *testEnv) orderStatus(t *testing.T, orderID uuid.UUID) string {
	t.Helper()
	var status string
	if err := e.pool.QueryRow(context.Background(),
		`SELECT status FROM orders WHERE id = $1`, orderID).Scan(&status); err != nil {
		t.Fatalf("load order status: %v", err)
	}
	return status
}

func TestDemoEnsureRidersIsIdempotent(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	first, err := ensureRiders(ctx, env.deps)
	if err != nil {
		t.Fatalf("ensureRiders: %v", err)
	}
	second, err := ensureRiders(ctx, env.deps)
	if err != nil {
		t.Fatalf("ensureRiders twice: %v", err)
	}
	if len(first) != env.deps.Riders || len(second) != env.deps.Riders {
		t.Fatalf("fleet sizes = %d/%d, want %d", len(first), len(second), env.deps.Riders)
	}
	for i := range first {
		if first[i].id != second[i].id {
			t.Fatalf("rider %d id drift: %s then %s", i, first[i].id, second[i].id)
		}
	}
	var count int
	if err := env.pool.QueryRow(ctx,
		`SELECT count(*) FROM users WHERE email LIKE 'demo-rider-%@demo.tomato.local'`).
		Scan(&count); err != nil {
		t.Fatalf("count demo riders: %v", err)
	}
	if count != env.deps.Riders {
		t.Fatalf("demo rider users = %d, want %d", count, env.deps.Riders)
	}
}

func TestDemoRestaurantTickAcceptsThenReadies(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	restaurant := env.register(t, auth.RoleRestaurant, "demo-kitchen@demo.tomato.local", 28.610, 77.200)
	if _, err := env.pool.Exec(ctx,
		`INSERT INTO web_catalog_restaurants (restaurant_id, cuisine, rating, eta_minutes_min, eta_minutes_max, price_band, sort) VALUES ($1, 'Demo', 4.5, 20, 30, '₹₹', 99)`, restaurant); err != nil {
		t.Fatalf("flag restaurant as catalog: %v", err)
	}
	customer := env.register(t, auth.RoleCustomer, "demo-eater@demo.tomato.local", 28.615, 77.205)
	orderID := env.createPaidOrder(t, customer, restaurant, "demo-kitchen-"+uuid.NewString())
	unpaid := env.createOrder(t, customer, restaurant, "demo-kitchen-unpaid-"+uuid.NewString())

	if err := restaurantTick(ctx, env.deps); err != nil {
		t.Fatalf("first restaurant tick: %v", err)
	}
	if got := env.orderStatus(t, orderID); got != "ACCEPTED" {
		t.Fatalf("after first tick status = %s, want ACCEPTED", got)
	}
	if got := env.orderStatus(t, unpaid); got != "PLACED" {
		t.Fatalf("unpaid order status = %s, want PLACED", got)
	}

	// the fresh ACCEPTED row must wait out PrepDelay: 25 s here
	if err := restaurantTick(ctx, env.deps); err != nil {
		t.Fatalf("second restaurant tick: %v", err)
	}
	if got := env.orderStatus(t, orderID); got != "ACCEPTED" {
		t.Fatalf("inside PrepDelay status = %s, want ACCEPTED still", got)
	}

	if _, err := env.pool.Exec(ctx,
		`UPDATE orders SET updated_at = now() - interval '1 minute' WHERE id = $1`, orderID); err != nil {
		t.Fatalf("age order past PrepDelay: %v", err)
	}
	if err := restaurantTick(ctx, env.deps); err != nil {
		t.Fatalf("third restaurant tick: %v", err)
	}
	if got := env.orderStatus(t, orderID); got != "READY" {
		t.Fatalf("past PrepDelay status = %s, want READY", got)
	}
	if dispatched := env.enqueuer.snapshot(); len(dispatched) != 1 ||
		dispatched[0] != orderID.String() {
		t.Fatalf("dispatch enqueues = %v, want exactly the readied order %s", dispatched, orderID)
	}
}

func TestDemoRestaurantTickToleratesEnqueueFailure(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	restaurant := env.register(t, auth.RoleRestaurant, "demo-kitchen-2@demo.tomato.local", 28.610, 77.200)
	if _, err := env.pool.Exec(ctx,
		`INSERT INTO web_catalog_restaurants (restaurant_id, cuisine, rating, eta_minutes_min, eta_minutes_max, price_band, sort) VALUES ($1, 'Demo', 4.5, 20, 30, '₹₹', 99)`, restaurant); err != nil {
		t.Fatalf("flag restaurant as catalog: %v", err)
	}
	customer := env.register(t, auth.RoleCustomer, "demo-eater-2@demo.tomato.local", 28.615, 77.205)
	orderID := env.createPaidOrder(t, customer, restaurant, "demo-kitchen-2-"+uuid.NewString())
	env.transition(t, orderID, restaurant, auth.RoleRestaurant, orders.StatusAccepted)
	if _, err := env.pool.Exec(ctx,
		`UPDATE orders SET updated_at = now() - interval '1 minute' WHERE id = $1`, orderID); err != nil {
		t.Fatalf("age order past PrepDelay: %v", err)
	}

	env.enqueuer.failErr = errors.New("asynq is down")
	if err := restaurantTick(ctx, env.deps); err != nil {
		t.Fatalf("restaurant tick with a failing enqueuer: %v", err)
	}
	if got := env.orderStatus(t, orderID); got != "READY" {
		t.Fatalf("despite enqueue failure status = %s, want READY", got)
	}
}

func TestDemoRiderTickAcceptsCarriesDelivers(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	fleet, err := ensureRiders(ctx, env.deps)
	if err != nil {
		t.Fatalf("ensureRiders: %v", err)
	}
	rider := fleet[0]
	restaurant := env.register(t, auth.RoleRestaurant, "demo-rider-kitchen@demo.tomato.local", 28.610, 77.200)
	customer := env.register(t, auth.RoleCustomer, "demo-rider-eater@demo.tomato.local", 28.615, 77.205)
	orderID := env.createPaidOrder(t, customer, restaurant, "demo-rider-"+uuid.NewString())
	env.transition(t, orderID, restaurant, auth.RoleRestaurant, orders.StatusAccepted)
	env.transition(t, orderID, restaurant, auth.RoleRestaurant, orders.StatusReady)

	// the offer arrives as dispatch would have written it: reserved
	// slot plus a PENDING row inside its expiry window
	if _, err := env.pool.Exec(ctx,
		`UPDATE riders SET reserved_orders = 1 WHERE id = $1`, rider.id); err != nil {
		t.Fatalf("reserve rider slot: %v", err)
	}
	if _, err := env.pool.Exec(ctx, `
                INSERT INTO offers (order_id, rider_id, status, expires_at)
                VALUES ($1, $2, 'PENDING', now() + interval '30 seconds')`,
		orderID, rider.id); err != nil {
		t.Fatalf("seed pending offer: %v", err)
	}

	// the rider waits at the restaurant, so one tick accepts the offer
	// and picks the order up
	rider.pos = point{Lat: 28.610, Lng: 77.200}
	riderTick(ctx, env.deps, rider)

	var offerStatus string
	if err := env.pool.QueryRow(ctx,
		`SELECT status FROM offers WHERE order_id = $1`, orderID).Scan(&offerStatus); err != nil {
		t.Fatalf("load offer status: %v", err)
	}
	if offerStatus != "ACCEPTED" {
		t.Fatalf("offer status = %s, want ACCEPTED", offerStatus)
	}
	if got := env.orderStatus(t, orderID); got != "PICKED_UP" {
		t.Fatalf("after the pickup tick status = %s, want PICKED_UP", got)
	}
	var assigned *uuid.UUID
	if err := env.pool.QueryRow(ctx,
		`SELECT assigned_rider_id FROM orders WHERE id = $1`, orderID).Scan(&assigned); err != nil {
		t.Fatalf("load assignment: %v", err)
	}
	if assigned == nil || *assigned != rider.id {
		t.Fatalf("assigned rider = %v, want %s", assigned, rider.id)
	}
	var active, reserved int
	if err := env.pool.QueryRow(ctx,
		`SELECT active_orders, reserved_orders FROM riders WHERE id = $1`, rider.id).
		Scan(&active, &reserved); err != nil {
		t.Fatalf("load rider counters: %v", err)
	}
	if active != 1 || reserved != 0 {
		t.Fatalf("rider counters = %d active / %d reserved, want 1/0", active, reserved)
	}

	// a second riderless READY order waits behind this delivery
	waiting := env.createPaidOrder(t, customer, restaurant, "demo-rider-waiting-"+uuid.NewString())
	env.transition(t, waiting, restaurant, auth.RoleRestaurant, orders.StatusAccepted)
	env.transition(t, waiting, restaurant, auth.RoleRestaurant, orders.StatusReady)

	rider.pos = point{Lat: 28.615, Lng: 77.205} // the drop
	riderTick(ctx, env.deps, rider)
	if got := env.orderStatus(t, orderID); got != "DELIVERED" {
		t.Fatalf("after the delivery tick status = %s, want DELIVERED", got)
	}
	if dispatched := env.enqueuer.snapshot(); len(dispatched) != 1 ||
		dispatched[0] != waiting.String() {
		t.Fatalf("dispatch enqueues = %v, want the freed slot to reach %s", dispatched, waiting)
	}
}

func TestDemoRunLogsLoudWarning(t *testing.T) {
	var buf bytes.Buffer
	deps := Deps{Log: slog.New(slog.NewTextHandler(&buf, nil))}
	_ = Run(context.Background(), deps) // unwired deps answer an error, never a crash
	if !strings.Contains(buf.String(), "demo autopilot is ON") {
		t.Fatalf("boot log missing the loud warning: %q", buf.String())
	}
}

func TestDemoRandomPasswordIsTwentyFourHexChars(t *testing.T) {
	password, err := randomPassword()
	if err != nil {
		t.Fatalf("randomPassword: %v", err)
	}
	if len(password) != 24 {
		t.Fatalf("password %q length = %d, want 24", password, len(password))
	}
}

func TestDemoDriftStaysInsideRadius(t *testing.T) {
	g := rand.New(rand.NewSource(7))
	centre := point{Lat: 28.61, Lng: 77.20}
	pos := centre
	maxDist := 0.0
	for range 2000 {
		pos = drift(pos, centre, g)
		if d := distanceM(pos, centre); d > maxDist {
			maxDist = d
		}
	}
	if maxDist > startRadiusM+1 {
		t.Fatalf("drift escaped the 2 km disc: %.1f m out", maxDist)
	}
}

func TestDemoStepTowardClosesThreeQuarters(t *testing.T) {
	got := stepToward(point{}, point{Lat: 1, Lng: 2}, 0.75)
	if got.Lat != 0.75 || got.Lng != 1.5 {
		t.Fatalf("stepToward = %+v, want 75%% of the way", got)
	}
}

func TestDemoAdvanceArrivesInsideFiftyMetres(t *testing.T) {
	g := rand.New(rand.NewSource(3))
	target := point{Lat: 28.61, Lng: 77.2004} // ~44 m east of the rider
	if got := advanceToward(point{Lat: 28.61, Lng: 77.20}, target, g); got != target {
		t.Fatalf("advanceToward = %+v, want arrival at %+v", got, target)
	}
}
