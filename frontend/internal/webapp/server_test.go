package webapp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/platform/postgres"
)

// testDatabaseURL returns the integration database or skips the test.
func testDatabaseURL(t *testing.T) string {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database test")
	}
	return databaseURL
}

// newTestServer builds a server against the integration database and
// returns it with its pool for direct SQL checks.
func newTestServer(t *testing.T, redis *goredis.Client, mutate func(*Config)) (*Server, *pgxpool.Pool) {
	t.Helper()
	pool, err := postgres.Open(context.Background(), testDatabaseURL(t))
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(pool.Close)
	cfg := Config{CookieSecure: false}
	if mutate != nil {
		mutate(&cfg)
	}
	server, err := New(Dependencies{
		DB:           pool,
		Redis:        redis,
		JWTSecret:    []byte("webtest-secret-0123456789abcdef0123456789"),
		AuthDefaults: auth.Defaults{Lat: 28.6139, Lng: 77.209, RiderCapacity: 2},
	}, cfg)
	if err != nil {
		t.Fatalf("build server: %v", err)
	}
	return server, pool
}

// doForm posts a form to the server's router and returns the response.
// A given origin is made same-origin by aligning the request Host, the
// way a real browser's same-origin POST would be.
func doForm(t *testing.T, server *Server, method, path, origin string, fields url.Values) *httptest.ResponseRecorder {
	t.Helper()
	var body *strings.Reader
	if fields == nil {
		body = strings.NewReader("")
	} else {
		body = strings.NewReader(fields.Encode())
	}
	request := httptest.NewRequest(method, path, body)
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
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

// doGet performs a plain GET, optionally carrying a cookie.
func doGet(t *testing.T, server *Server, path string, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	if cookie != nil {
		request.AddCookie(cookie)
	}
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	return recorder
}

// fetchRole reads the account's role straight from the database.
func fetchRole(t *testing.T, pool *pgxpool.Pool, email string) string {
	t.Helper()
	var role string
	err := pool.QueryRow(context.Background(),
		`SELECT role FROM users WHERE email = $1`, email).Scan(&role)
	if err != nil {
		t.Fatalf("load role for %q: %v", email, err)
	}
	return role
}

// TestWebSignupCreatesOnlyCustomers proves registration on the web makes
// a customer even when a foreign role is smuggled into the form.
func TestWebSignupCreatesOnlyCustomers(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newTestServer(t, nil, nil)
	email := "web-" + uuid.NewString()[:8] + "@signup.test"

	recorder := doForm(t, server, http.MethodPost, "/signup", "http://example.test", url.Values{
		"name": {"Web Signup"}, "email": {email}, "password": {"password123"},
		"role": {"admin"}, "next": {"/"},
	})
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("signup status = %d, want 303 (%s)", recorder.Code, recorder.Body.String())
	}
	if role := fetchRole(t, pool, email); role != "customer" {
		t.Fatalf("role = %q, want customer", role)
	}
	cookies := recorder.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != sessionCookie {
		t.Fatalf("signup must set the session cookie, got %v", cookies)
	}
	if !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie flags wrong: %+v", cookies[0])
	}
}

// TestWebSignupValidationErrors re-renders with a summary and inline
// field errors, preserving what the customer typed.
func TestWebSignupValidationErrors(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, _ := newTestServer(t, nil, nil)
	recorder := doForm(t, server, http.MethodPost, "/signup", "http://example.test", url.Values{
		"name": {strings.Repeat("x", 201)}, "email": {"not-an-email"}, "password": {"short"},
	})
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", recorder.Code)
	}
	body := recorder.Body.String()
	for _, want := range []string{"There is a problem", "not-an-email"} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q", want)
		}
	}
}

// TestWebSignupDuplicateEmail answers 409 with a field error.
func TestWebSignupDuplicateEmail(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, _ := newTestServer(t, nil, nil)
	email := "web-" + uuid.NewString()[:8] + "@dup.test"
	fields := url.Values{"name": {"Dup"}, "email": {email}, "password": {"password123"}}
	first := doForm(t, server, http.MethodPost, "/signup", "http://example.test", fields)
	if first.Code != http.StatusSeeOther {
		t.Fatalf("first signup status = %d, want 303", first.Code)
	}
	second := doForm(t, server, http.MethodPost, "/signup", "http://example.test", fields)
	if second.Code != http.StatusConflict {
		t.Fatalf("second signup status = %d, want 409", second.Code)
	}
	if !strings.Contains(second.Body.String(), "already registered") {
		t.Fatalf("second signup missing the taken-email message")
	}
}

