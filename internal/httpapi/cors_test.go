package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/quantadude/tomato/internal/auth"
)

// the deployment's two browser hosts: the API and the app subdomain
var deployedOrigins = []string{"https://roop-dev.space", "https://app.roop-dev.space"}

func newCORSServer(origins ...string) *Server {
	return NewServer(Dependencies{
		JWTSecret:      []byte(unitTestSecret),
		AllowedOrigins: origins,
		Defaults:       auth.Defaults{Lat: 28.6139, Lng: 77.209, RiderCapacity: 2},
	})
}

// doCORS performs a request with an Origin header against the server.
func doCORS(t *testing.T, server *Server, method, path, origin string, preflightMethod string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, nil)
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	if preflightMethod != "" {
		request.Header.Set("Access-Control-Request-Method", preflightMethod)
		request.Header.Set("Access-Control-Request-Headers", "authorization, content-type")
	}
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	return recorder
}

func TestCORSAllowsBothDeployedOrigins(t *testing.T) {
	t.Parallel()
	server := newCORSServer(deployedOrigins...)

	for _, origin := range deployedOrigins {
		recorder := doCORS(t, server, http.MethodGet, "/healthz", origin, "")
		if recorder.Code != http.StatusOK {
			t.Fatalf("origin %s: status = %d, want %d", origin, recorder.Code, http.StatusOK)
		}
		if got := recorder.Header().Get("Access-Control-Allow-Origin"); got != origin {
			t.Fatalf("origin %s: allow-origin = %q, want the origin echoed", origin, got)
		}
		if got := recorder.Header().Get("Vary"); !strings.Contains(got, "Origin") {
			t.Fatalf("origin %s: vary = %q, want Origin", origin, got)
		}
		if got := recorder.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
			t.Fatalf("origin %s: allow-credentials = %q, want true", origin, got)
		}
	}
}

func TestCORSRefusesForeignOrigins(t *testing.T) {
	t.Parallel()
	server := newCORSServer(deployedOrigins...)

	// the request still runs: CORS is a read permission, not an access gate
	recorder := doCORS(t, server, http.MethodGet, "/healthz", "https://evil.example", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: CORS must not block the request itself", recorder.Code, http.StatusOK)
	}
	if got := recorder.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("allow-origin = %q, want empty for a foreign origin", got)
	}
	if got := recorder.Header().Get("Vary"); !strings.Contains(got, "Origin") {
		t.Fatalf("vary = %q, want Origin even when refused", got)
	}
}

func TestCORSPreflightIsAnsweredByTheMiddleware(t *testing.T) {
	t.Parallel()
	server := newCORSServer(deployedOrigins...)

	for _, tc := range []struct {
		origin string
		allow  bool
	}{
		{"https://app.roop-dev.space", true},
		{"https://roop-dev.space", true},
		{"https://evil.example", false},
	} {
		recorder := doCORS(t, server, http.MethodOptions, "/api/auth/login", tc.origin, http.MethodPost)
		// the route only registers POST: reaching it with OPTIONS would 405
		if recorder.Code != http.StatusNoContent {
			t.Fatalf("origin %s: status = %d, want %d", tc.origin, recorder.Code, http.StatusNoContent)
		}
		if recorder.Body.Len() != 0 {
			t.Fatalf("origin %s: preflight body = %q, want empty", tc.origin, recorder.Body.String())
		}
		acao := recorder.Header().Get("Access-Control-Allow-Origin")
		if tc.allow && acao != tc.origin {
			t.Fatalf("origin %s: allow-origin = %q, want the origin echoed", tc.origin, acao)
		}
		if !tc.allow && acao != "" {
			t.Fatalf("origin %s: allow-origin = %q, want empty", tc.origin, acao)
		}
		if !tc.allow {
			continue
		}
		if got := recorder.Header().Get("Access-Control-Allow-Methods"); got != corsMethods {
			t.Fatalf("allow-methods = %q, want %q", got, corsMethods)
		}
		if got := recorder.Header().Get("Access-Control-Allow-Headers"); got != corsHeaders {
			t.Fatalf("allow-headers = %q, want %q", got, corsHeaders)
		}
		if got := recorder.Header().Get("Access-Control-Max-Age"); got != corsMaxAge {
			t.Fatalf("max-age = %q, want %q", got, corsMaxAge)
		}
		if got := recorder.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
			t.Fatalf("allow-credentials = %q, want true", got)
		}
	}
}

func TestCORSPlainOptionsFallsThroughToMethodNotAllowed(t *testing.T) {
	t.Parallel()
	server := newCORSServer(deployedOrigins...)

	// an actual OPTIONS, not a preflight: no browser headers, so chi answers
	recorder := doCORS(t, server, http.MethodOptions, "/healthz", "https://app.roop-dev.space", "")
	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusMethodNotAllowed)
	}
	if body := decodeErrorEnvelope(t, recorder); body.Code != "method_not_allowed" {
		t.Fatalf("code = %q, want method_not_allowed", body.Code)
	}
	if got := recorder.Header().Get("Access-Control-Allow-Origin"); got != "https://app.roop-dev.space" {
		t.Fatalf("allow-origin = %q, want the allowed origin on the 405", got)
	}
}

func TestCORSHeadersSurviveErrorEnvelopes(t *testing.T) {
	t.Parallel()
	server := newCORSServer(deployedOrigins...)

	recorder := doCORS(t, server, http.MethodGet, "/api/me", "https://app.roop-dev.space", "")
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}
	if got := recorder.Header().Get("Access-Control-Allow-Origin"); got != "https://app.roop-dev.space" {
		t.Fatalf("allow-origin = %q, want the allowed origin on the error envelope", got)
	}
}

func TestCORSNormalizesLiberalOriginSpellings(t *testing.T) {
	t.Parallel()
	server := newCORSServer(deployedOrigins...)

	for _, spelling := range []string{
		"https://app.roop-dev.space/",
		"HTTPS://APP.ROOP-DEV.SPACE",
		"  https://app.roop-dev.space ",
	} {
		recorder := doCORS(t, server, http.MethodGet, "/healthz", spelling, "")
		if got := recorder.Header().Get("Access-Control-Allow-Origin"); got != "https://app.roop-dev.space" {
			t.Fatalf("origin %q: allow-origin = %q, want the canonical echo", spelling, got)
		}
	}
}

func TestNoCORSMiddlewareWithoutOrigins(t *testing.T) {
	t.Parallel()
	// the shape every other test builds: no origins, no CORS headers
	server := newUnitServer(false)

	recorder := doCORS(t, server, http.MethodGet, "/healthz", "https://app.roop-dev.space", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusOK)
	}
	if got := recorder.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("allow-origin = %q, want empty without an allowlist", got)
	}
	if got := recorder.Header().Get("Vary"); strings.Contains(got, "Origin") {
		t.Fatalf("vary = %q, want no Origin vary without an allowlist", got)
	}
}
