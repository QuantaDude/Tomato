package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/go-chi/chi/v5"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/geo"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/platform/postgres"
	redisplatform "github.com/quantadude/tomato/internal/platform/redis"
)

// The Step 5 "done when" against real Postgres and Redis: a client sees
// snapshot, assignment, location and delivered events in order, the
// stream closes at the end, and the ETA moves as the rider moves.

// streamBudget covers hub fan-out, one redis round trip and the test
// machine's scheduling, the way the worker tests' budgets do.
const streamBudget = 4 * time.Second

// streamEnv wires one server to the real database and a Redis logical
// database of its own (default 10), with a fast heartbeat so the
// periodic re-read and the heartbeat are observable in tests.
type streamEnv struct {
	server     *Server
	ts         *httptest.Server
	pool       *pgxpool.Pool
	redis      *goredis.Client
	logs       *bytes.Buffer
	rider      auth.Actor
	restaurant auth.Actor
	customer   auth.Actor
	stranger   auth.Actor
}

func newStreamEnv(t *testing.T) *streamEnv {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database test")
	}
	addr := firstSetEnv("TEST_HTTPAPI_TRACKING_REDIS_ADDR", "TEST_REDIS_ADDR", "REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set; skipping Redis test")
	}
	db := 10
	if raw := os.Getenv("TEST_HTTPAPI_TRACKING_REDIS_DB"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			t.Fatalf("TEST_HTTPAPI_TRACKING_REDIS_DB = %q: must be a non-negative integer", raw)
		}
		db = parsed
	}
	ctx := context.Background()
	client, err := redisplatform.Open(ctx, addr, "", db)
	if err != nil {
		t.Fatalf("open tracking-test Redis db %d: %v", db, err)
	}
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("flush tracking-test Redis db %d: %v", db, err)
	}
	t.Cleanup(func() { _ = client.Close() })

	pool, err := postgres.Open(ctx, databaseURL)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(pool.Close)

	// the server log is captured, so the token-never-logged test can
	// assert against everything the process printed
	logs := &bytes.Buffer{}
	server := NewServer(Dependencies{
		DB:        pool,
		Redis:     client,
		JWTSecret: []byte(unitTestSecret),
		Defaults:  auth.Defaults{Lat: 28.61, Lng: 77.20, RiderCapacity: 2},
		Logger:    slog.New(slog.NewTextHandler(logs, nil)),
	})
	server.heartbeatInterval = 25 * time.Millisecond
	ts := httptest.NewUnstartedServer(server.Handler())
	// the SSE streams must wake when this server shuts down, the same
	// wiring cmd/api installs on its own http.Server
	server.RegisterOnShutdown(ts.Config)
	ts.Start()
	t.Cleanup(ts.Close)

	provisioner := auth.NewService(pool, []byte(unitTestSecret), auth.Defaults{
		Lat: 28.61, Lng: 77.20, RiderCapacity: 2,
	})
	actors, err := provisioner.CreateActors(ctx, auth.ActorsInput{
		Riders: 1, Restaurants: 1, Customers: 2,
		Lat: 28.61, Lng: 77.20, RiderCapacity: 2,
	})
	if err != nil {
		t.Fatalf("provision actors: %v", err)
	}
	return &streamEnv{
		server:     server,
		ts:         ts,
		pool:       pool,
		redis:      client,
		logs:       logs,
		rider:      actors.Riders[0],
		restaurant: actors.Restaurants[0],
		customer:   actors.Customers[0],
		stranger:   actors.Customers[1],
	}
}

// readyOrder creates one paid order and walks it to READY through the
// service; paid in SQL because the payment webhook is Step 6.
func (e *streamEnv) readyOrder(t *testing.T) orders.Order {
	t.Helper()
	ctx := context.Background()
	service := orders.NewService(e.pool)
	order, created, err := service.Create(ctx, "track-"+uuid.NewString(), orders.CreateInput{
		CustomerID:   e.customer.ID,
		RestaurantID: e.restaurant.ID,
		Items:        []orders.Item{{Name: "Biryani", Qty: 1, Price: json.Number("250.00")}},
		Drop:         &orders.Drop{Lat: 28.615, Lng: 77.205},
	})
	if err != nil || !created {
		t.Fatalf("create order: created=%v err=%v", created, err)
	}
	if _, err := e.pool.Exec(ctx,
		`UPDATE orders SET payment_status = 'SUCCEEDED' WHERE id = $1`, order.ID); err != nil {
		t.Fatalf("pay order: %v", err)
	}
	for _, to := range []orders.Status{orders.StatusAccepted, orders.StatusReady} {
		order, err = service.Transition(ctx, orders.TransitionInput{
			OrderID: order.ID, ActorID: e.restaurant.ID,
			Role: auth.RoleRestaurant, To: to,
		})
		if err != nil {
			t.Fatalf("move order to %s: %v", to, err)
		}
	}
	return order
}

// offerRider reserves the rider's slot and inserts a pending offer the
// way dispatch does, so the accept route assigns through the real path.
func (e *streamEnv) offerRider(t *testing.T, orderID uuid.UUID) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	tag, err := e.pool.Exec(ctx,
		`UPDATE riders SET reserved_orders = reserved_orders + 1
                  WHERE id = $1 AND active_orders + reserved_orders < capacity`,
		e.rider.ID)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("reserve the rider slot: rows=%d err=%v", tag.RowsAffected(), err)
	}
	var offerID uuid.UUID
	if err := e.pool.QueryRow(ctx, `
                INSERT INTO offers (order_id, rider_id, status, expires_at)
                VALUES ($1, $2, 'PENDING', now() + interval '30 seconds')
                RETURNING id`, orderID, e.rider.ID).Scan(&offerID); err != nil {
		t.Fatalf("insert offer: %v", err)
	}
	return offerID
}