// TestWebSigninWrongPassword re-renders 401 without leaking the password.
func TestWebSigninWrongPassword(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, _ := newTestServer(t, nil, nil)
	email := "web-" + uuid.NewString()[:8] + "@signin.test"
	doForm(t, server, http.MethodPost, "/signup", "http://example.test", url.Values{
		"name": {"Sign In"}, "email": {email}, "password": {"password123"},
	})
	recorder := doForm(t, server, http.MethodPost, "/signin", "http://example.test", url.Values{
		"email": {email}, "password": {"wrong-password"},
	})
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", recorder.Code)
	}
	if !strings.Contains(recorder.Body.String(), "not right") {
		t.Fatalf("body missing the failure message")
	}
	if strings.Contains(recorder.Body.String(), "password123") {
		t.Fatalf("body leaks the password")
	}
}

// TestWebSigninHappyPathFollowsNext signs in and returns to ?next=.
func TestWebSigninHappyPathFollowsNext(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, _ := newTestServer(t, nil, nil)
	email := "web-" + uuid.NewString()[:8] + "@next.test"
	doForm(t, server, http.MethodPost, "/signup", "http://example.test", url.Values{
		"name": {"Next"}, "email": {email}, "password": {"password123"},
	})
	recorder := doForm(t, server, http.MethodPost, "/signin", "http://example.test", url.Values{
		"email": {email}, "password": {"password123"}, "next": {"/orders"},
	})
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", recorder.Code)
	}
	if location := recorder.Header().Get("Location"); location != "/orders" {
		t.Fatalf("location = %q, want /orders", location)
	}
}

// TestWebSignoutClearsTheCookie expires the session on POST.
func TestWebSignoutClearsTheCookie(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, _ := newTestServer(t, nil, nil)
	recorder := doForm(t, server, http.MethodPost, "/signout", "http://example.test", nil)
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", recorder.Code)
	}
	cookies := recorder.Result().Cookies()
	if len(cookies) != 1 || cookies[0].MaxAge >= 0 {
		t.Fatalf("signout must expire the cookie, got %v", cookies)
	}
}

// TestWebAdminGate covers the three /admin outcomes: anonymous redirect,
// customer 403, admin 200.
func TestWebAdminGate(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newTestServer(t, nil, nil)

	anonymous := doGet(t, server, "/admin", nil)
	if anonymous.Code != http.StatusSeeOther {
		t.Fatalf("anonymous status = %d, want 303", anonymous.Code)
	}
	if location := anonymous.Header().Get("Location"); !strings.HasPrefix(location, "/admin/login?next=") {
		t.Fatalf("anonymous location = %q", location)
	}

	email := "web-" + uuid.NewString()[:8] + "@cust.test"
	signup := doForm(t, server, http.MethodPost, "/signup", "http://example.test", url.Values{
		"name": {"Cust"}, "email": {email}, "password": {"password123"},
	})
	customerCookie := signup.Result().Cookies()[0]

	if customer := doGet(t, server, "/admin", customerCookie); customer.Code != http.StatusForbidden {
		t.Fatalf("customer on /admin status = %d, want 403", customer.Code)
	}

	adminEmail := "web-admin-" + uuid.NewString()[:8] + "@admin.test"
	if err := auth.EnsureAdmin(context.Background(), pool, adminEmail, "admin-password-1234"); err != nil {
		t.Fatalf("seed admin: %v", err)
	}
	adminLogin := doForm(t, server, http.MethodPost, "/admin/login", "http://example.test", url.Values{
		"email": {adminEmail}, "password": {"admin-password-1234"},
	})
	if adminLogin.Code != http.StatusSeeOther {
		t.Fatalf("admin login status = %d, want 303", adminLogin.Code)
	}
	adminCookie := adminLogin.Result().Cookies()[0]
	if admin := doGet(t, server, "/admin", adminCookie); admin.Code != http.StatusOK {
		t.Fatalf("admin status = %d, want 200", admin.Code)
	}
}

