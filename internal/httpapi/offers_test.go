package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	redisplatform "github.com/quantadude/tomato/internal/platform/redis"
	"github.com/quantadude/tomato/internal/riders"
)

// offerEnv drives the offer routes over HTTP: actors from the real auth
// service, the order walked to READY through the real orders service,
// and the offer created by the real dispatch service.
type offerEnv struct {
	server       *Server
	pool         *pgxpool.Pool
	redis        *goredis.Client
	rider        auth.Actor
	customer     auth.Actor
	restaurant   auth.Actor
	orderService *orders.Service
}

// The offers test uses its own Redis logical database (10), away from
// db 0 (app), 11 (dispatch), 12 (worker), 13 (httpapi location), 15
// (seed), and flushes it at start like the other harnesses.
func newOfferEnv(t *testing.T) *offerEnv {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database test")
	}
	addr := firstSetEnv("TEST_HTTPAPI_REDIS_ADDR", "TEST_REDIS_ADDR", "REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set; skipping Redis test")
	}
	pool, err := postgres.Open(context.Background(), databaseURL)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(pool.Close)

	redisClient, err := redisplatform.Open(context.Background(), addr, "", 10)
	if err != nil {
		t.Fatalf("open offers-test Redis: %v", err)
	}
	if err := redisClient.FlushDB(context.Background()).Err(); err != nil {
		t.Fatalf("flush offers-test Redis: %v", err)
	}
	t.Cleanup(func() { _ = redisClient.Close() })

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

	server := NewServer(Dependencies{
		DB:        pool,
		Redis:     redisClient,
		JWTSecret: []byte(unitTestSecret),
		Defaults:  auth.Defaults{Lat: 28.6139, Lng: 77.209, RiderCapacity: 2},
	})
	return &offerEnv{
		server:       server,
		pool:         pool,
		redis:        redisClient,
		rider:        actors.Riders[0],
		customer:     actors.Customers[0],
		restaurant:   actors.Restaurants[0],
		orderService: orders.NewService(pool),
	}
}