// acceptOffer posts the real accept route and asserts it assigned.
func (e *streamEnv) acceptOffer(t *testing.T, orderID, offerID uuid.UUID) {
	t.Helper()
	response := e.call(t, http.MethodPost,
		"/api/riders/"+e.rider.ID.String()+"/offers/"+offerID.String()+"/accept",
		e.rider.Token, "")
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("accept offer: status %d (%s)", response.StatusCode, string(body))
	}
}

// call drives one plain request through the real HTTP server.
func (e *streamEnv) call(t *testing.T, method, path, token, body string) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	request, err := http.NewRequestWithContext(context.Background(), method,
		e.ts.URL+path, reader)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return response
}

// openStream connects to the SSE route with the header token and parses
// events and heartbeats; the cleanup cancels the connection.
func (e *streamEnv) openStream(t *testing.T, path, token string) *sseReader {
	t.Helper()
	request, err := http.NewRequestWithContext(context.Background(),
		http.MethodGet, e.ts.URL+path, nil)
	if err != nil {
		t.Fatalf("build stream request: %v", err)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	ctx, cancel := context.WithCancel(request.Context())
	request = request.WithContext(ctx)
	// no client timeout: the body is read live until the stream ends
	client := &http.Client{}
	response, err := client.Do(request)
	if err != nil {
		cancel()
		t.Fatalf("open stream %s: %v", path, err)
	}
	t.Cleanup(func() {
		cancel()
		_ = response.Body.Close()
	})
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		cancel()
		t.Fatalf("open stream %s: status %d (%s)",
			path, response.StatusCode, string(body))
	}
	if got := response.Header.Get("Content-Type"); got != "text/event-stream; charset=utf-8" {
		t.Fatalf("stream content type = %q, want text/event-stream", got)
	}
	return newSSEReader(t, response.Body)
}

// sseItem is one parsed piece of the stream: an event or a heartbeat.
type sseItem struct {
	event     bool
	name      string
	data      json.RawMessage
	heartbeat bool
}

// sseReader parses an SSE body on one goroutine and hands items to the
// test with a deadline instead of a sleep.
type sseReader struct {
	items  chan sseItem
	closed chan struct{}
}

func newSSEReader(t *testing.T, body io.Reader) *sseReader {
	t.Helper()
	reader := &sseReader{
		items:  make(chan sseItem, 1024),
		closed: make(chan struct{}),
	}
	go func() {
		defer close(reader.closed)
		defer close(reader.items)
		scanner := bufio.NewScanner(body)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		var name string
		var data []byte
		flush := func() {
			if name == "" && data == nil {
				return
			}
			reader.items <- sseItem{event: true, name: name,
				data: json.RawMessage(bytes.TrimSpace(data))}
			name, data = "", nil
		}
		for scanner.Scan() {
			line := scanner.Text()
			switch {
			case strings.HasPrefix(line, "event:"):
				name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:"):
				data = append(data, strings.TrimPrefix(line, "data:")...)
			case strings.HasPrefix(line, ":"):
				reader.items <- sseItem{heartbeat: true}
			case line == "":
				flush()
			}
		}
	}()
	return reader
}

// next waits for the next item until the deadline.
func (r *sseReader) next(t *testing.T, what string, deadline time.Duration) sseItem {
	t.Helper()
	select {
	case item, ok := <-r.items:
		if !ok {
			t.Fatalf("the stream closed while waiting for %s", what)
		}
		return item
	case <-time.After(deadline):
		t.Fatalf("no %s arrived within %s", what, deadline)
		return sseItem{}
	}
}

// nextEvent skips heartbeats until a named event arrives.
func (r *sseReader) nextEvent(t *testing.T, name, what string) json.RawMessage {
	t.Helper()
	for {
		item := r.next(t, what, streamBudget)
		if item.heartbeat {
			continue
		}
		if item.name != name {
			t.Fatalf("expected %s (%s), got event %s: %s",
				name, what, item.name, string(item.data))
		}
		return item.data
	}
}

// waitClosed asserts the stream ends within the deadline.
func (r *sseReader) waitClosed(t *testing.T, deadline time.Duration) {
	t.Helper()
	select {
	case <-r.closed:
		return
	case <-time.After(deadline):
		t.Fatalf("the stream did not close within %s", deadline)
	}
}

// pingRiderAt posts one ping through the real location route, offset
// metres east of the restaurant.
func (e *streamEnv) pingRiderAt(t *testing.T, offsetM float64) {
	t.Helper()
	response := e.call(t, http.MethodPost,
		"/api/riders/"+e.rider.ID.String()+"/location", e.rider.Token,
		fmt.Sprintf(`{"lat":%v,"lng":%v}`, 28.61, 77.20+offsetM/100000))
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("ping rider: status %d (%s)", response.StatusCode, string(body))
	}
}

// moveOrderTo posts a transition through the real status route.
func (e *streamEnv) moveOrderTo(t *testing.T, orderID uuid.UUID, to string) {
	t.Helper()
	response := e.call(t, http.MethodPost,
		"/api/orders/"+orderID.String()+"/status", e.rider.Token,
		`{"status":"`+to+`"}`)
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("move order to %s: status %d (%s)", to, response.StatusCode, string(body))
	}
}

