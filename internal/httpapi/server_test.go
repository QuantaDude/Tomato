package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/auth"
)

const unitTestSecret = "a-development-secret-that-is-long-enough-for-tests"

func newUnitServer(evalEnabled bool) *Server {
	return NewServer(Dependencies{
		EvalEnabled: evalEnabled,
		JWTSecret:   []byte(unitTestSecret),
		Defaults:    auth.Defaults{Lat: 28.6139, Lng: 77.209, RiderCapacity: 2},
	})
}

func issueUnitToken(t *testing.T, id string, role auth.Role) string {
	t.Helper()
	token, err := auth.IssueToken([]byte(unitTestSecret), id, role, time.Minute)
	if err != nil {
		t.Fatalf("IssueToken() error = %v", err)
	}
	return token
}

func doJSON(t *testing.T, server *Server, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body == "" {
		reader = bytes.NewReader(nil)
	} else {
		reader = bytes.NewReader([]byte(body))
	}
	request := httptest.NewRequest(method, path, reader)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	return recorder
}

func decodeErrorEnvelope(t *testing.T, recorder *httptest.ResponseRecorder) errorBody {
	t.Helper()
	var envelope errorEnvelope
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode envelope: %v (body: %s)", err, recorder.Body.String())
	}
	return envelope.Error
}

func TestHealth(t *testing.T) {
	t.Parallel()
	recorder := doJSON(t, newUnitServer(false), http.MethodGet, "/healthz", "", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusOK)
	}
	if !strings.Contains(recorder.Body.String(), `"status":"ok"`) {
		t.Fatalf("unexpected body: %s", recorder.Body.String())
	}
}

func TestReadyzWithoutDependencies(t *testing.T) {
	t.Parallel()
	recorder := doJSON(t, newUnitServer(false), http.MethodGet, "/readyz", "", "")
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusServiceUnavailable)
	}
	if body := decodeErrorEnvelope(t, recorder); body.Code != "not_ready" {
		t.Fatalf("code = %q, want not_ready", body.Code)
	}
}

func TestEvalActorsDisabledByDefault(t *testing.T) {
	t.Parallel()
	recorder := doJSON(t, newUnitServer(false), http.MethodPost, "/api/eval/actors", "", `{}`)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusNotFound)
	}
	if body := decodeErrorEnvelope(t, recorder); body.Code != "not_found" {
		t.Fatalf("code = %q, want not_found", body.Code)
	}
}

func TestMeRequiresAuthentication(t *testing.T) {
	t.Parallel()
	recorder := doJSON(t, newUnitServer(false), http.MethodGet, "/api/me", "", "")
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}
	if body := decodeErrorEnvelope(t, recorder); body.Code != "unauthenticated" {
		t.Fatalf("code = %q, want unauthenticated", body.Code)
	}
}

func TestMeReturnsClaims(t *testing.T) {
	t.Parallel()
	id := uuid.NewString()
	token := issueUnitToken(t, id, auth.RoleRestaurant)
	recorder := doJSON(t, newUnitServer(false), http.MethodGet, "/api/me", token, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusOK)
	}
	var body meResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.ID.String() != id || body.Role != auth.RoleRestaurant {
		t.Fatalf("body = %+v, want id %s role restaurant", body, id)
	}
}

func TestRegisterRejectsBadBody(t *testing.T) {
	t.Parallel()
	recorder := doJSON(t, newUnitServer(false), http.MethodPost, "/api/auth/register", "", `{`)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusBadRequest)
	}
	body := decodeErrorEnvelope(t, recorder)
	if body.Code != "validation_failed" {
		t.Fatalf("code = %q, want validation_failed", body.Code)
	}
	if body.Details == nil {
		t.Fatalf("details must always be present: %s", recorder.Body.String())
	}
}

