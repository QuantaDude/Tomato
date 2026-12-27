package webapp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/frontend"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/riders"
	"github.com/quantadude/tomato/internal/tracking"
)

// newOrdersTestServer wires the order and tracking services the way
// cmd/web does; the shared harness leaves them nil.
func newOrdersTestServer(t *testing.T, redis *goredis.Client, mutate func(*Config)) (*Server, *pgxpool.Pool) {
	t.Helper()
	server, pool := newTestServer(t, redis, mutate)
	server.orders = orders.NewService(pool)
	server.tracking = tracking.NewService(pool, redis, nil)
	return server, pool
}

// provisionActors seeds throwaway accounts through the auth service; the
// tokens are signed with the harness secret, so they work as web cookies.
func provisionActors(t *testing.T, pool *pgxpool.Pool, customers int) auth.ActorsResult {
	t.Helper()
	provisioner := auth.NewService(pool,
		[]byte("webtest-secret-0123456789abcdef0123456789"),
		auth.Defaults{Lat: 28.6139, Lng: 77.209, RiderCapacity: 2})
	result, err := provisioner.CreateActors(context.Background(), auth.ActorsInput{
		Customers: customers, Restaurants: 1, Riders: 1,
		Lat: 28.6139, Lng: 77.209, RiderCapacity: 2,
	})
	if err != nil {
		t.Fatalf("provision actors: %v", err)
	}
	return result
}

// viewerCookie wraps one provisioned token as the web session cookie.
func viewerCookie(token string) *http.Cookie {
	return &http.Cookie{Name: sessionCookie, Value: token}
}

// placeOrder creates one order through the real service with catalog-free
// items: the receipt prices whatever the order stores.
func placeOrder(t *testing.T, pool *pgxpool.Pool, customer, restaurant uuid.UUID,
	name, price string, qty int) orders.Order {
	t.Helper()
	service := orders.NewService(pool)
	order, created, err := service.Create(context.Background(),
		"web-orders-"+uuid.NewString(), orders.CreateInput{
			CustomerID:   customer,
			RestaurantID: restaurant,
			Items:        []orders.Item{{Name: name, Qty: qty, Price: json.Number(price)}},
			Drop:         &orders.Drop{Lat: 28.615, Lng: 77.205},
		})
	if err != nil || !created {
		t.Fatalf("create order: created=%v err=%v", created, err)
	}
	return order
}

// payOrder flips the order's payment through SQL, the way the webhook does.
func payOrder(t *testing.T, pool *pgxpool.Pool, orderID uuid.UUID) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`UPDATE orders SET payment_status = 'SUCCEEDED' WHERE id = $1`, orderID); err != nil {
		t.Fatalf("pay order: %v", err)
	}
}

// doFormCookie posts like the harness doForm but carries the session cookie.
func doFormCookie(t *testing.T, server *Server, method, path, origin string,
	fields url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	body := strings.NewReader("")
	if fields != nil {
		body = strings.NewReader(fields.Encode())
	}
	request := httptest.NewRequest(method, path, body)
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cookie != nil {
		request.AddCookie(cookie)
	}
	if origin != "" {
		request.Header.Set("Origin", origin)
		if parsed, err := url.Parse(origin); err == nil && parsed.Host != "" {
			request.Host = parsed.Host
		}
	}
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	return recorder
}

// doCrossOriginForm posts from evil.example at example.test: the CSRF
// guard must refuse it before any handler runs.
func doCrossOriginForm(t *testing.T, server *Server, path string,
	cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader("x=1"))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Host = "example.test"
	request.Header.Set("Origin", "https://evil.example")
	if cookie != nil {
		request.AddCookie(cookie)
	}
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	return recorder
}

// watchStream reads the SSE body on one goroutine and publishes each
// event name; tests wait on the channel with a budget, never a sleep.
func watchStream(t *testing.T, body io.Reader) (chan string, chan struct{}) {
	t.Helper()
	events := make(chan string, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(events)
		scanner := bufio.NewScanner(body)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			if line := scanner.Text(); strings.HasPrefix(line, "event:") {
				events <- strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			}
		}
	}()
	return events, done
}