// TestTrackStreamShowsTheWholeDelivery is the Step 5 done-when: the
// client sees snapshot, assignment, location and delivered events in
// order, the ETA shrinks as the rider approaches, and the stream closes.
func TestTrackStreamShowsTheWholeDelivery(t *testing.T) {
	env := newStreamEnv(t)
	order := env.readyOrder(t)

	// the stream opens before anything happens, exactly like a customer
	// waiting on the order page
	stream := env.openStream(t,
		"/api/orders/"+order.ID.String()+"/track", env.customer.Token)

	snapshotRaw := stream.nextEvent(t, "snapshot", "the snapshot")
	var snapshot struct {
		Order struct {
			ID     string      `json:"id"`
			Status string      `json:"status"`
			Total  json.Number `json:"total"`
		} `json:"order"`
		Rider *struct {
			RiderID string `json:"rider_id"`
		} `json:"rider"`
		ETA        *time.Time `json:"eta"`
		ETASeconds *int64     `json:"eta_seconds"`
		ETAMinutes *int64     `json:"eta_minutes"`
	}
	if err := json.Unmarshal(snapshotRaw, &snapshot); err != nil {
		t.Fatalf("decode snapshot: %v (%s)", err, string(snapshotRaw))
	}
	if snapshot.Order.ID != order.ID.String() || snapshot.Order.Status != "READY" {
		t.Fatalf("snapshot order = %+v, want the READY order", snapshot.Order)
	}
	if snapshot.Order.Total.String() != "250.00" {
		t.Fatalf("snapshot total = %s, want 250.00", snapshot.Order.Total.String())
	}
	if snapshot.Rider != nil {
		t.Fatalf("snapshot rider = %+v, want none before assignment", snapshot.Rider)
	}
	if snapshot.ETA == nil || snapshot.ETASeconds == nil || snapshot.ETAMinutes == nil {
		t.Fatalf("the snapshot carries no ETA triple for a riderless READY order: %s",
			snapshotRaw)
	}
	assertETAPair(t, "snapshot", *snapshot.ETASeconds, *snapshot.ETAMinutes)

	// the offer and its acceptance go through the real routes, so the
	// assigned event is the handler's own publish
	offerID := env.offerRider(t, order.ID)
	env.acceptOffer(t, order.ID, offerID)

	assignedRaw := stream.nextEvent(t, "assigned", "the assignment")
	var assigned struct {
		OrderID    string     `json:"order_id"`
		Status     string     `json:"status"`
		RiderID    string     `json:"rider_id"`
		ETA        *time.Time `json:"eta"`
		ETASeconds *int64     `json:"eta_seconds"`
		ETAMinutes *int64     `json:"eta_minutes"`
	}
	if err := json.Unmarshal(assignedRaw, &assigned); err != nil {
		t.Fatalf("decode assigned event: %v", err)
	}
	if assigned.RiderID != env.rider.ID.String() {
		t.Fatalf("assigned rider = %s, want %s", assigned.RiderID, env.rider.ID)
	}
	// the envelope: the order and its current status travel on every event
	if assigned.OrderID != order.ID.String() || assigned.Status != "READY" {
		t.Fatalf("assigned envelope = %s/%s, want the READY order",
			assigned.OrderID, assigned.Status)
	}
	if assigned.ETA == nil || assigned.ETASeconds == nil || assigned.ETAMinutes == nil {
		t.Fatalf("the assigned event carries no ETA triple: %s", assignedRaw)
	}
	assertETAPair(t, "assigned", *assigned.ETASeconds, *assigned.ETAMinutes)

	// two pings through the real location route: the location events
	// arrive in order and the ETA shrinks as the rider closes in
	env.pingRiderAt(t, 1000)
	farRaw := stream.nextEvent(t, "location", "the first ping")
	var farLocation struct {
		OrderID string  `json:"order_id"`
		Status  string  `json:"status"`
		RiderID string  `json:"rider_id"`
		Lat     float64 `json:"lat"`
		Lng     float64 `json:"lng"`
		Ts      int64   `json:"ts"`
		Rider   struct {
			RiderID string  `json:"rider_id"`
			Lat     float64 `json:"lat"`
			Lng     float64 `json:"lng"`
			Ts      int64   `json:"ts"`
		} `json:"rider"`
		ETA        *time.Time `json:"eta"`
		ETASeconds *int64     `json:"eta_seconds"`
		ETAMinutes *int64     `json:"eta_minutes"`
	}
	if err := json.Unmarshal(farRaw, &farLocation); err != nil {
		t.Fatalf("decode location event: %v", err)
	}
	if farLocation.RiderID != env.rider.ID.String() {
		t.Fatalf("location rider = %s, want %s", farLocation.RiderID, env.rider.ID)
	}
	if farLocation.OrderID != order.ID.String() || farLocation.Status != "READY" {
		t.Fatalf("location envelope = %s/%s, want the READY order",
			farLocation.OrderID, farLocation.Status)
	}
	// the flat position fields stay, and the rider object mirrors them
	// the way the snapshot's does
	if farLocation.Rider.RiderID != env.rider.ID.String() ||
		farLocation.Rider.Lat != farLocation.Lat ||
		farLocation.Rider.Lng != farLocation.Lng ||
		farLocation.Rider.Ts != farLocation.Ts {
		t.Fatalf("the nested rider = %+v, want the flat position %v/%v/%d",
			farLocation.Rider, farLocation.Lat, farLocation.Lng, farLocation.Ts)
	}
	if farLocation.ETA == nil || farLocation.ETASeconds == nil || farLocation.ETAMinutes == nil {
		t.Fatalf("the location event carries no ETA triple: %s", farRaw)
	}
	assertETAPair(t, "the far location", *farLocation.ETASeconds, *farLocation.ETAMinutes)

	// a heartbeat must arrive while the connection sits idle
	deadline := time.Now().Add(2 * time.Second)
	for {
		item := stream.next(t, "a heartbeat", time.Until(deadline))
		if item.heartbeat {
			break
		}
	}

	env.pingRiderAt(t, 200)
	nearRaw := stream.nextEvent(t, "location", "the second ping")
	var nearLocation struct {
		ETA        *time.Time `json:"eta"`
		ETASeconds *int64     `json:"eta_seconds"`
		ETAMinutes *int64     `json:"eta_minutes"`
	}
	if err := json.Unmarshal(nearRaw, &nearLocation); err != nil {
		t.Fatalf("decode the near location event: %v", err)
	}
	if nearLocation.ETA == nil || nearLocation.ETASeconds == nil || nearLocation.ETAMinutes == nil {
		t.Fatalf("the near location event carries no ETA triple: %s", nearRaw)
	}
	if !nearLocation.ETA.Before(*farLocation.ETA) {
		t.Fatalf("the ETA did not shrink as the rider approached: %s then %s",
			farLocation.ETA.Format(time.RFC3339), nearLocation.ETA.Format(time.RFC3339))
	}
	if *nearLocation.ETASeconds >= *farLocation.ETASeconds {
		t.Fatalf("eta_seconds did not strictly decrease as the rider approached: %d then %d",
			*farLocation.ETASeconds, *nearLocation.ETASeconds)
	}
	assertETAPair(t, "the near location", *nearLocation.ETASeconds, *nearLocation.ETAMinutes)

	// the delivery: PICKED_UP then DELIVERED, then the stream closes
	env.moveOrderTo(t, order.ID, "PICKED_UP")
	pickedRaw := stream.nextEvent(t, "status", "the PICKED_UP status")
	var picked struct {
		OrderID    string     `json:"order_id"`
		Status     string     `json:"status"`
		ETA        *time.Time `json:"eta"`
		ETASeconds *int64     `json:"eta_seconds"`
		ETAMinutes *int64     `json:"eta_minutes"`
	}
	if err := json.Unmarshal(pickedRaw, &picked); err != nil {
		t.Fatalf("decode PICKED_UP: %v", err)
	}
	if picked.Status != "PICKED_UP" || picked.OrderID != order.ID.String() {
		t.Fatalf("status event = %s on %s, want PICKED_UP on the order",
			picked.Status, picked.OrderID)
	}
	if picked.ETASeconds == nil || picked.ETAMinutes == nil {
		t.Fatalf("the PICKED_UP status event carries no numeric ETA: %s", pickedRaw)
	}
	assertETAPair(t, "the PICKED_UP status", *picked.ETASeconds, *picked.ETAMinutes)

	env.moveOrderTo(t, order.ID, "DELIVERED")
	deliveredRaw := stream.nextEvent(t, "status", "the DELIVERED status")
	var delivered struct {
		OrderID    string     `json:"order_id"`
		Status     string     `json:"status"`
		ETA        *time.Time `json:"eta"`
		ETASeconds *int64     `json:"eta_seconds"`
		ETAMinutes *int64     `json:"eta_minutes"`
	}
	if err := json.Unmarshal(deliveredRaw, &delivered); err != nil {
		t.Fatalf("decode DELIVERED: %v", err)
	}
	if delivered.Status != "DELIVERED" || delivered.OrderID != order.ID.String() {
		t.Fatalf("status event = %s on %s, want DELIVERED on the order",
			delivered.Status, delivered.OrderID)
	}
	// the order is over: a terminal event promises nothing, and the
	// numeric pair is absent, not zero
	if delivered.ETA != nil || delivered.ETASeconds != nil || delivered.ETAMinutes != nil {
		t.Fatalf("the DELIVERED event still carries an ETA: %s", deliveredRaw)
	}
	stream.waitClosed(t, streamBudget)
}

