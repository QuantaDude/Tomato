package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"sync"
	"testing"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/platform/postgres"
)

// rateLimitDBs maps each test name to its own logical database: a shared
// one with per-test FlushDB calls resets another test's counters mid-run,
// and name-keyed reuse keeps -count reruns inside their own slot.
var (
	rateLimitDBMu    sync.Mutex
	rateLimitDBNext  = 9
	rateLimitDBNames = map[string]int{}
)

// rateLimitDB hands the calling test its own database, counting down
// from 9; db 0 is never touched by any harness, and repeats of the
// same test name reuse their number instead of spending a new one.
func rateLimitDB(t *testing.T) int {
	rateLimitDBMu.Lock()
	defer rateLimitDBMu.Unlock()
	if db, ok := rateLimitDBNames[t.Name()]; ok {
		return db
	}
	db := rateLimitDBNext
	rateLimitDBNext--
	if db < 1 {
		t.Fatalf("more distinct rate-limit tests than spare Redis databases (9 down to 1)")
	}
	rateLimitDBNames[t.Name()] = db
	return db
}

// openRateLimitRedis connects to a fresh per-test database and flushes
// it, so every test starts from a clean slate without touching any
// other test's counters.
func openRateLimitRedis(t *testing.T) *goredis.Client {
	t.Helper()
	addr := firstSetEnv("TEST_HTTPAPI_REDIS_ADDR", "TEST_REDIS_ADDR", "REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set; skipping rate limit test")
	}
	db := rateLimitDB(t)
	client := goredis.NewClient(&goredis.Options{Addr: addr, DB: db})
	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Skipf("Redis at %s is unavailable; skipping: %v", addr, err)
	}
	if err := client.FlushDB(context.Background()).Err(); err != nil {
		t.Fatalf("flush rate-limit test Redis db %d: %v", db, err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// newRateLimitServer builds a unit server with the limiter wired to a
// real Redis on its own logical database, so the counters the tests
// spend are isolated from the other harnesses' traffic.
func newRateLimitServer(t *testing.T, limits RateLimits) (*Server, *goredis.Client) {
	t.Helper()
	client := openRateLimitRedis(t)
	server := NewServer(Dependencies{
		JWTSecret:  []byte(unitTestSecret),
		Redis:      client,
		Defaults:   auth.Defaults{Lat: 28.6139, Lng: 77.209, RiderCapacity: 2},
		RateLimits: limits,
	})
	return server, client
}

// meRequests fires n authenticated GET /api/me calls for one subject.
func meRequests(t *testing.T, server *Server, token string, n int) []int {
	t.Helper()
	codes := make([]int, 0, n)
	for i := 0; i < n; i++ {
		recorder := doJSON(t, server, http.MethodGet, "/api/me", token, "")
		codes = append(codes, recorder.Code)
	}
	return codes
}

func TestUserRateLimitAnswers429WithRetryAfterPastTheLimit(t *testing.T) {
	t.Parallel()
	server, _ := newRateLimitServer(t, RateLimits{
		Enabled:    true,
		UserPerSec: 2,
	})
	token := issueUnitToken(t, newUUIDString(), auth.RoleCustomer)

	codes := meRequests(t, server, token, 3)
	if codes[0] != http.StatusOK || codes[1] != http.StatusOK {
		t.Fatalf("first two answers = %v, want 200s inside the window", codes[:2])
	}
	if codes[2] != http.StatusTooManyRequests {
		t.Fatalf("third answer = %d, want 429", codes[2])
	}

	// the standard envelope, not a bare status
	request := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", recorder.Code)
	}
	body := decodeErrorEnvelope(t, recorder)
	if body.Code != "rate_limited" {
		t.Fatalf("error code = %q, want rate_limited", body.Code)
	}
	if retry := recorder.Header().Get("Retry-After"); retry == "" {
		t.Fatal("the 429 carries no Retry-After header")
	}

	// one user's window never spends another's budget
	other := issueUnitToken(t, newUUIDString(), auth.RoleCustomer)
	if codes := meRequests(t, server, other, 1); codes[0] != http.StatusOK {
		t.Fatalf("another user's answer = %d, want 200", codes[0])
	}
}

func TestRiderRoutesCarryTheirOwnGenerousScope(t *testing.T) {
	t.Parallel()
	server, _ := newRateLimitServer(t, RateLimits{
		Enabled:     true,
		RiderPerSec: 3,
		UserPerSec:  100,
	})
	rider := newUUIDString()
	token := issueUnitToken(t, rider, auth.RoleRider)
	path := "/api/riders/" + rider + "/offers"

	// the rider scope counts its own window: three pass, the fourth 429s
	for i := 0; i < 3; i++ {
		recorder := doJSON(t, server, http.MethodGet, path, token, "")
		if recorder.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d inside the rider limit was refused", i+1)
		}
	}
	recorder := doJSON(t, server, http.MethodGet, path, token, "")
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("rider request past its own limit answered %d, want 429", recorder.Code)
	}
}

