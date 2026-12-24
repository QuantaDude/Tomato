package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/geo"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/platform/postgres"
)

// orderTestEnv provisions one customer, one outsider customer, one restaurant
// and one rider with real accounts and tokens.
type orderTestEnv struct {
	server     *Server
	pool       *pgxpool.Pool
	customer   auth.Actor
	outsider   auth.Actor
	restaurant auth.Actor
	rider      auth.Actor
}

func newOrderTestEnv(t *testing.T) *orderTestEnv {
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

	provisioner := auth.NewService(pool, []byte(unitTestSecret), auth.Defaults{
		Lat: 28.61, Lng: 77.20, RiderCapacity: 2,
	})
	actors, err := provisioner.CreateActors(context.Background(), auth.ActorsInput{
		Riders: 1, Restaurants: 1, Customers: 2, Lat: 28.61, Lng: 77.20, RiderCapacity: 2,
	})
	if err != nil {
		t.Fatalf("provision actors: %v", err)
	}

	server := NewServer(Dependencies{
		DB:          pool,
		JWTSecret:   []byte(unitTestSecret),
		EvalEnabled: false,
		Defaults:    auth.Defaults{Lat: 28.6139, Lng: 77.209, RiderCapacity: 2},
	})
	return &orderTestEnv{
		server:     server,
		pool:       pool,
		customer:   actors.Customers[0],
		outsider:   actors.Customers[1],
		restaurant: actors.Restaurants[0],
		rider:      actors.Riders[0],
	}
}

// doOrder sends a request with an optional Idempotency-Key header.
func (e *orderTestEnv) doOrder(t *testing.T, method, path, token, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body == "" {
		reader = bytes.NewReader(nil)
	} else {
		reader = bytes.NewReader([]byte(body))
	}
	request := httptest.NewRequest(method, path, reader)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	recorder := httptest.NewRecorder()
	e.server.Handler().ServeHTTP(recorder, request)
	return recorder
}

func (e *orderTestEnv) createOrder(t *testing.T, token, key, body string) orders.Order {
	t.Helper()
	recorder := e.doOrder(t, http.MethodPost, "/api/orders", token, key, body)
	if recorder.Code != http.StatusCreated && recorder.Code != http.StatusOK {
		t.Fatalf("create order: status = %d (%s)", recorder.Code, recorder.Body.String())
	}
	var order orders.Order
	if err := json.Unmarshal(recorder.Body.Bytes(), &order); err != nil {
		t.Fatalf("decode order: %v (%s)", err, recorder.Body.String())
	}
	return order
}

const standardBody = `{"restaurant_id":"%s",
  "items":[{"name":"Biryani","qty":2,"price":250.00},
            {"name":"Naan","qty":3,"price":40.50}]}`

func (e *orderTestEnv) body() string { return fmt.Sprintf(standardBody, e.restaurant.ID) }

// secondRestaurant provisions one extra restaurant for conflict scenarios.
func (e *orderTestEnv) secondRestaurant(t *testing.T) auth.Actor {
	t.Helper()
	provisioner := auth.NewService(e.pool, []byte(unitTestSecret), auth.Defaults{})
	others, err := provisioner.CreateActors(context.Background(), auth.ActorsInput{
		Restaurants: 1, Lat: 28.62, Lng: 77.21,
	})
	if err != nil {
		t.Fatalf("provision second restaurant: %v", err)
	}
	return others.Restaurants[0]
}

func (e *orderTestEnv) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

func (e *orderTestEnv) mustStatus(t *testing.T, token string, orderID uuid.UUID, status string, want int) {
	t.Helper()
	body := fmt.Sprintf(`{"status":%q}`, status)
	recorder := e.doOrder(t, http.MethodPost, "/api/orders/"+orderID.String()+"/status", token, "", body)
	if recorder.Code != want {
		t.Fatalf("transition to %s: status = %d, want %d (%s)",
			status, recorder.Code, want, recorder.Body.String())
	}
}

