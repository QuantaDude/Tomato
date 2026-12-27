package webapp

import (
	"context"
	"log/slog"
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
	"github.com/quantadude/tomato/internal/platform/postgres"
	"github.com/quantadude/tomato/internal/support"
)

// TestSupportPageTemplateRenders proves the chat page parses and carries
// the static disclosure, the chip wiring and the htmx composer — no
// database involved, so it always runs.
func TestSupportPageTemplateRenders(t *testing.T) {
	templates, err := loadTemplates(frontend.Files(), nil)
	if err != nil {
		t.Fatalf("load templates: %v", err)
	}
	if _, ok := templates.pages["support.gohtml"]; !ok {
		t.Fatalf("support page template missing from the parsed sets")
	}
	server := &Server{templates: templates, log: slog.Default()}
	recorder := httptest.NewRecorder()
	server.renderPage(recorder, "support.gohtml", http.StatusOK, supportPageData{
		Common: Common{Title: "Support"},
		Orders: []supportOrderRow{{
			ID: uuid.New(), Name: "Chat Tandoor",
			Status: orders.StatusReady, Adjective: "Getting ready",
			CreatedAt: time.Date(2026, time.June, 2, 14, 5, 0, 0, time.UTC),
		}},
	})
	body := recorder.Body.String()
	for _, want := range []string{
		"the Tomato Live assistant", "an automated helper",
		`data-fill="Where is my order?"`, `id="chat-form"`, `id="chat-ta"`,
		`hx-post="/support/ask"`, `hx-target="#chat-log"`, `hx-swap="beforeend"`,
		`role="log"`, "Newest active order", "Chat Tandoor", "2 Jun, 14:05",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q", want)
		}
	}
}

// TestSupportChatTurnFragmentRenders proves the swapped fragment: the
// user echo, the answer, its meta chips and the source badge — plus the
// error bubble the failing statuses render.
func TestSupportChatTurnFragmentRenders(t *testing.T) {
	templates, err := loadTemplates(frontend.Files(), nil)
	if err != nil {
		t.Fatalf("load templates: %v", err)
	}
	if _, ok := templates.fragments["chat-turn.gohtml"]; !ok {
		t.Fatalf("chat-turn fragment template missing from the parsed sets")
	}
	server := &Server{templates: templates, log: slog.Default()}

	orderID := uuid.New()
	status := orders.StatusReady
	at := time.Date(2026, time.June, 2, 14, 5, 0, 0, time.UTC)
	reason := support.ReasonNoRiderAvailable
	recorder := httptest.NewRecorder()
	server.renderFragment(recorder, "chat-turn.gohtml", http.StatusOK, newChatTurn(
		"Where is my order?", support.AskResult{
			Answer:  "Your food is ready and waiting for a rider.",
			OrderID: &orderID, Status: &status, ETA: &at,
			DelayReason: &reason, Source: support.SourceTemplate,
		}))
	body := recorder.Body.String()
	for _, want := range []string{
		"Where is my order?", "Your food is ready and waiting for a rider.",
		`class="chat-meta"`, "Order " + orderID.String()[:8], "Getting ready",
		"ETA 2 Jun, 14:05", "No rider yet",
		`class="chat-badge chat-badge--template"`, "automated answer",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("success body missing %q", want)
		}
	}

	model := support.SourceModel
	modelRecorder := httptest.NewRecorder()
	server.renderFragment(modelRecorder, "chat-turn.gohtml", http.StatusOK, newChatTurn(
		"Is it late?", support.AskResult{Answer: "No, it is on time.", Source: model}))
	modelBody := modelRecorder.Body.String()
	if !strings.Contains(modelBody, `chat-badge--model`) ||
		!strings.Contains(modelBody, "AI answer") {
		t.Fatalf("model-source body missing the AI badge: %s", modelBody)
	}

	errRecorder := httptest.NewRecorder()
	server.renderChatError(errRecorder, http.StatusTooManyRequests,
		"Too many messages — take a breath and try again in a minute.")
	if errRecorder.Code != http.StatusTooManyRequests {
		t.Fatalf("error turn status = %d, want 429", errRecorder.Code)
	}
	errBody := errRecorder.Body.String()
	if !strings.Contains(errBody, `class="chat-err"`) ||
		!strings.Contains(errBody, "Too many messages") {
		t.Fatalf("error turn body wrong: %s", errBody)
	}
}

// newSupportTestServer mirrors newTestServer but wires the support
// service and the per-user window, which the shared harness leaves unset.
func newSupportTestServer(t *testing.T, redis *goredis.Client, perMin int64) (*Server, *pgxpool.Pool) {
	t.Helper()
	pool, err := postgres.Open(context.Background(), testDatabaseURL(t))
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(pool.Close)
	server, err := New(Dependencies{
		DB:            pool,
		Redis:         redis,
		JWTSecret:     []byte("webtest-secret-0123456789abcdef0123456789"),
		AuthDefaults:  auth.Defaults{Lat: 28.6139, Lng: 77.209, RiderCapacity: 2},
		Orders:        orders.NewService(pool),
		Support:       support.NewService(pool, redis, support.Settings{}),
		SupportPerMin: perMin,
	}, Config{CookieSecure: false})
	if err != nil {
		t.Fatalf("build server: %v", err)
	}
	return server, pool
}

