package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

// chi's RealIP rewrites RemoteAddr from client-supplied X-Forwarded-For and
// X-Real-IP headers, so any client could spoof its address — which would
// poison request ids and any future rate limiting. The stack keeps the
// dial address instead; a real proxy chain belongs in front of the server.
func TestRemoteAddrIgnoresSpoofableHeaders(t *testing.T) {
	t.Parallel()
	server := newUnitServer(false)

	probe := chi.NewRouter()
	server.installMiddleware(probe)
	remoteAddrs := make(chan string, 1)
	probe.Get("/whoami", func(_ http.ResponseWriter, r *http.Request) {
		remoteAddrs <- r.RemoteAddr
	})

	for _, headers := range []map[string]string{
		{"X-Forwarded-For": "9.9.9.9"},
		{"X-Real-IP": "8.8.8.8"},
		{"X-Forwarded-For": "1.1.1.1, 2.2.2.2"},
	} {
		request := httptest.NewRequest(http.MethodGet, "/whoami", nil)
		request.RemoteAddr = "192.0.2.10:4242"
		for key, value := range headers {
			request.Header.Set(key, value)
		}
		recorder := httptest.NewRecorder()
		probe.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", recorder.Code)
		}
		if got := <-remoteAddrs; got != "192.0.2.10:4242" {
			t.Fatalf("RemoteAddr = %q with headers %v, want the dial address 192.0.2.10:4242",
				got, headers)
		}
	}
}