func TestCreateOrderPersistsEverything(t *testing.T) {
	t.Parallel()
	env := newOrderTestEnv(t)
	key := "create-" + uuid.NewString()
	order := env.createOrder(t, env.customer.Token, key, env.body())

	if order.Status != orders.StatusPlaced {
		t.Fatalf("status = %q, want PLACED", order.Status)
	}
	if order.CustomerID != env.customer.ID || order.RestaurantID != env.restaurant.ID {
		t.Fatalf("wrong ids: %+v", order)
	}
	if string(order.Total) != "621.50" {
		t.Fatalf("total = %q, want 621.50 (2*250.00 + 3*40.50)", order.Total)
	}
	// drop omitted: the delivery point is the customer's stored location
	var lat, lng float64
	if err := env.pool.QueryRow(context.Background(),
		`SELECT lat, lng FROM customers WHERE id = $1`, env.customer.ID).Scan(&lat, &lng); err != nil {
		t.Fatalf("load customer location: %v", err)
	}
	if order.DeliveryLat != lat || order.DeliveryLng != lng {
		t.Fatalf("delivery = (%v, %v), want the customer's stored location (%v, %v)",
			order.DeliveryLat, order.DeliveryLng, lat, lng)
	}
	// the promise covers prep, road travel to the drop and a buffer
	// (decision 17); the drop defaulted to the customer's location
	var restLat, restLng float64
	if err := env.pool.QueryRow(context.Background(),
		`SELECT lat, lng FROM restaurants WHERE id = $1`, env.restaurant.ID).
		Scan(&restLat, &restLng); err != nil {
		t.Fatalf("load restaurant location: %v", err)
	}
	promise := orders.DefaultPrepTime +
		geo.TravelTime(geo.DistanceM(restLat, restLng, lat, lng)) +
		orders.PromiseBuffer
	until := time.Until(order.PromisedAt)
	if until < promise-30*time.Second || until > promise+30*time.Second {
		t.Fatalf("promised_at is %v away, want ~%v (prep + travel + buffer)",
			until, promise)
	}
	if len(order.Items) != 2 || order.Items[0].Name != "Biryani" || order.Items[0].Qty != 2 {
		t.Fatalf("items = %+v", order.Items)
	}
	if order.Items[1].Price.String() != "40.50" {
		t.Fatalf("price = %q, want 40.50", order.Items[1].Price.String())
	}

	var events int
	if err := env.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM order_events WHERE order_id = $1 AND event_type = 'created'`,
		order.ID).Scan(&events); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if events != 1 {
		t.Fatalf("created events = %d, want 1", events)
	}
}

func TestCreateOrderIdempotentReplay(t *testing.T) {
	t.Parallel()
	env := newOrderTestEnv(t)
	key := "replay-" + uuid.NewString()

	first := env.doOrder(t, http.MethodPost, "/api/orders", env.customer.Token, key, env.body())
	if first.Code != http.StatusCreated {
		t.Fatalf("first create status = %d, want %d (%s)", first.Code, http.StatusCreated, first.Body.String())
	}
	if got := first.Header().Get("Idempotent-Replayed"); got != "" {
		t.Fatalf("first create carries Idempotent-Replayed = %q, want none", got)
	}
	var created orders.Order
	if err := json.Unmarshal(first.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created order: %v", err)
	}

	recorder := env.doOrder(t, http.MethodPost, "/api/orders", env.customer.Token, key, env.body())
	if recorder.Code != http.StatusCreated {
		t.Fatalf("replay status = %d, want %d (%s)", recorder.Code, http.StatusCreated, recorder.Body.String())
	}
	if got := recorder.Header().Get("Idempotent-Replayed"); got != "true" {
		t.Fatalf("replay Idempotent-Replayed = %q, want true", got)
	}
	var replay orders.Order
	if err := json.Unmarshal(recorder.Body.Bytes(), &replay); err != nil {
		t.Fatalf("decode replay: %v", err)
	}
	if replay.ID != created.ID {
		t.Fatalf("replay id = %s, want %s", replay.ID, created.ID)
	}

	var count int
	if err := env.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM orders WHERE idempotency_key = $1`, key).Scan(&count); err != nil {
		t.Fatalf("count orders: %v", err)
	}
	if count != 1 {
		t.Fatalf("orders with key = %d, want 1", count)
	}
}

func TestCreateOrderSameKeyDifferentBodyGives422(t *testing.T) {
	t.Parallel()
	env := newOrderTestEnv(t)
	key := "reuse-" + uuid.NewString()
	env.createOrder(t, env.customer.Token, key, env.body())

	other := fmt.Sprintf(`{"restaurant_id":"%s",
	  "items":[{"name":"Biryani","qty":1,"price":250.00}]}`, env.restaurant.ID)
	recorder := env.doOrder(t, http.MethodPost, "/api/orders", env.customer.Token, key, other)
	if recorder.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (%s)", recorder.Code, recorder.Body.String())
	}
	if body := decodeErrorEnvelope(t, recorder); body.Code != "idempotency_key_reused" {
		t.Fatalf("code = %q, want idempotency_key_reused", body.Code)
	}

	var count int
	if err := env.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM orders WHERE idempotency_key = $1`, key).Scan(&count); err != nil {
		t.Fatalf("count orders: %v", err)
	}
	if count != 1 {
		t.Fatalf("the rejected replay created a second order: %d", count)
	}
}

// Regression: the idempotency hash must include the restaurant ID. With the
// same key, same items and same drop but a different restaurant, the request
// is a different order, so it must get 422, never a replay of the first.
func TestCreateOrderSameKeyDifferentRestaurantGives422(t *testing.T) {
	t.Parallel()
	env := newOrderTestEnv(t)
	other := env.secondRestaurant(t)
	key := "restaurant-" + uuid.NewString()
	first := env.createOrder(t, env.customer.Token, key, env.body())

	otherBody := fmt.Sprintf(standardBody, other.ID)
	recorder := env.doOrder(t, http.MethodPost, "/api/orders", env.customer.Token, key, otherBody)
	if recorder.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (%s)", recorder.Code, recorder.Body.String())
	}
	if body := decodeErrorEnvelope(t, recorder); body.Code != "idempotency_key_reused" {
		t.Fatalf("code = %q, want idempotency_key_reused", body.Code)
	}

	var (
		count      int
		restaurant uuid.UUID
	)
	if err := env.pool.QueryRow(context.Background(),
		`SELECT count(*), (SELECT restaurant_id FROM orders WHERE idempotency_key = $1)
		   FROM orders WHERE idempotency_key = $1`, key).Scan(&count, &restaurant); err != nil {
		t.Fatalf("count orders: %v", err)
	}
	if count != 1 {
		t.Fatalf("orders with key = %d, want 1", count)
	}
	if restaurant != first.RestaurantID {
		t.Fatalf("stored restaurant = %s, want the original %s", restaurant, first.RestaurantID)
	}
}

// Same key, same restaurant, same items, different drop: also a conflict.
func TestCreateOrderSameKeyDifferentDropGives422(t *testing.T) {
	t.Parallel()
	env := newOrderTestEnv(t)
	key := "drop-" + uuid.NewString()
	env.createOrder(t, env.customer.Token, key, env.body())

	other := fmt.Sprintf(`{"restaurant_id":"%s",
	  "items":[{"name":"Biryani","qty":2,"price":250.00},
	            {"name":"Naan","qty":3,"price":40.50}],
	  "drop":{"lat":28.70,"lng":77.40}}`, env.restaurant.ID)
	recorder := env.doOrder(t, http.MethodPost, "/api/orders", env.customer.Token, key, other)
	if recorder.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (%s)", recorder.Code, recorder.Body.String())
	}
	if body := decodeErrorEnvelope(t, recorder); body.Code != "idempotency_key_reused" {
		t.Fatalf("code = %q, want idempotency_key_reused", body.Code)
	}

	var count int
	if err := env.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM orders WHERE idempotency_key = $1`, key).Scan(&count); err != nil {
		t.Fatalf("count orders: %v", err)
	}
	if count != 1 {
		t.Fatalf("orders with key = %d, want 1", count)
	}
}

