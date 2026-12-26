package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/auth"
)

// newRateLimitServer builds a unit server with the limiter wired to a
// real Redis on its own logical database, so the counters the tests
// spend are isolated from the other harnesses' traffic.
func newRateLimitServer(t *testing.T, limits RateLimits) (*Server, *goredis.Client) {
	t.Helper()
	addr := firstSetEnv("TEST_HTTPAPI_REDIS_ADDR", "TEST_REDIS_ADDR", "REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set; skipping rate limit test")
	}
	client := goredis.NewClient(&goredis.Options{Addr: addr, DB: 9})
	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Skipf("Redis at %s is unavailable; skipping: %v", addr, err)
	}
	if err := client.FlushDB(context.Background()).Err(); err != nil {
		t.Fatalf("flush rate-limit test Redis db 9: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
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
	addr := firstSetEnv("TEST_HTTPAPI_REDIS_ADDR", "TEST_REDIS_ADDR", "REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set; skipping rate limit test")
	}
	client := goredis.NewClient(&goredis.Options{Addr: addr, DB: 9})
	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Skipf("Redis at %s is unavailable; skipping: %v", addr, err)
	}
	t.Cleanup(func() { _ = client.Close() })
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
