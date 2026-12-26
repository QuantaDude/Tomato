package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/dispatch"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/platform/postgres"
	redisplatform "github.com/quantadude/tomato/internal/platform/redis"
	"github.com/quantadude/tomato/internal/riders"
	"github.com/quantadude/tomato/migrations"
)

// adminErr formats the schema-isolation failure the other harnesses
// spell the same way.
func adminErr(schema string, err error) string {
	return fmt.Sprintf("%q: %v\nthe role in TEST_DATABASE_URL needs CREATE privilege on its database",
		schema, err)
}

// stopsEnv wires the full batching surface: two customers' orders
// batched onto one rider, real dispatch with batching on, and the REST
// views every role reads.
type stopsEnv struct {
	server     *Server
	pool       *pgxpool.Pool
	redis      *goredis.Client
	rider      auth.Actor
	restaurant auth.Actor
	customerA  auth.Actor
	customerB  auth.Actor
	orderSvc   *orders.Service
}

// newStopsEnv runs in a throwaway PostgreSQL schema beside its own
// Redis logical database (8), so the geo scan only ever sees this
// env's rider and no order leaks into another test's view.
func newStopsEnv(t *testing.T) *stopsEnv {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database test")
	}
	addr := firstSetEnv("TEST_HTTPAPI_REDIS_ADDR", "TEST_REDIS_ADDR", "REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set; skipping Redis test")
	}

	admin, err := postgres.Open(context.Background(), databaseURL)
	if err != nil {
		t.Fatalf("open schema admin pool: %v", err)
	}
	schema := "stopsit_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.Exec(context.Background(), "CREATE SCHEMA "+schema); err != nil {
		admin.Close()
		t.Fatalf("create isolated schema: %v", adminErr(schema, err))
	}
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

	client, err := redisplatform.Open(context.Background(), addr, "", 8)
	if err != nil {
		t.Fatalf("open stops-test Redis: %v", err)
	}
	if err := client.FlushDB(context.Background()).Err(); err != nil {
		t.Fatalf("flush stops-test Redis db 8: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	provisioner := auth.NewService(pool, []byte(unitTestSecret), auth.Defaults{
		Lat: 28.61, Lng: 77.20, RiderCapacity: 2,
	})
	actors, err := provisioner.CreateActors(context.Background(), auth.ActorsInput{
		Riders: 1, Restaurants: 1, Customers: 2,
		Lat: 28.61, Lng: 77.20, RiderCapacity: 2,
	})
	if err != nil {
		t.Fatalf("provision actors: %v", err)
	}
	server := NewServer(Dependencies{
		DB:        pool,
		Redis:     client,
		JWTSecret: []byte(unitTestSecret),
		Defaults:  auth.Defaults{Lat: 28.61, Lng: 77.20, RiderCapacity: 2},
	})
	return &stopsEnv{
		server:     server,
		pool:       pool,
		redis:      client,
		rider:      actors.Riders[0],
		restaurant: actors.Restaurants[0],
		customerA:  actors.Customers[0],
		customerB:  actors.Customers[1],
		orderSvc:   orders.NewService(pool),
	}
}

// batchedPair readies two orders at one kitchen, near enough to pair,
// and assigns both to the env's rider: the first by being alone, the
// second by the batching preference.
func (e *stopsEnv) batchedPair(t *testing.T) (first, second orders.Order) {
	t.Helper()
	first = e.readyOrder(t, e.customerA, "stops-first-"+uuid.NewString(),
		orders.Drop{Lat: 28.615, Lng: 77.205})
	e.assign(t, first)
	second = e.readyOrder(t, e.customerB, "stops-second-"+uuid.NewString(),
		orders.Drop{Lat: 28.6155, Lng: 77.2055})
	e.assign(t, second)
	return first, second
}