func TestRateLimitOffGivesTodaysBehaviour(t *testing.T) {
	t.Parallel()
	// the switch off: no 429 may appear no matter how small the (dead)
	// configured budgets are, because the limiter is never built
	server, _ := newRateLimitServer(t, RateLimits{
		Enabled:     false,
		UserPerSec:  1,
		RiderPerSec: 1,
	})
	token := issueUnitToken(t, newUUIDString(), auth.RoleCustomer)
	codes := meRequests(t, server, token, 5)
	for i, code := range codes {
		if code == http.StatusTooManyRequests {
			t.Fatalf("request %d answered 429 with limiting off", i+1)
		}
	}
}

func TestRateLimitFailsOpenWhenRedisIsUnreachable(t *testing.T) {
	t.Parallel()
	dead := goredis.NewClient(&goredis.Options{Addr: "127.0.0.1:1", DB: 9})
	t.Cleanup(func() { _ = dead.Close() })
	server := NewServer(Dependencies{
		JWTSecret:  []byte(unitTestSecret),
		Redis:      dead,
		Defaults:   auth.Defaults{Lat: 28.6139, Lng: 77.209, RiderCapacity: 2},
		RateLimits: RateLimits{Enabled: true, UserPerSec: 1},
	})
	token := issueUnitToken(t, newUUIDString(), auth.RoleCustomer)
	codes := meRequests(t, server, token, 4)
	for i, code := range codes {
		if code == http.StatusTooManyRequests {
			t.Fatalf("request %d was refused while the store is down", i+1)
		}
	}
}

func TestRegisterIsLimitedPerIP(t *testing.T) {
	t.Parallel()
	server, _ := newRateLimitServer(t, RateLimits{
		Enabled:        true,
		RegisterPerMin: 2,
	})
	body := `{"email":"rate@limit.test","password":"password123","role":"customer","name":"Rate"}`
	var codes []int
	for i := 0; i < 3; i++ {
		recorder := doJSON(t, server, http.MethodPost, "/api/auth/register", "", body)
		codes = append(codes, recorder.Code)
	}
	if codes[2] != http.StatusTooManyRequests {
		t.Fatalf("third register = %d, want 429 (codes %v)", codes[2], codes)
	}
	if codes[0] == http.StatusTooManyRequests || codes[1] == http.StatusTooManyRequests {
		t.Fatalf("first registers were refused: %v", codes[:2])
	}
}

func TestLoginIsLimitedPerIPAndEmail(t *testing.T) {
	t.Parallel()
	server, _ := newRateLimitServer(t, RateLimits{
		Enabled:     true,
		LoginPerMin: 2,
	})
	body := `{"email":"hammered@limit.test","password":"password123"}`

	// two attempts answer the login flow itself (401 or 500 without a
	// database), the third is the window's 429
	var codes []int
	for i := 0; i < 3; i++ {
		recorder := doJSON(t, server, http.MethodPost, "/api/auth/login", "", body)
		codes = append(codes, recorder.Code)
	}
	if codes[0] == http.StatusTooManyRequests || codes[1] == http.StatusTooManyRequests {
		t.Fatalf("first logins were refused: %v", codes)
	}
	if codes[2] != http.StatusTooManyRequests {
		t.Fatalf("third login for one email = %d, want 429 (codes %v)", codes[2], codes)
	}

	// the window is keyed by IP plus email: another account from the same
	// machine still has its own budget
	other := doJSON(t, server, http.MethodPost, "/api/auth/login", "",
		`{"email":"spared@limit.test","password":"password123"}`)
	if other.Code == http.StatusTooManyRequests {
		t.Fatal("a different email spent the first email's login budget")
	}
}