func TestRegisterValidation(t *testing.T) {
	t.Parallel()
	bad := `{"email":"not-an-email","password":"short","role":"admin","name":""}`
	recorder := doJSON(t, newUnitServer(false), http.MethodPost, "/api/auth/register", "", bad)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusBadRequest)
	}
	body := decodeErrorEnvelope(t, recorder)
	if body.Code != "validation_failed" {
		t.Fatalf("code = %q, want validation_failed", body.Code)
	}
	fields, _ := body.Details["fields"].([]any)
	if len(fields) != 4 {
		t.Fatalf("expected four invalid fields, got %v", body.Details["fields"])
	}
}

func TestLoginValidation(t *testing.T) {
	t.Parallel()
	recorder := doJSON(t, newUnitServer(false), http.MethodPost, "/api/auth/login", "", `{"email":"","password":""}`)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusBadRequest)
	}
	if body := decodeErrorEnvelope(t, recorder); body.Code != "validation_failed" {
		t.Fatalf("code = %q, want validation_failed", body.Code)
	}
}

func TestOrdersRequiresCustomerRole(t *testing.T) {
	t.Parallel()
	server := newUnitServer(false)

	// no token at all
	recorder := doJSON(t, server, http.MethodPost, "/api/orders", "", `{}`)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("no token: status = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}

	// wrong role
	token := issueUnitToken(t, uuid.NewString(), auth.RoleRider)
	recorder = doJSON(t, server, http.MethodPost, "/api/orders", token, `{}`)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("wrong role: status = %d, want %d", recorder.Code, http.StatusForbidden)
	}
	if body := decodeErrorEnvelope(t, recorder); body.Code != "forbidden" {
		t.Fatalf("wrong role: code = %q, want forbidden", body.Code)
	}

	// right role reaches the handler: the missing key is a 400 before any
	// database access (the unit server has none)
	token = issueUnitToken(t, uuid.NewString(), auth.RoleCustomer)
	recorder = doJSON(t, server, http.MethodPost, "/api/orders", token, `{}`)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("customer: status = %d, want %d", recorder.Code, http.StatusBadRequest)
	}
	if body := decodeErrorEnvelope(t, recorder); body.Code != "missing_idempotency_key" {
		t.Fatalf("customer: code = %q, want missing_idempotency_key", body.Code)
	}
}

func TestRiderRoutesSelfGuard(t *testing.T) {
	t.Parallel()
	server := newUnitServer(false)
	self := uuid.NewString()
	other := uuid.NewString()

	for _, tc := range []struct {
		name  string
		token string
		path  string
		want  int
	}{
		// no database behind the unit server: the guards pass, the
		// handler itself answers the misconfiguration 500
		{"own id", issueUnitToken(t, self, auth.RoleRider), "/api/riders/" + self + "/offers", http.StatusInternalServerError},
		{"foreign id", issueUnitToken(t, self, auth.RoleRider), "/api/riders/" + other + "/offers", http.StatusForbidden},
		{"not a uuid", issueUnitToken(t, self, auth.RoleRider), "/api/riders/not-a-uuid/offers", http.StatusBadRequest},
		{"wrong role", issueUnitToken(t, self, auth.RoleCustomer), "/api/riders/" + self + "/offers", http.StatusForbidden},
	} {
		recorder := doJSON(t, server, http.MethodGet, tc.path, tc.token, "")
		if recorder.Code != tc.want {
			t.Fatalf("%s: status = %d, want %d", tc.name, recorder.Code, tc.want)
		}
	}
}

func TestErrorEnvelopeCarriesRequestID(t *testing.T) {
	t.Parallel()
	server := newUnitServer(false)
	request := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	request.Header.Set("X-Request-Id", "step1-check")
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	body := decodeErrorEnvelope(t, recorder)
	if got, _ := body.Details["request_id"].(string); got != "step1-check" {
		t.Fatalf("details.request_id = %q, want step1-check (%s)", got, recorder.Body.String())
	}
}