// readyOrder creates and readies one customer's order at the kitchen.
func (e *stopsEnv) readyOrder(t *testing.T, customer auth.Actor, key string, drop orders.Drop) orders.Order {
	t.Helper()
	order, created, err := e.orderSvc.Create(context.Background(), key, orders.CreateInput{
		CustomerID:   customer.ID,
		RestaurantID: e.restaurant.ID,
		Items:        []orders.Item{{Name: "Biryani", Qty: 1, Price: json.Number("250.00")}},
		Drop:         &drop,
	})
	if err != nil || !created {
		t.Fatalf("create order: created=%v err=%v", created, err)
	}
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE orders SET payment_status = 'SUCCEEDED' WHERE id = $1`, order.ID); err != nil {
		t.Fatalf("pay order: %v", err)
	}
	for _, to := range []orders.Status{orders.StatusAccepted, orders.StatusReady} {
		order, err = e.orderSvc.Transition(context.Background(), orders.TransitionInput{
			OrderID: order.ID, ActorID: e.restaurant.ID,
			Role: auth.RoleRestaurant, To: to,
		})
		if err != nil {
			t.Fatalf("move order to %s: %v", to, err)
		}
	}
	return order
}

// assign dispatches and accepts for the env's rider.
func (e *stopsEnv) assign(t *testing.T, order orders.Order) {
	t.Helper()
	if err := riders.Ping(context.Background(), e.redis, e.rider.ID.String(), 28.61, 77.201); err != nil {
		t.Fatalf("ping rider: %v", err)
	}
	dispatcher := dispatch.NewService(e.pool, e.redis, dispatch.DefaultSettings(), nil, nil)
	if err := dispatcher.DispatchReady(context.Background(), order.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	var offerID uuid.UUID
	if err := e.pool.QueryRow(context.Background(), `
		SELECT id FROM offers WHERE order_id = $1 AND status = 'PENDING'`,
		order.ID).Scan(&offerID); err != nil {
		t.Fatalf("load the offer: %v", err)
	}
	recorder := e.call(t, http.MethodPost,
		"/api/riders/"+e.rider.ID.String()+"/offers/"+offerID.String()+"/accept",
		e.rider.Token)
	if recorder.Code != http.StatusOK {
		t.Fatalf("accept: status %d (%s)", recorder.Code, recorder.Body.String())
	}
}

func (e *stopsEnv) call(t *testing.T, method, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	return doJSON(t, e.server, method, path, token, "")
}

// stopMirror mirrors the REST stop shape for decoding.
type stopMirror struct {
	Kind        string     `json:"kind"`
	OrderID     string     `json:"order_id"`
	Lat         *float64   `json:"lat"`
	Lng         *float64   `json:"lng"`
	StopsBefore int        `json:"stops_before"`
	ETA         *time.Time `json:"eta"`
}

// orderStops decodes one order view's stop array.
func orderStops(t *testing.T, recorder *httptest.ResponseRecorder) []stopMirror {
	t.Helper()
	var view struct {
		Stops []stopMirror `json:"stops"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode the order view: %v", err)
	}
	return view.Stops
}

