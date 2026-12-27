package webapp

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quantadude/tomato/frontend"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/platform/postgres"
	"github.com/quantadude/tomato/internal/support"
)

// TestAdminDelaysReasonWording pins the contract's reason wording and the
// bounded tints; the red tint belongs to no-rider alone.
func TestAdminDelaysReasonWording(t *testing.T) {
	cases := []struct {
		reason support.Reason
		word   string
		tag    string
	}{
		{support.ReasonPaymentPending, "Payment pending", "dly-reason--grey"},
		{support.ReasonRestaurantSlowToAccept, "Restaurant slow to accept", "dly-reason--amber"},
		{support.ReasonKitchenDelay, "Kitchen delay", "dly-reason--amber"},
		{support.ReasonNoRiderAvailable, "No rider available", "dly-reason--red"},
		{support.ReasonRiderOffline, "Rider went offline", "dly-reason--amber"},
		{support.ReasonTravelDelay, "Rider running behind", "dly-reason--amber"},
		{support.ReasonNotLate, "Not late", "dly-reason--muted"},
		{support.ReasonUnknown, "Unknown", "dly-reason--grey"},
	}
	for _, c := range cases {
		if got := delayReasonWord(c.reason); got != c.word {
			t.Errorf("wording for %s = %q, want %q", c.reason, got, c.word)
		}
		if got := delayReasonTag(c.reason); got != c.tag {
			t.Errorf("tint for %s = %q, want %q", c.reason, got, c.tag)
		}
	}
}

// TestAdminDelaysTemplateRenders proves the page parses and carries every
// reason wording, the tints, the truncated notice, the surge copy and the
// waiting row; no database involved, so it always runs.
func TestAdminDelaysTemplateRenders(t *testing.T) {
	templates, err := loadTemplates(frontend.Files(), nil)
	if err != nil {
		t.Fatalf("load templates: %v", err)
	}
	if _, ok := templates.pages["admin-delays.gohtml"]; !ok {
		t.Fatalf("delays page template missing from the parsed sets")
	}
	server := &Server{templates: templates, log: slog.Default()}
	reasons := []support.Reason{
		support.ReasonPaymentPending, support.ReasonRestaurantSlowToAccept,
		support.ReasonKitchenDelay, support.ReasonNoRiderAvailable,
		support.ReasonRiderOffline, support.ReasonTravelDelay,
		support.ReasonNotLate, support.ReasonUnknown,
	}
	late := make([]adminDelayRow, 0, len(reasons))
	for _, reason := range reasons {
		id := uuid.NewString()
		late = append(late, adminDelayRow{
			OrderID: id, OrderIDShort: id[:8], Customer: "late@t.local",
			StatusWord: "Getting ready", StatusTag: "tag--ready",
			PromisedWhen: "2 Jun, 14:05", MinutesLate: "24 min",
			Reason: delayReasonWord(reason), ReasonTag: delayReasonTag(reason),
		})
	}
	waitID := uuid.NewString()
	waiting := []adminWaitingRow{{
		OrderID: waitID, OrderIDShort: waitID[:8],
		Restaurant: "Delay Kitchen", ReadyWhen: "2 Jun, 13:45",
	}}
	recorder := httptest.NewRecorder()
	server.renderPage(recorder, "admin-delays.gohtml", http.StatusOK, adminDelaysData{
		Common:    Common{Title: "Delays & surge", Nav: "delays"},
		Late:      late,
		Truncated: true,
		Surge:     adminSurge{Surge: true, Waiting: 9, FreeSlots: 2, RadiusKm: 3},
		Waiting:   waiting,
	})
	body := recorder.Body.String()
	for _, want := range []string{
		"Payment pending", "Restaurant slow to accept", "Kitchen delay",
		"No rider available", "Rider went offline", "Rider running behind",
		"Not late", "Unknown",
		`class="dly-reason dly-reason--grey"`,
		`class="dly-reason dly-reason--amber"`,
		`class="dly-reason dly-reason--muted"`,
		`class="dly-reason dly-reason--red"`,
		`class="tag tag--ready"`, "Getting ready",
		`class="dly-num dly-min"`, "24 min", "2 Jun, 14:05",
		"/admin/orders/" + late[3].OrderID, late[3].OrderIDShort,
		"Showing the 100 most overdue.",
		"Surge is on", `<dd class="dly-num">9</dd>`, `<dd class="dly-num">2</dd>`, "3.0 km",
		"8 km", "normal dispatch radius", "at least 5 orders waiting",
		"up to 10 km", "relaxes when the waiting count drops",
		"Waiting for a rider", "Delay Kitchen", "2 Jun, 13:45",
		"/admin/orders/" + waitID,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q", want)
		}
	}
	if strings.Contains(body, "No orders are running late.") {
		t.Fatalf("rows present must not render the late empty state")
	}
	if strings.Contains(body, "SELECT") {
		t.Fatalf("body leaks SQL")
	}
}

