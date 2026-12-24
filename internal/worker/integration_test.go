package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/config"
	"github.com/quantadude/tomato/internal/dispatch"
	"github.com/quantadude/tomato/internal/httpapi"
	"github.com/quantadude/tomato/internal/platform/postgres"
	redisplatform "github.com/quantadude/tomato/internal/platform/redis"
	"github.com/quantadude/tomato/internal/queue"
	"github.com/quantadude/tomato/internal/riders"
	"github.com/quantadude/tomato/migrations"
)

// The budgets sit well past asynq's documented polling (an idle
// processor picks a task up within about 1.5 s, a delayed one within
// about its delay plus 1.5 s), so a slow CI runner does not fail them.
const (
	testOfferTTL  = 2 * time.Second
	offerBudget   = 4 * time.Second
	handoffBudget = 8 * time.Second
)

// integrationSecret signs the actors' tokens; only the test server and
// provisioner share it.
const integrationSecret = "worker-integration-test-secret-32-bytes"

// recordingEnqueuer wraps the real queue enqueuer, so tests assert what
// the HTTP layer sent while the worker still consumes real tasks.
type recordingEnqueuer struct {
	mu         sync.Mutex
	inner      dispatch.Enqueuer
	dispatched []string
}

func (r *recordingEnqueuer) EnqueueDispatch(ctx context.Context, orderID string) error {
	r.mu.Lock()
	r.dispatched = append(r.dispatched, orderID)
	r.mu.Unlock()
	return r.inner.EnqueueDispatch(ctx, orderID)
}

func (r *recordingEnqueuer) EnqueueOfferExpiry(ctx context.Context, offerID string, in time.Duration) error {
	return r.inner.EnqueueOfferExpiry(ctx, offerID, in)
}

func (r *recordingEnqueuer) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.dispatched...)
}

// integrationEnv runs the real worker.Run against the real Postgres and
// Redis, with the real HTTP handlers enqueueing into the same queue.
type integrationEnv struct {
	pool       *pgxpool.Pool
	redis      *goredis.Client
	server     *httpapi.Server
	inspector  *asynq.Inspector
	customer   auth.Actor
	restaurant auth.Actor
	riders     []auth.Actor
	enqueue    *recordingEnqueuer
}

// newIntegrationEnv builds a hermetic environment: the reconciler
// dispatches every riderless READY order in the database, so leftover
// rows from other packages would be offered to these riders.
func newIntegrationEnv(t *testing.T, riderCount int) *integrationEnv {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database test")
	}
	redisAddr := firstSet("TEST_WORKER_REDIS_ADDR", "TEST_REDIS_ADDR", "REDIS_ADDR")
	if redisAddr == "" {
		t.Skip("REDIS_ADDR not set; skipping Redis test")
	}
	redisDB := workerRedisDB(t)

	// printed after every teardown step, so failures carry the logs
	logs := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("worker and API logs:\n%s", logs.String())
		}
	})

	admin, err := postgres.Open(context.Background(), databaseURL)
	if err != nil {
		t.Fatalf("open schema admin pool: %v", err)
	}
	schema := "workerit_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.Exec(context.Background(), "CREATE SCHEMA "+schema); err != nil {
		admin.Close()
		t.Fatalf("create isolated schema %q: %v\n"+
			"the role in TEST_DATABASE_URL needs CREATE privilege on its database",
			schema, err)
	}
	// registered before the pools below, so the schema drops only after
	// every connection that uses it has closed
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(),
			"DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
			t.Errorf("drop isolated schema %q: %v", schema, err)
		}
		admin.Close()
	})

	// search_path on the URL binds every later connection to the schema,
	// the same way cmd/worker's boot test binds its own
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
		t.Fatalf("open integration database: %v", err)
	}
	t.Cleanup(pool.Close)

	redisClient, err := redisplatform.Open(context.Background(), redisAddr, "", redisDB)
	if err != nil {
		t.Fatalf("open integration Redis db %d: %v", redisDB, err)
	}
	if err := redisClient.FlushDB(context.Background()).Err(); err != nil {
		t.Fatalf("flush integration Redis db %d: %v", redisDB, err)
	}
	t.Cleanup(func() { _ = redisClient.Close() })

	inspector := asynq.NewInspector(asynq.RedisClientOpt{
		Addr: redisAddr,
		DB:   redisDB,
	})
	t.Cleanup(func() { _ = inspector.Close() })

	cfg := config.Config{
		DatabaseURL:        schemaURL,
		RedisAddr:          redisAddr,
		RedisDB:            redisDB,
		DispatchRingsKm:    []float64{5},
		OfferTTL:           testOfferTTL,
		IgnoreCooldownBase: 2 * time.Minute,
		IgnoreCooldownMax:  10 * time.Minute,
		DispatchMaxWait:    10 * time.Minute,
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- Run(ctx, cfg, logger) }()
	// registered last, so it runs first: the worker must be down before
	// any pool or client it shares closes
	t.Cleanup(func() {
		cancel()
		select {
		case <-stopped:
		case <-time.After(30 * time.Second):
			t.Errorf("worker.Run did not stop within 30 s")
		}
	})

	provisioner := auth.NewService(pool, []byte(integrationSecret), auth.Defaults{
		Lat: 28.61, Lng: 77.20, RiderCapacity: 2,
	})
	actors, err := provisioner.CreateActors(context.Background(), auth.ActorsInput{
		Riders: riderCount, Restaurants: 1, Customers: 1,
		Lat: 28.61, Lng: 77.20, RiderCapacity: 2,
	})
	if err != nil {
		t.Fatalf("provision actors: %v", err)
	}

	enqueuer := queue.NewEnqueuer(redisAddr, "", redisDB)
	t.Cleanup(func() { _ = enqueuer.Close() })
	env := &integrationEnv{
		pool:       pool,
		redis:      redisClient,
		inspector:  inspector,
		customer:   actors.Customers[0],
		restaurant: actors.Restaurants[0],
		riders:     actors.Riders,
		enqueue:    &recordingEnqueuer{inner: enqueuer},
	}
	env.server = httpapi.NewServer(httpapi.Dependencies{
		DB:        pool,
		Redis:     redisClient,
		JWTSecret: []byte(integrationSecret),
		Defaults:  auth.Defaults{Lat: 28.61, Lng: 77.20, RiderCapacity: 2},
		Dispatch: dispatch.NewService(pool, redisClient, dispatch.Settings{
			Rings:        cfg.DispatchRingsKm,
			OfferTTL:     cfg.OfferTTL,
			CooldownBase: cfg.IgnoreCooldownBase,
			CooldownMax:  cfg.IgnoreCooldownMax,
			MaxWait:      cfg.DispatchMaxWait,
		}, env.enqueue, logger),
		Enqueue: env.enqueue,
		Logger:  logger,
	})
	return env
}