// assertETAPair pins the numeric pair's contract (DECISIONS 48): both
// fields are present together, seconds never runs negative and minutes
// is seconds rounded up to whole minutes.
func assertETAPair(t *testing.T, what string, seconds, minutes int64) {
	t.Helper()
	if seconds < 0 {
		t.Fatalf("%s: eta_seconds = %d, want floor at 0", what, seconds)
	}
	if minutes*60 < seconds || minutes*60 >= seconds+60 {
		t.Fatalf("%s: eta_minutes = %d, want ceil of eta_seconds %d", what, minutes, seconds)
	}
}

// TestTrackStreamEndsPromptlyOnServerShutdown pins the shutdown half
// of the stream contract: a live, idle stream must not hold Shutdown
// hostage — the RegisterOnShutdown channel wakes the handler early.
func TestTrackStreamEndsPromptlyOnServerShutdown(t *testing.T) {
	env := newStreamEnv(t)
	order := env.readyOrder(t)
	stream := env.openStream(t,
		"/api/orders/"+order.ID.String()+"/track", env.customer.Token)
	stream.nextEvent(t, "snapshot", "the snapshot before shutdown")

	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		done <- env.ts.Config.Shutdown(ctx)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Shutdown with an open stream: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown blocked on the open stream for 2 s")
	}
	// the client sees the stream end without a terminal event
	stream.waitClosed(t, streamBudget)
}

// TestTrackStreamOnATerminalOrderIsSnapshotThenClose pins the reconnect
// case: an order that is already over answers one snapshot and closes.
func TestTrackStreamOnATerminalOrderIsSnapshotThenClose(t *testing.T) {
	env := newStreamEnv(t)
	ctx := context.Background()
	order, created, err := orders.NewService(env.pool).Create(ctx,
		"track-terminal-"+uuid.NewString(), orders.CreateInput{
			CustomerID:   env.customer.ID,
			RestaurantID: env.restaurant.ID,
			Items:        []orders.Item{{Name: "Biryani", Qty: 1, Price: json.Number("250.00")}},
			Drop:         &orders.Drop{Lat: 28.615, Lng: 77.205},
		})
	if err != nil || !created {
		t.Fatalf("create order: created=%v err=%v", created, err)
	}
	if _, err := orders.NewService(env.pool).Transition(ctx, orders.TransitionInput{
		OrderID: order.ID, ActorID: env.customer.ID,
		Role: auth.RoleCustomer, To: orders.StatusCancelled,
	}); err != nil {
		t.Fatalf("cancel order: %v", err)
	}

	stream := env.openStream(t, "/api/orders/"+order.ID.String()+"/track",
		env.customer.Token)
	raw := stream.nextEvent(t, "snapshot", "the snapshot")
	var snapshot struct {
		Order struct {
			Status string `json:"status"`
		} `json:"order"`
	}
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	if snapshot.Order.Status != "CANCELLED" {
		t.Fatalf("snapshot status = %s, want CANCELLED", snapshot.Order.Status)
	}
	// nothing follows: the stream is over
	stream.waitClosed(t, streamBudget)
}