// supportSignup registers a customer and returns the session cookie with
// the account's email.
func supportSignup(t *testing.T, server *Server) (*http.Cookie, string) {
	t.Helper()
	email := "web-" + uuid.NewString()[:8] + "@support.test"
	recorder := doForm(t, server, http.MethodPost, "/signup", "http://example.test", url.Values{
		"name": {"Support Test"}, "email": {email}, "password": {"password123"},
	})
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("signup status = %d, want 303", recorder.Code)
	}
	cookies := recorder.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != sessionCookie {
		t.Fatalf("signup must set the session cookie, got %v", cookies)
	}
	return cookies[0], email
}

// supportUserID resolves an email to the account's id.
func supportUserID(t *testing.T, pool *pgxpool.Pool, email string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := pool.QueryRow(context.Background(),
		`SELECT id FROM users WHERE email = $1`, email).Scan(&id); err != nil {
		t.Fatalf("load user id: %v", err)
	}
	return id
}

// supportSeedRestaurant inserts one restaurant row an order can point at.
func supportSeedRestaurant(t *testing.T, pool *pgxpool.Pool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	email := "chat-restaurant-" + id.String()[:8] + "@support.test"
	ctx := context.Background()
	// two statements: pgx prepares each Exec, and a prepared statement
	// accepts only one command
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, email, password_hash, role) VALUES ($1, $2, 'x', 'restaurant')`,
		id, email); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO restaurants (id, name, lat, lng) VALUES ($1, $2, 28.61, 77.21)`,
		id, "Chat Tandoor"); err != nil {
		t.Fatalf("seed restaurant: %v", err)
	}
	return id
}

// supportSeedOrder creates one PLACED order owned by the customer.
func supportSeedOrder(t *testing.T, server *Server, customer, restaurant uuid.UUID) orders.Order {
	t.Helper()
	order, created, err := server.orders.Create(context.Background(),
		"support-"+uuid.NewString(), orders.CreateInput{
			CustomerID:   customer,
			RestaurantID: restaurant,
			Items:        []orders.Item{{Name: "Dosa", Qty: 1, Price: "120.00"}},
			Drop:         &orders.Drop{Lat: 28.61, Lng: 77.21},
		})
	if err != nil || !created {
		t.Fatalf("seed order: created=%v err=%v", created, err)
	}
	return order
}

// supportPost posts the ask form with the session cookie attached. No
// Origin header is sent, the browserless shape the CSRF guard passes.
func supportPost(t *testing.T, server *Server, cookie *http.Cookie, fields url.Values) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/support/ask", strings.NewReader(fields.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cookie != nil {
		request.AddCookie(cookie)
	}
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	return recorder
}

// TestSupportPageRedirectsAnonymous sends the anonymous visitor to the
// sign-in page with a return path.
func TestSupportPageRedirectsAnonymous(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, _ := newSupportTestServer(t, nil, 0)
	recorder := doGet(t, server, "/support", nil)
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", recorder.Code)
	}
	if location := recorder.Header().Get("Location"); location != "/signin?next=%2Fsupport" {
		t.Fatalf("location = %q, want the sign-in redirect", location)
	}
}

// TestSupportPageShowsDisclosureAndPicker covers the signed-in chat
// screen: the static disclosure bubble, the suggested chips, the htmx
// composer wiring and the order picker's newest rows.
func TestSupportPageShowsDisclosureAndPicker(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newSupportTestServer(t, nil, 0)
	cookie, email := supportSignup(t, server)
	restaurant := supportSeedRestaurant(t, pool)
	supportSeedOrder(t, server, supportUserID(t, pool, email), restaurant)

	recorder := doGet(t, server, "/support", cookie)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	body := recorder.Body.String()
	for _, want := range []string{
		"the Tomato Live assistant", "an automated helper",
		`data-fill="Where is my order?"`, `id="chat-form"`, `id="chat-ta"`,
		`hx-post="/support/ask"`, `hx-target="#chat-log"`, `hx-swap="beforeend"`,
		"Chat Tandoor", "Newest active order",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q", want)
		}
	}
}

// TestSupportAskAnswersFragment proves the happy turn: the user bubble
// echoes the question, the template answer lands with its meta chips
// and the source badge.
func TestSupportAskAnswersFragment(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newSupportTestServer(t, nil, 0)
	cookie, email := supportSignup(t, server)
	restaurant := supportSeedRestaurant(t, pool)
	supportSeedOrder(t, server, supportUserID(t, pool, email), restaurant)

	recorder := supportPost(t, server, cookie, url.Values{"question": {"Where is my order?"}})
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	for _, want := range []string{
		"Where is my order?",
		"waiting for the payment to be confirmed",
		`class="chat-meta"`, "Order ", "Placed", "Not late",
		`class="chat-badge chat-badge--template"`, "automated answer",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q", want)
		}
	}
}