// TestBatchedStopSequenceIsRedactedPerRole: customers and the
// restaurant see only their own stops with how many come first; the
// rider and the admin see the full sequence.
func TestBatchedStopSequenceIsRedactedPerRole(t *testing.T) {
	env := newStopsEnv(t)
	first, second := env.batchedPair(t)

	// the owning customer of the second order: their two stops, the
	// pickup second in the sequence and the drop last
	recorder := env.call(t, http.MethodGet, "/api/orders/"+second.ID.String(), env.customerB.Token)
	if recorder.Code != http.StatusOK {
		t.Fatalf("customer view: status %d (%s)", recorder.Code, recorder.Body.String())
	}
	stops := orderStops(t, recorder)
	if len(stops) != 2 {
		t.Fatalf("customer stops = %d, want their own two", len(stops))
	}
	if stops[0].Kind != "pickup" || stops[0].StopsBefore != 1 {
		t.Fatalf("pickup stop = %+v, want kind pickup with one stop first", stops[0])
	}
	if stops[1].Kind != "drop" || stops[1].StopsBefore != 3 {
		t.Fatalf("drop stop = %+v, want kind drop with three stops first", stops[1])
	}
	body := recorder.Body.String()
	if strings.Contains(body, first.ID.String()) {
		t.Fatal("the customer view leaks the other order's id")
	}
	if strings.Contains(body, `"order_id"`) || strings.Contains(body, `"lat"`) || strings.Contains(body, `"lng"`) {
		t.Fatal("the customer view carries coordinates or ids: only their own stops belong")
	}

	// the first order's customer mirrors it from the other side
	recorder = env.call(t, http.MethodGet, "/api/orders/"+first.ID.String(), env.customerA.Token)
	stops = orderStops(t, recorder)
	if len(stops) != 2 || stops[0].StopsBefore != 0 || stops[1].StopsBefore != 2 {
		t.Fatalf("first customer stops = %+v, want pickup first and drop third", stops)
	}
	if strings.Contains(recorder.Body.String(), second.ID.String()) {
		t.Fatal("the first customer's view leaks the second order's id")
	}

	// the assigned rider and an admin see the full four-stop sequence
	recorder = env.call(t, http.MethodGet, "/api/orders/"+second.ID.String(), env.rider.Token)
	stops = orderStops(t, recorder)
	if len(stops) != 4 {
		t.Fatalf("rider stops = %d, want the full four", len(stops))
	}
	seen := map[string]bool{}
	for _, stop := range stops {
		if stop.OrderID == "" || stop.Lat == nil || stop.Lng == nil {
			t.Fatalf("rider stop %+v lacks the id or coordinates", stop)
		}
		seen[stop.OrderID] = true
	}
	if !seen[first.ID.String()] || !seen[second.ID.String()] {
		t.Fatal("the rider's sequence must carry both orders")
	}

	admin := issueUnitToken(t, uuid.NewString(), auth.RoleAdmin)
	recorder = env.call(t, http.MethodGet, "/api/orders/"+second.ID.String(), admin)
	if len(orderStops(t, recorder)) != 4 {
		t.Fatal("the admin view must carry the full sequence too")
	}

	// the restaurant sees the owning order's own stops only, like a
	// customer: the kitchen learns its place in the route, not the
	// other order's
	recorder = env.call(t, http.MethodGet, "/api/orders/"+second.ID.String(), env.restaurant.Token)
	if stops := orderStops(t, recorder); len(stops) != 2 {
		t.Fatalf("restaurant stops = %d, want the owning order's two", len(stops))
	}
	if strings.Contains(recorder.Body.String(), first.ID.String()) {
		t.Fatal("the restaurant view leaks the other order's id")
	}
}

// adminToken issues a token for an admin that exists in users: the
// transition records the actor, and order_events has the foreign key.
func (e *stopsEnv) adminToken(t *testing.T) string {
	t.Helper()
	id := uuid.New()
	if _, err := e.pool.Exec(context.Background(), `
		INSERT INTO users (id, email, password_hash, role)
		VALUES ($1, $2, 'not-a-real-hash', 'admin')`,
		id, "stops-admin-"+id.String()+"@tomato.test"); err != nil {
		t.Fatalf("insert admin: %v", err)
	}
	token, err := auth.IssueToken([]byte(unitTestSecret), id.String(), auth.RoleAdmin, time.Minute)
	if err != nil {
		t.Fatalf("issue admin token: %v", err)
	}
	return token
}

// TestCancellingOneBatchedOrderUpdatesTheSequence: cancelling the first
// order frees the second to a solo route, and its REST view and the
// tracking ETA follow the shortened sequence.
func TestCancellingOneBatchedOrderUpdatesTheSequence(t *testing.T) {
	env := newStopsEnv(t)
	first, second := env.batchedPair(t)

	admin := env.adminToken(t)
	recorder := doJSON(t, env.server, http.MethodPost, "/api/orders/"+first.ID.String()+"/status",
		admin, `{"status":"CANCELLED"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("cancel the first: status %d (%s)", recorder.Code, recorder.Body.String())
	}

	// the surviving order's stop sequence collapses to its own two
	recorder = env.call(t, http.MethodGet, "/api/orders/"+second.ID.String(), env.customerB.Token)
	stops := orderStops(t, recorder)
	if len(stops) != 2 || stops[0].StopsBefore != 0 || stops[1].StopsBefore != 1 {
		t.Fatalf("stops after the cancellation = %+v, want the solo sequence", stops)
	}

	// the ETA follows the same route: the solo estimate is sooner than
	// the batched one would have been
	solo, ok := env.server.tracking.ETA(context.Background(), second)
	if !ok {
		t.Fatal("the surviving order has no ETA after the cancellation")
	}
	// a solo route is rider-to-kitchen-to-drop; with the rider next to
	// the kitchen it must sit inside a short bound
	if solo.Sub(time.Now()) > 15*time.Minute {
		t.Fatalf("solo ETA = %s, want the short direct estimate", solo.Format(time.RFC3339))
	}
}