// Same key racing on two different restaurants: exactly one order is
// created, requests with the winning body replay it, and every request with
// the other body gets the 422 conflict response.
func TestConcurrentSameKeyDifferentRestaurants(t *testing.T) {
	t.Parallel()
	env := newOrderTestEnv(t)
	other := env.secondRestaurant(t)
	key := "race-restaurant-" + uuid.NewString()
	bodyA := env.body()
	bodyB := fmt.Sprintf(standardBody, other.ID)

	const calls = 20
	type result struct {
		status int
		replay bool
		order  orders.Order
		err    error
	}
	results := make(chan result, calls)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < calls; i++ {
		body := bodyA
		if i%2 == 1 {
			body = bodyB
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			recorder := env.doOrder(t, http.MethodPost, "/api/orders", env.customer.Token, key, body)
			var order orders.Order
			err := json.Unmarshal(recorder.Body.Bytes(), &order)
			results <- result{status: recorder.Code,
				replay: recorder.Header().Get("Idempotent-Replayed") == "true",
				order:  order, err: err}
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	created, conflict, replayed := 0, 0, 0
	var winner orders.Order
	for res := range results {
		switch {
		case res.status == http.StatusCreated && res.replay:
			replayed++
		case res.status == http.StatusCreated:
			created++
			winner = res.order
		case res.status == http.StatusUnprocessableEntity:
			conflict++
		default:
			t.Errorf("unexpected status %d", res.status)
		}
		if res.status == http.StatusCreated {
			if res.err != nil {
				t.Fatalf("response body did not decode: %v", res.err)
			}
			if res.order.ID != winner.ID && winner.ID != uuid.Nil {
				t.Fatalf("replay id = %s, want the winner's %s", res.order.ID, winner.ID)
			}
			if winner.ID == uuid.Nil {
				winner = res.order
			}
		}
	}
	if created != 1 || created+replayed+conflict != calls {
		t.Fatalf("created = %d, replayed = %d, conflict = %d; want 1 of %d total",
			created, replayed, conflict, calls)
	}

	var (
		count      int
		restaurant uuid.UUID
	)
	if err := env.pool.QueryRow(context.Background(),
		`SELECT count(*), (SELECT restaurant_id FROM orders WHERE idempotency_key = $1)
		   FROM orders WHERE idempotency_key = $1`, key).Scan(&count, &restaurant); err != nil {
		t.Fatalf("count orders: %v", err)
	}
	if count != 1 {
		t.Fatalf("orders with key = %d, want exactly 1", count)
	}
	if restaurant != winner.RestaurantID {
		t.Fatalf("stored restaurant = %s, want the winner's %s", restaurant, winner.RestaurantID)
	}
}

// Step 2 "done when": 50 concurrent creates with one key give one order.
func TestFiftyConcurrentCreatesWithOneKeyGiveOneOrder(t *testing.T) {
	t.Parallel()
	env := newOrderTestEnv(t)
	key := "concurrent-" + uuid.NewString()
	body := env.body()

	const calls = 50
	type result struct {
		status int
		replay bool
		order  orders.Order
		err    error
	}
	results := make(chan result, calls)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < calls; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			recorder := env.doOrder(t, http.MethodPost, "/api/orders", env.customer.Token, key, body)
			var order orders.Order
			err := json.Unmarshal(recorder.Body.Bytes(), &order)
			results <- result{status: recorder.Code,
				replay: recorder.Header().Get("Idempotent-Replayed") == "true",
				order:  order, err: err}
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	created, replayed, failed := 0, 0, 0
	var orderID uuid.UUID
	for res := range results {
		switch {
		case res.status == http.StatusCreated && res.replay:
			replayed++
		case res.status == http.StatusCreated:
			created++
			orderID = res.order.ID
		default:
			failed++
			t.Errorf("unexpected status %d", res.status)
		}
		if res.status == http.StatusCreated {
			if res.err != nil {
				t.Fatalf("response body did not decode: %v", res.err)
			}
			if res.order.ID != orderID && orderID != uuid.Nil {
				t.Fatalf("replay id = %s, want %s", res.order.ID, orderID)
			}
			if orderID == uuid.Nil {
				orderID = res.order.ID
			}
		}
	}
	if failed != 0 || created != 1 || replayed != calls-1 {
		t.Fatalf("created = %d, replayed = %d, failed = %d; want 1/%d/0",
			created, replayed, failed, calls-1)
	}

	var count int
	if err := env.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM orders WHERE idempotency_key = $1`, key).Scan(&count); err != nil {
		t.Fatalf("count orders: %v", err)
	}
	if count != 1 {
		t.Fatalf("orders with key = %d, want exactly 1", count)
	}
}

func TestCreateOrderValidation(t *testing.T) {
	t.Parallel()
	env := newOrderTestEnv(t)

	for _, tc := range []struct {
		name    string
		key     string
		body    string
		want    int
		wantErr string
	}{
		{"missing key", "", env.body(), http.StatusBadRequest, "missing_idempotency_key"},
		{"overlong key", strings.Repeat("a", 129), env.body(), http.StatusBadRequest, "validation_failed"},
		{"bad restaurant", "v1", `{"restaurant_id":"nope","items":[{"name":"x","qty":1,"price":1.00}]}`,
			http.StatusBadRequest, "validation_failed"},
		{"no items", "v2", `{"restaurant_id":"` + env.restaurant.ID.String() + `","items":[]}`,
			http.StatusBadRequest, "validation_failed"},
		{"bad price", "v3", `{"restaurant_id":"` + env.restaurant.ID.String() + `","items":[{"name":"x","qty":1,"price":1.234}]}`,
			http.StatusBadRequest, "validation_failed"},
		{"negative price", "v4", `{"restaurant_id":"` + env.restaurant.ID.String() + `","items":[{"name":"x","qty":1,"price":-5.00}]}`,
			http.StatusBadRequest, "validation_failed"},
		{"bad qty", "v5", `{"restaurant_id":"` + env.restaurant.ID.String() + `","items":[{"name":"x","qty":0,"price":5.00}]}`,
			http.StatusBadRequest, "validation_failed"},
		{"bad drop", "v6", `{"restaurant_id":"` + env.restaurant.ID.String() + `","items":[{"name":"x","qty":1,"price":5.00}],"drop":{"lat":91,"lng":0}}`,
			http.StatusBadRequest, "validation_failed"},
		{"drop missing latitude", "d1", `{"restaurant_id":"` + env.restaurant.ID.String() + `","items":[{"name":"x","qty":1,"price":5.00}],"drop":{"lng":77.4}}`,
			http.StatusBadRequest, "validation_failed"},
		{"drop missing longitude", "d2", `{"restaurant_id":"` + env.restaurant.ID.String() + `","items":[{"name":"x","qty":1,"price":5.00}],"drop":{"lat":28.7}}`,
			http.StatusBadRequest, "validation_failed"},
		{"drop missing both", "d3", `{"restaurant_id":"` + env.restaurant.ID.String() + `","items":[{"name":"x","qty":1,"price":5.00}],"drop":{}}`,
			http.StatusBadRequest, "validation_failed"},
		{"drop null coordinates", "d4", `{"restaurant_id":"` + env.restaurant.ID.String() + `","items":[{"name":"x","qty":1,"price":5.00}],"drop":{"lat":null,"lng":null}}`,
			http.StatusBadRequest, "validation_failed"},
		{"drop latitude out of range", "d5", `{"restaurant_id":"` + env.restaurant.ID.String() + `","items":[{"name":"x","qty":1,"price":5.00}],"drop":{"lat":-90.5,"lng":0}}`,
			http.StatusBadRequest, "validation_failed"},
		{"drop longitude out of range", "d6", `{"restaurant_id":"` + env.restaurant.ID.String() + `","items":[{"name":"x","qty":1,"price":5.00}],"drop":{"lat":0,"lng":180.5}}`,
			http.StatusBadRequest, "validation_failed"},
		{"unknown restaurant", "v7", `{"restaurant_id":"` + uuid.NewString() + `","items":[{"name":"x","qty":1,"price":5.00}]}`,
			http.StatusBadRequest, "validation_failed"},
	} {
		recorder := env.doOrder(t, http.MethodPost, "/api/orders", env.customer.Token, tc.key, tc.body)
		if recorder.Code != tc.want {
			t.Fatalf("%s: status = %d, want %d (%s)", tc.name, recorder.Code, tc.want, recorder.Body.String())
		}
		if body := decodeErrorEnvelope(t, recorder); body.Code != tc.wantErr {
			t.Fatalf("%s: code = %q, want %q", tc.name, body.Code, tc.wantErr)
		}
	}
}

// An explicit drop is stored as sent; explicit zeros stay valid, because a
// supplied coordinate is never confused with an absent one.
func TestCreateOrderWithExplicitDrop(t *testing.T) {
	t.Parallel()
	env := newOrderTestEnv(t)
	body := fmt.Sprintf(`{"restaurant_id":"%s",
	  "items":[{"name":"Biryani","qty":1,"price":250.00}],
	  "drop":{"lat":28.70,"lng":77.40}}`, env.restaurant.ID)
	order := env.createOrder(t, env.customer.Token, "drop-ok-"+uuid.NewString(), body)
	if order.DeliveryLat != 28.70 || order.DeliveryLng != 77.40 {
		t.Fatalf("delivery = (%v, %v), want (28.70, 77.40)", order.DeliveryLat, order.DeliveryLng)
	}

	zero := fmt.Sprintf(`{"restaurant_id":"%s",
	  "items":[{"name":"Biryani","qty":1,"price":250.00}],
	  "drop":{"lat":0,"lng":0}}`, env.restaurant.ID)
	order = env.createOrder(t, env.customer.Token, "drop-zero-"+uuid.NewString(), zero)
	if order.DeliveryLat != 0 || order.DeliveryLng != 0 {
		t.Fatalf("delivery = (%v, %v), want the explicit (0, 0)", order.DeliveryLat, order.DeliveryLng)
	}
}

// Money boundaries end to end: the largest valid price, quantity, item count
// and order total are accepted, and the first value past each boundary is a
// 400 validation_failed — never a panic or a 500.
func TestCreateOrderMoneyBoundaries(t *testing.T) {
	t.Parallel()
	env := newOrderTestEnv(t)
	rest := env.restaurant.ID.String()
	itemsBody := func(n, qty int, price string) string {
		line := fmt.Sprintf(`{"name":"x","qty":%d,"price":%s}`, qty, price)
		return fmt.Sprintf(`{"restaurant_id":"%s","items":[%s]}`,
			rest, strings.TrimSuffix(strings.Repeat(line+",", n), ","))
	}
	reject := func(name, key, body string) {
		t.Helper()
		recorder := env.doOrder(t, http.MethodPost, "/api/orders", env.customer.Token, key, body)
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400 (%s)", name, recorder.Code, recorder.Body.String())
		}
		if envelope := decodeErrorEnvelope(t, recorder); envelope.Code != "validation_failed" {
			t.Fatalf("%s: code = %q, want validation_failed", name, envelope.Code)
		}
	}

	// the maximum item price is accepted and stored exactly
	order := env.createOrder(t, env.customer.Token, "money-max-price-"+uuid.NewString(),
		itemsBody(1, 1, "9999999.99"))
	if string(order.Total) != "9999999.99" {
		t.Fatalf("total = %q, want 9999999.99", order.Total)
	}
	reject("price over the maximum", "money-over-price-"+uuid.NewString(), itemsBody(1, 1, "10000000.00"))

	// quantity: 100 is the maximum, 101 is rejected
	order = env.createOrder(t, env.customer.Token, "money-max-qty-"+uuid.NewString(), itemsBody(1, 100, "1.00"))
	if string(order.Total) != "100.00" {
		t.Fatalf("total = %q, want 100.00", order.Total)
	}
	reject("qty over the maximum", "money-over-qty-"+uuid.NewString(), itemsBody(1, 101, "1.00"))

	// item count: 100 is the maximum, 101 is rejected
	order = env.createOrder(t, env.customer.Token, "money-max-items-"+uuid.NewString(), itemsBody(100, 1, "1.00"))
	if string(order.Total) != "100.00" {
		t.Fatalf("total = %q, want 100.00", order.Total)
	}
	reject("item count over the maximum", "money-over-items-"+uuid.NewString(), itemsBody(101, 1, "1.00"))

	// order total: 10 x (qty 100 x 9999999.99) + one 9.99 line lands on the
	// exact NUMERIC(12,2) cap; a 10.00 line crosses it and is a client error
	tenLines := strings.TrimSuffix(strings.Repeat(`{"name":"x","qty":100,"price":9999999.99},`, 10), ",")
	capBody := func(lastLine string) string {
		return fmt.Sprintf(`{"restaurant_id":"%s","items":[%s,%s]}`, rest, tenLines, lastLine)
	}
	order = env.createOrder(t, env.customer.Token, "money-max-total-"+uuid.NewString(),
		capBody(`{"name":"cap","qty":1,"price":9.99}`))
	if string(order.Total) != "9999999999.99" {
		t.Fatalf("total = %q, want 9999999999.99", order.Total)
	}
	reject("total over NUMERIC(12,2)", "money-over-total-"+uuid.NewString(),
		capBody(`{"name":"cap","qty":1,"price":10.00}`))

	// JSON null decodes to an empty price literal and is rejected
	reject("null price", "money-null-price-"+uuid.NewString(),
		`{"restaurant_id":"`+rest+`","items":[{"name":"x","qty":1,"price":null}]}`)

	// a zero-price item is valid; the total is exactly zero
	order = env.createOrder(t, env.customer.Token, "money-zero-price-"+uuid.NewString(), itemsBody(1, 1, "0.00"))
	if string(order.Total) != "0.00" {
		t.Fatalf("total = %q, want 0.00", order.Total)
	}
}

func TestCreateOrderOnlyForCustomerRole(t *testing.T) {
	t.Parallel()
	env := newOrderTestEnv(t)
	recorder := env.doOrder(t, http.MethodPost, "/api/orders", env.restaurant.Token, "k", env.body())
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", recorder.Code)
	}
}

// The same key is scoped per customer, not globally.
func TestIdempotencyKeyScopedToCustomer(t *testing.T) {
	t.Parallel()
	env := newOrderTestEnv(t)
	key := "shared-" + uuid.NewString()
	first := env.createOrder(t, env.customer.Token, key, env.body())
	second := env.createOrder(t, env.outsider.Token, key, env.body())
	if first.ID == second.ID {
		t.Fatal("two customers sharing a key got the same order")
	}
}

func TestGetOrderAuthorization(t *testing.T) {
	t.Parallel()
	env := newOrderTestEnv(t)
	order := env.createOrder(t, env.customer.Token, "get-"+uuid.NewString(), env.body())
	path := "/api/orders/" + order.ID.String()

	for _, tc := range []struct {
		name  string
		token string
		want  int
	}{
		{"owner customer", env.customer.Token, http.StatusOK},
		{"owning restaurant", env.restaurant.Token, http.StatusOK},
		{"admin", env.adminToken(t), http.StatusOK},
		{"another customer", env.outsider.Token, http.StatusForbidden},
		{"unassigned rider", env.rider.Token, http.StatusForbidden},
	} {
		recorder := env.doOrder(t, http.MethodGet, path, tc.token, "", "")
		if recorder.Code != tc.want {
			t.Fatalf("%s: status = %d, want %d", tc.name, recorder.Code, tc.want)
		}
	}

	// once READY with the rider assigned, the rider may view it
	env.exec(t, `UPDATE orders SET payment_status = 'SUCCEEDED' WHERE id = $1`, order.ID)
	env.mustStatus(t, env.restaurant.Token, order.ID, "ACCEPTED", http.StatusOK)
	env.mustStatus(t, env.restaurant.Token, order.ID, "READY", http.StatusOK)
	env.exec(t, `UPDATE orders SET assigned_rider_id = $1 WHERE id = $2`, env.rider.ID, order.ID)
	recorder := env.doOrder(t, http.MethodGet, path, env.rider.Token, "", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("assigned rider: status = %d, want 200 (%s)", recorder.Code, recorder.Body.String())
	}

	recorder = env.doOrder(t, http.MethodGet, "/api/orders/"+uuid.NewString(), env.customer.Token, "", "")
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("unknown order: status = %d, want 404", recorder.Code)
	}
	recorder = env.doOrder(t, http.MethodGet, "/api/orders/not-a-uuid", env.customer.Token, "", "")
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("non-uuid path: status = %d, want 400", recorder.Code)
	}
}

// adminToken issues a token for an admin that really exists in users,
// because order_events.actor_id has a foreign key there.
func (e *orderTestEnv) adminToken(t *testing.T) string {
	t.Helper()
	id := uuid.New()
	email := "admin-" + uuid.NewString() + "@tomato.test"
	_, err := e.pool.Exec(context.Background(),
		`INSERT INTO users (id, email, password_hash, role) VALUES ($1, $2, 'x', 'admin')`,
		id, email)
	if err != nil {
		t.Fatalf("insert admin: %v", err)
	}
	token, err := auth.IssueToken([]byte(unitTestSecret), id.String(), auth.RoleAdmin, time.Minute)
	if err != nil {
		t.Fatalf("IssueToken() error = %v", err)
	}
	return token
}

func paidPlacedOrder(t *testing.T, env *orderTestEnv) orders.Order {
	t.Helper()
	order := env.createOrder(t, env.customer.Token, "paid-"+uuid.NewString(), env.body())
	env.exec(t, `UPDATE orders SET payment_status = 'SUCCEEDED' WHERE id = $1`, order.ID)
	return order
}

func readyOrderWithRider(t *testing.T, env *orderTestEnv) orders.Order {
	t.Helper()
	order := paidPlacedOrder(t, env)
	env.mustStatus(t, env.restaurant.Token, order.ID, "ACCEPTED", http.StatusOK)
	env.mustStatus(t, env.restaurant.Token, order.ID, "READY", http.StatusOK)
	// dispatch (Step 4) will assign and count the slot; tests set it directly
	env.exec(t, `UPDATE orders SET assigned_rider_id = $1 WHERE id = $2`, env.rider.ID, order.ID)
	env.exec(t, `UPDATE riders SET active_orders = 1 WHERE id = $1`, env.rider.ID)
	return order
}

func TestLegalHappyPathTransitions(t *testing.T) {
	t.Parallel()
	env := newOrderTestEnv(t)
	order := readyOrderWithRider(t, env)

	var readyAt *time.Time
	if err := env.pool.QueryRow(context.Background(),
		`SELECT ready_at FROM orders WHERE id = $1`, order.ID).Scan(&readyAt); err != nil {
		t.Fatalf("load ready_at: %v", err)
	}
	if readyAt == nil {
		t.Fatal("ready_at was not set on READY")
	}

	env.mustStatus(t, env.rider.Token, order.ID, "PICKED_UP", http.StatusOK)
	env.mustStatus(t, env.rider.Token, order.ID, "DELIVERED", http.StatusOK)

	var status string
	if err := env.pool.QueryRow(context.Background(),
		`SELECT status FROM orders WHERE id = $1`, order.ID).Scan(&status); err != nil {
		t.Fatalf("load status: %v", err)
	}
	if status != "DELIVERED" {
		t.Fatalf("status = %q, want DELIVERED", status)
	}

	// the rider's slot was released in the same transaction
	var active int
	if err := env.pool.QueryRow(context.Background(),
		`SELECT active_orders FROM riders WHERE id = $1`, env.rider.ID).Scan(&active); err != nil {
		t.Fatalf("load active_orders: %v", err)
	}
	if active != 0 {
		t.Fatalf("active_orders = %d, want 0 after delivery", active)
	}

	// every hop wrote a status_changed event
	var events int
	if err := env.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM order_events WHERE order_id = $1 AND event_type = 'status_changed'`,
		order.ID).Scan(&events); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if events != 4 { // ACCEPTED, READY, PICKED_UP, DELIVERED
		t.Fatalf("status_changed events = %d, want 4", events)
	}
}

// Step 2 "done when": every illegal transition returns 409.
func TestIllegalTransitionsGive409(t *testing.T) {
	t.Parallel()
	env := newOrderTestEnv(t)

	// a delivered order cannot move anywhere (admin included)
	delivered := readyOrderWithRider(t, env)
	env.mustStatus(t, env.rider.Token, delivered.ID, "PICKED_UP", http.StatusOK)
	env.mustStatus(t, env.rider.Token, delivered.ID, "DELIVERED", http.StatusOK)
	for _, to := range []string{"PLACED", "ACCEPTED", "READY", "PICKED_UP", "DELIVERED", "CANCELLED"} {
		env.mustStatus(t, env.adminToken(t), delivered.ID, to, http.StatusConflict)
	}

	// a placed (unpaid) order skips states: 409 invalid_transition even for admin
	placed := env.createOrder(t, env.customer.Token, "illegal-"+uuid.NewString(), env.body())
	for _, to := range []string{"READY", "PICKED_UP", "DELIVERED"} {
		env.mustStatus(t, env.adminToken(t), placed.ID, to, http.StatusConflict)
	}

	// cancelling twice, and transitions out of CANCELLED
	env.mustStatus(t, env.customer.Token, placed.ID, "CANCELLED", http.StatusOK)
	for _, to := range []string{"PLACED", "ACCEPTED", "READY", "PICKED_UP", "DELIVERED", "CANCELLED"} {
		env.mustStatus(t, env.adminToken(t), placed.ID, to, http.StatusConflict)
	}

	// ACCEPTED cannot jump to PICKED_UP or DELIVERED
	accepted := paidPlacedOrder(t, env)
	env.mustStatus(t, env.restaurant.Token, accepted.ID, "ACCEPTED", http.StatusOK)
	for _, to := range []string{"PICKED_UP", "DELIVERED", "PLACED"} {
		env.mustStatus(t, env.adminToken(t), accepted.ID, to, http.StatusConflict)
	}

	// READY cannot go back to ACCEPTED
	ready := readyOrderWithRider(t, env)
	env.mustStatus(t, env.adminToken(t), ready.ID, "ACCEPTED", http.StatusConflict)

	// unknown status string in the body
	recorder := env.doOrder(t, http.MethodPost, "/api/orders/"+placed.ID.String()+"/status",
		env.adminToken(t), "", `{"status":"SHIPPED"}`)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("unknown status: %d, want 400", recorder.Code)
	}
}