// callAPI drives one request through the real router; headers carries
// the Idempotency-Key where the route needs it.
func (e *integrationEnv) callAPI(t *testing.T, method, path, token, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	request := httptest.NewRequest(method, path, reader)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	recorder := httptest.NewRecorder()
	e.server.Handler().ServeHTTP(recorder, request)
	return recorder
}

// pingRider puts one rider online at offset metres east of the
// restaurant, so the distance order is exact.
func (e *integrationEnv) pingRider(t *testing.T, rider auth.Actor, offsetM float64) {
	t.Helper()
	err := riders.Ping(context.Background(), e.redis, rider.ID.String(),
		28.61, 77.20+offsetM/100000)
	if err != nil {
		t.Fatalf("ping rider: %v", err)
	}
}

// placeOrder creates one order through the real HTTP route and returns
// its id.
func (e *integrationEnv) placeOrder(t *testing.T) string {
	t.Helper()
	recorder := e.callAPI(t, http.MethodPost, "/api/orders", e.customer.Token,
		`{"restaurant_id":"`+e.restaurant.ID.String()+
			`","items":[{"name":"Biryani","qty":1,"price":250.00}]}`,
		map[string]string{"Idempotency-Key": "worker-int-" + uuid.NewString()})
	if recorder.Code != http.StatusCreated {
		t.Fatalf("place order: status = %d (%s)", recorder.Code, recorder.Body.String())
	}
	var order struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &order); err != nil {
		t.Fatalf("decode placed order: %v (%s)", err, recorder.Body.String())
	}
	return order.ID
}