func TestRealIPHonorsForwardedForOnlyFromTrustedPeers(t *testing.T) {
	t.Parallel()
	trusted := []netip.Prefix{mustPrefix("192.0.2.0/24")}
	untrusted := []netip.Prefix{}

	cases := []struct {
		name      string
		trusted   []netip.Prefix
		remote    string
		forwarded string
		want      string
	}{
		{"no trust ignores the header", untrusted, "192.0.2.10:4242", "9.9.9.9", "192.0.2.10"},
		{"trusted peer reads the client", trusted, "192.0.2.10:4242", "9.9.9.9", "9.9.9.9"},
		{"client is the rightmost non-trusted hop", trusted, "192.0.2.10:4242",
			"1.1.1.1, 9.9.9.9", "9.9.9.9"},
		{"spoofed client is skipped when a real one follows", trusted, "192.0.2.10:4242",
			"9.9.9.9, 198.51.100.7", "198.51.100.7"},
		{"all hops trusted falls back to the peer", trusted, "192.0.2.10:4242",
			"192.0.2.4, 192.0.2.5", "192.0.2.10"},
		{"no header falls back to the peer", trusted, "192.0.2.10:4242", "", "192.0.2.10"},
	}
	for _, tc := range cases {
		request := httptest.NewRequest(http.MethodGet, "/api/me", nil)
		request.RemoteAddr = tc.remote
		if tc.forwarded != "" {
			request.Header.Set("X-Forwarded-For", tc.forwarded)
		}
		if got := realIP(tc.trusted, request); got != tc.want {
			t.Errorf("%s: realIP = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestThe429IsReadableCrossOrigin(t *testing.T) {
	t.Parallel()
	client := openRateLimitRedis(t)
	server := NewServer(Dependencies{
		JWTSecret:      []byte(unitTestSecret),
		Redis:          client,
		Defaults:       auth.Defaults{Lat: 28.6139, Lng: 77.209, RiderCapacity: 2},
		AllowedOrigins: []string{"https://app.roop-dev.space"},
		RateLimits:     RateLimits{Enabled: true, UserPerSec: 1},
	})
	token := issueUnitToken(t, newUUIDString(), auth.RoleCustomer)
	_ = meRequests(t, server, token, 2)

	request := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Origin", "https://app.roop-dev.space")
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", recorder.Code)
	}
	if origin := recorder.Header().Get("Access-Control-Allow-Origin"); origin != "https://app.roop-dev.space" {
		t.Fatalf("Allow-Origin = %q, want the allowed origin on the 429", origin)
	}
	if exposed := recorder.Header().Get("Access-Control-Expose-Headers"); exposed != "Retry-After" {
		t.Fatalf("Expose-Headers = %q, want Retry-After so the browser can read the wait", exposed)
	}
	if retry := recorder.Header().Get("Retry-After"); retry == "" {
		t.Fatal("the cross-origin 429 carries no Retry-After header")
	}
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode the 429 body: %v", err)
	}
	if envelope.Error.Code != "rate_limited" {
		t.Fatalf("429 code = %q, want rate_limited", envelope.Error.Code)
	}
}

func mustPrefix(cidr string) netip.Prefix {
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil {
		panic(err)
	}
	return prefix
}

func newUUIDString() string {
	return uuid.NewString()
}

// TestLoginLimitKeyIgnoresEmailCase (DECISIONS 90): the login window
// folds the email to lowercase exactly as Login does, so hammering one
// account through case variants still spends the one budget.
func TestLoginLimitKeyIgnoresEmailCase(t *testing.T) {
	t.Parallel()
	server, _ := newRateLimitServer(t, RateLimits{
		Enabled:     true,
		LoginPerMin: 2,
	})

	// two attempts spell the address differently; both are inside the
	// window, so neither may be refused
	first := doJSON(t, server, http.MethodPost, "/api/auth/login", "",
		`{"email":"Hammered@Limit.Test","password":"password123"}`)
	second := doJSON(t, server, http.MethodPost, "/api/auth/login", "",
		`{"email":"hammered@limit.test","password":"password123"}`)
	if first.Code == http.StatusTooManyRequests || second.Code == http.StatusTooManyRequests {
		t.Fatalf("first two mixed-case attempts = %d/%d, want no 429", first.Code, second.Code)
	}

	// a third spelling is the same account's budget: it must be spent
	third := doJSON(t, server, http.MethodPost, "/api/auth/login", "",
		`{"email":"HAMMERED@LIMIT.TEST","password":"password123"}`)
	if third.Code != http.StatusTooManyRequests {
		t.Fatalf("third mixed-case login = %d, want 429: case variants share the one window", third.Code)
	}

	// another account from the same machine keeps its own budget
	other := doJSON(t, server, http.MethodPost, "/api/auth/login", "",
		`{"email":"spared-again@limit.test","password":"password123"}`)
	if other.Code == http.StatusTooManyRequests {
		t.Fatal("a different email spent the first email's login budget")
	}
}

// TestFiftyConcurrentCreatesWithOneKeyGetNo429 (DECISIONS 90): the
// documented 100/s per-user window must fit one customer's whole
// idempotent create burst: 50 creates, one key, never 429, one order.
func TestFiftyConcurrentCreatesWithOneKeyGetNo429(t *testing.T) {
	t.Parallel()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database test")
	}
	client := openRateLimitRedis(t)

	pool, err := postgres.Open(context.Background(), databaseURL)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(pool.Close)
	provisioner := auth.NewService(pool, []byte(unitTestSecret), auth.Defaults{
		Lat: 28.61, Lng: 77.20, RiderCapacity: 2,
	})
	actors, err := provisioner.CreateActors(context.Background(), auth.ActorsInput{
		Riders: 1, Restaurants: 1, Customers: 1, Lat: 28.61, Lng: 77.20, RiderCapacity: 2,
	})
	if err != nil {
		t.Fatalf("provision actors: %v", err)
	}
	server := NewServer(Dependencies{
		DB:        pool,
		JWTSecret: []byte(unitTestSecret),
		Redis:     client,
		Defaults:  auth.Defaults{Lat: 28.6139, Lng: 77.209, RiderCapacity: 2},
		// the documented defaults: the burst must fit the window
		RateLimits: RateLimits{Enabled: true, UserPerSec: 100, RiderPerSec: 100},
	})

	body := fmt.Sprintf(`{"restaurant_id":"%s","items":[{"name":"Biryani","qty":1,"price":250.00}]}`,
		actors.Restaurants[0].ID)
	key := "burst-" + uuid.NewString()

	const calls = 50
	codes := make(chan int, calls)
	ids := make(chan string, calls)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < calls; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			request := httptest.NewRequest(http.MethodPost, "/api/orders", bytes.NewReader([]byte(body)))
			request.Header.Set("Authorization", "Bearer "+actors.Customers[0].Token)
			request.Header.Set("Idempotency-Key", key)
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			server.Handler().ServeHTTP(recorder, request)
			codes <- recorder.Code
			var order struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &order); err == nil {
				ids <- order.ID
			}
		}()
	}
	close(start)
	wg.Wait()
	close(codes)
	close(ids)

	refused, created := 0, 0
	for code := range codes {
		switch code {
		case http.StatusCreated, http.StatusOK:
			created++
		case http.StatusTooManyRequests:
			refused++
		default:
			t.Errorf("unexpected status %d", code)
		}
	}
	if refused != 0 {
		t.Fatalf("%d of the %d concurrent creates were refused with 429; the per-user window must fit the burst",
			refused, calls)
	}
	if created != calls {
		t.Fatalf("created = %d of %d", created, calls)
	}
	distinct := map[string]bool{}
	for id := range ids {
		distinct[id] = true
	}
	if len(distinct) != 1 {
		t.Fatalf("the one idempotency key produced %d distinct orders, want 1", len(distinct))
	}
}