func TestPaidGateOnAcceptance(t *testing.T) {
	t.Parallel()
	env := newOrderTestEnv(t)
	order := env.createOrder(t, env.customer.Token, "gate-"+uuid.NewString(), env.body())

	// unpaid: the restaurant gets payment_required, not invalid_transition
	env.mustStatus(t, env.restaurant.Token, order.ID, "ACCEPTED", http.StatusConflict)
	body := fmt.Sprintf(`{"status":"ACCEPTED"}`)
	recorder := env.doOrder(t, http.MethodPost, "/api/orders/"+order.ID.String()+"/status",
		env.restaurant.Token, "", body)
	if envelope := decodeErrorEnvelope(t, recorder); envelope.Code != "payment_required" {
		t.Fatalf("code = %q, want payment_required", envelope.Code)
	}

	env.exec(t, `UPDATE orders SET payment_status = 'SUCCEEDED' WHERE id = $1`, order.ID)
	env.mustStatus(t, env.restaurant.Token, order.ID, "ACCEPTED", http.StatusOK)
}

func TestCancelRoleMatrix(t *testing.T) {
	t.Parallel()
	env := newOrderTestEnv(t)

	// PLACED: customer, restaurant, admin
	order := env.createOrder(t, env.customer.Token, "c1-"+uuid.NewString(), env.body())
	env.mustStatus(t, env.restaurant.Token, order.ID, "CANCELLED", http.StatusOK)

	order = env.createOrder(t, env.customer.Token, "c2-"+uuid.NewString(), env.body())
	env.mustStatus(t, env.customer.Token, order.ID, "CANCELLED", http.StatusOK)

	order = env.createOrder(t, env.customer.Token, "c3-"+uuid.NewString(), env.body())
	env.mustStatus(t, env.adminToken(t), order.ID, "CANCELLED", http.StatusOK)

	// PLACED: a rider cannot cancel
	order = env.createOrder(t, env.customer.Token, "c4-"+uuid.NewString(), env.body())
	env.mustStatus(t, env.rider.Token, order.ID, "CANCELLED", http.StatusForbidden)

	// ACCEPTED: restaurant and admin, but not the customer
	accepted := paidPlacedOrder(t, env)
	env.mustStatus(t, env.restaurant.Token, accepted.ID, "ACCEPTED", http.StatusOK)
	env.mustStatus(t, env.customer.Token, accepted.ID, "CANCELLED", http.StatusForbidden)

	accepted = paidPlacedOrder(t, env)
	env.mustStatus(t, env.restaurant.Token, accepted.ID, "ACCEPTED", http.StatusOK)
	env.mustStatus(t, env.restaurant.Token, accepted.ID, "CANCELLED", http.StatusOK)

	accepted = paidPlacedOrder(t, env)
	env.mustStatus(t, env.restaurant.Token, accepted.ID, "ACCEPTED", http.StatusOK)
	env.mustStatus(t, env.adminToken(t), accepted.ID, "CANCELLED", http.StatusOK)

	// READY: only admin
	ready := readyOrderWithRider(t, env)
	env.mustStatus(t, env.customer.Token, ready.ID, "CANCELLED", http.StatusForbidden)
	env.mustStatus(t, env.restaurant.Token, ready.ID, "CANCELLED", http.StatusForbidden)

	ready = readyOrderWithRider(t, env)
	env.mustStatus(t, env.adminToken(t), ready.ID, "CANCELLED", http.StatusOK)

	// cancelling a READY order releases the rider's slot
	var active int
	if err := env.pool.QueryRow(context.Background(),
		`SELECT active_orders FROM riders WHERE id = $1`, env.rider.ID).Scan(&active); err != nil {
		t.Fatalf("load active_orders: %v", err)
	}
	if active != 0 {
		t.Fatalf("active_orders = %d, want 0 after cancellation", active)
	}

	// PICKED_UP: nobody can cancel, not even admin (DECISIONS 4)
	picked := readyOrderWithRider(t, env)
	env.mustStatus(t, env.rider.Token, picked.ID, "PICKED_UP", http.StatusOK)
	env.mustStatus(t, env.adminToken(t), picked.ID, "CANCELLED", http.StatusConflict)
}