// TestTrackGuards pins the stream's auth: the role guard, the ownership
// check and the malformed-id 400, all before any streaming starts.
func TestTrackGuards(t *testing.T) {
	env := newStreamEnv(t)
	order := env.readyOrder(t)
	trackPath := "/api/orders/" + order.ID.String() + "/track"

	for _, tc := range []struct {
		name  string
		token string
		path  string
		want  int
	}{
		{"no token", "", trackPath, http.StatusUnauthorized},
		{"restaurant role", env.restaurant.Token, trackPath, http.StatusForbidden},
		{"rider role", env.rider.Token, trackPath, http.StatusForbidden},
		{"foreign customer", env.stranger.Token, trackPath, http.StatusForbidden},
		{"malformed id", env.customer.Token,
			"/api/orders/not-a-uuid/track", http.StatusBadRequest},
		{"unknown order", env.customer.Token,
			"/api/orders/" + uuid.NewString() + "/track", http.StatusNotFound},
	} {
		recorder := doJSON(t, env.server, http.MethodGet, tc.path, tc.token, "")
		if recorder.Code != tc.want {
			t.Fatalf("%s: status = %d, want %d (%s)",
				tc.name, recorder.Code, tc.want, recorder.Body.String())
		}
	}
}

// TestTrackAdminMayFollowAnyOrder: section 4 lets the admin stream any
// order, and the snapshot arrives like the owner's.
func TestTrackAdminMayFollowAnyOrder(t *testing.T) {
	env := newStreamEnv(t)
	ctx := context.Background()

	adminID := uuid.New()
	if _, err := env.pool.Exec(ctx,
		`INSERT INTO users (id, email, password_hash, role)
                 VALUES ($1, $2, 'not-a-real-hash', 'admin')`,
		adminID, "track-admin-"+uuid.NewString()+"@tomato.test"); err != nil {
		t.Fatalf("insert admin: %v", err)
	}
	token, err := auth.IssueToken([]byte(unitTestSecret),
		adminID.String(), auth.RoleAdmin, time.Minute)
	if err != nil {
		t.Fatalf("issue admin token: %v", err)
	}

	order := env.readyOrder(t)
	stream := env.openStream(t, "/api/orders/"+order.ID.String()+"/track", token)
	raw := stream.nextEvent(t, "snapshot", "the admin's snapshot")
	var snapshot struct {
		Order struct {
			ID string `json:"id"`
		} `json:"order"`
	}
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	if snapshot.Order.ID != order.ID.String() {
		t.Fatalf("admin snapshot order = %s, want %s", snapshot.Order.ID, order.ID)
	}
}

// TestTrackQueryTokenAuthenticatesAndStaysOutOfLogs pins decision 37:
// EventSource clients authenticate with ?access_token=, and the token
// never appears in the server's captured log.
func TestTrackQueryTokenAuthenticatesAndStaysOutOfLogs(t *testing.T) {
	env := newStreamEnv(t)
	ctx := context.Background()
	order, created, err := orders.NewService(env.pool).Create(ctx,
		"track-query-"+uuid.NewString(), orders.CreateInput{
			CustomerID:   env.customer.ID,
			RestaurantID: env.restaurant.ID,
			Items:        []orders.Item{{Name: "Biryani", Qty: 1, Price: json.Number("250.00")}},
			Drop:         &orders.Drop{Lat: 28.615, Lng: 77.205},
		})
	if err != nil || !created {
		t.Fatalf("create order: created=%v err=%v", created, err)
	}
	if _, err := orders.NewService(env.pool).Transition(ctx, orders.TransitionInput{
		OrderID: order.ID, ActorID: env.customer.ID,
		Role: auth.RoleCustomer, To: orders.StatusCancelled,
	}); err != nil {
		t.Fatalf("cancel order: %v", err)
	}

	// no Authorization header at all: the query parameter is the only
	// credential, the EventSource situation
	stream := env.openStream(t,
		"/api/orders/"+order.ID.String()+"/track?access_token="+env.customer.Token, "")
	raw := stream.nextEvent(t, "snapshot", "the snapshot over the query token")
	var snapshot struct {
		Order struct {
			Status string `json:"status"`
		} `json:"order"`
	}
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	if snapshot.Order.Status != "CANCELLED" {
		t.Fatalf("snapshot status = %s, want CANCELLED", snapshot.Order.Status)
	}
	stream.waitClosed(t, streamBudget)

	// whatever the server printed while serving the request, the token
	// must not be in it (the capturing handler sees everything)
	if strings.Contains(env.logs.String(), env.customer.Token) {
		t.Fatalf("the access token leaked into the server log:\n%s", env.logs.String())
	}
}