// ---- unit tests: no database, no redis ----

// TestStatusAdjective words every status; the tags and timelines speak
// adjectives, never the machine state.
func TestStatusAdjective(t *testing.T) {
	for status, want := range map[orders.Status]string{
		orders.StatusPlaced:    "Placed",
		orders.StatusAccepted:  "Accepted",
		orders.StatusReady:     "Getting ready",
		orders.StatusPickedUp:  "On the way",
		orders.StatusDelivered: "Delivered",
		orders.StatusCancelled: "Cancelled",
	} {
		if got := statusAdjective(status); got != want {
			t.Errorf("statusAdjective(%s) = %q, want %q", status, got, want)
		}
	}
	if got := statusTag(orders.StatusPickedUp); got != "tag--picked_up" {
		t.Errorf("statusTag(PICKED_UP) = %q, want tag--picked_up", got)
	}
}

// TestOrderTimeline covers the rail for the live statuses and the short
// cancelled variant.
func TestOrderTimeline(t *testing.T) {
	placed := orderTimeline(orders.StatusPlaced)
	if len(placed) != 5 || placed[0].State != "current" || placed[1].State != "todo" {
		t.Fatalf("PLACED timeline wrong: %+v", placed)
	}
	picked := orderTimeline(orders.StatusPickedUp)
	if picked[0].State != "done" || picked[3].State != "current" || picked[4].State != "todo" {
		t.Fatalf("PICKED_UP timeline wrong: %+v", picked)
	}
	delivered := orderTimeline(orders.StatusDelivered)
	for i, step := range delivered {
		if step.State != "done" {
			t.Fatalf("DELIVERED step %d = %q, want done", i, step.State)
		}
	}
	cancelled := orderTimeline(orders.StatusCancelled)
	if len(cancelled) != 2 || cancelled[0].State != "done" || cancelled[1].State != "current" {
		t.Fatalf("CANCELLED timeline wrong: %+v", cancelled)
	}
}

// TestItemsSummary words the row's items: count plus the first item.
func TestItemsSummary(t *testing.T) {
	cases := []struct {
		items []orders.Item
		want  string
	}{
		{nil, "No items"},
		{[]orders.Item{{Name: "Masala Dosa"}}, "1 item · Masala Dosa"},
		{[]orders.Item{{Name: "Paneer Tikka"}, {Name: "Naan"}}, "2 items · Paneer Tikka"},
	}
	for _, c := range cases {
		if got := itemsSummary(c.items); got != c.want {
			t.Errorf("itemsSummary = %q, want %q", got, c.want)
		}
	}
}

// TestEventWords words the order event log the way the page shows it.
func TestEventWords(t *testing.T) {
	if got := eventWords("created", nil); got != "Order placed" {
		t.Errorf("created = %q, want 'Order placed'", got)
	}
	if got := eventWords("status_changed", []byte(`{"from":"PLACED","to":"READY"}`)); got != "Getting ready" {
		t.Errorf("status_changed to READY = %q, want 'Getting ready'", got)
	}
	if got := eventWords("odd_kind", nil); got != "odd kind" {
		t.Errorf("unknown kind = %q, want 'odd kind'", got)
	}
}

// TestReceiptRows prices lines through the orders package's money math.
func TestReceiptRows(t *testing.T) {
	rows := receiptRows([]orders.Item{
		{Name: "Paneer Tikka", Qty: 2, Price: json.Number("250.00")},
		{Name: "Naan", Qty: 1, Price: json.Number("60.50")},
	})
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	if rows[0].Line != "₹500" || rows[0].Price != "₹250" {
		t.Errorf("first line = %q / %q, want ₹500 / ₹250", rows[0].Line, rows[0].Price)
	}
	if rows[1].Line != "₹60.50" {
		t.Errorf("second line = %q, want ₹60.50", rows[1].Line)
	}
}