// offerReadyOrder readies one order for the env's rider and offers it,
// returning order id and offer id.
func (e *offerEnv) offerReadyOrder(t *testing.T, key string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	order, created, err := e.orderService.Create(context.Background(), key, orders.CreateInput{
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
		order, err = e.orderService.Transition(context.Background(), orders.TransitionInput{
			OrderID: order.ID, ActorID: e.restaurant.ID,
			Role: auth.RoleRestaurant, To: to,
		})
		if err != nil {
			t.Fatalf("move order to %s: %v", to, err)
		}
	}
	// the rider must be live for the geo scan to see them
	if err := riders.Ping(context.Background(), e.redis, e.rider.ID.String(), 28.61, 77.201); err != nil {
		t.Fatalf("ping rider: %v", err)
	}
	dispatcher := dispatch.NewService(e.pool, e.redis, dispatch.DefaultSettings(), nil, nil)
	if err := dispatcher.DispatchReady(context.Background(), order.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	var offerID uuid.UUID
	err = e.pool.QueryRow(context.Background(), `
		SELECT id FROM offers WHERE order_id = $1 AND status = 'PENDING'`,
		order.ID).Scan(&offerID)
	if err != nil {
		t.Fatalf("load the new offer: %v", err)
	}
	return order.ID, offerID
}

func (e *offerEnv) call(t *testing.T, method, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	return doJSON(t, e.server, method, path, token, "")
}

// TestAcceptFallbackEchoesTheAssignmentNotAStatus pins the degraded
// accept answer: it reports the assignment, never a status — an
// assigned order is still READY (section 5), not ACCEPTED.
func TestAcceptFallbackEchoesTheAssignmentNotAStatus(t *testing.T) {
	env := newOfferEnv(t)
	orderID, offerID := env.offerReadyOrder(t, "accept-fallback-"+uuid.NewString())

	// break only the echo: the dispatch service keeps the pool it was
	// built with, so the accept itself still commits
	brokenPool, err := postgres.Open(context.Background(), os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("open the broken pool: %v", err)
	}
	brokenPool.Close()
	env.server.orderService = orders.NewService(brokenPool)

	recorder := env.call(t, http.MethodPost,
		"/api/riders/"+env.rider.ID.String()+"/offers/"+offerID.String()+"/accept",
		env.rider.Token)
	if recorder.Code != http.StatusOK {
		t.Fatalf("accept with a failed echo: status %d (%s)",
			recorder.Code, recorder.Body.String())
	}
	var fallback struct {
		OrderID       string `json:"order_id"`
		AssignedRider string `json:"assigned_rider_id"`
		Status        string `json:"status"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &fallback); err != nil {
		t.Fatalf("decode the fallback body: %v", err)
	}
	if fallback.OrderID != orderID.String() || fallback.AssignedRider != env.rider.ID.String() {
		t.Fatalf("fallback = %+v, want the order and the assigned rider", fallback)
	}
	if fallback.Status != "" {
		t.Fatalf("the fallback guesses status %q; the order is still READY", fallback.Status)
	}

	// the accept itself committed through the dispatch service's pool
	var assigned *uuid.UUID
	var offerStatus string
	err = env.pool.QueryRow(context.Background(),
		`SELECT o.assigned_rider_id, f.status FROM orders o
		  JOIN offers f ON f.id = $1 WHERE o.id = $2`, offerID, orderID).
		Scan(&assigned, &offerStatus)
	if err != nil {
		t.Fatalf("load the accepted state: %v", err)
	}
	if assigned == nil || *assigned != env.rider.ID || offerStatus != "ACCEPTED" {
		t.Fatalf("accepted state = rider %v offer %s, want the rider and ACCEPTED",
			assigned, offerStatus)
	}
}

func TestOfferRoutesOverHTTP(t *testing.T) {
	env := newOfferEnv(t)
	riderPath := "/api/riders/" + env.rider.ID.String()

	// the live offer lists with the required keys and a real distance
	orderID, offerID := env.offerReadyOrder(t, "offers-http-"+uuid.NewString())
	recorder := env.call(t, http.MethodGet, riderPath+"/offers", env.rider.Token)
	if recorder.Code != http.StatusOK {
		t.Fatalf("list offers: status = %d (%s)", recorder.Code, recorder.Body.String())
	}
	var listed struct {
		Offers []struct {
			OfferID   string `json:"offer_id"`
			OrderID   string `json:"order_id"`
			ExpiresAt string `json:"expires_at"`
			Pickup    struct {
				Lat float64 `json:"lat"`
				Lng float64 `json:"lng"`
			} `json:"pickup"`
			Drop struct {
				Lat float64 `json:"lat"`
				Lng float64 `json:"lng"`
			} `json:"drop"`
			DistanceM float64 `json:"distance_m"`
		} `json:"offers"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode offers: %v (%s)", err, recorder.Body.String())
	}
	if len(listed.Offers) != 1 {
		t.Fatalf("offers = %d, want the one live offer (%s)", len(listed.Offers), recorder.Body.String())
	}
	got := listed.Offers[0]
	if got.OfferID != offerID.String() || got.OrderID != orderID.String() {
		t.Fatalf("offer = %s/%s, want %s/%s", got.OfferID, got.OrderID, offerID, orderID)
	}
	if got.DistanceM <= 0 || got.ExpiresAt == "" || got.Pickup.Lat == 0 {
		t.Fatalf("offer is missing decision data: %+v", got)
	}
	if _, err := time.Parse(time.RFC3339, got.ExpiresAt); err != nil {
		t.Fatalf("expires_at = %q is not RFC3339: %v", got.ExpiresAt, err)
	}

	// accepting assigns the order and answers with the order body
	recorder = env.call(t, http.MethodPost,
		riderPath+"/offers/"+offerID.String()+"/accept", env.rider.Token)
	if recorder.Code != http.StatusOK {
		t.Fatalf("accept: status = %d (%s)", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), `"assigned_rider_id":"`+env.rider.ID.String()+`"`) {
		t.Fatalf("accept body has no assignment: %s", recorder.Body.String())
	}

	// repeating the accept is the documented idempotent success
	recorder = env.call(t, http.MethodPost,
		riderPath+"/offers/"+offerID.String()+"/accept", env.rider.Token)
	if recorder.Code != http.StatusOK {
		t.Fatalf("repeat accept: status = %d (%s)", recorder.Code, recorder.Body.String())
	}

	// an unknown offer is 404, not 410: nothing expired here
	recorder = env.call(t, http.MethodPost,
		riderPath+"/offers/"+uuid.NewString()+"/accept", env.rider.Token)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("unknown accept: status = %d, want 404 (%s)", recorder.Code, recorder.Body.String())
	}

	// a late accept answers 410 with the offer_expired code
	lateOrder, lateOffer := env.offerReadyOrder(t, "offers-late-"+uuid.NewString())
	_ = lateOrder
	if _, err := env.pool.Exec(context.Background(), `
		UPDATE offers
		   SET created_at = now() - interval '1 minute',
		       expires_at = now() - interval '1 second'
		 WHERE id = $1`, lateOffer); err != nil {
		t.Fatalf("age offer: %v", err)
	}
	recorder = env.call(t, http.MethodPost,
		riderPath+"/offers/"+lateOffer.String()+"/accept", env.rider.Token)
	if recorder.Code != http.StatusGone {
		t.Fatalf("late accept: status = %d, want 410 (%s)", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), `"offer_expired"`) {
		t.Fatalf("late accept body = %s, want the offer_expired code", recorder.Body.String())
	}

	// after the late one expired, the live list no longer shows it
	recorder = env.call(t, http.MethodGet, riderPath+"/offers", env.rider.Token)
	if recorder.Code != http.StatusOK || strings.Contains(recorder.Body.String(), lateOffer.String()) {
		t.Fatalf("expired offer still listed: status %d (%s)", recorder.Code, recorder.Body.String())
	}
}

// recordingEnqueuer pins the READY fast path: the dispatch task is
// enqueued once the transition committed, and only for READY.
type recordingEnqueuer struct {
	mu         sync.Mutex
	dispatched []string
}

func (r *recordingEnqueuer) EnqueueDispatch(_ context.Context, orderID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dispatched = append(r.dispatched, orderID)
	return nil
}

func (r *recordingEnqueuer) EnqueueOfferExpiry(context.Context, string, time.Duration) error {
	return nil
}

func (r *recordingEnqueuer) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.dispatched...)
}