// TestAccessTokenFromQueryIsLiftedAndStripped pins the anti-leak half of
// decision 37: the parameter becomes the Authorization header and
// disappears from the URL the handlers see; the header wins if both.
func TestAccessTokenFromQueryIsLiftedAndStripped(t *testing.T) {
	t.Parallel()
	var seenURL, seenHeader string
	probe := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenURL = r.URL.String()
		seenHeader = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	})
	router := chi.NewRouter()
	router.With(accessTokenFromQuery).Get("/stream", probe)

	request := httptest.NewRequest(http.MethodGet,
		"/stream?access_token=the-secret-token&x=1", nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("probe status = %d, want 200", recorder.Code)
	}
	if seenHeader != "Bearer the-secret-token" {
		t.Fatalf("Authorization = %q, want the lifted token", seenHeader)
	}
	if seenURL != "/stream?x=1" {
		t.Fatalf("the handler saw %q, want the token stripped", seenURL)
	}

	// the header wins when both are present
	request = httptest.NewRequest(http.MethodGet,
		"/stream?access_token=query-token", nil)
	request.Header.Set("Authorization", "Bearer header-token")
	recorder = httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	if seenHeader != "Bearer header-token" {
		t.Fatalf("Authorization = %q, want the explicit header to win", seenHeader)
	}
	if strings.Contains(seenURL, "access_token") {
		t.Fatalf("the token stayed in the URL: %q", seenURL)
	}
}

// TestStreamRefreshRendersTheAssignedRiderPosition pins the safety
// net's location half: the one ping predates the rider-channel
// subscription, so only the re-read can say where the rider is.
func TestStreamRefreshRendersTheAssignedRiderPosition(t *testing.T) {
	env := newStreamEnv(t)
	order := env.readyOrder(t)
	env.pingRiderAt(t, 400)

	stream := env.openStream(t,
		"/api/orders/"+order.ID.String()+"/track", env.customer.Token)
	stream.nextEvent(t, "snapshot", "the snapshot")

	offerID := env.offerRider(t, order.ID)
	env.acceptOffer(t, order.ID, offerID)
	stream.nextEvent(t, "assigned", "the assigned event")

	// no further ping: the position must arrive through the re-read.
	// One overall deadline, because the per-item wait resets on every
	// heartbeat and the 25 ms tick would stretch it forever.
	deadline := time.Now().Add(streamBudget)
	var raw json.RawMessage
	for raw == nil {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("no location event arrived within %s", streamBudget)
		}
		item := stream.next(t, "the assigned rider's position", remaining)
		if item.heartbeat {
			continue
		}
		if item.name != "location" {
			t.Fatalf("expected the location, got event %s: %s",
				item.name, string(item.data))
		}
		raw = item.data
	}
	var location struct {
		Rider struct {
			RiderID string  `json:"rider_id"`
			Lat     float64 `json:"lat"`
			Lng     float64 `json:"lng"`
		} `json:"rider"`
	}
	if err := json.Unmarshal(raw, &location); err != nil {
		t.Fatalf("decode location event: %v (%s)", err, string(raw))
	}
	if location.Rider.RiderID != env.rider.ID.String() {
		t.Fatalf("location rider = %s, want the assigned rider",
			location.Rider.RiderID)
	}
	// the ping stood 400 m east of the restaurant, past geohash jitter
	wantLng := 77.20 + 400.0/100000
	if math.Abs(location.Rider.Lng-wantLng) > 1e-4 || math.Abs(location.Rider.Lat-28.61) > 1e-4 {
		t.Fatalf("location = %v/%v, want the pinged 28.61/%v",
			location.Rider.Lat, location.Rider.Lng, wantLng)
	}
}

// readyOrderDroppingAt is readyOrder with a chosen drop, so two orders
// of one rider can sit at clearly different delivery points.
func (e *streamEnv) readyOrderDroppingAt(t *testing.T, key string, drop orders.Drop) orders.Order {
	t.Helper()
	ctx := context.Background()
	service := orders.NewService(e.pool)
	order, created, err := service.Create(ctx, key, orders.CreateInput{
		CustomerID:   e.customer.ID,
		RestaurantID: e.restaurant.ID,
		Items:        []orders.Item{{Name: "Biryani", Qty: 1, Price: json.Number("250.00")}},
		Drop:         &drop,
	})
	if err != nil || !created {
		t.Fatalf("create order: created=%v err=%v", created, err)
	}
	if _, err := e.pool.Exec(ctx,
		`UPDATE orders SET payment_status = 'SUCCEEDED' WHERE id = $1`, order.ID); err != nil {
		t.Fatalf("pay order: %v", err)
	}
	for _, to := range []orders.Status{orders.StatusAccepted, orders.StatusReady} {
		order, err = service.Transition(ctx, orders.TransitionInput{
			OrderID: order.ID, ActorID: e.restaurant.ID,
			Role: auth.RoleRestaurant, To: to,
		})
		if err != nil {
			t.Fatalf("move order to %s: %v", to, err)
		}
	}
	return order
}

// legsOf is the section 8 travel time for a list of points, the
// expectation the ETA math must match.
func legsOf(points ...orders.Drop) time.Duration {
	total := time.Duration(0)
	for i := 1; i < len(points); i++ {
		total += geo.TravelTime(geo.DistanceM(
			points[i-1].Lat, points[i-1].Lng, points[i].Lat, points[i].Lng))
	}
	return total
}

