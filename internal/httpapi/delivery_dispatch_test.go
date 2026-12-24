package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/platform/postgres"
	"github.com/quantadude/tomato/migrations"
)

// deliveryEnv drives the freed-slot fast path over HTTP: the orders are
// built through the service (which never enqueues, decision 42), so the
// recorder sees only what the delivery handler sends.
type deliveryEnv struct {
	server     *Server
	pool       *pgxpool.Pool
	enqueuer   *recordingEnqueuer
	rider      auth.Actor
	customer   auth.Actor
	restaurant auth.Actor
	orders     *orders.Service
}

// newDeliveryEnv runs in a throwaway PostgreSQL schema: the trigger
// asks for the oldest waiting order in the database, so leftover READY
// rows from other packages' tests would be enqueued instead.
func newDeliveryEnv(t *testing.T) *deliveryEnv {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database test")
	}

	admin, err := postgres.Open(context.Background(), databaseURL)
	if err != nil {
		t.Fatalf("open schema admin pool: %v", err)
	}
	schema := "httpit_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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

	provisioner := auth.NewService(pool, []byte(unitTestSecret), auth.Defaults{
		Lat: 28.61, Lng: 77.20, RiderCapacity: 2,
	})
	actors, err := provisioner.CreateActors(context.Background(), auth.ActorsInput{
		Riders: 1, Restaurants: 1, Customers: 1,
		Lat: 28.61, Lng: 77.20, RiderCapacity: 2,
	})
	if err != nil {
		t.Fatalf("provision actors: %v", err)
	}
	enqueuer := &recordingEnqueuer{}
	server := NewServer(Dependencies{
		DB:        pool,
		JWTSecret: []byte(unitTestSecret),
		Defaults:  auth.Defaults{Lat: 28.6139, Lng: 77.209, RiderCapacity: 2},
		Enqueue:   enqueuer,
	})
	return &deliveryEnv{
		server:     server,
		pool:       pool,
		enqueuer:   enqueuer,
		rider:      actors.Riders[0],
		customer:   actors.Customers[0],
		restaurant: actors.Restaurants[0],
		orders:     orders.NewService(pool),
	}
}

// readyOrder creates one paid order and walks it to READY through the
// service; it is marked paid in SQL because the webhook is Step 6.
func (e *deliveryEnv) readyOrder(t *testing.T, key string) uuid.UUID {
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
	return order.ID
}

// assign hands the order to the env's rider directly, the way the seed
// assigns its scenarios: dispatch is not under test here.
func (e *deliveryEnv) assign(t *testing.T, orderID uuid.UUID) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE orders SET assigned_rider_id = $1 WHERE id = $2`,
		e.rider.ID, orderID); err != nil {
		t.Fatalf("assign rider: %v", err)
	}
}

// pickUp posts the pickup through the real handler: it frees no slot,
// so it must not enqueue anything.
func (e *deliveryEnv) pickUp(t *testing.T, orderID uuid.UUID) {
	t.Helper()
	recorder := doJSON(t, e.server, http.MethodPost,
		"/api/orders/"+orderID.String()+"/status", e.rider.Token,
		`{"status":"PICKED_UP"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("pick up: status = %d (%s)", recorder.Code, recorder.Body.String())
	}
}

// deliver posts the final transition through the real handler, which is
// the trigger under test.
func (e *deliveryEnv) deliver(t *testing.T, orderID uuid.UUID) {
	t.Helper()
	recorder := doJSON(t, e.server, http.MethodPost,
		"/api/orders/"+orderID.String()+"/status", e.rider.Token,
		`{"status":"DELIVERED"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("deliver: status = %d (%s)", recorder.Code, recorder.Body.String())
	}
}

// TestDeliveryEnqueuesTheOldestWaitingOrder pins the freed-slot fast
// path: a delivery enqueues a dispatch task for the oldest waiting
// READY order in the same request, and nothing else does.
func TestDeliveryEnqueuesTheOldestWaitingOrder(t *testing.T) {
	env := newDeliveryEnv(t)

	// a delivery with nobody waiting enqueues nothing
	first := env.readyOrder(t, "delivery-none-"+uuid.NewString())
	env.assign(t, first)
	before := env.enqueuer.snapshot()
	env.pickUp(t, first)
	if got := env.enqueuer.snapshot(); len(got) != len(before) {
		t.Fatalf("PICKED_UP enqueued %v, want nothing", got[len(before):])
	}
	env.deliver(t, first)
	if got := env.enqueuer.snapshot(); len(got) != len(before) {
		t.Fatalf("a delivery with nobody waiting enqueued %v, want nothing", got[len(before):])
	}

	// two orders wait; the older one is what the next delivery enqueues
	older := env.readyOrder(t, "delivery-older-"+uuid.NewString())
	newer := env.readyOrder(t, "delivery-newer-"+uuid.NewString())
	if _, err := env.pool.Exec(context.Background(),
		`UPDATE orders SET ready_at = now() - interval '1 minute' WHERE id = $1`,
		older); err != nil {
		t.Fatalf("backdate the older order: %v", err)
	}
	second := env.readyOrder(t, "delivery-second-"+uuid.NewString())
	env.assign(t, second)
	before = env.enqueuer.snapshot()
	env.pickUp(t, second)
	if got := env.enqueuer.snapshot(); len(got) != len(before) {
		t.Fatalf("PICKED_UP enqueued %v, want nothing", got[len(before):])
	}
	env.deliver(t, second)

	got := env.enqueuer.snapshot()
	if len(got) != len(before)+1 || got[len(got)-1] != older.String() {
		t.Fatalf("the delivery enqueued %v, want %v plus exactly the oldest %s",
			got, before, older)
	}
	_ = newer
}
