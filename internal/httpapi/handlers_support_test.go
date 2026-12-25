package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"
	"google.golang.org/genai"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/platform/postgres"
	redisplatform "github.com/quantadude/tomato/internal/platform/redis"
	"github.com/quantadude/tomato/internal/support"
	"github.com/quantadude/tomato/internal/tracking"
)

// The support route against real Postgres and a fake Gemini over HTTP:
// the exact wire the provider sees, no real model calls.

// scriptedGemini records every Interactions request and serves the
// scripted response bodies in order.
type scriptedGemini struct {
	mu       sync.Mutex
	requests []map[string]any
	bodies   []string
	index    int
	failWith int // HTTP status to answer instead of a body, when set
}

func (g *scriptedGemini) script(body string) { g.bodies = append(g.bodies, body) }

func (g *scriptedGemini) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read error", http.StatusInternalServerError)
			return
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("the request body is not JSON: %v", err)
		}
		g.mu.Lock()
		g.requests = append(g.requests, body)
		index := g.index
		g.index++
		failWith := g.failWith
		g.mu.Unlock()
		if failWith != 0 {
			w.WriteHeader(failWith)
			_, _ = w.Write([]byte(`{"error":{"code":429,"message":"quota"}}`))
			return
		}
		if index >= len(g.bodies) {
			index = len(g.bodies) - 1
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(g.bodies[index]))
	}
}

// purgePlantedSupportOrders removes every order any support test
// planted: the delays listing is global, so leftovers across files and
// packages would leak into count assertions.
func purgePlantedSupportOrders(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	for _, stmt := range []string{
		`DELETE FROM order_events WHERE order_id IN
                   (SELECT id FROM orders WHERE idempotency_key LIKE 'support-%')`,
		`DELETE FROM payment_events WHERE order_id IN
                   (SELECT id FROM orders WHERE idempotency_key LIKE 'support-%')`,
		`DELETE FROM offers WHERE order_id IN
                   (SELECT id FROM orders WHERE idempotency_key LIKE 'support-%')`,
		`DELETE FROM orders WHERE idempotency_key LIKE 'support-%'`,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("purge planted support orders: %v", err)
		}
	}
}

// supportEnv is the database, the fake Gemini and the server over them.
type supportEnv struct {
	server     *Server
	pool       *pgxpool.Pool
	customer   auth.Actor
	restaurant auth.Actor
	gemini     *scriptedGemini
	etaFn      support.ETAProvider
}

func newSupportEnv(t *testing.T, withGemini bool) *supportEnv {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database test")
	}
	pool, err := postgres.Open(context.Background(), databaseURL)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(pool.Close)
	// the planted rows carry the shared prefix; purge them in and out so
	// the global late-order listing sees only this test's orders
	purgePlantedSupportOrders(t, pool)
	t.Cleanup(func() { purgePlantedSupportOrders(t, pool) })
	var redisClient *goredis.Client
	// db 13 is the httpapi location tests' logical database: this file
	// only reads rider freshness through it, never writes
	for _, name := range []string{"TEST_HTTPAPI_SUPPORT_REDIS_ADDR", "TEST_REDIS_ADDR", "REDIS_ADDR"} {
		if v := os.Getenv(name); v != "" {
			client, err := redisplatform.Open(context.Background(), v, "", 13)
			if err != nil {
				t.Fatalf("open support-test Redis: %v", err)
			}
			t.Cleanup(func() { _ = client.Close() })
			redisClient = client
			break
		}
	}
	actors, err := auth.NewService(pool, []byte(unitTestSecret), auth.Defaults{
		Lat: 28.61, Lng: 77.20, RiderCapacity: 2,
	}).CreateActors(context.Background(), auth.ActorsInput{
		Riders: 1, Restaurants: 1, Customers: 1, Lat: 28.61, Lng: 77.20,
	})
	if err != nil {
		t.Fatalf("provision actors: %v", err)
	}

	etaFn := tracking.NewService(pool, redisClient, nil).ETA
	settings := support.Settings{ETA: etaFn}
	if withGemini {
		gemini := &scriptedGemini{}
		fake := httptest.NewServer(gemini.handler(t))
		t.Cleanup(fake.Close)
		client, err := genai.NewClient(context.Background(), &genai.ClientConfig{
			APIKey:      "test-key",
			Backend:     genai.BackendGeminiAPI,
			HTTPOptions: genai.HTTPOptions{BaseURL: fake.URL},
		})
		if err != nil {
			t.Fatalf("build the genai client: %v", err)
		}
		settings.Model = support.NewGeminiModelFromClient(client, support.DefaultModel)
		env := &supportEnv{
			pool:       pool,
			customer:   actors.Customers[0],
			restaurant: actors.Restaurants[0],
			gemini:     gemini,
			etaFn:      etaFn,
		}
		env.server = NewServer(Dependencies{
			DB:        pool,
			Redis:     redisClient,
			JWTSecret: []byte(unitTestSecret),
			Defaults:  auth.Defaults{Lat: 28.6139, Lng: 77.209, RiderCapacity: 2},
			Support:   support.NewService(pool, redisClient, settings),
		})
		return env
	}
	return &supportEnv{
		server: NewServer(Dependencies{
			DB:        pool,
			Redis:     redisClient,
			JWTSecret: []byte(unitTestSecret),
			Defaults:  auth.Defaults{Lat: 28.6139, Lng: 77.209, RiderCapacity: 2},
			Support:   support.NewService(pool, redisClient, settings),
		}),
		pool:       pool,
		customer:   actors.Customers[0],
		restaurant: actors.Restaurants[0],
		etaFn:      etaFn,
	}
}