// TestPickedUpETAIncludesTheEarlierOrderOfTheSameRider pins section 8's
// "including any earlier batched stop" (DECISIONS 61): one rider
// carrying two orders prices the second one's ETA through the first.
func TestPickedUpETAIncludesTheEarlierOrderOfTheSameRider(t *testing.T) {
	env := newStreamEnv(t)
	// the rider starts at the restaurant; the first order drops 1 km
	// east, the second 3 km north: the detour is clearly longer than
	// the direct leg
	rest := orders.Drop{Lat: 28.61, Lng: 77.20}
	firstDrop := orders.Drop{Lat: 28.61, Lng: 77.20 + 1000.0/100000}
	secondDrop := orders.Drop{Lat: 28.61 + 3000.0/6371000.0*180/math.Pi, Lng: 77.20}

	first := env.readyOrderDroppingAt(t, "carry-first-"+uuid.NewString(), firstDrop)
	second := env.readyOrderDroppingAt(t, "carry-second-"+uuid.NewString(), secondDrop)

	// capacity 2: the same rider takes both orders, first then second
	firstOffer := env.offerRider(t, first.ID)
	env.acceptOffer(t, first.ID, firstOffer)
	secondOffer := env.offerRider(t, second.ID)
	env.acceptOffer(t, second.ID, secondOffer)

	env.pingRiderAt(t, 0)
	env.moveOrderTo(t, first.ID, "PICKED_UP")
	env.moveOrderTo(t, second.ID, "PICKED_UP")

	readSnapshotETA := func(orderID uuid.UUID) *int64 {
		t.Helper()
		stream := env.openStream(t,
			"/api/orders/"+orderID.String()+"/track", env.customer.Token)
		raw := stream.nextEvent(t, "snapshot", "the snapshot")
		var snapshot struct {
			Status     string `json:"status"`
			ETASeconds *int64 `json:"eta_seconds"`
		}
		if err := json.Unmarshal(raw, &snapshot); err != nil {
			t.Fatalf("decode snapshot: %v (%s)", err, string(raw))
		}
		if snapshot.Status != "PICKED_UP" {
			t.Fatalf("snapshot status = %s, want PICKED_UP", snapshot.Status)
		}
		if snapshot.ETASeconds == nil {
			t.Fatalf("the snapshot carries no eta_seconds: %s", string(raw))
		}
		return snapshot.ETASeconds
	}

	// the second customer's ETA chains the first drop: rest -> firstDrop
	// -> secondDrop; the first customer's is the direct leg
	secondETA := readSnapshotETA(second.ID)
	firstETA := readSnapshotETA(first.ID)
	wantDetour := int64(legsOf(rest, firstDrop, secondDrop).Seconds())
	wantDirect := int64(legsOf(rest, firstDrop).Seconds())
	if *secondETA < wantDetour-30 || *secondETA > wantDetour+30 {
		t.Fatalf("second eta_seconds = %d, want the detour legs ~%d", *secondETA, wantDetour)
	}
	if *firstETA < wantDirect-30 || *firstETA > wantDirect+30 {
		t.Fatalf("first eta_seconds = %d, want the direct leg ~%d", *firstETA, wantDirect)
	}
	if *secondETA <= *firstETA {
		t.Fatalf("the carried order's ETA %d does not exceed the first's %d",
			*secondETA, *firstETA)
	}

	// delivering the first order clears the detour: the second
	// customer's next location event prices the direct remaining leg
	env.moveOrderTo(t, first.ID, "DELIVERED")

	// the stream opens before the ping: pub/sub does not replay
	secondStream := env.openStream(t,
		"/api/orders/"+second.ID.String()+"/track", env.customer.Token)
	secondStream.nextEvent(t, "snapshot", "the reopened snapshot")
	env.pingRiderAt(t, 100)
	raw := secondStream.nextEvent(t, "location", "the ping after the delivery")
	var location struct {
		ETASeconds *int64 `json:"eta_seconds"`
	}
	if err := json.Unmarshal(raw, &location); err != nil {
		t.Fatalf("decode location event: %v (%s)", err, string(raw))
	}
	if location.ETASeconds == nil {
		t.Fatalf("the location event carries no eta_seconds: %s", string(raw))
	}
	near := orders.Drop{Lat: 28.61, Lng: 77.20 + 100.0/100000}
	wantDirectRemaining := int64(legsOf(near, secondDrop).Seconds())
	if *location.ETASeconds < wantDirectRemaining-30 || *location.ETASeconds > wantDirectRemaining+30 {
		t.Fatalf("eta_seconds after the delivery = %d, want the direct leg ~%d",
			*location.ETASeconds, wantDirectRemaining)
	}
	if *location.ETASeconds >= *secondETA {
		t.Fatalf("the detour did not clear: %d then %d", *secondETA, *location.ETASeconds)
	}
}

// TestOneOpenStreamKeepsTheCarriedETACurrent pins the open stream's stop
// freshness (DECISIONS 61): one stream stays open across the second pickup
// and the first delivery with no 15 s tick, so the events must price it.
func TestOneOpenStreamKeepsTheCarriedETACurrent(t *testing.T) {
	env := newStreamEnv(t)
	// no tick may run during the test: the re-read it triggers would
	// hide a stale view from the status and location events
	env.server.heartbeatInterval = time.Hour

	rest := orders.Drop{Lat: 28.61, Lng: 77.20}
	firstDrop := orders.Drop{Lat: 28.61, Lng: 77.20 + 1000.0/100000}
	secondDrop := orders.Drop{Lat: 28.61 + 3000.0/6371000.0*180/math.Pi, Lng: 77.20}

	first := env.readyOrderDroppingAt(t, "open-first-"+uuid.NewString(), firstDrop)
	second := env.readyOrderDroppingAt(t, "open-second-"+uuid.NewString(), secondDrop)

	firstOffer := env.offerRider(t, first.ID)
	env.acceptOffer(t, first.ID, firstOffer)
	secondOffer := env.offerRider(t, second.ID)
	env.acceptOffer(t, second.ID, secondOffer)

	env.pingRiderAt(t, 0)
	// one stream, opened while the second order is still READY and
	// never reopened: both assertions below run through it
	stream := env.openStream(t,
		"/api/orders/"+second.ID.String()+"/track", env.customer.Token)
	stream.nextEvent(t, "snapshot", "the snapshot")

	env.moveOrderTo(t, first.ID, "PICKED_UP")
	env.moveOrderTo(t, second.ID, "PICKED_UP")
	pickedUpRaw := stream.nextEvent(t, "status", "the second order's PICKED_UP")
	var pickedUp struct {
		Status     string `json:"status"`
		ETASeconds *int64 `json:"eta_seconds"`
	}
	if err := json.Unmarshal(pickedUpRaw, &pickedUp); err != nil {
		t.Fatalf("decode status event: %v (%s)", err, string(pickedUpRaw))
	}
	if pickedUp.Status != "PICKED_UP" || pickedUp.ETASeconds == nil {
		t.Fatalf("status event = %s, want PICKED_UP with an ETA: %s",
			pickedUp.Status, string(pickedUpRaw))
	}
	// the detour prices the second pickup through the first drop:
	// rest -> firstDrop -> secondDrop, not the direct 3 km leg
	wantDetour := int64(legsOf(rest, firstDrop, secondDrop).Seconds())
	if *pickedUp.ETASeconds < wantDetour-30 || *pickedUp.ETASeconds > wantDetour+30 {
		t.Fatalf("the PICKED_UP eta_seconds = %d, want the detour legs ~%d",
			*pickedUp.ETASeconds, wantDetour)
	}

	// the first order's delivery publishes on its own channel, which
	// this stream never hears; the next ping must still drop the stop
	env.moveOrderTo(t, first.ID, "DELIVERED")
	env.pingRiderAt(t, 100)
	locationRaw := stream.nextEvent(t, "location", "the ping after the delivery")
	var location struct {
		ETASeconds *int64 `json:"eta_seconds"`
	}
	if err := json.Unmarshal(locationRaw, &location); err != nil {
		t.Fatalf("decode location event: %v (%s)", err, string(locationRaw))
	}
	if location.ETASeconds == nil {
		t.Fatalf("the location event carries no eta_seconds: %s", string(locationRaw))
	}
	near := orders.Drop{Lat: 28.61, Lng: 77.20 + 100.0/100000}
	wantDirect := int64(legsOf(near, secondDrop).Seconds())
	if *location.ETASeconds < wantDirect-30 || *location.ETASeconds > wantDirect+30 {
		t.Fatalf("eta_seconds after the delivery = %d, want the direct leg ~%d",
			*location.ETASeconds, wantDirect)
	}
	if *location.ETASeconds >= *pickedUp.ETASeconds {
		t.Fatalf("the delivered stop stayed in the route: %d then %d",
			*pickedUp.ETASeconds, *location.ETASeconds)
	}
}