// TestTrackDataBridgeJSON pins the bridge shape _patch-track.js parses.
func TestTrackDataBridgeJSON(t *testing.T) {
	var bridge TrackData
	bridge.OrderID = "0b6f8b1e-0000-0000-0000-000000000001"
	bridge.Status = "PLACED"
	bridge.Terminal = false
	bridge.CanCancel = true
	bridge.Restaurant.Name = "Tandoor Flame"
	bridge.Restaurant.Lat = 28.61
	bridge.Restaurant.Lng = 77.21
	bridge.Drop.Lat = 28.615
	bridge.Drop.Lng = 77.205
	bridge.Rider.Has = true
	bridge.Rider.Lat = 28.612
	bridge.Rider.Lng = 77.208
	bridge.ETA.Has = true
	bridge.ETA.At = "2025-06-02T19:45:00+05:30"
	bridge.ETA.Minutes = 8
	raw, err := json.Marshal(bridge)
	if err != nil {
		t.Fatalf("marshal bridge: %v", err)
	}
	body := string(raw)
	for _, want := range []string{
		`"orderID"`, `"status"`, `"terminal"`, `"canCancel"`,
		`"restaurant"`, `"drop"`, `"rider"`, `"eta"`, `"minutes":8`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("bridge JSON missing %q: %s", want, body)
		}
	}
}

// TestEtaMinutesAndClock checks the rounding the page and bridge share.
func TestEtaMinutesAndClock(t *testing.T) {
	now := time.Now()
	if got := etaMinutes(now.Add(61*time.Second), now); got != 2 {
		t.Errorf("etaMinutes(61s) = %d, want 2", got)
	}
	if got := etaMinutes(now.Add(-time.Minute), now); got != 0 {
		t.Errorf("etaMinutes(past) = %d, want 0", got)
	}
	at := time.Date(2025, 6, 2, 19, 45, 0, 0, time.UTC)
	if got := etaClock(at, time.UTC); got != "7:45 pm" {
		t.Errorf("etaClock = %q, want '7:45 pm'", got)
	}
}

// ---- database-gated tests ----

// TestOrdersPageOwnRowsOnly covers the gate and the split: anonymous
// redirect, a customer sees only their own rows, and an empty account
// sees the empty state.
func TestOrdersPageOwnRowsOnly(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newOrdersTestServer(t, nil, nil)
	actors := provisionActors(t, pool, 3)
	rest := actors.Restaurants[0]
	placeOrder(t, pool, actors.Customers[0].ID, rest.ID, "Masala Dosa", "120.00", 1)
	placeOrder(t, pool, actors.Customers[1].ID, rest.ID, "Chilli Paneer", "180.00", 1)

	anonymous := doGet(t, server, "/orders", nil)
	if anonymous.Code != http.StatusSeeOther {
		t.Fatalf("anonymous status = %d, want 303", anonymous.Code)
	}
	if location := anonymous.Header().Get("Location"); location != "/signin?next=%2Forders" {
		t.Fatalf("anonymous location = %q, want the orders next", location)
	}

	view := doGet(t, server, "/orders", viewerCookie(actors.Customers[0].Token))
	if view.Code != http.StatusOK {
		t.Fatalf("owner status = %d, want 200 (%s)", view.Code, view.Body.String())
	}
	body := view.Body.String()
	for _, want := range []string{"Happening now", "Masala Dosa", "1 item", "₹120"} {
		if !strings.Contains(body, want) {
			t.Errorf("history missing %q", want)
		}
	}
	if strings.Contains(body, "Chilli Paneer") {
		t.Error("history leaks another customer's order")
	}

	empty := doGet(t, server, "/orders", viewerCookie(actors.Customers[2].Token))
	if !strings.Contains(empty.Body.String(), "No orders yet") {
		t.Error("empty history missing the empty state")
	}
}

