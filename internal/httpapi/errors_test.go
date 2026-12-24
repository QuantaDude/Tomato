package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// The single error format (ARCHITECTURE section 4) must cover the failures
// chi used to answer in plain text: unknown routes, wrong methods and panics.

func TestNotFoundReturnsErrorEnvelope(t *testing.T) {
	t.Parallel()
	server := newUnitServer(false)

	recorder := doJSON(t, server, http.MethodGet, "/api/does-not-exist", "", "")
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusNotFound)
	}
	body := decodeErrorEnvelope(t, recorder)
	if body.Code != "not_found" {
		t.Fatalf("code = %q, want not_found", body.Code)
	}
	if body.Details["request_id"] == "" || body.Details["request_id"] == nil {
		t.Fatalf("details.request_id missing: %v", body.Details)
	}
	if recorder.Header().Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("content type = %q, want the JSON envelope", recorder.Header().Get("Content-Type"))
	}
}

func TestMethodNotAllowedReturnsErrorEnvelope(t *testing.T) {
	t.Parallel()
	server := newUnitServer(false)

	recorder := doJSON(t, server, http.MethodDelete, "/healthz", "", "")
	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusMethodNotAllowed)
	}
	body := decodeErrorEnvelope(t, recorder)
	if body.Code != "method_not_allowed" {
		t.Fatalf("code = %q, want method_not_allowed", body.Code)
	}
	if body.Details["request_id"] == "" || body.Details["request_id"] == nil {
		t.Fatalf("details.request_id missing: %v", body.Details)
	}
}

// The panic test needs a route that actually panics, so it installs the same
// middleware stack on a private router and probes it.
func TestPanicReturnsErrorEnvelope(t *testing.T) {
	t.Parallel()
	server := newUnitServer(false)

	probe := chi.NewRouter()
	server.installMiddleware(probe)
	probe.Get("/boom", func(w http.ResponseWriter, _ *http.Request) {
		panic("probe panic")
	})

	request := httptest.NewRequest(http.MethodGet, "/boom", nil)
	recorder := httptest.NewRecorder()
	probe.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d (%s)", recorder.Code,
			http.StatusInternalServerError, recorder.Body.String())
	}
	body := decodeErrorEnvelope(t, recorder)
	if body.Code != "internal_error" {
		t.Fatalf("code = %q, want internal_error", body.Code)
	}
	if body.Details["request_id"] == "" || body.Details["request_id"] == nil {
		t.Fatalf("details.request_id missing: %v", body.Details)
	}
	if strings.Contains(recorder.Body.String(), "probe panic") {
		t.Fatal("panic message leaked into the response body")
	}
	// the stack went to the log, not the wire; the body is one JSON object
	var envelope struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("body is not the error envelope: %v", err)
	}
}
