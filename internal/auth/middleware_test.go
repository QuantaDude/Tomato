package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

func newGuardedRouter(t *testing.T) chi.Router {
	t.Helper()
	r := chi.NewRouter()
	r.Get("/public", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("public"))
	})
	r.Group(func(g chi.Router) {
		g.Use(Authenticator([]byte(testSecret)))
		g.Get("/me", func(w http.ResponseWriter, req *http.Request) {
			claims, _ := ClaimsFromContext(req.Context())
			_, _ = w.Write([]byte(claims.Subject))
		})
		g.With(RoleGuard(RoleRider)).Get("/rider", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("rider"))
		})
		g.With(SelfGuard("id")).Get("/actors/{id}", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("self"))
		})
	})
	return r
}

func TestAuthenticatorRejectsMissingHeader(t *testing.T) {
	t.Parallel()
	recorder := httptest.NewRecorder()
	newGuardedRouter(t).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/me", nil))
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}
	var body map[string]struct {
		Code    string         `json:"code"`
		Details map[string]any `json:"details"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if body["error"].Code != "unauthenticated" {
		t.Fatalf("code = %q", body["error"].Code)
	}
	if body["error"].Details == nil {
		t.Fatal("details must always be present in the error envelope")
	}
}

func TestAuthenticatorRejectsGarbageHeader(t *testing.T) {
	t.Parallel()
	for _, header := range []string{"Token abc", "Bearer", "Bearer "} {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/me", nil)
		request.Header.Set("Authorization", header)
		newGuardedRouter(t).ServeHTTP(recorder, request)
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("header %q: status = %d, want %d", header, recorder.Code, http.StatusUnauthorized)
		}
	}
}

func TestAuthenticatorAcceptsValidToken(t *testing.T) {
	t.Parallel()
	id := uuid.NewString()
	token, err := IssueToken([]byte(testSecret), id, RoleRider, time.Minute)
	if err != nil {
		t.Fatalf("IssueToken() error = %v", err)
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/me", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	newGuardedRouter(t).ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusOK)
	}
	if recorder.Body.String() != id {
		t.Fatalf("body = %q, want subject %q", recorder.Body.String(), id)
	}
}

func TestRoleGuardRejectsOtherRoles(t *testing.T) {
	t.Parallel()
	token, err := IssueToken([]byte(testSecret), uuid.NewString(), RoleCustomer, time.Minute)
	if err != nil {
		t.Fatalf("IssueToken() error = %v", err)
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/rider", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	newGuardedRouter(t).ServeHTTP(recorder, request)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusForbidden)
	}
}

func TestSelfGuardComparesUUIDs(t *testing.T) {
	t.Parallel()
	self := uuid.NewString()
	other := uuid.NewString()
	token, err := IssueToken([]byte(testSecret), self, RoleRider, time.Minute)
	if err != nil {
		t.Fatalf("IssueToken() error = %v", err)
	}

	for _, tc := range []struct {
		path string
		want int
	}{
		{"/actors/" + self, http.StatusOK},
		{"/actors/" + other, http.StatusForbidden},
		{"/actors/not-a-uuid", http.StatusBadRequest},
	} {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, tc.path, nil)
		request.Header.Set("Authorization", "Bearer "+token)
		newGuardedRouter(t).ServeHTTP(recorder, request)
		if recorder.Code != tc.want {
			t.Fatalf("%s: status = %d, want %d", tc.path, recorder.Code, tc.want)
		}
	}
}

func TestGuardsFailClosedWithoutAuthenticator(t *testing.T) {
	t.Parallel()
	router := chi.NewRouter()
	router.With(RoleGuard(RoleRider)).Get("/rider", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("rider"))
	})
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/rider", nil))
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusInternalServerError)
	}
}

func TestMiddlewareEnvelopeMatchesSpec(t *testing.T) {
	t.Parallel()
	router := chi.NewRouter()
	router.Group(func(g chi.Router) {
		g.Use(Authenticator([]byte(testSecret)))
		g.Get("/me", func(w http.ResponseWriter, _ *http.Request) {})
	})
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/me", nil))
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if body.Error.Code == "" || body.Error.Message == "" || body.Error.Details == nil {
		t.Fatalf("envelope must have code, message and details: %s", recorder.Body.String())
	}
}