// TestAdminDelaysZeroLateEmptyState covers the quiet page: no late orders,
// no waiting orders, surge off, and the way back to the overview.
func TestAdminDelaysZeroLateEmptyState(t *testing.T) {
	templates, err := loadTemplates(frontend.Files(), nil)
	if err != nil {
		t.Fatalf("load templates: %v", err)
	}
	server := &Server{templates: templates, log: slog.Default()}
	recorder := httptest.NewRecorder()
	server.renderPage(recorder, "admin-delays.gohtml", http.StatusOK, adminDelaysData{
		Common: Common{Title: "Delays & surge", Nav: "delays"},
	})
	body := recorder.Body.String()
	for _, want := range []string{
		"No orders are running late.",
		"/static/assets/gopher-empty.webp",
		`href="/admin"`, "Back to overview",
		"No orders are waiting for a rider.",
		"Surge is off", "—",
		"8 km", "up to 10 km",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q", want)
		}
	}
	if strings.Contains(body, "Showing the 100 most overdue.") {
		t.Fatalf("the truncation line needs rows to cut off")
	}
}

// newDelaysTestServer mirrors newTestServer but wires the support
// service the delays page reads, the way cmd/web builds it. A nil redis
// still classifies: rider reasons fall to travel delay, never offline.
func newDelaysTestServer(t *testing.T) (*Server, *pgxpool.Pool) {
	t.Helper()
	pool, err := postgres.Open(context.Background(), testDatabaseURL(t))
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(pool.Close)
	server, err := New(Dependencies{
		DB:           pool,
		JWTSecret:    []byte("webtest-secret-0123456789abcdef0123456789"),
		AuthDefaults: auth.Defaults{Lat: 28.6139, Lng: 77.209, RiderCapacity: 2},
		Orders:       orders.NewService(pool),
		Support:      support.NewService(pool, nil, support.Settings{}),
	}, Config{CookieSecure: false})
	if err != nil {
		t.Fatalf("build server: %v", err)
	}
	return server, pool
}

// delaysAdminCookie seeds and signs in one throwaway admin, the way the
// admin gate test does.
func delaysAdminCookie(t *testing.T, server *Server, pool *pgxpool.Pool) *http.Cookie {
	t.Helper()
	email := "dly-admin-" + uuid.NewString()[:8] + "@admin.test"
	if err := auth.EnsureAdmin(context.Background(), pool, email, "admin-password-1234"); err != nil {
		t.Fatalf("seed admin: %v", err)
	}
	login := doForm(t, server, http.MethodPost, "/admin/login", "http://example.test", url.Values{
		"email": {email}, "password": {"admin-password-1234"},
	})
	if login.Code != http.StatusSeeOther {
		t.Fatalf("admin login status = %d, want 303", login.Code)
	}
	return login.Result().Cookies()[0]
}