// payOrder marks the order paid in SQL: the payment webhook is Step 6,
// and the seed marks scenarios paid the same way.
func (e *integrationEnv) payOrder(t *testing.T, orderID string) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE orders SET payment_status = 'SUCCEEDED' WHERE id = $1`, orderID); err != nil {
		t.Fatalf("pay order: %v", err)
	}
}

// moveOrder applies one transition through the real HTTP route, with
// the actor the transition table allows for it.
func (e *integrationEnv) moveOrder(t *testing.T, orderID, to string, actor auth.Actor) {
	t.Helper()
	recorder := e.callAPI(t, http.MethodPost, "/api/orders/"+orderID+"/status",
		actor.Token, `{"status":"`+to+`"}`, nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("move order to %s: status = %d (%s)", to, recorder.Code, recorder.Body.String())
	}
}

type offerView struct {
	OfferID   string `json:"offer_id"`
	OrderID   string `json:"order_id"`
	ExpiresAt string `json:"expires_at"`
}

func (e *integrationEnv) listOffers(t *testing.T, rider auth.Actor) []offerView {
	t.Helper()
	recorder := e.callAPI(t, http.MethodGet,
		"/api/riders/"+rider.ID.String()+"/offers", rider.Token, "", nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("list offers: status = %d (%s)", recorder.Code, recorder.Body.String())
	}
	var listed struct {
		Offers []offerView `json:"offers"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode offers: %v (%s)", err, recorder.Body.String())
	}
	return listed.Offers
}