// TestWebAdminLoginRefusesCustomers rejects a valid non-admin account
// without setting the cookie.
func TestWebAdminLoginRefusesCustomers(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, _ := newTestServer(t, nil, nil)
	email := "web-" + uuid.NewString()[:8] + "@notadmin.test"
	doForm(t, server, http.MethodPost, "/signup", "http://example.test", url.Values{
		"name": {"Not Admin"}, "email": {email}, "password": {"password123"},
	})
	recorder := doForm(t, server, http.MethodPost, "/admin/login", "http://example.test", url.Values{
		"email": {email}, "password": {"password123"},
	})
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", recorder.Code)
	}
	if cookies := recorder.Result().Cookies(); len(cookies) != 0 {
		t.Fatalf("non-admin login must not set a cookie, got %v", cookies)
	}
}

// TestWebCSRFBlocksCrossOriginPosts proves the guard: a cross-origin
// Origin (Host differs) is 403, a same-origin Origin passes, a browserless
// request (no Origin) passes.
func TestWebCSRFBlocksCrossOriginPosts(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, _ := newTestServer(t, nil, nil)
	fields := url.Values{"email": {"a@b.test"}, "password": {"password123"}}

	// the attacker's page posts from evil.example to example.test
	request := httptest.NewRequest(http.MethodPost, "/signin", strings.NewReader(fields.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Host = "example.test"
	request.Header.Set("Origin", "https://evil.example")
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("cross-origin status = %d, want 403", recorder.Code)
	}

	same := doForm(t, server, http.MethodPost, "/signin", "http://example.test", fields)
	if same.Code == http.StatusForbidden {
		t.Fatalf("same-origin POST must not be CSRF-blocked")
	}
	bare := doForm(t, server, http.MethodPost, "/signin", "", fields)
	if bare.Code == http.StatusForbidden {
		t.Fatalf("browserless POST must not be CSRF-blocked")
	}
}

// TestWebHomeServesStaticAndPages sanity-checks the public surface.
func TestWebHomeServesStaticAndPages(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, _ := newTestServer(t, nil, nil)
	for _, path := range []string{"/", "/signin", "/signup", "/admin/login",
		"/static/css/app.css", "/static/lib/htmx.min.js",
		"/static/assets/gopher-chef.webp", "/static/fonts/manrope-latin.woff2"} {
		if recorder := doGet(t, server, path, nil); recorder.Code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200", path, recorder.Code)
		}
	}
	if recorder := doGet(t, server, "/no-such-page", nil); recorder.Code != http.StatusNotFound {
		t.Fatalf("404 page status = %d, want 404", recorder.Code)
	}
}

// rateLimitDBs mirrors the API test suite's per-test logical database so
// parallel web rate-limit tests never share one counter set.
var (
	rateLimitDBMu    sync.Mutex
	rateLimitDBNext  = 9
	rateLimitDBNames = map[string]int{}
)

func rateLimitDB(t *testing.T) int {
	rateLimitDBMu.Lock()
	defer rateLimitDBMu.Unlock()
	if db, ok := rateLimitDBNames[t.Name()]; ok {
		return db
	}
	db := rateLimitDBNext
	rateLimitDBNext--
	if db < 1 {
		t.Fatalf("more distinct web rate-limit tests than spare Redis databases")
	}
	rateLimitDBNames[t.Name()] = db
	return db
}

// TestWebLoginRateLimit 429s past the configured window, with Retry-After.
func TestWebLoginRateLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	addr := firstSetEnv("TEST_WEBAPP_REDIS_ADDR", "REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set; skipping web rate limit test")
	}
	client := goredis.NewClient(&goredis.Options{Addr: addr, DB: rateLimitDB(t)})
	if err := client.FlushDB(context.Background()).Err(); err != nil {
		t.Fatalf("flush test redis: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	server, _ := newTestServer(t, client, func(cfg *Config) {
		cfg.LoginPerMin = 2
		cfg.RegisterPerMin = 0
	})
	fields := url.Values{"email": {"rate@limit.test"}, "password": {"password123"}}
	for i := 0; i < 3; i++ {
		recorder := doForm(t, server, http.MethodPost, "/signin", "http://example.test", fields)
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
		if !strings.Contains(recorder.Body.String(), "Too many attempts") {
			t.Fatalf("429 body missing the wait message")
		}
	}
}

// firstSetEnv returns the first set environment variable, empty if none.
func firstSetEnv(names ...string) string {
	for _, name := range names {
		if v := os.Getenv(name); v != "" {
			return v
		}
	}
	return ""
}