// placedOrder creates one PLACED unpaid order for the env's customer.
func (e *supportEnv) placedOrder(t *testing.T) orders.Order {
	t.Helper()
	order, created, err := orders.NewService(e.pool).Create(context.Background(),
		"support-"+uuid.NewString(), orders.CreateInput{
			CustomerID:   e.customer.ID,
			RestaurantID: e.restaurant.ID,
			Items:        []orders.Item{{Name: "Biryani", Qty: 1, Price: json.Number("250.00")}},
			Drop:         &orders.Drop{Lat: 28.615, Lng: 77.205},
		})
	if err != nil || !created {
		t.Fatalf("create order: created=%v err=%v", created, err)
	}
	return order
}

// makeLate moves an order's promise into the past.
func (e *supportEnv) makeLate(t *testing.T, orderID uuid.UUID, minutes int) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE orders SET promised_at = now() - ($1::text)::interval WHERE id = $2`,
		fmt.Sprintf("%d minutes", minutes), orderID); err != nil {
		t.Fatalf("age the order: %v", err)
	}
}

func (e *supportEnv) ask(t *testing.T, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	return doJSON(t, e.server, http.MethodPost, "/api/support/ask", token, body)
}

func (e *supportEnv) askJSON(t *testing.T, token, body string) map[string]any {
	t.Helper()
	recorder := e.ask(t, token, body)
	if recorder.Code != http.StatusOK {
		t.Fatalf("POST /api/support/ask = %d: %s", recorder.Code, recorder.Body.String())
	}
	var decoded map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("decode the answer: %v (%s)", err, recorder.Body.String())
	}
	return decoded
}

func TestSupportAskAnswersThroughTheFakeGemini(t *testing.T) {
	env := newSupportEnv(t, true)
	order := env.placedOrder(t)
	etaAt, ok := env.etaFn(context.Background(), order)
	if !ok {
		t.Fatal("a fresh order should carry an estimate")
	}
	answer := fmt.Sprintf(
		"Your order is PLACED and waiting for payment; the estimated delivery is around %s.",
		etaAt.Format("15:04"))
	env.gemini.script(fmt.Sprintf(
		`{"id":"i1","status":"requires_action","steps":[{"type":"function_call","id":"c1","name":"get_order","arguments":{"order_id":%q}}]}`,
		order.ID.String()))
	env.gemini.script(fmt.Sprintf(
		`{"id":"i2","status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":%q}]}]}`,
		answer))

	decoded := env.askJSON(t, issueUnitToken(t, env.customer.ID.String(), auth.RoleCustomer),
		fmt.Sprintf(`{"question":"where is my order?","order_id":%q}`, order.ID))

	if decoded["source"] != "model" {
		t.Fatalf("source = %v, want model (%v)", decoded["source"], decoded)
	}
	if decoded["answer"] != answer {
		t.Errorf("answer = %v, want the model's text", decoded["answer"])
	}
	if decoded["status"] != string(orders.StatusPlaced) {
		t.Errorf("status = %v, want PLACED", decoded["status"])
	}
	if decoded["order_id"] != order.ID.String() {
		t.Errorf("order_id = %v, want %s", decoded["order_id"], order.ID)
	}
	if decoded["delay_reason"] != string(support.ReasonNotLate) {
		t.Errorf("delay_reason = %v, want NOT_LATE", decoded["delay_reason"])
	}
	eta, _ := decoded["eta"].(string)
	if eta == "" {
		t.Errorf("eta = %v, want the estimate timestamp", decoded["eta"])
	}
	// the wire the provider saw: storage off, tools declared
	first := env.gemini.requests[0]
	if store, _ := first["store"].(bool); store {
		t.Error("server-side storage must be off")
	}
	tools, _ := first["tools"].([]any)
	if len(tools) != 5 {
		t.Errorf("tools = %d, want five", len(tools))
	}
}

func TestSupportAskFallsBackWhenGeminiFails(t *testing.T) {
	env := newSupportEnv(t, true)
	env.placedOrder(t)
	env.gemini.failWith = http.StatusBadRequest
	decoded := env.askJSON(t,
		issueUnitToken(t, env.customer.ID.String(), auth.RoleCustomer),
		`{"question":"where is my order?"}`)
	if decoded["source"] != "template" {
		t.Fatalf("source = %v, want template after the model failed", decoded["source"])
	}
	if decoded["status"] != string(orders.StatusPlaced) {
		t.Errorf("status = %v, want the real PLACED", decoded["status"])
	}
	answer, _ := decoded["answer"].(string)
	if !strings.Contains(answer, "waiting for the payment") {
		t.Errorf("answer %q should be the template's placed sentence", answer)
	}
}

func TestSupportAskTemplatesWithoutAnyAPIKey(t *testing.T) {
	env := newSupportEnv(t, false)
	env.placedOrder(t)
	decoded := env.askJSON(t,
		issueUnitToken(t, env.customer.ID.String(), auth.RoleCustomer),
		`{"question":"why is my order late?"}`)
	if decoded["source"] != "template" {
		t.Fatalf("source = %v, want template with no API key", decoded["source"])
	}
	answer, _ := decoded["answer"].(string)
	if !strings.Contains(answer, "isn't late") {
		t.Errorf("answer %q should say the order isn't late yet", answer)
	}
}

func TestSupportAskNoOrdersStillAnswers(t *testing.T) {
	env := newSupportEnv(t, false)
	customer, err := auth.NewService(env.pool, []byte(unitTestSecret), auth.Defaults{
		Lat: 28.61, Lng: 77.20, RiderCapacity: 2,
	}).CreateActors(context.Background(), auth.ActorsInput{Customers: 1, Lat: 28.61, Lng: 77.20})
	if err != nil {
		t.Fatalf("provision an empty customer: %v", err)
	}
	decoded := env.askJSON(t,
		issueUnitToken(t, customer.Customers[0].ID.String(), auth.RoleCustomer),
		`{"question":"where is my order?"}`)
	if decoded["status"] != nil || decoded["order_id"] != nil ||
		decoded["eta"] != nil || decoded["delay_reason"] != nil {
		t.Fatalf("fields should be null without orders: %v", decoded)
	}
	answer, _ := decoded["answer"].(string)
	if !strings.Contains(answer, "no orders") {
		t.Errorf("answer %q should say there are no orders", answer)
	}
}

func TestSupportAskValidation(t *testing.T) {
	env := newSupportEnv(t, false)
	env.placedOrder(t)
	token := issueUnitToken(t, env.customer.ID.String(), auth.RoleCustomer)
	cases := []struct {
		name   string
		body   string
		fields []string
	}{
		{"empty question", `{"question":""}`, []string{"question"}},
		{"question over 2000 characters",
			fmt.Sprintf(`{"question":%q}`, strings.Repeat("why ", 501)), []string{"question"}},
		{"order_id not a uuid", `{"question":"hi","order_id":"nope"}`, []string{"order_id"}},
	}
	for _, tc := range cases {
		recorder := env.ask(t, token, tc.body)
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400 (%s)", tc.name, recorder.Code, recorder.Body.String())
			continue
		}
		envelope := decodeErrorEnvelope(t, recorder)
		if envelope.Code != "validation_failed" {
			t.Errorf("%s: code = %s, want validation_failed", tc.name, envelope.Code)
		}
	}
	// 2000 characters still passes
	recorder := env.ask(t, token,
		fmt.Sprintf(`{"question":%q}`, strings.Repeat("a", 2000)))
	if recorder.Code != http.StatusOK {
		t.Errorf("a 2000-character question should pass, got %d", recorder.Code)
	}
}

func TestSupportAskGuards(t *testing.T) {
	env := newSupportEnv(t, false)
	order := env.placedOrder(t)
	foreign := env.placedOrderFor(t, env.anotherCustomer(t))

	// another customer's order: the same 403 as GET /api/orders/:id
	recorder := env.ask(t, issueUnitToken(t, env.customer.ID.String(), auth.RoleCustomer),
		fmt.Sprintf(`{"question":"where is my order?","order_id":%q}`, foreign.ID))
	if recorder.Code != http.StatusForbidden {
		t.Errorf("foreign order = %d, want 403", recorder.Code)
	}
	// an unknown order: 404
	missing := uuid.New()
	recorder = env.ask(t, issueUnitToken(t, env.customer.ID.String(), auth.RoleCustomer),
		fmt.Sprintf(`{"question":"where is my order?","order_id":%q}`, missing))
	if recorder.Code != http.StatusNotFound {
		t.Errorf("unknown order = %d, want 404", recorder.Code)
	}
	// the route is customer-only: another role is 403
	recorder = env.ask(t, issueUnitToken(t, env.restaurant.ID.String(), auth.RoleRestaurant),
		fmt.Sprintf(`{"question":"where is my order?","order_id":%q}`, order.ID))
	if recorder.Code != http.StatusForbidden {
		t.Errorf("restaurant role = %d, want 403", recorder.Code)
	}
	// and unauthenticated without a token
	recorder = env.ask(t, "", `{"question":"where is my order?"}`)
	if recorder.Code != http.StatusUnauthorized {
		t.Errorf("no token = %d, want 401", recorder.Code)
	}
}

// anotherCustomer provisions a second, order-less customer.
func (e *supportEnv) anotherCustomer(t *testing.T) uuid.UUID {
	t.Helper()
	actors, err := auth.NewService(e.pool, []byte(unitTestSecret), auth.Defaults{
		Lat: 28.61, Lng: 77.20, RiderCapacity: 2,
	}).CreateActors(context.Background(), auth.ActorsInput{Customers: 1, Lat: 28.61, Lng: 77.20})
	if err != nil {
		t.Fatalf("provision a second customer: %v", err)
	}
	return actors.Customers[0].ID
}

// placedOrderFor creates one order for a given customer.
func (e *supportEnv) placedOrderFor(t *testing.T, customerID uuid.UUID) orders.Order {
	t.Helper()
	order, created, err := orders.NewService(e.pool).Create(context.Background(),
		"support-"+uuid.NewString(), orders.CreateInput{
			CustomerID:   customerID,
			RestaurantID: e.restaurant.ID,
			Items:        []orders.Item{{Name: "Biryani", Qty: 1, Price: json.Number("250.00")}},
			Drop:         &orders.Drop{Lat: 28.615, Lng: 77.205},
		})
	if err != nil || !created {
		t.Fatalf("create order: created=%v err=%v", created, err)
	}
	return order
}

func TestAdminDelaysListsLateOrders(t *testing.T) {
	env := newSupportEnv(t, false)
	unpaid := env.placedOrder(t)
	env.makeLate(t, unpaid.ID, 30)
	late := env.placedOrder(t)
	if _, err := env.pool.Exec(context.Background(),
		`UPDATE orders SET payment_status = 'SUCCEEDED', status = 'ACCEPTED',
                        updated_at = now() WHERE id = $1`, late.ID); err != nil {
		t.Fatalf("advance the second order: %v", err)
	}
	env.makeLate(t, late.ID, 30)
	if _, err := env.pool.Exec(context.Background(), `
                INSERT INTO order_events (order_id, event_type, actor_id, payload, created_at)
                VALUES ($1, 'status_changed', $2, '{"from":"PLACED","to":"ACCEPTED"}'::jsonb,
                        now() - interval '40 minutes')`, late.ID, env.restaurant.ID); err != nil {
		t.Fatalf("plant the accepted event: %v", err)
	}
	// an on-time order that must never be listed
	env.placedOrder(t)

	admin := issueUnitToken(t, uuid.NewString(), auth.RoleAdmin)
	recorder := doJSON(t, env.server, http.MethodGet, "/api/admin/delays", admin, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET /api/admin/delays = %d: %s", recorder.Code, recorder.Body.String())
	}
	var listing struct {
		Delays []struct {
			OrderID     string `json:"order_id"`
			Status      string `json:"status"`
			Reason      string `json:"reason"`
			MinutesLate int    `json:"minutes_late"`
		} `json:"delays"`
		Count     int  `json:"count"`
		Truncated bool `json:"truncated"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &listing); err != nil {
		t.Fatalf("decode the listing: %v", err)
	}
	if listing.Count != 2 || len(listing.Delays) != 2 || listing.Truncated {
		t.Fatalf("listing = %+v, want the two late orders", listing)
	}
	reasons := map[string]string{}
	for _, row := range listing.Delays {
		reasons[row.OrderID] = row.Reason
	}
	if reasons[unpaid.ID.String()] != string(support.ReasonPaymentPending) {
		t.Errorf("unpaid order reason = %s, want PAYMENT_PENDING", reasons[unpaid.ID.String()])
	}
	if reasons[late.ID.String()] != string(support.ReasonKitchenDelay) {
		t.Errorf("accepted order reason = %s, want KITCHEN_DELAY", reasons[late.ID.String()])
	}

	// the listing is admin-only
	customer := issueUnitToken(t, env.customer.ID.String(), auth.RoleCustomer)
	recorder = doJSON(t, env.server, http.MethodGet, "/api/admin/delays", customer, "")
	if recorder.Code != http.StatusForbidden {
		t.Errorf("customer role = %d, want 403", recorder.Code)
	}
	recorder = doJSON(t, env.server, http.MethodGet, "/api/admin/delays", "", "")
	if recorder.Code != http.StatusUnauthorized {
		t.Errorf("no token = %d, want 401", recorder.Code)
	}
}