func TestForeignRestaurantCannotTransition(t *testing.T) {
	t.Parallel()
	env := newOrderTestEnv(t)
	order := paidPlacedOrder(t, env)

	// another restaurant's token: legal edge, wrong order -> 403
	other := env.secondRestaurant(t)
	env.mustStatus(t, other.Token, order.ID, "ACCEPTED", http.StatusForbidden)

	var status string
	if err := env.pool.QueryRow(context.Background(),
		`SELECT status FROM orders WHERE id = $1`, order.ID).Scan(&status); err != nil {
		t.Fatalf("load status: %v", err)
	}
	if status != "PLACED" {
		t.Fatalf("status = %q, want PLACED (no change)", status)
	}
}

func TestUnassignedRiderCannotPickUp(t *testing.T) {
	t.Parallel()
	env := newOrderTestEnv(t)
	order := paidPlacedOrder(t, env)
	env.mustStatus(t, env.restaurant.Token, order.ID, "ACCEPTED", http.StatusOK)
	env.mustStatus(t, env.restaurant.Token, order.ID, "READY", http.StatusOK)

	// rider is legal on this edge but not assigned to this order -> 403
	env.mustStatus(t, env.rider.Token, order.ID, "PICKED_UP", http.StatusForbidden)
}

// A failure after the status UPDATE must roll the whole transition back.
// order_events.actor_id has a foreign key to users, so an admin token whose
// subject is not a user fails the event insert after the update succeeds.
func TestTransitionFailureRollsBack(t *testing.T) {
	t.Parallel()
	env := newOrderTestEnv(t)
	order := paidPlacedOrder(t, env)

	ghost := uuid.New()
	token, err := auth.IssueToken([]byte(unitTestSecret), ghost.String(), auth.RoleAdmin, time.Minute)
	if err != nil {
		t.Fatalf("IssueToken() error = %v", err)
	}
	recorder := env.doOrder(t, http.MethodPost, "/api/orders/"+order.ID.String()+"/status",
		token, "", `{"status":"ACCEPTED"}`)
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (%s)", recorder.Code, recorder.Body.String())
	}

	var (
		status string
		events int
	)
	if err := env.pool.QueryRow(context.Background(),
		`SELECT status FROM orders WHERE id = $1`, order.ID).Scan(&status); err != nil {
		t.Fatalf("load status: %v", err)
	}
	if err := env.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM order_events WHERE order_id = $1 AND event_type = 'status_changed'`,
		order.ID).Scan(&events); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if status != "PLACED" || events != 0 {
		t.Fatalf("after the failed transition: status = %q, events = %d; want PLACED and 0",
			status, events)
	}
}