// TestOrderPageAccess covers the four access outcomes of the order page.
func TestOrderPageAccess(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newOrdersTestServer(t, nil, nil)
	actors := provisionActors(t, pool, 2)
	order := placeOrder(t, pool, actors.Customers[0].ID,
		actors.Restaurants[0].ID, "Paneer Tikka", "250.00", 2)
	path := "/orders/" + order.ID.String()

	anonymous := doGet(t, server, path, nil)
	if anonymous.Code != http.StatusSeeOther {
		t.Fatalf("anonymous status = %d, want 303", anonymous.Code)
	}

	unknown := doGet(t, server, "/orders/"+uuid.NewString(), viewerCookie(actors.Customers[0].Token))
	if unknown.Code != http.StatusNotFound {
		t.Fatalf("unknown order status = %d, want 404", unknown.Code)
	}
	if !strings.Contains(unknown.Body.String(), "find that order") {
		t.Error("404 body missing the plain-language message")
	}

	foreign := doGet(t, server, path, viewerCookie(actors.Customers[1].Token))
	if foreign.Code != http.StatusForbidden {
		t.Fatalf("foreign order status = %d, want 403", foreign.Code)
	}

	owner := doGet(t, server, path, viewerCookie(actors.Customers[0].Token))
	if owner.Code != http.StatusOK {
		t.Fatalf("owner status = %d, want 200 (%s)", owner.Code, owner.Body.String())
	}
	body := owner.Body.String()
	for _, want := range []string{
		"Order placed", "tag--placed", "Your items", "₹500",
		`id="track-data"`, `"canCancel":true`, `"terminal":false`, "Cancel order",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("order page missing %q", want)
		}
	}
}