func TestAdminDelaysBoundedWhenFull(t *testing.T) {
	env := newSupportEnv(t, false)
	// one hundred and one late orders: the listing keeps its bound
	for i := 0; i < 101; i++ {
		order := env.placedOrder(t)
		env.makeLate(t, order.ID, 30+i)
	}
	admin := issueUnitToken(t, uuid.NewString(), auth.RoleAdmin)
	recorder := doJSON(t, env.server, http.MethodGet, "/api/admin/delays", admin, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET /api/admin/delays = %d: %s", recorder.Code, recorder.Body.String())
	}
	var listing struct {
		Count     int  `json:"count"`
		Truncated bool `json:"truncated"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &listing); err != nil {
		t.Fatalf("decode the listing: %v", err)
	}
	if listing.Count != 100 || !listing.Truncated {
		t.Fatalf("listing = %+v, want 100 rows and truncated=true", listing)
	}
}

func TestSupportAskAnswersWithoutRedis(t *testing.T) {
	if os.Getenv("TEST_REDIS_ADDR") != "" || os.Getenv("REDIS_ADDR") != "" {
		t.Skip("Redis configured: the degraded case needs it unset")
	}
	env := newSupportEnv(t, false)
	order := env.placedOrder(t)
	decoded := env.askJSON(t,
		issueUnitToken(t, env.customer.ID.String(), auth.RoleCustomer),
		fmt.Sprintf(`{"question":"where is my order?","order_id":%q}`, order.ID))
	if decoded["status"] != string(orders.StatusPlaced) {
		t.Errorf("status = %v, want PLACED", decoded["status"])
	}
	if decoded["eta"] == nil {
		t.Error("the eta should still price without Redis (default pickup legs)")
	}
}