// waitForOffer polls the rider's offer list until one for the order
// shows up, and fails the test at the deadline instead of sleeping.
func (e *integrationEnv) waitForOffer(t *testing.T, rider auth.Actor, orderID string, deadline time.Time) offerView {
	t.Helper()
	for {
		for _, offer := range e.listOffers(t, rider) {
			if offer.OrderID == orderID {
				return offer
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("rider %s saw no offer for order %s before %s",
				rider.ID, orderID, deadline.Format(time.RFC3339))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// acceptOffer takes the offer through the real HTTP route and asserts
// the answer assigned this rider the order.
func (e *integrationEnv) acceptOffer(t *testing.T, rider auth.Actor, offer offerView) string {
	t.Helper()
	recorder := e.callAPI(t, http.MethodPost,
		"/api/riders/"+rider.ID.String()+"/offers/"+offer.OfferID+"/accept",
		rider.Token, "", nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("accept offer: status = %d (%s)", recorder.Code, recorder.Body.String())
	}
	var order struct {
		ID              string  `json:"id"`
		AssignedRiderID *string `json:"assigned_rider_id"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &order); err != nil {
		t.Fatalf("decode accepted order: %v (%s)", err, recorder.Body.String())
	}
	if order.AssignedRiderID == nil || *order.AssignedRiderID != rider.ID.String() {
		t.Fatalf("accepted order is assigned to %v, want rider %s",
			order.AssignedRiderID, rider.ID)
	}
	return order.ID
}

type integrationRiderState struct {
	Active   int
	Reserved int
	Ignored  int
	Cooldown *time.Time
}

func (e *integrationEnv) riderState(t *testing.T, riderID string) integrationRiderState {
	t.Helper()
	var state integrationRiderState
	err := e.pool.QueryRow(context.Background(), `
                SELECT active_orders, reserved_orders, ignored_streak, cooldown_until
                  FROM riders WHERE id = $1`, riderID).
		Scan(&state.Active, &state.Reserved, &state.Ignored, &state.Cooldown)
	if err != nil {
		t.Fatalf("load rider state: %v", err)
	}
	return state
}

func contains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

// TestWorkerRunDispatchesExpiresAndHandsOverEndToEnd runs the real
// worker.Run over the real queue: the service-level tests fake the
// enqueuer, so a broken hand-off would pass every check.
func TestWorkerRunDispatchesExpiresAndHandsOverEndToEnd(t *testing.T) {
	env := newIntegrationEnv(t, 2)
	nearer := env.riders[0]
	farther := env.riders[1]
	env.pingRider(t, nearer, 100)
	env.pingRider(t, farther, 400)

	orderID := env.placeOrder(t)
	env.payOrder(t, orderID)
	env.moveOrder(t, orderID, "ACCEPTED", env.restaurant)
	readyAt := time.Now()
	env.moveOrder(t, orderID, "READY", env.restaurant)

	// the READY handler sent the dispatch task before it answered
	if !contains(env.enqueue.snapshot(), orderID) {
		t.Fatalf("the READY response never enqueued a dispatch task for %s", orderID)
	}

	// the nearer rider is offered within the offer budget
	offer := env.waitForOffer(t, nearer, orderID, readyAt.Add(offerBudget))
	t.Logf("the nearer rider was offered %v after READY", time.Since(readyAt))
	if offers := env.listOffers(t, farther); len(offers) != 0 {
		t.Fatalf("the farther rider saw offers %v while the nearer one's was live", offers)
	}
	expiresAt, err := time.Parse(time.RFC3339, offer.ExpiresAt)
	if err != nil {
		t.Fatalf("expires_at %q is not RFC3339: %v", offer.ExpiresAt, err)
	}

	// the nearer rider never accepts: the offer expires and the next
	// rider is offered within the hand-off budget
	handedOver := env.waitForOffer(t, farther, orderID, expiresAt.Add(handoffBudget))
	t.Logf("the farther rider was offered %v after the first offer expired",
		time.Since(expiresAt))

	// the ignore cost the first rider a streak, a cooldown and the slot
	state := env.riderState(t, nearer.ID.String())
	if state.Ignored != 1 || state.Reserved != 0 || state.Active != 0 {
		t.Fatalf("after expiry streak = %d reserved = %d active = %d, want 1/0/0",
			state.Ignored, state.Reserved, state.Active)
	}
	if state.Cooldown == nil || time.Until(*state.Cooldown) < time.Minute {
		t.Fatalf("cooldown_until = %v, want roughly the 2-minute base", state.Cooldown)
	}
	if offers := env.listOffers(t, nearer); len(offers) != 0 {
		t.Fatalf("the expired offer is still live for the ignoring rider: %+v", offers)
	}

	// the second rider accepts and the order is theirs
	if got := env.acceptOffer(t, farther, handedOver); got != orderID {
		t.Fatalf("accept answered with order %s, want %s", got, orderID)
	}
	state = env.riderState(t, farther.ID.String())
	if state.Active != 1 || state.Reserved != 0 || state.Ignored != 0 {
		t.Fatalf("after accept active = %d reserved = %d streak = %d, want 1/0/0",
			state.Active, state.Reserved, state.Ignored)
	}
}

// waitDispatchQuiescent waits until the dispatch queue has nothing
// pending or active: an in-flight task for the waiting order would
// swallow the delivery's enqueue inside asynq's Unique window.
func (e *integrationEnv) waitDispatchQuiescent(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		info, err := e.inspector.GetQueueInfo(queue.QueueDispatch)
		if err != nil {
			t.Fatalf("inspect the dispatch queue: %v", err)
		}
		if info.Pending == 0 && info.Active == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("dispatch queue never settled: %d pending, %d active",
				info.Pending, info.Active)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestDeliveryFreesTheSlotAndRedispatchesTheWaitingOrder pins the
// freed-slot fast path end to end: the delivery's enqueue becomes an
// offer through the real worker, with only the queue pickup between.
func TestDeliveryFreesTheSlotAndRedispatchesTheWaitingOrder(t *testing.T) {
	env := newIntegrationEnv(t, 1)
	rider := env.riders[0]
	// capacity 1: the first order fills the only rider, so the second
	// order waits until the delivery frees the slot
	if _, err := env.pool.Exec(context.Background(),
		`UPDATE riders SET capacity = 1 WHERE id = $1`, rider.ID); err != nil {
		t.Fatalf("cap the rider: %v", err)
	}
	env.pingRider(t, rider, 150)

	first := env.placeOrder(t)
	env.payOrder(t, first)
	env.moveOrder(t, first, "ACCEPTED", env.restaurant)
	readyAt := time.Now()
	env.moveOrder(t, first, "READY", env.restaurant)
	offer := env.waitForOffer(t, rider, first, readyAt.Add(offerBudget))
	if got := env.acceptOffer(t, rider, offer); got != first {
		t.Fatalf("accept answered with order %s, want %s", got, first)
	}

	// the second order goes READY and finds nobody free, so it waits
	waiting := env.placeOrder(t)
	env.payOrder(t, waiting)
	env.moveOrder(t, waiting, "ACCEPTED", env.restaurant)
	env.moveOrder(t, waiting, "READY", env.restaurant)
	env.waitDispatchQuiescent(t)

	before := env.enqueue.snapshot()
	env.moveOrder(t, first, "PICKED_UP", rider)
	if got := env.enqueue.snapshot(); len(got) != len(before) {
		t.Fatalf("PICKED_UP enqueued %v, want nothing", got[len(before):])
	}
	deliveredAt := time.Now()
	env.moveOrder(t, first, "DELIVERED", rider)

	// the delivery response itself enqueued the waiting order's task
	after := env.enqueue.snapshot()
	if len(after) != len(before)+1 || after[len(after)-1] != waiting {
		t.Fatalf("the delivery enqueued %v, want %v plus exactly %s",
			after, before, waiting)
	}

	// the freed slot becomes an offer with only the queue pickup between
	offer = env.waitForOffer(t, rider, waiting, deliveredAt.Add(offerBudget))
	t.Logf("the waiting order was offered %v after delivery", time.Since(deliveredAt))
	if got := env.acceptOffer(t, rider, offer); got != waiting {
		t.Fatalf("accept answered with order %s, want %s", got, waiting)
	}
}
