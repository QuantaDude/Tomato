package httpapi

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/platform/redis"
	"github.com/quantadude/tomato/internal/riders"
)

// The location route needs no database, only the Redis location store,
// so these tests run against a unit server with a real Redis connection
// to a dedicated logical database (default 13).
func newLocationServer(t *testing.T) (*Server, *goredis.Client) {
	t.Helper()
	addr := firstSetEnv("TEST_HTTPAPI_REDIS_ADDR", "TEST_REDIS_ADDR", "REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set; skipping Redis test")
	}
	db := 13
	if raw := os.Getenv("TEST_HTTPAPI_REDIS_DB"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			t.Fatalf("TEST_HTTPAPI_REDIS_DB = %q: must be a non-negative integer", raw)
		}
		db = parsed
	}
	ctx := context.Background()
	client, err := redis.Open(ctx, addr, "", db)
	if err != nil {
		t.Fatalf("open httpapi-test Redis db %d at %s: %v", db, addr, err)
	}
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("flush httpapi-test Redis db %d: %v", db, err)
	}
	t.Cleanup(func() { _ = client.Close() })
	server := NewServer(Dependencies{
		Redis:     client,
		JWTSecret: []byte(unitTestSecret),
		Defaults:  auth.Defaults{Lat: 28.6139, Lng: 77.209, RiderCapacity: 2},
	})
	return server, client
}

func firstSetEnv(names ...string) string {
	for _, name := range names {
		if v := os.Getenv(name); v != "" {
			return v
		}
	}
	return ""
}

// mentionInFields reports whether the validation error names the field.
func mentionInFields(t *testing.T, recorder *httptest.ResponseRecorder, want string) bool {
	t.Helper()
	body := decodeErrorEnvelope(t, recorder)
	if fields, ok := body.Details["fields"].([]any); ok {
		for _, field := range fields {
			if value, ok := field.(string); ok && value == want {
				return true
			}
		}
	}
	return strings.Contains(body.Message, want)
}

// The happy path: a ping by the rider themselves answers 204 and lands
// in the location store; every malformed body answers the standard
// envelope with the offending field, and none of them writes anything.
func TestRiderLocationIngestsAndValidates(t *testing.T) {
	server, client := newLocationServer(t)
	ctx := context.Background()
	rider := uuid.NewString()
	token := issueUnitToken(t, rider, auth.RoleRider)

	recorder := doJSON(t, server, http.MethodPost, "/api/riders/"+rider+"/location",
		token, `{"lat": 28.6119, "lng": 77.2091}`)
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (%s)", recorder.Code, recorder.Body.String())
	}
	positions, err := client.GeoPos(ctx, riders.GeoKey, rider).Result()
	if err != nil || len(positions) != 1 || positions[0] == nil {
		t.Fatalf("GEOPOS after ping: %v (%v)", positions, err)
	}
	if math.Abs(positions[0].Latitude-28.6119) > 1e-4 || math.Abs(positions[0].Longitude-77.2091) > 1e-4 {
		t.Fatalf("stored position = (%v, %v), want the pinged one",
			positions[0].Latitude, positions[0].Longitude)
	}
	score, err := client.ZScore(ctx, riders.SeenKey, rider).Result()
	if err != nil {
		t.Fatalf("freshness score missing: %v", err)
	}
	if age := time.Since(time.Unix(int64(score), 0)); age > 5*time.Second {
		t.Fatalf("freshness score = %v (%s old), want just now", score, age)
	}

	for name, tc := range map[string]struct {
		body   string
		wantIn string
	}{
		"latitude out of range":  {`{"lat": 90.5, "lng": 77.2091}`, "lat"},
		"longitude out of range": {`{"lat": 28.61, "lng": -180.5}`, "lng"},
		"missing longitude":      {`{"lat": 28.61}`, "lng"},
		"not json":               {`{lat: 28.61}`, "valid JSON"},
		"empty body":             {``, "valid JSON"},
	} {
		recorder := doJSON(t, server, http.MethodPost, "/api/riders/"+rider+"/location", token, tc.body)
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400 (%s)", name, recorder.Code, recorder.Body.String())
		}
		if got := decodeErrorEnvelope(t, recorder).Code; got != "validation_failed" {
			t.Fatalf("%s: code = %q, want validation_failed", name, got)
		}
		if !mentionInFields(t, recorder, tc.wantIn) {
			t.Fatalf("%s: details = %v, want %q mentioned", name, recorder.Body.String(), tc.wantIn)
		}
	}

	// only the one successful request wrote anything
	members, err := client.ZRange(ctx, riders.SeenKey, 0, -1).Result()
	if err != nil || len(members) != 1 || members[0] != rider {
		t.Fatalf("riders:seen = %v (%v), want only the one pinged rider", members, err)
	}
}

// The route guards: no token is 401, a foreign role is 403 and another
// rider's id is 403 — before anything reaches Redis.
func TestRiderLocationGuards(t *testing.T) {
	server, client := newLocationServer(t)
	rider := uuid.NewString()
	other := uuid.NewString()
	riderToken := issueUnitToken(t, rider, auth.RoleRider)
	customerToken := issueUnitToken(t, uuid.NewString(), auth.RoleCustomer)
	path := "/api/riders/" + rider + "/location"
	body := `{"lat": 28.6119, "lng": 77.2091}`

	for name, tc := range map[string]struct {
		token string
		path  string
	}{
		"no token":         {"", path},
		"customer role":    {customerToken, path},
		"another rider id": {riderToken, "/api/riders/" + other + "/location"},
	} {
		recorder := doJSON(t, server, http.MethodPost, tc.path, tc.token, body)
		want := http.StatusUnauthorized
		if tc.token != "" {
			want = http.StatusForbidden
		}
		if recorder.Code != want {
			t.Fatalf("%s: status = %d, want %d (%s)", name, recorder.Code, want, recorder.Body.String())
		}
	}
	if n, err := client.ZCard(context.Background(), riders.SeenKey).Result(); err != nil || n != 0 {
		t.Fatalf("riders:seen holds %d members after refused pings (err = %v), want 0", n, err)
	}
}