// TestOrderCancelHappyPath cancels a paid order and proves the committed
// effects: status, refund flag and the order_events row.
func TestOrderCancelHappyPath(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newOrdersTestServer(t, nil, nil)
	actors := provisionActors(t, pool, 1)
	order := placeOrder(t, pool, actors.Customers[0].ID,
		actors.Restaurants[0].ID, "Biryani", "250.00", 1)
	payOrder(t, pool, order.ID)
	path := "/orders/" + order.ID.String()
	cookie := viewerCookie(actors.Customers[0].Token)

	cancelled := doFormCookie(t, server, http.MethodPost, path+"/cancel",
		"http://example.test", url.Values{}, cookie)
	if cancelled.Code != http.StatusSeeOther {
		t.Fatalf("cancel status = %d, want 303 (%s)", cancelled.Code, cancelled.Body.String())
	}
	if location := cancelled.Header().Get("Location"); location != path {
		t.Fatalf("cancel location = %q, want %q", location, path)
	}

	var status, payment string
	err := pool.QueryRow(context.Background(),
		`SELECT status, payment_status FROM orders WHERE id = $1`, order.ID).
		Scan(&status, &payment)
	if err != nil || status != "CANCELLED" || payment != "REFUND_REQUIRED" {
		t.Fatalf("after cancel: status=%s payment=%s err=%v", status, payment, err)
	}
	var events int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM order_events WHERE order_id = $1 AND event_type = 'status_changed'
                  AND payload->>'to' = 'CANCELLED'`, order.ID).Scan(&events); err != nil || events != 1 {
		t.Fatalf("cancel event rows = %d err=%v, want 1", events, err)
	}

	view := doGet(t, server, path, cookie)
	if !strings.Contains(view.Body.String(), "This order was cancelled") {
		t.Error("cancelled page missing the terminal panel")
	}

	again := doFormCookie(t, server, http.MethodPost, path+"/cancel",
		"http://example.test", url.Values{}, cookie)
	if again.Code != http.StatusConflict {
		t.Fatalf("second cancel status = %d, want 409", again.Code)
	}
	if !strings.Contains(again.Body.String(), "This order can no longer be cancelled") {
		t.Error("second cancel missing the inline notice")
	}
}

// TestOrderCancelForeignAndCSRF refuses a foreign owner and a
// cross-origin post.
func TestOrderCancelForeignAndCSRF(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newOrdersTestServer(t, nil, nil)
	actors := provisionActors(t, pool, 2)
	order := placeOrder(t, pool, actors.Customers[0].ID,
		actors.Restaurants[0].ID, "Biryani", "250.00", 1)
	path := "/orders/" + order.ID.String() + "/cancel"

	foreign := doFormCookie(t, server, http.MethodPost, path,
		"http://example.test", url.Values{}, viewerCookie(actors.Customers[1].Token))
	if foreign.Code != http.StatusForbidden {
		t.Fatalf("foreign cancel status = %d, want 403", foreign.Code)
	}

	owner := viewerCookie(actors.Customers[0].Token)
	cross := doCrossOriginForm(t, server, path, owner)
	if cross.Code != http.StatusForbidden {
		t.Fatalf("cross-origin cancel status = %d, want 403", cross.Code)
	}
	var status string
	if err := pool.QueryRow(context.Background(),
		`SELECT status FROM orders WHERE id = $1`, order.ID).Scan(&status); err != nil || status != "PLACED" {
		t.Fatalf("order status = %s err=%v, want PLACED (nothing changed)", status, err)
	}
}

// TestOrderStreamAccess gates the stream route: anonymous redirect,
// foreign 403 and unknown 404 all answer before any stream opens.
func TestOrderStreamAccess(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newOrdersTestServer(t, nil, nil)
	actors := provisionActors(t, pool, 2)
	order := placeOrder(t, pool, actors.Customers[0].ID,
		actors.Restaurants[0].ID, "Biryani", "250.00", 1)
	path := "/orders/" + order.ID.String() + "/stream"

	anonymous := doGet(t, server, path, nil)
	if anonymous.Code != http.StatusSeeOther {
		t.Fatalf("anonymous stream status = %d, want 303", anonymous.Code)
	}
	unknown := doGet(t, server, "/orders/"+uuid.NewString()+"/stream", viewerCookie(actors.Customers[0].Token))
	if unknown.Code != http.StatusNotFound {
		t.Fatalf("unknown stream status = %d, want 404", unknown.Code)
	}
	foreign := doGet(t, server, path, viewerCookie(actors.Customers[1].Token))
	if foreign.Code != http.StatusForbidden {
		t.Fatalf("foreign stream status = %d, want 403", foreign.Code)
	}
}

// TestOrderStreamLive opens the real SSE stream on the customer's own
// PLACED order: snapshot first, then it ends when the client cancels.
func TestOrderStreamLive(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	addr := firstSetEnv("TEST_WEBAPP_REDIS_ADDR", "REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set; skipping web order stream test")
	}
	client := goredis.NewClient(&goredis.Options{Addr: addr, DB: rateLimitDB(t)})
	if err := client.FlushDB(context.Background()).Err(); err != nil {
		t.Fatalf("flush test redis: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	server, pool := newOrdersTestServer(t, client, nil)
	actors := provisionActors(t, pool, 2)
	order := placeOrder(t, pool, actors.Customers[0].ID,
		actors.Restaurants[0].ID, "Biryani", "250.00", 1)

	handlerDone := make(chan struct{})
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		server.Handler().ServeHTTP(w, r)
	})
	ts := httptest.NewServer(wrapped)
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		ts.URL+"/orders/"+order.ID.String()+"/stream", nil)
	if err != nil {
		t.Fatalf("build stream request: %v", err)
	}
	request.AddCookie(viewerCookie(actors.Customers[0].Token))
	response, err := (&http.Client{}).Do(request)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d, want 200", response.StatusCode)
	}
	if got := response.Header.Get("Content-Type"); got != "text/event-stream; charset=utf-8" {
		t.Fatalf("stream content type = %q, want text/event-stream", got)
	}

	events, read := watchStream(t, response.Body)
	select {
	case name := <-events:
		if name != "snapshot" {
			t.Fatalf("first stream event = %q, want snapshot", name)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("no snapshot event within the budget")
	}

	cancel()
	select {
	case <-handlerDone:
	case <-time.After(4 * time.Second):
		t.Fatal("stream did not end after the client cancelled")
	}
	<-read
}

// TestOrderPageRiderBridge proves the page's rider read and the JSON
// bridge agree with the live location store.
func TestOrderPageRiderBridge(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	addr := firstSetEnv("TEST_WEBAPP_REDIS_ADDR", "REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set; skipping web order stream test")
	}
	client := goredis.NewClient(&goredis.Options{Addr: addr, DB: rateLimitDB(t)})
	if err := client.FlushDB(context.Background()).Err(); err != nil {
		t.Fatalf("flush test redis: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	server, pool := newOrdersTestServer(t, client, nil)
	actors := provisionActors(t, pool, 1)
	rider := actors.Riders[0]
	service := orders.NewService(pool)
	order := placeOrder(t, pool, actors.Customers[0].ID,
		actors.Restaurants[0].ID, "Biryani", "250.00", 1)
	payOrder(t, pool, order.ID)
	// walk to READY, then hand the order to the rider the way dispatch does
	for _, to := range []orders.Status{orders.StatusAccepted, orders.StatusReady} {
		var err error
		order, err = service.Transition(context.Background(), orders.TransitionInput{
			OrderID: order.ID, ActorID: actors.Restaurants[0].ID,
			Role: auth.RoleRestaurant, To: to,
		})
		if err != nil {
			t.Fatalf("move order to %s: %v", to, err)
		}
	}
	if _, err := pool.Exec(context.Background(),
		`UPDATE orders SET assigned_rider_id = $1 WHERE id = $2`, rider.ID, order.ID); err != nil {
		t.Fatalf("assign rider: %v", err)
	}
	if err := riders.Ping(context.Background(), client, rider.ID.String(), 28.612, 77.208); err != nil {
		t.Fatalf("ping rider: %v", err)
	}

	view := doGet(t, server, "/orders/"+order.ID.String(),
		viewerCookie(actors.Customers[0].Token))
	if view.Code != http.StatusOK {
		t.Fatalf("order page status = %d, want 200", view.Code)
	}
	body := view.Body.String()
	for _, want := range []string{
		`"rider":{"has":true`, `"terminal":false`, `"status":"READY"`, "Getting ready",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("order page missing %q", want)
		}
	}
	if strings.Contains(body, `"canCancel":true`) {
		t.Error("READY order must not offer cancel")
	}
}

// renderPageTemplate executes one parsed page set against data, the way
// renderPage does, without a database.
func renderPageTemplate(t *testing.T, page string, data any) string {
	t.Helper()
	templates, err := loadTemplates(frontend.Files(), nil)
	if err != nil {
		t.Fatalf("load templates: %v", err)
	}
	set, ok := templates.pages[page]
	if !ok {
		t.Fatalf("page %q was not parsed", page)
	}
	var out strings.Builder
	if err := set.ExecuteTemplate(&out, page, data); err != nil {
		t.Fatalf("render %s: %v", page, err)
	}
	return out.String()
}

// TestOrderTemplatesRender executes both pages with synthetic data: with
// no database in this tree, this is the proof they parse and that the
// data struct and template agree on every field name.
func TestOrderTemplatesRender(t *testing.T) {
	var data orderPageData
	data.Common = Common{Title: "Order", SignedIn: true, Viewer: &Viewer{Name: "Sneha"}}
	data.Order = orders.Order{
		ID:            uuid.MustParse("0b6f8b1e-0000-0000-0000-000000000001"),
		Status:        orders.StatusPlaced,
		PaymentStatus: orders.PaymentSucceeded,
		Items:         []orders.Item{{Name: "Paneer Tikka", Qty: 2, Price: json.Number("250.00")}},
		Total:         orders.MoneyJSON("500.00"),
		DeliveryLat:   28.615,
		DeliveryLng:   77.205,
		CreatedAt:     time.Date(2025, 6, 2, 19, 5, 0, 0, time.UTC),
	}
	data.RestaurantName = "Tandoor Flame"
	data.StatusWord = statusAdjective(orders.StatusPlaced)
	data.StatusTag = statusTag(orders.StatusPlaced)
	data.Timeline = orderTimeline(orders.StatusPlaced)
	data.Events = []eventRow{{Words: "Order placed", When: "2 Jun, 19:05"}}
	data.Rider.Has = true
	data.Rider.Lat = 28.612
	data.Rider.Lng = 77.208
	data.Rider.Seen = true
	data.ETA.Has = true
	data.ETA.At = time.Date(2025, 6, 2, 19, 45, 0, 0, time.UTC)
	data.ETA.Minutes = 8
	data.ETAWhen = "Arriving ~7:45 pm"
	data.ETASub = "8 min"
	data.Items = receiptRows(data.Order.Items)
	data.Total = inrMoney(string(data.Order.Total))
	data.CanCancel = true
	var bridge TrackData
	bridge.OrderID = data.Order.ID.String()
	bridge.Status = "PLACED"
	bridge.CanCancel = true
	bridge.Restaurant.Name = "Tandoor Flame"
	bridge.Drop.Lat, bridge.Drop.Lng = data.Order.DeliveryLat, data.Order.DeliveryLng
	bridge.Rider.Has, bridge.Rider.Lat, bridge.Rider.Lng = true, 28.612, 77.208
	bridge.ETA.Has, bridge.ETA.At, bridge.ETA.Minutes = true, "2025-06-02T19:45:00Z", 8
	data.Track = bridge

	live := renderPageTemplate(t, "order.gohtml", data)
	for _, want := range []string{
		"Tandoor Flame", "Arriving ~7:45 pm", "8 min", "tag--placed",
		`id="live-chip"`, `id="tmap"`, `id="tmap-recentre"`,
		"Your items", "₹500", "Order placed", "tstep--current", "tstep--todo",
		`id="cancel-open"`, `id="cancel-dlg"`, "/orders/" + data.Order.ID.String() + "/cancel",
		`type="application/json" id="track-data"`, `"canCancel":true`,
		`"rider":{"has":true`, `id="order-tag"`, "Order events",
		"/static/lib/leaflet.css", "/static/lib/leaflet.js",
	} {
		if !strings.Contains(live, want) {
			t.Errorf("live order page missing %q", want)
		}
	}

	data.Terminal, data.Cancelled = true, true
	data.StatusWord = statusAdjective(orders.StatusCancelled)
	data.StatusTag = statusTag(orders.StatusCancelled)
	data.Timeline = orderTimeline(orders.StatusCancelled)
	data.CanCancel = false
	data.Track.Terminal = true
	data.Track.CanCancel = false
	ended := renderPageTemplate(t, "order.gohtml", data)
	if !strings.Contains(ended, "This order was cancelled") {
		t.Error("cancelled page missing the terminal panel")
	}
	if strings.Contains(ended, "tmap") || strings.Contains(ended, "live-chip") {
		t.Error("cancelled page must not render the map or the live chip")
	}
	if strings.Contains(ended, "cancel-dlg") {
		t.Error("cancelled page must not offer the cancel dialog")
	}
	if !strings.Contains(ended, `"terminal":true`) {
		t.Error("bridge must mark the terminal order")
	}

	history := renderPageTemplate(t, "orders.gohtml", ordersPageData{
		Active: []orderRow{{
			ID: data.Order.ID, Restaurant: "Tandoor Flame", Status: "Placed",
			StatusTag: "tag--placed", Items: "1 item · Paneer Tikka",
			Total: "₹500", When: "2 Jun, 19:05", Track: true,
		}},
		Past: []orderRow{{
			ID: uuid.New(), Restaurant: "Dosa & Co", Status: "Delivered",
			StatusTag: "tag--delivered", Items: "2 items · Ghee Roast",
			Total: "₹240", When: "1 Jun, 13:10",
		}},
	})
	for _, want := range []string{"Happening now", "Earlier", "tag--placed",
		"tag--delivered", "Track", "₹500", "/orders/" + data.Order.ID.String()} {
		if !strings.Contains(history, want) {
			t.Errorf("history page missing %q", want)
		}
	}

	empty := renderPageTemplate(t, "orders.gohtml", ordersPageData{})
	if !strings.Contains(empty, "No orders yet — browse restaurants") {
		t.Error("empty history missing the empty state")
	}
}
