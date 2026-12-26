package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"testing"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/platform/postgres"
	redisplatform "github.com/quantadude/tomato/internal/platform/redis"
)

// newSurgeEndpointServer answers admin/surge against a real database and
// Redis, so the measurement behind the endpoint runs for real.
func newSurgeEndpointServer(t *testing.T) *Server {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database test")
	}
	addr := firstSetEnv("TEST_HTTPAPI_REDIS_ADDR", "TEST_REDIS_ADDR", "REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set; skipping Redis test")
	}
	pool, err := postgres.Open(context.Background(), databaseURL)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(pool.Close)
	redisClient, err := redisplatform.Open(context.Background(), addr, "", 9)
	if err != nil {
		t.Fatalf("open endpoint-test Redis: %v", err)
	}
	t.Cleanup(func() { _ = redisClient.Close() })
	return NewServer(Dependencies{
		DB:        pool,
		Redis:     redisClient,
		JWTSecret: []byte(unitTestSecret),
		Defaults:  auth.Defaults{Lat: 28.6139, Lng: 77.209, RiderCapacity: 2},
	})
}

func TestAdminSurgeReportsTheMeasuredState(t *testing.T) {
	t.Parallel()
	server := newSurgeEndpointServer(t)
	admin := issueUnitToken(t, uuid.NewString(), auth.RoleAdmin)

	recorder := doJSON(t, server, http.MethodGet,
		"/api/admin/surge?lat=28.61&lng=77.20", admin, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", recorder.Code, recorder.Body.String())
	}
	var state struct {
		Surge     bool    `json:"surge"`
		Waiting   int     `json:"waiting"`
		FreeSlots int     `json:"free_slots"`
		RadiusKm  float64 `json:"radius_km"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &state); err != nil {
		t.Fatalf("decode the surge state: %v", err)
	}
	if state.RadiusKm <= 0 {
		t.Fatalf("radius_km = %v, want a positive search radius", state.RadiusKm)
	}
	if state.Surge && state.Waiting <= state.FreeSlots {
		t.Fatalf("state = %+v, surge without demand beyond supply", state)
	}
}

func TestAdminSurgeIsAdminOnly(t *testing.T) {
	t.Parallel()
	server := newSurgeEndpointServer(t)
	customer := issueUnitToken(t, uuid.NewString(), auth.RoleCustomer)

	recorder := doJSON(t, server, http.MethodGet,
		"/api/admin/surge?lat=28.61&lng=77.20", customer, "")
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("customer status = %d, want 403", recorder.Code)
	}
	recorder = doJSON(t, server, http.MethodGet, "/api/admin/surge?lat=28.61&lng=77.20", "", "")
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous status = %d, want 401", recorder.Code)
	}
}

func TestAdminSurgeRejectsCoordinatesOutOfRange(t *testing.T) {
	t.Parallel()
	server := newSurgeEndpointServer(t)
	admin := issueUnitToken(t, uuid.NewString(), auth.RoleAdmin)

	for _, query := range []string{
		"?lat=91&lng=0", "?lat=28.61", "?lng=77.20", "?lat=abc&lng=0",
	} {
		recorder := doJSON(t, server, http.MethodGet, "/api/admin/surge"+query, admin, "")
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("query %q status = %d, want 400", query, recorder.Code)
		}
	}
}