// delaysFixture seeds one late READY order with no rider and one
// delivered order past its promise, which must never be listed
// (DECISIONS 66). Orders are removed afterwards so reruns stay stable.
func delaysFixture(t *testing.T, server *Server, key string) (lateID, goneID uuid.UUID, restaurant string) {
	t.Helper()
	ctx := context.Background()
	var cust, rest string
	if err := server.db.QueryRow(ctx, `
                WITH c AS (
                        INSERT INTO users (email, password_hash, role)
                        VALUES ('dly-' || $1 || '@t.local', 'h', 'customer')
                        RETURNING id)
                INSERT INTO customers (id, name) SELECT id, 'delays' FROM c
                RETURNING id`, key).Scan(&cust); err != nil {
		t.Fatalf("seed customer: %v", err)
	}
	restaurant = "Delay Kitchen " + key
	if err := server.db.QueryRow(ctx, `
                WITH u AS (
                        INSERT INTO users (email, password_hash, role)
                        VALUES ('dly-r-' || $1 || '@t.local', 'h', 'restaurant')
                        RETURNING id)
                INSERT INTO restaurants (id, name, lat, lng)
                SELECT id, $2, 28.61, 77.20 FROM u
                RETURNING id`, key, restaurant).Scan(&rest); err != nil {
		t.Fatalf("seed restaurant: %v", err)
	}
	now := time.Now()
	seed := func(status string, promised, ready time.Time) uuid.UUID {
		var id uuid.UUID
		if err := server.db.QueryRow(ctx, `
                        INSERT INTO orders (customer_id, restaurant_id, idempotency_key, request_hash,
                                        status, payment_status, items, total, delivery_lat, delivery_lng,
                                        promised_at, ready_at, created_at)
                        VALUES ($1, $2, $3, 'h', $4, 'SUCCEEDED', '[]'::jsonb, 100, 28.61, 77.20,
                                        $5, $6, now() - interval '2 hours')
                        RETURNING id`,
			cust, rest, "dly-"+key+"-"+status, status, promised, ready).Scan(&id); err != nil {
			t.Fatalf("seed %s order: %v", status, err)
		}
		return id
	}
	lateID = seed("READY", now.Add(-30*time.Minute), now.Add(-45*time.Minute))
	goneID = seed("DELIVERED", now.Add(-40*time.Minute), now.Add(-50*time.Minute))
	t.Cleanup(func() {
		if _, err := server.db.Exec(context.Background(),
			`DELETE FROM orders WHERE id = ANY($1)`, []uuid.UUID{lateID, goneID}); err != nil {
			t.Logf("clean up fixture orders: %v", err)
		}
	})
	return lateID, goneID, restaurant
}

// TestAdminDelaysPageListsLateNotDelivered runs the page against the real
// support service: the late READY order renders worded and tinted, the
// delivered one stays absent, and the waiting list carries the fixture.
func TestAdminDelaysPageListsLateNotDelivered(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newDelaysTestServer(t)
	cookie := delaysAdminCookie(t, server, pool)
	key := time.Now().UTC().Format("150405.000000000")
	lateID, goneID, restaurant := delaysFixture(t, server, key)

	recorder := doGet(t, server, "/admin/delays", cookie)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	body := recorder.Body.String()
	if !strings.Contains(body, lateID.String()[:8]) {
		t.Fatalf("body missing the late order %s", lateID)
	}
	if !strings.Contains(body, "/admin/orders/"+lateID.String()) {
		t.Fatalf("body missing the late order's detail link")
	}
	if !strings.Contains(body, "No rider available") {
		t.Fatalf("body missing the no-rider reason wording")
	}
	if !strings.Contains(body, `class="dly-reason dly-reason--red"`) {
		t.Fatalf("body missing the no-rider reason tint")
	}
	if !strings.Contains(body, "dly-"+key+"@t.local") {
		t.Fatalf("body missing the late order's customer email")
	}
	if matched := regexp.MustCompile(`\d+ min`).FindString(body); matched == "" {
		t.Fatalf("body missing the minutes-late cell")
	}
	if !strings.Contains(body, restaurant) {
		t.Fatalf("body missing the waiting row's restaurant %s", restaurant)
	}
	if !strings.Contains(body, "Surge is off") {
		t.Fatalf("body missing the surge state word")
	}
	if strings.Contains(body, goneID.String()[:8]) {
		t.Fatalf("the delivered order must never be listed (DECISIONS 66)")
	}
	if strings.Contains(body, "SELECT") {
		t.Fatalf("body leaks SQL")
	}
}

// TestAdminDelaysWithoutSupportService proves the page fails calmly when
// the support service never booted, instead of panicking.
func TestAdminDelaysWithoutSupportService(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newTestServer(t, nil, nil)
	cookie := delaysAdminCookie(t, server, pool)
	recorder := doGet(t, server, "/admin/delays", cookie)
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", recorder.Code)
	}
	if !strings.Contains(recorder.Body.String(), "Delay analysis is unavailable right now.") {
		t.Fatalf("body missing the calm unavailable message")
	}
}