// TestSupportAskNoOrdersStillAnswers: a customer without orders still
// gets a 200 turn — the honest no-orders answer, without meta chips.
func TestSupportAskNoOrdersStillAnswers(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, _ := newSupportTestServer(t, nil, 0)
	cookie, _ := supportSignup(t, server)
	recorder := supportPost(t, server, cookie, url.Values{"question": {"Where is my order?"}})
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	body := recorder.Body.String()
	if !strings.Contains(body, "You have no orders yet") {
		t.Fatalf("body missing the no-orders answer")
	}
	if strings.Contains(body, `class="chat-meta"`) {
		t.Fatalf("no-order answers must not show meta chips")
	}
}

// TestSupportAskValidation covers the two question bounds and an
// unreadable order reference; each is a 400 error bubble.
func TestSupportAskValidation(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, _ := newSupportTestServer(t, nil, 0)
	cookie, _ := supportSignup(t, server)

	empty := supportPost(t, server, cookie, url.Values{"question": {"   "}})
	if empty.Code != http.StatusBadRequest {
		t.Fatalf("empty question status = %d, want 400", empty.Code)
	}
	if !strings.Contains(empty.Body.String(), "Enter a message between 1 and 2000 characters.") {
		t.Fatalf("empty question missing the length message")
	}

	long := supportPost(t, server, cookie, url.Values{"question": {strings.Repeat("x", 2001)}})
	if long.Code != http.StatusBadRequest {
		t.Fatalf("long question status = %d, want 400", long.Code)
	}
	if !strings.Contains(long.Body.String(), "Enter a message between 1 and 2000 characters.") {
		t.Fatalf("long question missing the length message")
	}

	badOrder := supportPost(t, server, cookie, url.Values{
		"question": {"Where is my order?"}, "order_id": {"not-a-uuid"},
	})
	if badOrder.Code != http.StatusBadRequest {
		t.Fatalf("bad order id status = %d, want 400", badOrder.Code)
	}
	if !strings.Contains(badOrder.Body.String(), "pick one from the list") {
		t.Fatalf("bad order id missing the picker message")
	}
}

// TestSupportAskForeignOrderForbidden: naming another customer's order
// is the API's own 403, as a chat bubble.
func TestSupportAskForeignOrderForbidden(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newSupportTestServer(t, nil, 0)
	cookie, _ := supportSignup(t, server)
	_, otherEmail := supportSignup(t, server)
	restaurant := supportSeedRestaurant(t, pool)
	order := supportSeedOrder(t, server, supportUserID(t, pool, otherEmail), restaurant)

	recorder := supportPost(t, server, cookie, url.Values{
		"question": {"Where is my order?"}, "order_id": {order.ID.String()},
	})
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", recorder.Code)
	}
	if !strings.Contains(recorder.Body.String(), "yours to ask about") {
		t.Fatalf("body missing the foreign-order message")
	}
}

// TestSupportAskBlocksCrossOrigin proves the shared CSRF guard covers
// the chat's form endpoint too.
func TestSupportAskBlocksCrossOrigin(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, _ := newSupportTestServer(t, nil, 0)
	fields := url.Values{"question": {"Where is my order?"}}

	// the attacker's page posts from evil.example at example.test
	request := httptest.NewRequest(http.MethodPost, "/support/ask", strings.NewReader(fields.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Host = "example.test"
	request.Header.Set("Origin", "https://evil.example")
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("cross-origin status = %d, want 403", recorder.Code)
	}

	same := supportPost(t, server, nil, fields)
	if same.Code == http.StatusForbidden {
		t.Fatalf("browserless POST must not be CSRF-blocked")
	}
}

// TestSupportAskRateLimited 429s past the per-user window, with a
// Retry-After header and the wait message inside the bubble.
func TestSupportAskRateLimited(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	addr := firstSetEnv("TEST_WEBAPP_REDIS_ADDR", "REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set; skipping web support rate limit test")
	}
	client := goredis.NewClient(&goredis.Options{Addr: addr, DB: rateLimitDB(t)})
	if err := client.FlushDB(context.Background()).Err(); err != nil {
		t.Fatalf("flush test redis: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	server, _ := newSupportTestServer(t, client, 2)
	cookie, _ := supportSignup(t, server)
	fields := url.Values{"question": {"Where is my order?"}}
	for i := 0; i < 3; i++ {
		recorder := supportPost(t, server, cookie, fields)
		if i < 2 {
			if recorder.Code == http.StatusTooManyRequests {
				t.Fatalf("attempt %d hit the limit too early", i)
			}
			continue
		}
		if recorder.Code != http.StatusTooManyRequests {
			t.Fatalf("attempt %d status = %d, want 429", i, recorder.Code)
		}
		if recorder.Header().Get("Retry-After") == "" {
			t.Fatalf("429 missing Retry-After")
		}
		if !strings.Contains(recorder.Body.String(), "Too many messages") {
			t.Fatalf("429 body missing the wait message")
		}
	}
}
