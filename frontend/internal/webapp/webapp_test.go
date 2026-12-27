package webapp

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

// httptestRecorder is a shorthand recorder for cookie unit tests.
func httptestRecorder() *httptest.ResponseRecorder {
	return httptest.NewRecorder()
}

func TestLoadWebConfigDefaults(t *testing.T) {
	t.Setenv("WEB_ADDR", "")
	t.Setenv("WEB_COOKIE_SECURE", "")
	cfg, err := LoadWebConfig()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Addr != ":8081" {
		t.Fatalf("addr = %q, want :8081", cfg.Addr)
	}
	if !cfg.CookieSecure {
		t.Fatalf("cookie secure default = false, want true")
	}
}

func TestLoadWebConfigOverrides(t *testing.T) {
	t.Setenv("WEB_ADDR", "127.0.0.1:8082")
	t.Setenv("WEB_COOKIE_SECURE", "false")
	cfg, err := LoadWebConfig()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Addr != "127.0.0.1:8082" {
		t.Fatalf("addr = %q", cfg.Addr)
	}
	if cfg.CookieSecure {
		t.Fatalf("cookie secure = true, want the override false")
	}
}

func TestLoadWebConfigRejectsBadSecureFlag(t *testing.T) {
	t.Setenv("WEB_COOKIE_SECURE", "maybe")
	if _, err := LoadWebConfig(); err == nil {
		t.Fatalf("bad WEB_COOKIE_SECURE must fail to load")
	}
}

func TestSafeNext(t *testing.T) {
	cases := map[string]string{
		"":            "/",
		"/orders/123": "/orders/123",
		// an open redirect must never smuggle a foreign URL through
		"https://evil.example": "/",
		"//evil.example":       "/",
		"/\\evil":              "/",
		"evil":                 "/",
	}
	for input, want := range cases {
		if got := safeNext("/", input); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestRealIPHonoursTrustedProxiesOnly(t *testing.T) {
	proxy, err := netip.ParsePrefix("10.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	trusted := []netip.Prefix{proxy}

	same := &http.Request{RemoteAddr: "10.0.0.5:1234", Header: http.Header{}}
	same.Header.Set("X-Forwarded-For", "203.0.113.7, 10.0.0.9")
	if got := realIP(trusted, same); got != "203.0.113.7" {
		t.Fatalf("trusted proxy forwarded ip = %q, want 203.0.113.7", got)
	}

	untrusted := &http.Request{RemoteAddr: "192.0.2.5:1234", Header: http.Header{}}
	untrusted.Header.Set("X-Forwarded-For", "203.0.113.7")
	if got := realIP(trusted, untrusted); got != "192.0.2.5" {
		t.Fatalf("untrusted peer forwarded ip = %q, want the peer itself", got)
	}

	if got := realIP(nil, same); got != "10.0.0.5" {
		t.Fatalf("empty trust list ip = %q, want the peer", got)
	}
}

func TestSessionCookieShape(t *testing.T) {
	recorder := httptestRecorder()
	setSessionCookie(recorder, "token-value", true)
	cookies := recorder.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("cookies = %d, want 1", len(cookies))
	}
	c := cookies[0]
	if c.Name != sessionCookie {
		t.Fatalf("name = %q", c.Name)
	}
	if !c.HttpOnly || !c.Secure {
		t.Fatalf("cookie flags: HttpOnly=%v Secure=%v, want both", c.HttpOnly, c.Secure)
	}
	if c.SameSite != http.SameSiteLaxMode {
		t.Fatalf("SameSite = %v, want Lax", c.SameSite)
	}
	if c.Domain != "" {
		t.Fatalf("Domain = %q, want empty (host-only)", c.Domain)
	}
	if c.MaxAge != sessionCookieMaxAge {
		t.Fatalf("MaxAge = %d, want %d", c.MaxAge, sessionCookieMaxAge)
	}
}

func TestSessionCookieInsecureMode(t *testing.T) {
	recorder := httptestRecorder()
	setSessionCookie(recorder, "token-value", false)
	if c := recorder.Result().Cookies()[0]; c.Secure {
		t.Fatalf("Secure flag set in insecure mode")
	}
}

func TestClearSessionCookieExpires(t *testing.T) {
	recorder := httptestRecorder()
	clearSessionCookie(recorder, true)
	if c := recorder.Result().Cookies()[0]; c.MaxAge >= 0 {
		t.Fatalf("clear MaxAge = %d, want negative", c.MaxAge)
	}
}

func TestFormDataHasErrors(t *testing.T) {
	if (FormData{}).HasErrors() {
		t.Fatalf("empty form reports errors")
	}
	if !(FormData{General: "boom"}).HasErrors() {
		t.Fatalf("general error not reported")
	}
	if !(FormData{Errors: map[string]string{"email": "bad"}}).HasErrors() {
		t.Fatalf("field error not reported")
	}
}

func TestValidEmail(t *testing.T) {
	valid := []string{"a@b.in", "First.Last+tag@sub.example.com"}
	invalid := []string{"", "no-at", "a@b", "a @b.in", "a@b .in"}
	for _, email := range valid {
		if !validEmail(email) {
			t.Errorf("validEmail(%q) = false", email)
		}
	}
	for _, email := range invalid {
		if validEmail(email) {
			t.Errorf("validEmail(%q) = true", email)
		}
	}
}