// TestTrackConcurrentStreams pins the hub's fan-out under the race
// detector: several customers and the admin watch one order, and every
// stream sees the same ordered milestones and closes at the end.
func TestTrackConcurrentStreams(t *testing.T) {
	env := newStreamEnv(t)
	order := env.readyOrder(t)

	const watchers = 5
	readers := make([]*sseReader, watchers)
	for i := range watchers {
		readers[i] = env.openStream(t,
			"/api/orders/"+order.ID.String()+"/track", env.customer.Token)
	}

	// every reader collects its events on its own goroutine and names
	// each one for the milestone barriers below
	type outcome struct {
		names    []string
		etas     int
		lastData []byte
		closed   bool
	}
	outcomes := make(chan outcome, watchers)
	observed := make(chan string, 8*watchers)
	var wg sync.WaitGroup
	for _, reader := range readers {
		wg.Add(1)
		go func(reader *sseReader) {
			defer wg.Done()
			out := outcome{}
			deadline := time.After(2 * streamBudget)
		collect:
			for {
				select {
				case item, ok := <-reader.items:
					if !ok {
						out.closed = true
						break collect
					}
					if item.event {
						out.names = append(out.names, item.name)
						out.lastData = item.data
						if bytes.Contains(item.data, []byte(`"eta"`)) {
							out.etas++
						}
						observed <- item.name
					}
				case <-deadline:
					break collect
				}
			}
			outcomes <- out
		}(reader)
	}

	// the barrier: each milestone waits until every reader observed it,
	// so one action's pub/sub drains before the next begins and the
	// re-read cannot summarise undelivered events
	waitAllSaw := func(name string) {
		t.Helper()
		deadline := time.NewTimer(streamBudget)
		defer deadline.Stop()
		for seen := 0; seen < watchers; {
			select {
			case got := <-observed:
				if got == name {
					seen++
				}
			case <-deadline.C:
				t.Fatalf("only %d of %d streams saw a %s event within %s",
					seen, watchers, name, streamBudget)
			}
		}
	}

	// drive the order through assignment, movement and delivery, one
	// observed milestone at a time
	offerID := env.offerRider(t, order.ID)
	env.acceptOffer(t, order.ID, offerID)
	waitAllSaw("assigned")
	env.pingRiderAt(t, 800)
	waitAllSaw("location")
	env.pingRiderAt(t, 300)
	waitAllSaw("location")
	env.moveOrderTo(t, order.ID, "PICKED_UP")
	waitAllSaw("status")
	env.moveOrderTo(t, order.ID, "DELIVERED")
	waitAllSaw("status")

	wg.Wait()
	close(outcomes)
	for out := range outcomes {
		if !out.closed {
			t.Fatalf("a stream never closed; events seen: %v (last data: %s)",
				out.names, string(out.lastData))
		}
		// the coalescing queue and the re-read's overlap with in-flight
		// pub/sub may add a location, so the count is a floor
		if len(out.names) < 5 {
			t.Fatalf("a stream saw only %v, want snapshot, assigned, a location and two statuses",
				out.names)
		}
		if out.names[0] != "snapshot" {
			t.Fatalf("a stream's first event was %s, want snapshot", out.names[0])
		}
		if out.names[1] != "assigned" {
			t.Fatalf("a stream's second event was %s, want assigned", out.names[1])
		}
		if last := out.names[len(out.names)-1]; last != "status" {
			t.Fatalf("a stream's last event was %s, want the DELIVERED status", last)
		}
		if !bytes.Contains(out.lastData, []byte(`"status":"DELIVERED"`)) {
			t.Fatalf("a stream's last event was not DELIVERED: %s", string(out.lastData))
		}
		if out.etas == 0 {
			t.Fatal("a stream saw no ETA at all")
		}
	}
}