// TestReadyTransitionEnqueuesDispatch walks one order to READY over
// HTTP and asserts the dispatch task went out exactly once (decision
// 42: from the handler, after the commit, never from the service).
func TestReadyTransitionEnqueuesDispatch(t *testing.T) {
	env := newOfferEnv(t)
	enqueuer := &recordingEnqueuer{}
	server := NewServer(Dependencies{
		DB:        env.pool,
		Redis:     env.redis,
		JWTSecret: []byte(unitTestSecret),
		Defaults:  auth.Defaults{Lat: 28.6139, Lng: 77.209, RiderCapacity: 2},
		Enqueue:   enqueuer,
	})

	order, created, err := env.orderService.Create(context.Background(),
		"ready-enqueue-"+uuid.NewString(), orders.CreateInput{
			CustomerID:   env.customer.ID,
			RestaurantID: env.restaurant.ID,
			Items:        []orders.Item{{Name: "Biryani", Qty: 1, Price: json.Number("250.00")}},
			Drop:         &orders.Drop{Lat: 28.615, Lng: 77.205},
		})
	if err != nil || !created {
		t.Fatalf("create order: created=%v err=%v", created, err)
	}
	if _, err := env.pool.Exec(context.Background(),
		`UPDATE orders SET payment_status = 'SUCCEEDED' WHERE id = $1`, order.ID); err != nil {
		t.Fatalf("pay order: %v", err)
	}

	move := func(to string) {
		t.Helper()
		recorder := doJSON(t, server, http.MethodPost,
			"/api/orders/"+order.ID.String()+"/status",
			env.restaurant.Token, `{"status":"`+to+`"}`)
		if recorder.Code != http.StatusOK {
			t.Fatalf("move to %s: status = %d (%s)", to, recorder.Code, recorder.Body.String())
		}
	}
	move("ACCEPTED")
	if got := enqueuer.snapshot(); len(got) != 0 {
		t.Fatalf("ACCEPTED enqueued dispatch for %v, want nothing yet", got)
	}
	move("READY")

	dispatched := enqueuer.snapshot()
	if len(dispatched) != 1 || dispatched[0] != order.ID.String() {
		t.Fatalf("READY enqueued %v, want exactly [%s]", dispatched, order.ID)
	}
}
